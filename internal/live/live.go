// Package live is the polling loop that ties the real feeds to the
// detector: fetch every source, fold the feeds into the store, build
// best-price tables from the fresh snapshot, and hand them to the
// alerter.
//
// A Source is anything that can hand back feeds. One book is one
// feed, but an aggregator returns a feed per book in a single call,
// so FetchFeeds returns a slice and a source is named for the API it
// talks to, not for a book. Sources are fetched concurrently and a
// failing source never blocks the others: its error lands in the
// report, its books' last prices stay in the store aging toward
// stale, and detection runs on whatever is still fresh. A source may
// also return feeds and an error together — the sports that answered
// before one failed — and those feeds are used, not thrown away.
package live

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

// Source is one live odds API. FetchFeeds returns the feeds it got;
// returning feeds with a non-nil error means partial success and the
// feeds still count. Implementations must honor ctx cancellation.
type Source interface {
	Name() string
	FetchFeeds(ctx context.Context) ([]provider.Feed, error)
}

type sourceFunc struct {
	name  string
	fetch func(ctx context.Context) ([]provider.Feed, error)
}

func (s sourceFunc) Name() string { return s.name }

func (s sourceFunc) FetchFeeds(ctx context.Context) ([]provider.Feed, error) {
	return s.fetch(ctx)
}

// FromProvider adapts a single-book provider.Provider to a Source.
// Wrap the provider in resilience.New first if it should be guarded.
func FromProvider(p provider.Provider) Source {
	return sourceFunc{
		name: p.Name(),
		fetch: func(ctx context.Context) ([]provider.Feed, error) {
			feed, err := p.Fetch(ctx)
			if err != nil {
				return nil, err
			}
			return []provider.Feed{feed}, nil
		},
	}
}

// Guarded wraps a Source in the resilience policy: retries, rate
// limiting, and a circuit breaker around the whole multi-feed fetch.
// Note a retry re-runs the entire fetch, so for a metered API a
// policy with MaxAttempts 1 (fail this poll, try again next interval)
// is usually cheaper than retrying inside the poll.
func Guarded(src Source, policy resilience.Policy) (Source, error) {
	if src == nil {
		return nil, fmt.Errorf("source is required")
	}
	guarded, err := resilience.GuardFunc(src.Name(), src.FetchFeeds, policy)
	if err != nil {
		return nil, err
	}
	return sourceFunc{name: guarded.Name(), fetch: guarded.Fetch}, nil
}

// Config tunes the loop. Interval is the poll cadence; MaxAge is how
// old a price may be — by the book's own priced time when the feed
// carries one — and still enter detection. A book that fails a poll
// or stops repricing keeps contributing until its prices age past
// MaxAge, then drops out instead of anchoring a phantom arbitrage.
// The rest is the alerting policy, passed through to the alerter.
type Config struct {
	Interval         time.Duration
	MaxAge           time.Duration
	MinProfitPercent float64
	Cooldown         time.Duration
	TotalStake       float64
}

func (c Config) validate() error {
	if c.Interval <= 0 {
		return fmt.Errorf("poll interval must be positive, got %v", c.Interval)
	}
	if c.MaxAge <= 0 {
		return fmt.Errorf("max price age must be positive, got %v", c.MaxAge)
	}
	return nil
}

// SkipError is a source deliberately not fetched this poll — the
// quota budget shut its gate. It is not a failure: PollOnce records
// it under Report.Skipped, not Errors, and detection still runs on
// the fresh snapshot, so a metered source backing off never takes
// the alert path down with it.
type SkipError struct {
	Source string
	Wait   time.Duration
	Reason string
}

func (e *SkipError) Error() string {
	return fmt.Sprintf("%s skipped: %s (next poll in %s)",
		e.Source, e.Reason, e.Wait.Round(time.Second))
}

// Report is what one poll did. Changed counts new or repriced
// markets per book; Errors is per source, so a partial failure still
// shows the books that updated. CompareErrors holds markets whose
// books could not be lined up (mismatched outcomes, say); those
// markets are skipped for this poll instead of blinding the rest.
type Report struct {
	At            time.Time
	Changed       map[string]int
	Unchanged     map[string]int // re-polled at the same price and priced time
	Errors        map[string]error
	Skipped       map[string]string // source -> why it sat this poll out
	CompareErrors map[string]error
	FreshMarkets  int      // store entries inside MaxAge at scan time
	StaleMarkets  int      // entries kept out of detection by MaxAge
	StaleBooks    []string // books with at least one stale entry, sorted
	Tables        int      // markets lined up for detection
	Alerts        []alert.Alert
	ScanError     error         // alerter/sink failure, if any
	NextWait      time.Duration // how long Run waits before the next poll
}

// OK reports whether the poll fetched, compared, and scanned cleanly.
func (r Report) OK() bool {
	return len(r.Errors) == 0 && len(r.CompareErrors) == 0 && r.ScanError == nil
}

// Runner owns the store and alerter for one live loop. It is meant
// to be driven from one goroutine (Run, or PollOnce in a test);
// sources are fetched concurrently inside each poll.
type Runner struct {
	cfg     Config
	sources []Source
	store   *store.Store
	alerter *alert.Alerter
	now     func() time.Time
}

