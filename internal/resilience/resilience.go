// Package resilience wraps a provider so a misbehaving book cannot
// take the poller down with it.
//
// Real books fail in boring ways: a request times out, the API rate
// limits you, the feed goes down for ten minutes. Guarded handles
// each one differently. A transient error is retried with exponential
// backoff and jitter, so a blip heals itself but a struggling book is
// not hammered. Fetches are spaced by a minimum interval, so polling
// faster than a book allows just waits instead of earning a ban.
// After enough consecutive failures the circuit opens and fetches
// fail fast for a cooldown, leaving the book's last prices in the
// store to age into staleness — which detection already ignores —
// instead of burning a goroutine on a dead feed every poll. One probe
// fetch after the cooldown decides whether the book is back.
package resilience

import (
	"context"
	"errors"
	"fmt"
	"math/rand"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
)

// ErrCircuitOpen is returned without calling the provider while its
// circuit is open. Callers can errors.Is it to tell "book is down,
// backing off" apart from a fetch that actually failed.
var ErrCircuitOpen = errors.New("circuit open")

// permanentError marks a failure retrying cannot fix — bad API key,
// malformed request. Retrying those just wastes the rate limit.
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

// Permanent wraps err so Guarded returns it immediately instead of
// retrying. Providers use it for failures only a human can fix.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanentError{err}
}

// IsPermanent reports whether err was marked Permanent.
func IsPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// Policy tunes a Guarded provider. The zero value is not usable;
// start from DefaultPolicy and adjust.
type Policy struct {
	// MaxAttempts is total tries per Fetch, including the first.
	MaxAttempts int
	// BaseDelay is the first retry wait; each retry doubles it,
	// capped at MaxDelay, with up to half again added as jitter.
	BaseDelay time.Duration
	MaxDelay  time.Duration
	// FailureThreshold consecutive failed Fetches open the circuit.
	FailureThreshold int
	// Cooldown is how long the circuit stays open before one probe
	// fetch is let through.
	Cooldown time.Duration
	// MinInterval spaces out fetch starts, retries included, so the
	// book's rate limit is respected even while retrying.
	MinInterval time.Duration
}

// DefaultPolicy is a sane starting point for a book polled every few
// seconds: three tries over about a second, circuit opens after
// three bad polls, one probe a minute while down.
func DefaultPolicy() Policy {
	return Policy{
		MaxAttempts:      3,
		BaseDelay:        200 * time.Millisecond,
		MaxDelay:         5 * time.Second,
		FailureThreshold: 3,
		Cooldown:         time.Minute,
		MinInterval:      time.Second,
	}
}

func (p Policy) validate() error {
	switch {
	case p.MaxAttempts < 1:
		return fmt.Errorf("max attempts must be at least 1, got %d", p.MaxAttempts)
	case p.BaseDelay < 0 || p.MaxDelay < p.BaseDelay:
		return fmt.Errorf("need 0 <= base delay <= max delay, got %v and %v", p.BaseDelay, p.MaxDelay)
	case p.FailureThreshold < 1:
		return fmt.Errorf("failure threshold must be at least 1, got %d", p.FailureThreshold)
	case p.Cooldown < 0 || p.MinInterval < 0:
		return fmt.Errorf("cooldown and min interval cannot be negative")
	}
	return nil
}

// State is the circuit's position.
type State int

const (
	// Closed is normal operation: fetches go through.
	Closed State = iota
	// Open fails fast until the cooldown passes.
	Open
	// HalfOpen lets one probe fetch through to test the book.
	HalfOpen
)

func (s State) String() string {
	switch s {
	case Open:
		return "open"
	case HalfOpen:
		return "half-open"
	default:
		return "closed"
	}
}

// Stats is a snapshot of what a Guarded provider has been through,
// for logging and health checks.
type Stats struct {
	State               State
	Attempts            int
	Successes           int
	Failures            int
	ConsecutiveFailures int
	LastSuccess         time.Time
	LastError           error
}

// Guarded is a provider.Provider with retries, rate limiting, and a
// circuit breaker around an inner provider. It is safe for concurrent
// use, though the poller already fetches each book from one goroutine.
type Guarded struct {
	inner  provider.Provider
	policy Policy

	// Injectable for tests; production uses the real clock.
	now    func() time.Time
	sleep  func(ctx context.Context, d time.Duration) error
	jitter func(d time.Duration) time.Duration

	mu          sync.Mutex
	state       State
	openedAt    time.Time
	probing     bool
	lastStart   time.Time
	attempts    int
	successes   int
	failures    int
	consecutive int
	lastSuccess time.Time
	lastError   error
}

