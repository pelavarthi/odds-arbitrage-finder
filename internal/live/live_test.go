package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/oddsapi"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

var testNow = time.Date(2026, 12, 30, 17, 0, 0, 0, time.UTC)

func market(book, id string, home, away float64) odds.Market {
	return odds.Market{
		ID:    id,
		Book:  book,
		Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: odds.Decimal(home)},
			{Name: "away", Odds: odds.Decimal(away)},
		},
	}
}

func feed(book string, at time.Time, markets ...odds.Market) provider.Feed {
	return provider.Feed{Book: book, FetchedAt: at, Markets: markets}
}

// arbFeeds is the classic two-book disagreement: each book is longest
// on a different side, so the best prices imply 0.952 in total.
func arbFeeds(at time.Time) []provider.Feed {
	return []provider.Feed{
		feed("book-a", at, market("book-a", "game1-ml", 2.10, 1.80)),
		feed("book-b", at, market("book-b", "game1-ml", 1.80, 2.10)),
	}
}

// stubProvider is a single-book provider.Provider at a fixed time.
type stubProvider struct {
	name string
	feed provider.Feed
}

func (s stubProvider) Name() string { return s.name }

func (s stubProvider) Fetch(ctx context.Context) (provider.Feed, error) {
	return s.feed, ctx.Err()
}

type fakeSource struct {
	name  string
	feeds []provider.Feed
	err   error
	fn    func(ctx context.Context) ([]provider.Feed, error)
	calls int
}

func (s *fakeSource) Name() string { return s.name }

func (s *fakeSource) FetchFeeds(ctx context.Context) ([]provider.Feed, error) {
	s.calls++
	if s.fn != nil {
		return s.fn(ctx)
	}
	return s.feeds, s.err
}

func testConfig() Config {
	return Config{
		Interval:         time.Hour,
		MaxAge:           time.Minute,
		MinProfitPercent: 1,
		Cooldown:         10 * time.Minute,
		TotalStake:       100,
	}
}

func newRunner(t *testing.T, sink alert.Sink, sources ...Source) *Runner {
	t.Helper()
	runner, err := New(testConfig(), sink, sources...)
	if err != nil {
		t.Fatal(err)
	}
	runner.now = func() time.Time { return testNow }
	return runner
}

func TestPollOnceAlertsAcrossBooksOnce(t *testing.T) {
	var sent []alert.Alert
	sink := alert.SinkFunc(func(a alert.Alert) error {
		sent = append(sent, a)
		return nil
	})
	// One aggregator source returning a feed per book, plus a
	// single-book provider adapted with FromProvider.
	aggregator := &fakeSource{name: "the-odds-api", feeds: arbFeeds(testNow)}
	bookC := stubProvider{name: "book-c", feed: feed("book-c", testNow,
		market("book-c", "game1-ml", 2.00, 1.95))}
	runner := newRunner(t, sink, aggregator, FromProvider(bookC))

	report := runner.PollOnce(context.Background())
	if !report.OK() {
		t.Fatalf("report not ok: %+v", report)
	}
	if report.FreshMarkets != 3 || report.Tables != 1 {
		t.Fatalf("fresh %d tables %d, want 3 and 1", report.FreshMarkets, report.Tables)
	}
	if len(report.Alerts) != 1 || len(sent) != 1 {
		t.Fatalf("alerts %d sent %d, want 1 and 1", len(report.Alerts), len(sent))
	}
	if report.Changed["book-a"] != 1 || report.Changed["book-b"] != 1 {
		t.Fatalf("changed %v, want one per book", report.Changed)
	}

	// Same prices next poll: detection still sees the arbitrage but
	// the alerter stays quiet, and nothing counts as changed.
	aggregator.feeds = arbFeeds(testNow)
	report = runner.PollOnce(context.Background())
	if len(report.Alerts) != 0 || len(sent) != 1 {
		t.Fatalf("second poll alerts %d sent %d, want 0 and 1",
			len(report.Alerts), len(sent))
	}
	if report.Changed["book-a"] != 0 || report.Changed["book-b"] != 0 {
		t.Fatalf("second poll changed %v, want zeros", report.Changed)
	}
}