// New builds a Runner over sources, sending alerts to sink.
// Duplicate source names are rejected: two sources claiming to be
// the same API would make the report's errors ambiguous.
func New(cfg Config, sink alert.Sink, sources ...Source) (*Runner, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("at least one source is required")
	}
	seen := make(map[string]bool, len(sources))
	for _, src := range sources {
		if src == nil || src.Name() == "" {
			return nil, fmt.Errorf("source name is required")
		}
		if seen[src.Name()] {
			return nil, fmt.Errorf("duplicate source %q", src.Name())
		}
		seen[src.Name()] = true
	}
	alerter, err := alert.New(alert.Config{
		MinProfitPercent: cfg.MinProfitPercent,
		Cooldown:         cfg.Cooldown,
		TotalStake:       cfg.TotalStake,
	}, sink)
	if err != nil {
		return nil, err
	}
	return &Runner{
		cfg:     cfg,
		sources: sources,
		store:   store.New(),
		alerter: alerter,
		now:     time.Now,
	}, nil
}

// Store exposes the runner's market store for inspection. Detection
// reads snapshots of it; callers should treat it as read-only.
func (r *Runner) Store() *store.Store { return r.store }

// PollOnce fetches every source once, concurrently, updates the
// store with whatever feeds came back, then scans the fresh snapshot
// for arbitrages. It always returns a report: a dead source is data
// for the report, not a reason to skip detection on the live ones.
func (r *Runner) PollOnce(ctx context.Context) Report {
	report := Report{
		Changed:       make(map[string]int),
		Unchanged:     make(map[string]int),
		Errors:        make(map[string]error),
		Skipped:       make(map[string]string),
		CompareErrors: make(map[string]error),
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, src := range r.sources {
		wg.Add(1)
		go func(src Source) {
			defer wg.Done()
			feeds, err := src.FetchFeeds(ctx)
			mu.Lock()
			defer mu.Unlock()
			for _, feed := range feeds {
				stats, updateErr := r.store.UpdateDetailed(feed)
				if updateErr != nil {
					if err == nil {
						err = updateErr
					}
					continue
				}
				report.Changed[feed.Book] += stats.Changed
				report.Unchanged[feed.Book] += stats.Unchanged
			}
			if err != nil {
				var skip *SkipError
				if errors.As(err, &skip) {
					report.Skipped[src.Name()] = skip.Error()
				} else {
					report.Errors[src.Name()] = err
				}
			}
		}(src)
	}
	wg.Wait()

	report.At = r.now()
	snap := r.store.Snapshot(report.At, r.cfg.MaxAge)
	report.FreshMarkets = len(snap.Entries)
	stale := r.store.Stale(report.At, r.cfg.MaxAge)
	report.StaleMarkets = len(stale)
	seenStale := make(map[string]bool)
	for _, e := range stale {
		if !seenStale[e.Market.Book] {
			seenStale[e.Market.Book] = true
			report.StaleBooks = append(report.StaleBooks, e.Market.Book)
		}
	}
	sort.Strings(report.StaleBooks)
	tables := tablesFrom(snap.Entries, report.CompareErrors)
	report.Tables = len(tables)
	alerts, err := r.alerter.Scan(tables, report.At)
	report.Alerts = alerts
	report.ScanError = err
	report.NextWait = r.nextWait()
	return report
}

// nextWait is how long Run sleeps before the next poll: the
// earliest any source wants waking. A source with no opinion (a
// free feed) counts as the configured interval; a metered source
// under a quota budget reports its budget wait, which can be far
// longer. With only the metered source the loop sleeps the whole
// budget wait instead of waking every interval to skip it; with a
// free source alongside, the free cadence wins and the metered
// source simply sits out the polls in between.
func (r *Runner) nextWait() time.Duration {
	wait := r.cfg.Interval
	for i, src := range r.sources {
		w := r.cfg.Interval
		if nw, ok := src.(interface{ NextWait() time.Duration }); ok {
			if got := nw.NextWait(); got > 0 {
				w = got
			}
		}
		if i == 0 || w < wait {
			wait = w
		}
	}
	if wait <= 0 {
		return r.cfg.Interval
	}
	return wait
}

// Run polls immediately, then every interval, until ctx is
// cancelled. Cancellation is a clean shutdown, not an error: Run
// returns nil, whether ctx ends during the wait or mid-poll (the
// in-flight fetches see the cancellation through their ctx).
// onPoll, if set, sees each report; it runs on Run's goroutine, so
// it should be quick.
func (r *Runner) Run(ctx context.Context, onPoll func(Report)) error {
	for {
		report := r.PollOnce(ctx)
		if onPoll != nil {
			onPoll(report)
		}
		if ctx.Err() != nil {
			return nil
		}
		// A timer, not a ticker: the wait adapts per poll, so a
		// quota budget stretching the metered source to hourly
		// stretches the sleep too when nothing else is due.
		timer := time.NewTimer(report.NextWait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// tablesFrom groups fresh entries by market and builds one
// best-price table per market. A market whose books do not line up
// is recorded in errs and skipped; compare.CompareAll would fail
// the whole snapshot for one bad market, which is the wrong trade
// live, where the other markets' arbitrages are still real.
func tablesFrom(entries []store.Entry, errs map[string]error) []compare.Table {
	byID := make(map[string][]odds.Market)
	for _, e := range entries {
		byID[e.Market.ID] = append(byID[e.Market.ID], e.Market)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tables := make([]compare.Table, 0, len(ids))
	for _, id := range ids {
		table, err := compare.Compare(byID[id])
		if err != nil {
			errs[id] = err
			continue
		}
		tables = append(tables, table)
	}
	return tables
}