// New wraps inner with the given policy.
func New(inner provider.Provider, policy Policy) (*Guarded, error) {
	if inner == nil || inner.Name() == "" {
		return nil, fmt.Errorf("provider with a name is required")
	}
	if err := policy.validate(); err != nil {
		return nil, fmt.Errorf("provider %q: %w", inner.Name(), err)
	}
	return &Guarded{
		inner:  inner,
		policy: policy,
		now:    time.Now,
		sleep:  sleepCtx,
		jitter: func(d time.Duration) time.Duration {
			if d <= 0 {
				return 0
			}
			return time.Duration(rand.Int63n(int64(d) / 2))
		},
	}, nil
}

func (g *Guarded) Name() string { return g.inner.Name() }

// Fetch runs the inner provider under the policy: wait for the rate
// limit, check the circuit, retry transient failures with backoff.
// A permanent error or a cancelled context stops retrying at once.
// While the circuit is open it returns ErrCircuitOpen immediately
// and the book's stored prices simply age toward stale.
func (g *Guarded) Fetch(ctx context.Context) (provider.Feed, error) {
	probe, err := g.admit()
	if err != nil {
		return provider.Feed{}, err
	}

	var lastErr error
	for attempt := 0; attempt < g.policy.MaxAttempts; attempt++ {
		if attempt > 0 {
			if err := g.sleep(ctx, g.backoff(attempt)); err != nil {
				g.finish(probe, err)
				return provider.Feed{}, err
			}
		}
		if err := g.waitTurn(ctx); err != nil {
			g.finish(probe, err)
			return provider.Feed{}, err
		}
		feed, err := g.inner.Fetch(ctx)
		g.countAttempt()
		if err == nil {
			g.finish(probe, nil)
			return feed, nil
		}
		lastErr = err
		if IsPermanent(err) || ctx.Err() != nil {
			break
		}
	}
	g.finish(probe, lastErr)
	return provider.Feed{}, lastErr
}

// backoff is the wait before retry number attempt (1-based): base
// doubled per retry, capped, plus jitter so books that failed
// together do not retry in lockstep.
func (g *Guarded) backoff(attempt int) time.Duration {
	d := g.policy.BaseDelay << (attempt - 1)
	if d > g.policy.MaxDelay || d <= 0 {
		d = g.policy.MaxDelay
	}
	return d + g.jitter(d)
}

// admit checks the circuit before a fetch. It reports whether this
// fetch is the half-open probe, so finish knows a failure reopens
// the circuit immediately instead of counting toward the threshold.
func (g *Guarded) admit() (probe bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.state == Open && g.now().Sub(g.openedAt) >= g.policy.Cooldown {
		g.state = HalfOpen
	}
	switch g.state {
	case Open:
		return false, fmt.Errorf("provider %q: %w, last error: %v", g.Name(), ErrCircuitOpen, g.lastError)
	case HalfOpen:
		if g.probing {
			return false, fmt.Errorf("provider %q: %w, probe in flight", g.Name(), ErrCircuitOpen)
		}
		g.probing = true
		return true, nil
	default:
		return false, nil
	}
}

// finish records a fetch's outcome and moves the circuit: success
// closes it and clears the failure streak; failure extends the
// streak and opens the circuit at the threshold, or at once for a
// failed probe. A cancelled context says nothing about the book's
// health, so it is not counted as a failure.
func (g *Guarded) finish(probe bool, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if probe {
		g.probing = false
	}
	if err == nil {
		g.successes++
		g.consecutive = 0
		g.state = Closed
		g.lastSuccess = g.now()
		g.lastError = nil
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if probe {
			g.state = Open
			g.openedAt = g.now()
		}
		return
	}
	g.failures++
	g.consecutive++
	g.lastError = err
	if probe || g.consecutive >= g.policy.FailureThreshold {
		g.state = Open
		g.openedAt = g.now()
	}
}

// waitTurn enforces MinInterval between fetch starts. The slot is
// reserved under the lock so concurrent fetches queue up spaced out
// instead of all waking at once.
func (g *Guarded) waitTurn(ctx context.Context) error {
	g.mu.Lock()
	now := g.now()
	start := now
	if earliest := g.lastStart.Add(g.policy.MinInterval); earliest.After(now) {
		start = earliest
	}
	g.lastStart = start
	g.mu.Unlock()
	if wait := start.Sub(now); wait > 0 {
		return g.sleep(ctx, wait)
	}
	return ctx.Err()
}

func (g *Guarded) countAttempt() {
	g.mu.Lock()
	g.attempts++
	g.mu.Unlock()
}

// Stats snapshots the counters and circuit state.
func (g *Guarded) Stats() Stats {
	g.mu.Lock()
	defer g.mu.Unlock()
	state := g.state
	if state == Open && g.now().Sub(g.openedAt) >= g.policy.Cooldown {
		state = HalfOpen
	}
	return Stats{
		State:               state,
		Attempts:            g.attempts,
		Successes:           g.successes,
		Failures:            g.failures,
		ConsecutiveFailures: g.consecutive,
		LastSuccess:         g.lastSuccess,
		LastError:           g.lastError,
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
