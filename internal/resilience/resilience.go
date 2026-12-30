// Package resilience wraps a provider so a misbehaving book cannot
// take the poller down with it. Guarded covers a single book's
// provider.Provider; GuardFunc applies the same policy to any fetch
// function, for sources that return many books at once.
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

// core is the retry / rate-limit / circuit-breaker state machine
// shared by Guarded and GuardedFunc. It knows nothing about what a
// fetch returns, only whether it failed, so the same policy can guard
// a single book's feed and a multi-book source alike.
type core struct {
	name   string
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

func newCore(name string, policy Policy) (*core, error) {
	if name == "" {
		return nil, fmt.Errorf("provider with a name is required")
	}
	if err := policy.validate(); err != nil {
		return nil, fmt.Errorf("provider %q: %w", name, err)
	}
	return &core{
		name:   name,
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

// run executes fetch under the policy: wait for the rate limit, check
// the circuit, retry transient failures with backoff. A permanent
// error or a cancelled context stops retrying at once. While the
// circuit is open it returns ErrCircuitOpen immediately and the
// book's stored prices simply age toward stale.
func (c *core) run(ctx context.Context, fetch func(ctx context.Context) error) error {
	probe, err := c.admit()
	if err != nil {
		return err
	}

	var lastErr error
	for attempt := 0; attempt < c.policy.MaxAttempts; attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, c.backoff(attempt)); err != nil {
				c.finish(probe, err)
				return err
			}
		}
		if err := c.waitTurn(ctx); err != nil {
			c.finish(probe, err)
			return err
		}
		err := fetch(ctx)
		c.countAttempt()
		if err == nil {
			c.finish(probe, nil)
			return nil
		}
		lastErr = err
		if IsPermanent(err) || ctx.Err() != nil {
			break
		}
	}
	c.finish(probe, lastErr)
	return lastErr
}

func (c *core) backoff(attempt int) time.Duration {
	d := c.policy.BaseDelay << (attempt - 1)
	if d > c.policy.MaxDelay || d <= 0 {
		d = c.policy.MaxDelay
	}
	return d + c.jitter(d)
}

// admit checks the circuit before a fetch. It reports whether this
// fetch is the half-open probe, so finish knows a failure reopens
// the circuit immediately instead of counting toward the threshold.
func (c *core) admit() (probe bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.state == Open && c.now().Sub(c.openedAt) >= c.policy.Cooldown {
		c.state = HalfOpen
	}
	switch c.state {
	case Open:
		return false, fmt.Errorf("provider %q: %w, last error: %v", c.name, ErrCircuitOpen, c.lastError)
	case HalfOpen:
		if c.probing {
			return false, fmt.Errorf("provider %q: %w, probe in flight", c.name, ErrCircuitOpen)
		}
		c.probing = true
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
func (c *core) finish(probe bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if probe {
		c.probing = false
	}
	if err == nil {
		c.successes++
		c.consecutive = 0
		c.state = Closed
		c.lastSuccess = c.now()
		c.lastError = nil
		return
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		if probe {
			c.state = Open
			c.openedAt = c.now()
		}
		return
	}
	c.failures++
	c.consecutive++
	c.lastError = err
	if probe || c.consecutive >= c.policy.FailureThreshold {
		c.state = Open
		c.openedAt = c.now()
	}
}

// waitTurn enforces MinInterval between fetch starts. The slot is
// reserved under the lock so concurrent fetches queue up spaced out
// instead of all waking at once.
func (c *core) waitTurn(ctx context.Context) error {
	c.mu.Lock()
	now := c.now()
	start := now
	if earliest := c.lastStart.Add(c.policy.MinInterval); earliest.After(now) {
		start = earliest
	}
	c.lastStart = start
	c.mu.Unlock()
	if wait := start.Sub(now); wait > 0 {
		return c.sleep(ctx, wait)
	}
	return ctx.Err()
}

func (c *core) countAttempt() {
	c.mu.Lock()
	c.attempts++
	c.mu.Unlock()
}

func (c *core) stats() Stats {
	c.mu.Lock()
	defer c.mu.Unlock()
	state := c.state
	if state == Open && c.now().Sub(c.openedAt) >= c.policy.Cooldown {
		state = HalfOpen
	}
	return Stats{
		State:               state,
		Attempts:            c.attempts,
		Successes:           c.successes,
		Failures:            c.failures,
		ConsecutiveFailures: c.consecutive,
		LastSuccess:         c.lastSuccess,
		LastError:           c.lastError,
	}
}

// Guarded is a provider.Provider with retries, rate limiting, and a
// circuit breaker around an inner provider. It is safe for concurrent
// use, though the poller already fetches each book from one goroutine.
type Guarded struct {
	inner provider.Provider
	core  *core
}

// New wraps inner with the given policy.
func New(inner provider.Provider, policy Policy) (*Guarded, error) {
	if inner == nil {
		return nil, fmt.Errorf("provider with a name is required")
	}
	c, err := newCore(inner.Name(), policy)
	if err != nil {
		return nil, err
	}
	return &Guarded{inner: inner, core: c}, nil
}

func (g *Guarded) Name() string { return g.inner.Name() }

// Fetch runs the inner provider under the policy. See core.run.
func (g *Guarded) Fetch(ctx context.Context) (provider.Feed, error) {
	var feed provider.Feed
	err := g.core.run(ctx, func(ctx context.Context) error {
		fetched, err := g.inner.Fetch(ctx)
		if err == nil {
			feed = fetched
		}
		return err
	})
	if err != nil {
		return provider.Feed{}, err
	}
	return feed, nil
}

// Stats snapshots the counters and circuit state.
func (g *Guarded) Stats() Stats { return g.core.stats() }

// GuardedFunc is the same guard around any fetch function, for
// sources that do not fit provider.Provider — an aggregator that
// returns one feed per book in a single call, say. Unlike Guarded, a
// failed Fetch still returns whatever the last attempt produced
// alongside the error, so a caller can use a partial result (the
// sports that did answer) instead of throwing it away.
type GuardedFunc[T any] struct {
	name  string
	fetch func(ctx context.Context) (T, error)
	core  *core
}

// GuardFunc wraps fetch with the given policy under name.
func GuardFunc[T any](name string, fetch func(ctx context.Context) (T, error), policy Policy) (*GuardedFunc[T], error) {
	if fetch == nil {
		return nil, fmt.Errorf("provider %q: fetch function is required", name)
	}
	c, err := newCore(name, policy)
	if err != nil {
		return nil, err
	}
	return &GuardedFunc[T]{name: name, fetch: fetch, core: c}, nil
}

func (g *GuardedFunc[T]) Name() string { return g.name }

// Fetch runs the fetch function under the policy. See core.run.
func (g *GuardedFunc[T]) Fetch(ctx context.Context) (T, error) {
	var result T
	err := g.core.run(ctx, func(ctx context.Context) error {
		fetched, err := g.fetch(ctx)
		result = fetched
		return err
	})
	return result, err
}

// Stats snapshots the counters and circuit state.
func (g *GuardedFunc[T]) Stats() Stats { return g.core.stats() }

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
