package cli

import (
	"context"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/kalshi"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/live"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/oddsapi"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

// stringList collects a repeatable flag: -sport a -sport b, or
// comma-separated -sport a,b. Both forms show up in shell history,
// so both work.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return fmt.Errorf("empty value in %q", value)
		}
		*s = append(*s, part)
	}
	return nil
}

// runLive is the write side the query commands read about: poll the
// real feeds, scan for arbitrages, print alerts as they fire. It
// runs until ctx is cancelled (Ctrl-C in main), then exits 0 — a
// clean shutdown, not a failure. -once polls a single time, which
// is the smoke test that keys and tickers are right.
//
// Each -sport is one The Odds API call per poll, so the interval is
// a credit decision, not just a freshness one: at the default 1m a
// single sport burns 1,440 credits a day against a free tier of 500
// a month. The default is a starting point for trying it, and the
// quota budgeting that makes it safe to leave running is its own
// chunk. Kalshi reads are free and need no key.
func runLive(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlagSet("run", stderr)
	interval := fs.Duration("interval", time.Minute, "poll interval")
	maxAge := fs.Duration("max-age", 0, "oldest priced time detection will use (default twice the interval, at least 10m)")
	minProfit := fs.Float64("min-profit", 1, "alert at or above this profit percent")
	stake := fs.Float64("stake", 100, "total stake the alert split is sized on")
	cooldown := fs.Duration("cooldown", 10*time.Minute, "quiet period before an unchanged arbitrage re-alerts")
	once := fs.Bool("once", false, "poll once and exit")
	var sports, series stringList
	fs.Var(&sports, "sport", "The Odds API sport key to poll, e.g. basketball_nba (repeatable, needs ODDS_API_KEY)")
	fs.Var(&series, "kalshi-series", "Kalshi series ticker to poll, e.g. KXFEDDECISION (repeatable, no key)")
	if ok, code := parseFlags(fs, args, stdout); !ok {
		return code
	}
	if len(sports) == 0 && len(series) == 0 {
		fmt.Fprintln(stderr, "run: name at least one -sport or -kalshi-series to poll")
		return 2
	}
	if *maxAge == 0 {
		// Priced time, not fetch time: a quiet book may not
		// reprice for minutes, so twice a short interval would
		// filter out honest prices. Ten minutes is the floor.
		*maxAge = max(2**interval, 10*time.Minute)
	}

	var sources []live.Source
	if len(sports) > 0 {
		client, err := oddsapi.NewFromEnv("", oddsapi.Config{})
		if err != nil {
			fmt.Fprintf(stderr, "run: %v\n", err)
			return 1
		}
		src, err := live.OddsAPISource(client, sports...)
		if err != nil {
			fmt.Fprintf(stderr, "run: %v\n", err)
			return 2
		}
		// No in-poll retries: a retry re-spends a credit per sport.
		// The circuit breaker still backs off a dead API, and the
		// next interval is the retry.
		policy := resilience.DefaultPolicy()
		policy.MaxAttempts = 1
		guarded, err := live.Guarded(src, policy)
		if err != nil {
			fmt.Fprintf(stderr, "run: %v\n", err)
			return 1
		}
		sources = append(sources, guarded)
	}
	if len(series) > 0 {
		client, err := kalshi.NewPublic(kalshi.Config{})
		if err != nil {
			fmt.Fprintf(stderr, "run: %v\n", err)
			return 1
		}
		provider, err := kalshi.NewProvider(client, series...)
		if err != nil {
			fmt.Fprintf(stderr, "run: %v\n", err)
			return 2
		}
		// Kalshi reads are free, so the default retry policy is fine.
		guarded, err := resilience.New(provider, resilience.DefaultPolicy())
		if err != nil {
			fmt.Fprintf(stderr, "run: %v\n", err)
			return 1
		}
		sources = append(sources, live.FromProvider(guarded))
	}

	runner, err := live.New(live.Config{
		Interval:         *interval,
		MaxAge:           *maxAge,
		MinProfitPercent: *minProfit,
		Cooldown:         *cooldown,
		TotalStake:       *stake,
	}, alert.SinkFunc(func(a alert.Alert) error {
		fmt.Fprintln(stdout, a)
		return nil
	}), sources...)
	if err != nil {
		fmt.Fprintf(stderr, "run: %v\n", err)
		return 2
	}

	printReport := func(report live.Report) {
		changed := 0
		for _, n := range report.Changed {
			changed += n
		}
		fmt.Fprintf(stdout, "%s poll: %d changed, %d fresh markets, %d stale, %d tables, %d alert(s)\n",
			report.At.Format("15:04:05"), changed, report.FreshMarkets,
			report.StaleMarkets, report.Tables, len(report.Alerts))
		if len(report.StaleBooks) > 0 {
			fmt.Fprintf(stdout, "  stale books (priced too long ago): %s\n",
				strings.Join(report.StaleBooks, ", "))
		}
		for _, name := range sortedKeys(report.Errors) {
			fmt.Fprintf(stderr, "run: source %s: %v\n", name, report.Errors[name])
		}
		for _, id := range sortedKeys(report.CompareErrors) {
			fmt.Fprintf(stderr, "run: market %s skipped: %v\n", id, report.CompareErrors[id])
		}
		if report.ScanError != nil {
			fmt.Fprintf(stderr, "run: alert scan: %v\n", report.ScanError)
		}
	}

	if *once {
		printReport(runner.PollOnce(ctx))
		return 0
	}
	fmt.Fprintf(stdout, "polling every %s; ctrl-c to stop\n", *interval)
	if err := runner.Run(ctx, printReport); err != nil {
		fmt.Fprintf(stderr, "run: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, "stopped")
	return 0
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
