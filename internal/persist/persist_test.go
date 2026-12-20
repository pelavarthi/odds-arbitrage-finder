package persist

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

var t0 = time.Date(2026, 12, 20, 17, 0, 0, 0, time.UTC)

func entry(book string, at time.Time, home, away odds.Decimal) store.Entry {
	return store.Entry{
		Market: odds.Market{
			ID:    "game1-ml",
			Book:  book,
			Event: "Home vs Away",
			Outcomes: []odds.Outcome{
				{Name: "home", Odds: home},
				{Name: "away", Odds: away},
			},
		},
		FetchedAt: at,
	}
}

func arbAlert(t *testing.T, at time.Time) alert.Alert {
	t.Helper()
	opp, found, err := arbitrage.Detect([]arbitrage.Quote{
		{Outcome: "home", Book: "book-b", Odds: 2.10},
		{Outcome: "away", Book: "book-c", Odds: 2.10},
	}, 100)
	if err != nil || !found {
		t.Fatalf("detect: found=%v err=%v", found, err)
	}
	return alert.Alert{
		MarketID:    "game1-ml",
		Event:       "Home vs Away",
		Opportunity: opp,
		DetectedAt:  at,
	}
}

func openTemp(t *testing.T) (*Log, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "data", "odds.jsonl")
	log, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { log.Close() })
	return log, path
}

func TestRoundTripMarketsAndArbs(t *testing.T) {
	log, path := openTemp(t)
	if err := log.AppendMarkets([]store.Entry{
		entry("book-a", t0, 1.91, 1.91),
		entry("book-b", t0, 2.10, 1.80),
	}); err != nil {
		t.Fatal(err)
	}
	if err := log.AppendArb(arbAlert(t, t0.Add(time.Minute))); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}

	records, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Markets) != 2 || len(records.Arbs) != 1 {
		t.Fatalf("loaded %d markets, %d arbs; want 2 and 1", len(records.Markets), len(records.Arbs))
	}
	got := records.Markets[1]
	if got.Market.Book != "book-b" || got.Market.Outcomes[0].Odds != 2.10 || !got.FetchedAt.Equal(t0) {
		t.Errorf("market record = %+v, want book-b home 2.10 at t0", got)
	}
	arb := records.Arbs[0]
	if arb.MarketID != "game1-ml" || len(arb.Opportunity.Legs) != 2 {
		t.Errorf("arb record = %+v", arb)
	}
	if arb.Opportunity.ProfitPercent < 4.9 || arb.Opportunity.ProfitPercent > 5.1 {
		t.Errorf("profit percent = %v, want about 5", arb.Opportunity.ProfitPercent)
	}
}

func TestReopenAppendsInsteadOfTruncating(t *testing.T) {
	log, path := openTemp(t)
	if err := log.AppendMarket(entry("book-a", t0, 1.91, 1.91)); err != nil {
		t.Fatal(err)
	}
	log.Close()

	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer again.Close()
	if err := again.AppendMarket(entry("book-a", t0.Add(time.Minute), 1.95, 1.87)); err != nil {
		t.Fatal(err)
	}
	records, err := again.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Markets) != 2 {
		t.Fatalf("markets = %d, want both appends kept", len(records.Markets))
	}
	latest := records.LatestMarkets()
	if len(latest) != 1 || latest[0].Market.Outcomes[0].Odds != 1.95 {
		t.Errorf("latest = %+v, want the newer 1.95 price only", latest)
	}
}

func TestRestoreRebuildsStoreWithLatestPrices(t *testing.T) {
	records := Records{Markets: []MarketRecord{
		{Market: entry("book-a", t0.Add(time.Minute), 1.95, 1.87).Market, FetchedAt: t0.Add(time.Minute)},
		{Market: entry("book-a", t0, 1.91, 1.91).Market, FetchedAt: t0},
		{Market: entry("book-b", t0, 2.10, 1.80).Market, FetchedAt: t0},
	}}
	restored, err := records.Restore()
	if err != nil {
		t.Fatal(err)
	}
	if restored.Len() != 2 {
		t.Fatalf("restored %d markets, want 2", restored.Len())
	}
	got, ok := restored.Get("book-a", "game1-ml")
	if !ok || got.Market.Outcomes[0].Odds != 1.95 {
		t.Errorf("book-a home = %v (ok=%v), want latest 1.95 even though it was written first", got.Market.Outcomes[0].Odds, ok)
	}
	// Restored prices keep their fetch times, so staleness still applies:
	// an hour later with a one-minute max age, nothing is fresh.
	if snap := restored.Snapshot(t0.Add(time.Hour), time.Minute); len(snap.Entries) != 0 {
		t.Errorf("snapshot has %d fresh entries an hour later, want 0", len(snap.Entries))
	}
}