func TestPollOncePartialFailureStillScans(t *testing.T) {
	var sent int
	sink := alert.SinkFunc(func(alert.Alert) error { sent++; return nil })
	down := &fakeSource{name: "kalshi", err: errors.New("connection refused")}
	// Partial success: feeds and an error together. The feeds count.
	partial := &fakeSource{
		name:  "the-odds-api",
		feeds: arbFeeds(testNow),
		err:   errors.New("sport \"bad\": http 500"),
	}
	runner := newRunner(t, sink, down, partial)

	report := runner.PollOnce(context.Background())
	if report.OK() {
		t.Fatal("report ok despite source errors")
	}
	if report.Errors["kalshi"] == nil || report.Errors["the-odds-api"] == nil {
		t.Fatalf("errors %v, want both sources", report.Errors)
	}
	if len(report.Alerts) != 1 || sent != 1 {
		t.Fatalf("alerts %d sent %d, want the partial feeds to alert",
			len(report.Alerts), sent)
	}
}

func TestPollOnceCompareErrorSkipsOneMarket(t *testing.T) {
	sink := alert.SinkFunc(func(alert.Alert) error { return nil })
	bad := market("book-b", "game2-ml", 1.80, 2.10)
	bad.Outcomes[1].Name = "draw" // book-a calls it "away"
	src := &fakeSource{name: "the-odds-api", feeds: []provider.Feed{
		feed("book-a", testNow,
			market("book-a", "game1-ml", 2.10, 1.80),
			market("book-a", "game2-ml", 2.10, 1.80)),
		feed("book-b", testNow,
			market("book-b", "game1-ml", 1.80, 2.10), bad),
	}}
	runner := newRunner(t, sink, src)

	report := runner.PollOnce(context.Background())
	if report.CompareErrors["game2-ml"] == nil {
		t.Fatalf("compare errors %v, want game2-ml", report.CompareErrors)
	}
	if report.Tables != 1 || len(report.Alerts) != 1 {
		t.Fatalf("tables %d alerts %d, want the good market to alert",
			report.Tables, len(report.Alerts))
	}
}

func TestPollOnceStalePricesDoNotAlert(t *testing.T) {
	sink := alert.SinkFunc(func(alert.Alert) error {
		t.Fatal("stale prices alerted")
		return nil
	})
	src := &fakeSource{name: "the-odds-api",
		feeds: arbFeeds(testNow.Add(-10 * time.Minute))}
	runner := newRunner(t, sink, src)

	report := runner.PollOnce(context.Background())
	if report.FreshMarkets != 0 || report.Tables != 0 || len(report.Alerts) != 0 {
		t.Fatalf("fresh %d tables %d alerts %d, want all zero",
			report.FreshMarkets, report.Tables, len(report.Alerts))
	}
	if runner.Store().Len() != 2 {
		t.Fatalf("store holds %d, want the stale entries kept", runner.Store().Len())
	}
}

func TestRunStopsCleanlyOnCancel(t *testing.T) {
	sink := alert.SinkFunc(func(alert.Alert) error { return nil })
	src := &fakeSource{name: "the-odds-api", feeds: arbFeeds(testNow)}
	runner := newRunner(t, sink, src)
	runner.cfg.Interval = time.Hour // cancel must interrupt the wait

	ctx, cancel := context.WithCancel(context.Background())
	polls := 0
	err := runner.Run(ctx, func(Report) {
		polls++
		cancel()
	})
	if err != nil {
		t.Fatalf("Run returned %v, want nil on clean shutdown", err)
	}
	if polls != 1 {
		t.Fatalf("polls %d, want 1", polls)
	}
}

func TestRunCancelMidPoll(t *testing.T) {
	sink := alert.SinkFunc(func(alert.Alert) error { return nil })
	started := make(chan struct{})
	src := &fakeSource{name: "slow", fn: func(ctx context.Context) ([]provider.Feed, error) {
		close(started)
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	runner := newRunner(t, sink, src)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- runner.Run(ctx, nil) }()
	<-started
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop after cancel mid-poll")
	}
}

func TestNewValidation(t *testing.T) {
	sink := alert.SinkFunc(func(alert.Alert) error { return nil })
	src := &fakeSource{name: "a"}
	if _, err := New(testConfig(), sink); err == nil {
		t.Fatal("no sources accepted")
	}
	if _, err := New(testConfig(), sink, src, &fakeSource{name: "a"}); err == nil {
		t.Fatal("duplicate source names accepted")
	}
	cfg := testConfig()
	cfg.Interval = 0
	if _, err := New(cfg, sink, src); err == nil {
		t.Fatal("zero interval accepted")
	}
	cfg = testConfig()
	cfg.TotalStake = 0
	if _, err := New(cfg, sink, src); err == nil {
		t.Fatal("zero stake accepted")
	}
	if _, err := Guarded(nil, resilience.DefaultPolicy()); err == nil {
		t.Fatal("nil source guarded")
	}
	if _, err := OddsAPISource(nil, "basketball_nba"); err == nil {
		t.Fatal("nil client accepted")
	}
}

