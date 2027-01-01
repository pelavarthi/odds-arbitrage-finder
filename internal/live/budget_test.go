package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/quota"
)

// stubReporter hands the budget a fixed server usage report.
type stubReporter struct{ usage quota.Usage }

func (s stubReporter) Usage() (quota.Usage, bool) { return s.usage, true }

func budgeted(t *testing.T, src Source, cfg quota.Config, reporter usageReporter) *budgetedSource {
	t.Helper()
	budget, err := quota.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	wrapped, err := Budgeted(src, budget, reporter)
	if err != nil {
		t.Fatal(err)
	}
	bs := wrapped.(*budgetedSource)
	bs.now = func() time.Time { return testNow }
	return bs
}

func TestBudgetedSkipsMeteredSourceButAlertsStillFire(t *testing.T) {
	var sent int
	sink := alert.SinkFunc(func(alert.Alert) error { sent++; return nil })
	// The metered source is exhausted; the free source carries the
	// arbitrage on its own two books.
	metered := &fakeSource{name: "the-odds-api", feeds: arbFeeds(testNow)}
	bs := budgeted(t, metered, quota.Config{
		MonthlyCredits: 500, CostPerPoll: 1, MinInterval: time.Minute,
	}, stubReporter{quota.Usage{Remaining: 0, Used: 500, At: testNow}})
	// One allowed poll first so the budget learns it is exhausted
	// from the reporter's headers.
	if _, err := bs.FetchFeeds(context.Background()); err != nil {
		t.Fatal(err)
	}
	free := &fakeSource{name: "kalshi", feeds: arbFeeds(testNow)}
	runner := newRunner(t, sink, bs, free)

	report := runner.PollOnce(context.Background())
	if metered.calls != 1 {
		t.Errorf("metered source fetched %d times, want the exhausted poll skipped", metered.calls)
	}
	if len(report.Errors) != 0 || !report.OK() {
		t.Errorf("skip counted as failure: errors %v", report.Errors)
	}
	if !strings.Contains(report.Skipped["the-odds-api"], "credits exhausted") {
		t.Errorf("skipped %v, want the exhaustion named", report.Skipped)
	}
	if len(report.Alerts) != 1 || sent != 1 {
		t.Errorf("alerts %d sent %d, want the free source to still alert", len(report.Alerts), sent)
	}
	// The free source sets the cadence; the budget wait (until the
	// monthly reset) must not slow the whole loop down.
	if report.NextWait != time.Hour {
		t.Errorf("next wait %v, want the free cadence (1h test interval)", report.NextWait)
	}
}

func TestBudgetedOnlySourceStretchesNextWait(t *testing.T) {
	sink := alert.SinkFunc(func(alert.Alert) error { return nil })
	metered := &fakeSource{name: "the-odds-api", feeds: arbFeeds(testNow)}
	bs := budgeted(t, metered, quota.Config{
		MonthlyCredits: 500, CostPerPoll: 1, MinInterval: time.Minute,
	}, nil)
	runner := newRunner(t, sink, bs)
	runner.cfg.Interval = time.Minute

	report := runner.PollOnce(context.Background())
	// 499 estimated credits spread over the last ~31 hours of
	// December is a poll every ~3m43s; with nothing free to poll,
	// the loop sleeps that budget wait instead of waking every
	// minute to skip.
	if report.NextWait < 3*time.Minute || report.NextWait > 5*time.Minute {
		t.Errorf("next wait %v, want the ~3m43s spread cadence, not 1m", report.NextWait)
	}
	report = runner.PollOnce(context.Background())
	if metered.calls != 1 || len(report.Skipped) != 1 {
		t.Errorf("second poll calls %d skipped %v, want skipped", metered.calls, report.Skipped)
	}
	// The prices from the first poll are still fresh, so the scan
	// still runs even though nothing was fetched.
	if report.Tables != 1 {
		t.Errorf("tables %d, want detection on the fresh snapshot", report.Tables)
	}
}

func TestBudgetedRateLimitBacksOff(t *testing.T) {
	limited := &fakeSource{name: "the-odds-api", fn: func(ctx context.Context) ([]provider.Feed, error) {
		return nil, fmt.Errorf("provider %q: %w", "the-odds-api", &httpprovider.HTTPError{
			Status: http.StatusTooManyRequests, RetryAfter: 5 * time.Minute,
		})
	}}
	bs := budgeted(t, limited, quota.Config{
		MonthlyCredits: 500, CostPerPoll: 1, MinInterval: time.Minute,
	}, nil)

	if _, err := bs.FetchFeeds(context.Background()); err == nil {
		t.Fatal("429 swallowed")
	}
	// Retry-After wins over the one-minute base backoff, and the
	// next fetch is skipped without touching the API.
	_, err := bs.FetchFeeds(context.Background())
	var skip *SkipError
	if !errors.As(err, &skip) || !strings.Contains(skip.Reason, "rate limited") {
		t.Fatalf("second fetch err %v, want a rate-limit skip", err)
	}
	if limited.calls != 1 {
		t.Errorf("api called %d times during backoff, want 1", limited.calls)
	}
	if wait := bs.NextWait(); wait < 4*time.Minute || wait > 5*time.Minute {
		t.Errorf("next wait %v, want about the 5m Retry-After", wait)
	}
}

func TestBudgetedValidation(t *testing.T) {
	budget, err := quota.New(quota.Config{MonthlyCredits: 500})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Budgeted(nil, budget, nil); err == nil {
		t.Error("nil source accepted")
	}
	if _, err := Budgeted(&fakeSource{name: "x"}, nil, nil); err == nil {
		t.Error("nil budget accepted")
	}
}