func TestTornLastLineIsSkipped(t *testing.T) {
	log, path := openTemp(t)
	if err := log.AppendMarket(entry("book-a", t0, 1.91, 1.91)); err != nil {
		t.Fatal(err)
	}
	log.Close()
	// A crash mid-append leaves half a record with no newline.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"v":1,"type":"market","fetched_at":"2026-12-20T17:0`); err != nil {
		t.Fatal(err)
	}
	f.Close()

	records, err := Load(path)
	if err != nil {
		t.Fatalf("torn last line should load, got %v", err)
	}
	if len(records.Markets) != 1 {
		t.Errorf("markets = %d, want the one whole record", len(records.Markets))
	}
}

func TestCorruptMiddleLineIsAnError(t *testing.T) {
	log, path := openTemp(t)
	if err := log.AppendMarkets([]store.Entry{
		entry("book-a", t0, 1.91, 1.91),
		entry("book-b", t0, 2.10, 1.80),
	}); err != nil {
		t.Fatal(err)
	}
	log.Close()

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	lines[0] = `{"v":1,"type":"market",broken`
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil || !strings.Contains(err.Error(), "line 1") {
		t.Errorf("err = %v, want a line 1 corruption error", err)
	}
}

func TestBadValuesAreRejectedOnAppendAndLoad(t *testing.T) {
	log, path := openTemp(t)
	bad := entry("book-a", t0, 1.91, 1.91)
	bad.Market.Outcomes[0].Odds = 0.95
	if err := log.AppendMarket(bad); err == nil {
		t.Error("appending odds below 1.0 should fail")
	}
	noTime := entry("book-a", time.Time{}, 1.91, 1.91)
	if err := log.AppendMarket(noTime); err == nil {
		t.Error("appending a market with no fetch time should fail")
	}
	// A batch with one bad entry writes nothing at all.
	if err := log.AppendMarkets([]store.Entry{entry("book-b", t0, 2.10, 1.80), bad}); err == nil {
		t.Error("batch with a bad entry should fail")
	}
	records, err := log.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Markets) != 0 {
		t.Errorf("markets = %d, want nothing written by rejected appends", len(records.Markets))
	}
	log.Close()

	// Well-formed JSON with impossible values is corruption, not a torn
	// write, even on the last line.
	line := `{"v":1,"type":"arb","detected_at":"2026-12-20T17:00:00Z","market_id":"m","event":"e",` +
		`"opportunity":{"legs":[],"total_stake":100,"guaranteed_payout":105,"profit":5,"profit_percent":5,"implied_sum":0.95}}` + "\n"
	if err := os.WriteFile(path, []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(path); err == nil {
		t.Error("arb with no legs should fail to load")
	}
}

func TestArbsSinceAndMissingFile(t *testing.T) {
	records, err := Load(filepath.Join(t.TempDir(), "never-written.jsonl"))
	if err != nil || len(records.Markets) != 0 || len(records.Arbs) != 0 {
		t.Errorf("missing file = %+v, %v; want empty, no error", records, err)
	}

	log, _ := openTemp(t)
	for _, at := range []time.Time{t0, t0.Add(time.Hour), t0.Add(2 * time.Hour)} {
		if err := log.AppendArb(arbAlert(t, at)); err != nil {
			t.Fatal(err)
		}
	}
	loaded, err := log.Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.ArbsSince(t0.Add(time.Hour)); len(got) != 2 {
		t.Errorf("arbs since t0+1h = %d, want 2 (boundary included)", len(got))
	}
}

func TestCompactKeepsLatestMarketsAndAllArbs(t *testing.T) {
	log, path := openTemp(t)
	for i := 0; i < 5; i++ {
		price := odds.Decimal(1.90 + float64(i)*0.01)
		if err := log.AppendMarket(entry("book-a", t0.Add(time.Duration(i)*time.Minute), price, 1.91)); err != nil {
			t.Fatal(err)
		}
	}
	if err := log.AppendMarket(entry("book-b", t0, 2.10, 1.80)); err != nil {
		t.Fatal(err)
	}
	if err := log.AppendArb(arbAlert(t, t0)); err != nil {
		t.Fatal(err)
	}
	if err := log.Compact(); err != nil {
		t.Fatal(err)
	}
	records, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Markets) != 2 || len(records.Arbs) != 1 {
		t.Fatalf("after compact: %d markets, %d arbs; want 2 and 1", len(records.Markets), len(records.Arbs))
	}
	latest := records.LatestMarkets()
	if latest[0].Market.Book != "book-a" || latest[0].Market.Outcomes[0].Odds != 1.94 {
		t.Errorf("book-a latest = %v, want the last written 1.94", latest[0].Market.Outcomes[0].Odds)
	}
	// The log stays appendable after compaction.
	if err := log.AppendMarket(entry("book-a", t0.Add(time.Hour), 2.00, 1.85)); err != nil {
		t.Fatal(err)
	}
	records, err = log.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Markets) != 3 {
		t.Errorf("markets after post-compact append = %d, want 3", len(records.Markets))
	}
}

func TestConcurrentAppendsStayWholeLines(t *testing.T) {
	log, _ := openTemp(t)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := log.AppendMarket(entry("book-a", t0, 1.91, 1.91)); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	records, err := log.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(records.Markets) != 20 {
		t.Errorf("markets = %d, want 20 whole records", len(records.Markets))
	}
}