func TestOddsAPISourcePartialSports(t *testing.T) {
	const event = `[{"id":"ev1","sport_key":"basketball_nba",
		"commence_time":"2026-12-31T00:00:00Z",
		"home_team":"Home","away_team":"Away",
		"bookmakers":[{"key":"book-a","last_update":"2026-12-30T17:00:00Z",
		"markets":[{"key":"h2h","last_update":"2026-12-30T17:00:00Z",
		"outcomes":[{"name":"Home","price":-110},{"name":"Away","price":-110}]}]}]}]`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "basketball_nba") {
			fmt.Fprint(w, event)
			return
		}
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer server.Close()
	t.Setenv("ODDS_API_KEY", "test-key")
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name: "the-odds-api", BaseURL: server.URL,
		APIKeyEnv: "ODDS_API_KEY", Auth: httpprovider.AuthQuery,
	})
	if err != nil {
		t.Fatal(err)
	}
	client, err := oddsapi.New(httpClient, oddsapi.Config{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := OddsAPISource(client); err == nil {
		t.Fatal("no sports accepted")
	}
	if _, err := OddsAPISource(client, "basketball_nba", "basketball_nba"); err == nil {
		t.Fatal("duplicate sports accepted")
	}
	src, err := OddsAPISource(client, "basketball_nba", "bad_sport")
	if err != nil {
		t.Fatal(err)
	}
	feeds, err := src.FetchFeeds(context.Background())
	if err == nil || !strings.Contains(err.Error(), "bad_sport") {
		t.Fatalf("err %v, want it to name the failed sport", err)
	}
	if len(feeds) != 1 || feeds[0].Book != "book-a" {
		t.Fatalf("feeds %+v, want the answered sport kept", feeds)
	}

	// Guarded with one attempt: the partial result survives the guard.
	policy := resilience.DefaultPolicy()
	policy.MaxAttempts = 1
	policy.MinInterval = 0
	guarded, err := Guarded(src, policy)
	if err != nil {
		t.Fatal(err)
	}
	feeds, err = guarded.FetchFeeds(context.Background())
	if err == nil || len(feeds) != 1 {
		t.Fatalf("guarded feeds %d err %v, want partial kept", len(feeds), err)
	}
}

// Freshness with real latency: book-b's price was set ten minutes
// ago even though the fetch is current, so it is stale, the
// arbitrage it would have anchored never alerts, and the report
// names the stale book. A second identical poll dedupes.
func TestPollOnceLaggingBookDoesNotAlert(t *testing.T) {
	sink := alert.SinkFunc(func(a alert.Alert) error {
		t.Fatalf("lagging price alerted: %+v", a)
		return nil
	})
	lagging := market("book-b", "game1-ml", 1.80, 2.10)
	lagging.UpdatedAt = testNow.Add(-10 * time.Minute)
	src := &fakeSource{name: "the-odds-api", feeds: []provider.Feed{
		feed("book-a", testNow, market("book-a", "game1-ml", 2.10, 1.80)),
		feed("book-b", testNow, lagging),
	}}
	runner := newRunner(t, sink, src)
	report := runner.PollOnce(context.Background())
	if report.FreshMarkets != 1 || report.StaleMarkets != 1 {
		t.Fatalf("fresh %d stale %d, want 1 and 1", report.FreshMarkets, report.StaleMarkets)
	}
	if len(report.StaleBooks) != 1 || report.StaleBooks[0] != "book-b" {
		t.Fatalf("stale books %v, want [book-b]", report.StaleBooks)
	}
	if len(report.Alerts) != 0 {
		t.Fatalf("alerts %d, want none off a lagging leg", len(report.Alerts))
	}

	report = runner.PollOnce(context.Background())
	if report.Changed["book-a"] != 0 || report.Unchanged["book-a"] != 1 {
		t.Fatalf("second poll changed %v unchanged %v, want deduped",
			report.Changed, report.Unchanged)
	}
}
