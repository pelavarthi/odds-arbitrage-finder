package live

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/oddsapi"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/quota"
)

// OddsAPISource polls The Odds API for a fixed set of sports. Each
// sport is one API call returning a feed per bookmaker, so the
// sports list is the credit knob: every sport added costs a call
// per poll. Sports are fetched in order and a failure partway
// returns the feeds already gathered with the error, so one bad
// league does not waste the calls that succeeded. Wrap the result
// in Guarded for the circuit breaker; MaxAttempts 1 there, since a
// retry would re-spend credits on every sport.
func OddsAPISource(client *oddsapi.Client, sports ...string) (Source, error) {
	if client == nil {
		return nil, fmt.Errorf("odds api client is required")
	}
	if len(sports) == 0 {
		return nil, fmt.Errorf("odds api source needs at least one sport")
	}
	seen := make(map[string]bool, len(sports))
	for _, sport := range sports {
		if sport == "" {
			return nil, fmt.Errorf("sport key is required")
		}
		if seen[sport] {
			return nil, fmt.Errorf("duplicate sport %q", sport)
		}
		seen[sport] = true
	}
	sports = append([]string(nil), sports...)
	return sourceFunc{
		name: client.Name(),
		fetch: func(ctx context.Context) ([]provider.Feed, error) {
			var feeds []provider.Feed
			for _, sport := range sports {
				got, err := client.Odds(ctx, sport)
				if err != nil {
					return feeds, fmt.Errorf("sport %q: %w", sport, err)
				}
				feeds = append(feeds, got...)
			}
			return feeds, nil
		},
	}, nil
}

// usageReporter is a client that can report the API's own credit
// accounting after a call, from its rate-limit headers.
type usageReporter interface {
	Usage() (quota.Usage, bool)
}

// budgetedSource gates a metered source behind a quota budget.
// While the gate is shut the source is skipped with a SkipError —
// the poll still scans the fresh snapshot and free sources still
// fetch, so backing off the paid feed never silences alerts. A 429
// feeds the budget's backoff (honoring Retry-After); a success
// clears the streak. Either way the poll is charged and the next
// allowed time is set by spreading the remaining credits.
type budgetedSource struct {
	src      Source
	budget   *quota.Budget
	reporter usageReporter // may be nil: budget runs on its estimate
	now      func() time.Time
}

// Budgeted wraps src in the quota gate. reporter, when non-nil,
// supplies server-reported usage after each fetch; pass the API
// client. Wrap order: Guarded inside, Budgeted outside, so a
// skipped poll never reaches the circuit breaker either.
func Budgeted(src Source, budget *quota.Budget, reporter usageReporter) (Source, error) {
	if src == nil {
		return nil, fmt.Errorf("source is required")
	}
	if budget == nil {
		return nil, fmt.Errorf("quota budget is required")
	}
	return &budgetedSource{src: src, budget: budget, reporter: reporter, now: time.Now}, nil
}

func (s *budgetedSource) Name() string { return s.src.Name() }

// NextWait tells the runner when this source next wants waking, so
// a loop with nothing free to poll can sleep the budget wait.
func (s *budgetedSource) NextWait() time.Duration {
	return s.budget.Status(s.now()).Wait
}

func (s *budgetedSource) FetchFeeds(ctx context.Context) ([]provider.Feed, error) {
	start := s.now()
	if d := s.budget.Check(start); !d.Allowed {
		return nil, &SkipError{Source: s.Name(), Wait: d.Wait, Reason: d.Reason}
	}
	feeds, err := s.src.FetchFeeds(ctx)
	now := s.now()
	if s.reporter != nil {
		// Only usage this fetch produced: a stale report from an
		// earlier call must not overwrite the estimate's charge.
		if u, ok := s.reporter.Usage(); ok && !u.At.Before(start) {
			s.budget.Observe(u)
		}
	}
	var httpErr *httpprovider.HTTPError
	switch {
	case err == nil:
		s.budget.NoteSuccess()
	case errors.As(err, &httpErr) && httpErr.Status == http.StatusTooManyRequests:
		s.budget.NoteRateLimited(httpErr.RetryAfter, now)
	}
	s.budget.Charge(now)
	return feeds, err
}
