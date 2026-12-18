package alert

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

var start = time.Date(2026, 12, 18, 17, 0, 0, 0, time.UTC)

// table builds a two-book market whose best prices are homeBest and
// awayBest, so tests control the arbitrage size directly. 2.10/2.10 is
// about 5% profit; 1.90/1.90 is no arbitrage at all.
func table(t *testing.T, id string, homeBest, awayBest odds.Decimal) compare.Table {
	t.Helper()
	markets := []odds.Market{
		{ID: id, Book: "book-a", Event: "Home vs Away", Outcomes: []odds.Outcome{
			{Name: "home", Odds: homeBest}, {Name: "away", Odds: 1.80},
		}},
		{ID: id, Book: "book-b", Event: "Home vs Away", Outcomes: []odds.Outcome{
			{Name: "home", Odds: 1.80}, {Name: "away", Odds: awayBest},
		}},
	}
	tbl, err := compare.Compare(markets)
	if err != nil {
		t.Fatal(err)
	}
	return tbl
}

type recorder struct {
	alerts []Alert
	fail   bool
}

func (r *recorder) Send(a Alert) error {
	if r.fail {
		return errors.New("sink down")
	}
	r.alerts = append(r.alerts, a)
	return nil
}

func newAlerter(t *testing.T, minProfit float64, cooldown time.Duration, sink Sink) *Alerter {
	t.Helper()
	a, err := New(Config{MinProfitPercent: minProfit, Cooldown: cooldown, TotalStake: 100}, sink)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestAlertsOnceAboveThreshold(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 1, 0, sink)
	arb := table(t, "game1-ml", 2.10, 2.10)

	sent, err := a.Scan([]compare.Table{arb}, start)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || len(sink.alerts) != 1 {
		t.Fatalf("sent %d alerts, sink got %d, want 1 each", len(sent), len(sink.alerts))
	}
	if sent[0].Reminder {
		t.Error("first sighting marked as reminder")
	}
	if sent[0].Opportunity.ProfitPercent < 4.9 || sent[0].Opportunity.ProfitPercent > 5.1 {
		t.Errorf("profit %.2f%%, want about 5%%", sent[0].Opportunity.ProfitPercent)
	}

	// The next poll sees the same prices and stays quiet.
	sent, err = a.Scan([]compare.Table{arb}, start.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 0 {
		t.Fatalf("repeat sighting sent %d alerts, want 0", len(sent))
	}
	stats := a.Stats()
	if stats.Scans != 2 || stats.Qualifying != 2 || stats.Sent != 1 || stats.Suppressed != 1 {
		t.Errorf("stats %+v, want 2 scans, 2 qualifying, 1 sent, 1 suppressed", stats)
	}
}

func TestBelowThresholdAndNoArbitrageStayQuiet(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 6, 0, sink) // the 5% arbitrage is too thin

	for _, tbl := range []compare.Table{
		table(t, "game1-ml", 2.10, 2.10),
		table(t, "game2-ml", 1.90, 1.90),
	} {
		sent, err := a.Scan([]compare.Table{tbl}, start)
		if err != nil {
			t.Fatal(err)
		}
		if len(sent) != 0 {
			t.Fatalf("market %s sent %d alerts, want 0", tbl.MarketID, len(sent))
		}
	}
	if len(a.History()) != 0 {
		t.Errorf("history has %d alerts, want 0", len(a.History()))
	}
}

func TestChangedLegsAlertAgain(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 1, 0, sink)

	if _, err := a.Scan([]compare.Table{table(t, "game1-ml", 2.10, 2.10)}, start); err != nil {
		t.Fatal(err)
	}
	// Away drifts from 2.10 to 2.20: same market, different trade.
	sent, err := a.Scan([]compare.Table{table(t, "game1-ml", 2.10, 2.20)}, start.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatalf("changed legs sent %d alerts, want 1", len(sent))
	}
	if sent[0].Opportunity.ProfitPercent <= 5 {
		t.Errorf("profit %.2f%%, want above the old 5%%", sent[0].Opportunity.ProfitPercent)
	}
}

func TestDisappearingArbitrageAlertsWhenItReturns(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 1, 0, sink)
	arb := table(t, "game1-ml", 2.10, 2.10)

	if _, err := a.Scan([]compare.Table{arb}, start); err != nil {
		t.Fatal(err)
	}
	// Prices converge, then the market drops out of the snapshot.
	if _, err := a.Scan([]compare.Table{table(t, "game1-ml", 1.90, 1.90)}, start.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Scan(nil, start.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	sent, err := a.Scan([]compare.Table{arb}, start.Add(3*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].Reminder {
		t.Fatalf("returned arbitrage sent %+v, want one fresh alert", sent)
	}
}

func TestCooldownRepeatsAsReminder(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 1, 10*time.Minute, sink)
	arb := table(t, "game1-ml", 2.10, 2.10)

	if _, err := a.Scan([]compare.Table{arb}, start); err != nil {
		t.Fatal(err)
	}
	sent, err := a.Scan([]compare.Table{arb}, start.Add(9*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 0 {
		t.Fatalf("inside cooldown sent %d alerts, want 0", len(sent))
	}
	sent, err = a.Scan([]compare.Table{arb}, start.Add(10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || !sent[0].Reminder {
		t.Fatalf("after cooldown sent %+v, want one reminder", sent)
	}
}

func TestSinkFailureRetriesNextScan(t *testing.T) {
	sink := &recorder{fail: true}
	a := newAlerter(t, 1, 0, sink)
	arb := table(t, "game1-ml", 2.10, 2.10)

	if _, err := a.Scan([]compare.Table{arb}, start); err == nil {
		t.Fatal("scan with failing sink returned no error")
	}
	sink.fail = false
	sent, err := a.Scan([]compare.Table{arb}, start.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 {
		t.Fatalf("retry sent %d alerts, want 1 (failure must not mark it seen)", len(sent))
	}
}

func TestScanSortsMostProfitableFirst(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 1, 0, sink)
	tables := []compare.Table{
		table(t, "small-ml", 2.05, 2.05), // about 2.5%
		table(t, "big-ml", 2.20, 2.20),   // 10%
	}
	sent, err := a.Scan(tables, start)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 2 || sent[0].MarketID != "big-ml" || sent[1].MarketID != "small-ml" {
		t.Fatalf("alerts %+v, want big-ml first", sent)
	}
	if got := a.History(); len(got) != 2 || got[0].MarketID != "big-ml" {
		t.Errorf("history %+v, want both alerts in send order", got)
	}
}

func TestAlertStringNamesLegsAndProfit(t *testing.T) {
	sink := &recorder{}
	a := newAlerter(t, 1, 0, sink)
	sent, err := a.Scan([]compare.Table{table(t, "game1-ml", 2.10, 2.10)}, start)
	if err != nil {
		t.Fatal(err)
	}
	msg := sent[0].String()
	for _, want := range []string{"game1-ml", "5.00% profit", "home at book-a", "away at book-b"} {
		if !strings.Contains(msg, want) {
			t.Errorf("alert message %q missing %q", msg, want)
		}
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	sink := &recorder{}
	for _, cfg := range []Config{
		{MinProfitPercent: -1, TotalStake: 100},
		{MinProfitPercent: 1, Cooldown: -time.Minute, TotalStake: 100},
		{MinProfitPercent: 1, TotalStake: 0},
	} {
		if _, err := New(cfg, sink); err == nil {
			t.Errorf("config %+v accepted, want error", cfg)
		}
	}
	if _, err := New(Config{MinProfitPercent: 1, TotalStake: 100}, nil); err == nil {
		t.Error("nil sink accepted, want error")
	}
}
