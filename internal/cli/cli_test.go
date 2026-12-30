package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/persist"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

var now = time.Date(2026, 12, 21, 17, 0, 0, 0, time.UTC)

func entry(book, id string, at time.Time, home, away odds.Decimal) store.Entry {
	return store.Entry{
		Market: odds.Market{
			ID:    id,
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

func arb(t *testing.T, at time.Time, home, away odds.Decimal) alert.Alert {
	t.Helper()
	opp, found, err := arbitrage.Detect([]arbitrage.Quote{
		{Outcome: "home", Book: "book-b", Odds: home},
		{Outcome: "away", Book: "book-c", Odds: away},
	}, 100)
	if err != nil || !found {
		t.Fatalf("detect %v/%v: found=%v err=%v", home, away, found, err)
	}
	return alert.Alert{
		MarketID:    "game1-ml",
		Event:       "Home vs Away",
		Opportunity: opp,
		DetectedAt:  at,
	}
}

// seedLog writes a small history: three books on game1-ml (book-c
// stale, book-b with an older snapshot that must lose to its newer
// one), one other market, and arbitrages on two days.
func seedLog(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "odds.jsonl")
	log, err := persist.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	entries := []store.Entry{
		entry("book-b", "game1-ml", now.Add(-time.Hour), 1.95, 1.95),
		entry("book-a", "game1-ml", now.Add(-30*time.Second), 1.909, 1.909),
		entry("book-b", "game1-ml", now.Add(-20*time.Second), 2.10, 1.80),
		entry("book-c", "game1-ml", now.Add(-10*time.Minute), 2.00, 1.95),
		entry("book-a", "game2-ml", now.Add(-15*time.Second), 1.50, 2.60),
	}
	if err := log.AppendMarkets(entries); err != nil {
		t.Fatal(err)
	}
	for _, a := range []alert.Alert{
		arb(t, now.Add(-26*time.Hour), 2.10, 2.10), // yesterday, 5%
		arb(t, now.Add(-2*time.Hour), 2.02, 2.02),  // today, ~1%
		arb(t, now.Add(-time.Hour), 2.10, 2.10),    // today, 5%
	} {
		if err := log.AppendArb(a); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func run(t *testing.T, path string, args ...string) (string, string, int) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	full := append([]string{"-log", path}, args...)
	code := Run(context.Background(), full, &stdout, &stderr, now)
	return stdout.String(), stderr.String(), code
}

func TestMarketsListsLatestAndMarksStale(t *testing.T) {
	out, _, code := run(t, seedLog(t), "markets")
	if code != 0 {
		t.Fatalf("code = %d, out = %q", code, out)
	}
	for _, want := range []string{
		"book-a game1-ml", "book-b game1-ml", "home 2.100", // latest book-b, not 1.95
		"book-c game1-ml", "(stale)", "book-a game2-ml",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("markets output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "home 1.950") {
		t.Errorf("older book-b snapshot leaked into latest:\n%s", out)
	}
}

func TestMarketsFilters(t *testing.T) {
	path := seedLog(t)
	out, _, _ := run(t, path, "markets", "-book", "book-a")
	if strings.Contains(out, "book-b") || !strings.Contains(out, "game2-ml") {
		t.Errorf("-book filter wrong:\n%s", out)
	}
	out, _, _ = run(t, path, "markets", "-fresh")
	if strings.Contains(out, "book-c") {
		t.Errorf("-fresh should hide stale book-c:\n%s", out)
	}
	out, _, _ = run(t, path, "markets", "-market", "game1-ml", "-fresh")
	for _, want := range []string{
		"best prices for game1-ml across 2 books",
		"home: best 2.100 at book-b",
		"arbitrage: false", // fresh bests are 2.10 and 1.909, sum above 1
	} {
		if !strings.Contains(out, want) {
			t.Errorf("best table missing %q:\n%s", want, out)
		}
	}
}

func TestMarketsBestTableFindsArbitrage(t *testing.T) {
	// With stale book-c included, bests are 2.10 and 1.95: an arbitrage.
	out, _, code := run(t, seedLog(t), "markets", "-market", "game1-ml")
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	for _, want := range []string{"arbitrage: true", "bet $", "guaranteed $"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestArbsFiltersNewestFirst(t *testing.T) {
	path := seedLog(t)
	out, _, _ := run(t, path, "arbs")
	if got := strings.Count(out, "profit, $"); got != 3 {
		t.Fatalf("arbs listed %d, want 3:\n%s", got, out)
	}
	if strings.Index(out, "2026-12-21 16:00") > strings.Index(out, "2026-12-20") {
		t.Errorf("arbs not newest first:\n%s", out)
	}
	out, _, _ = run(t, path, "arbs", "-min-profit", "2")
	if got := strings.Count(out, "profit, $"); got != 2 {
		t.Errorf("-min-profit 2 listed %d, want 2:\n%s", got, out)
	}
	out, _, _ = run(t, path, "arbs", "-since", "3h", "-limit", "1")
	if got := strings.Count(out, "profit, $"); got != 1 || !strings.Contains(out, "5.00%") {
		t.Errorf("-since/-limit wrong:\n%s", out)
	}
}

func TestReportSummarizesOneDay(t *testing.T) {
	path := seedLog(t)
	out, _, code := run(t, path, "report")
	if code != 0 {
		t.Fatalf("code = %d", code)
	}
	for _, want := range []string{
		"report for 2026-12-21",
		"snapshots recorded: 5 across 3 books, 2 markets",
		"arbitrages found: 2",
		"best 5.00%",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report missing %q:\n%s", want, out)
		}
	}
	out, _, _ = run(t, path, "report", "-date", "2026-12-20")
	if !strings.Contains(out, "arbitrages found: 1") ||
		!strings.Contains(out, "snapshots recorded: 0") {
		t.Errorf("yesterday's report wrong:\n%s", out)
	}
}

func TestJSONOutput(t *testing.T) {
	path := seedLog(t)
	out, _, _ := run(t, path, "markets", "-json")
	var markets []marketOut
	if err := json.Unmarshal([]byte(out), &markets); err != nil {
		t.Fatalf("markets json: %v\n%s", err, out)
	}
	if len(markets) != 4 {
		t.Errorf("json markets = %d, want 4 latest", len(markets))
	}
	out, _, _ = run(t, path, "report", "-json")
	var report dailyReport
	if err := json.Unmarshal([]byte(out), &report); err != nil {
		t.Fatalf("report json: %v\n%s", err, out)
	}
	if report.Arbitrages != 2 || report.Best == nil || report.TotalProfit <= 0 {
		t.Errorf("report json wrong: %+v", report)
	}
}

func TestMissingLogIsEmptyNotError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "never-written.jsonl")
	for _, cmd := range []string{"markets", "arbs"} {
		out, _, code := run(t, path, cmd)
		if code != 0 || !strings.Contains(out, "no ") {
			t.Errorf("%s on missing log: code %d out %q", cmd, code, out)
		}
	}
	out, _, code := run(t, path, "report")
	if code != 0 || !strings.Contains(out, "arbitrages found: 0") {
		t.Errorf("report on missing log: code %d out %q", code, out)
	}
}

func TestUsageErrors(t *testing.T) {
	path := seedLog(t)
	cases := [][]string{
		{"bogus"},
		{"markets", "-max-age", "0"},
		{"arbs", "-min-profit", "-1"},
		{"report", "-date", "Dec 21"},
		{"markets", "extra"},
	}
	for _, args := range cases {
		if _, _, code := run(t, path, args...); code != 2 {
			t.Errorf("%v: code = %d, want 2", args, code)
		}
	}
	var stdout, stderr bytes.Buffer
	if code := Run(context.Background(), []string{"help"}, &stdout, &stderr, now); code != 0 ||
		!strings.Contains(stdout.String(), "markets") {
		t.Errorf("help: code %d out %q", code, stdout.String())
	}
	if code := Run(context.Background(), []string{"-bogus"}, &stdout, &stderr, now); code != 2 {
		t.Errorf("bad global flag: code = %d, want 2", code)
	}
}
