package resilience

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
)

// flaky fails the first failTimes fetches, then succeeds. errFn picks
// the error for a given call number when set.
type flaky struct {
	name      string
	failTimes int
	errFn     func(call int) error
	calls     int
}

func (f *flaky) Name() string { return f.name }

func (f *flaky) Fetch(ctx context.Context) (provider.Feed, error) {
	if err := ctx.Err(); err != nil {
		return provider.Feed{}, err
	}
	f.calls++
	if f.calls <= f.failTimes {
		if f.errFn != nil {
			return provider.Feed{}, f.errFn(f.calls)
		}
		return provider.Feed{}, errors.New("book timed out")
	}
	return provider.Feed{Book: f.name, FetchedAt: time.Now()}, nil
}

// fakeClock makes sleeps instant and recorded, so backoff and rate
// limit timing can be asserted exactly.
type fakeClock struct {
	now    time.Time
	sleeps []time.Duration
}

func (c *fakeClock) install(g *Guarded) {
	g.core.now = func() time.Time { return c.now }
	g.core.sleep = func(ctx context.Context, d time.Duration) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		c.sleeps = append(c.sleeps, d)
		c.now = c.now.Add(d)
		return nil
	}
	g.core.jitter = func(time.Duration) time.Duration { return 0 }
}

func testPolicy() Policy {
	return Policy{
		MaxAttempts:      3,
		BaseDelay:        100 * time.Millisecond,
		MaxDelay:         time.Second,
		FailureThreshold: 2,
		Cooldown:         time.Minute,
		MinInterval:      0,
	}
}

func newGuarded(t *testing.T, inner provider.Provider, policy Policy) (*Guarded, *fakeClock) {
	t.Helper()
	g, err := New(inner, policy)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Date(2026, 12, 22, 17, 0, 0, 0, time.UTC)}
	clock.install(g)
	return g, clock
}

func TestRetryHealsTransientFailure(t *testing.T) {
	book := &flaky{name: "booka", failTimes: 2}
	g, clock := newGuarded(t, book, testPolicy())

	feed, err := g.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if feed.Book != "booka" || book.calls != 3 {
		t.Fatalf("feed=%+v calls=%d, want booka after 3 tries", feed, book.calls)
	}
	// Backoff doubles: 100ms, then 200ms (jitter pinned to 0).
	want := []time.Duration{100 * time.Millisecond, 200 * time.Millisecond}
	if len(clock.sleeps) != len(want) || clock.sleeps[0] != want[0] || clock.sleeps[1] != want[1] {
		t.Fatalf("sleeps=%v, want %v", clock.sleeps, want)
	}
	stats := g.Stats()
	if stats.Attempts != 3 || stats.Successes != 1 || stats.Failures != 0 || stats.State != Closed {
		t.Fatalf("stats=%+v", stats)
	}
}

func TestBackoffCapsAtMaxDelay(t *testing.T) {
	policy := testPolicy()
	policy.MaxAttempts = 5
	policy.MaxDelay = 250 * time.Millisecond
	book := &flaky{name: "booka", failTimes: 99}
	g, clock := newGuarded(t, book, policy)

	if _, err := g.Fetch(context.Background()); err == nil {
		t.Fatal("want error after exhausting attempts")
	}
	want := []time.Duration{100, 200, 250, 250}
	if len(clock.sleeps) != len(want) {
		t.Fatalf("sleeps=%v", clock.sleeps)
	}
	for i, ms := range want {
		if clock.sleeps[i] != ms*time.Millisecond {
			t.Fatalf("sleep %d = %v, want %v", i, clock.sleeps[i], ms*time.Millisecond)
		}
	}
}

func TestPermanentErrorSkipsRetries(t *testing.T) {
	book := &flaky{name: "booka", failTimes: 99, errFn: func(int) error {
		return Permanent(errors.New("bad api key"))
	}}
	g, clock := newGuarded(t, book, testPolicy())

	_, err := g.Fetch(context.Background())
	if !IsPermanent(err) || book.calls != 1 || len(clock.sleeps) != 0 {
		t.Fatalf("err=%v calls=%d sleeps=%v, want one permanent failure", err, book.calls, clock.sleeps)
	}
}

func TestCircuitOpensThenProbeClosesIt(t *testing.T) {
	book := &flaky{name: "booka", failTimes: 6} // two full Fetches of 3 tries
	g, clock := newGuarded(t, book, testPolicy())
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if _, err := g.Fetch(ctx); err == nil {
			t.Fatal("want failure")
		}
	}
	if stats := g.Stats(); stats.State != Open || stats.ConsecutiveFailures != 2 {
		t.Fatalf("stats=%+v, want open after threshold", stats)
	}

	// Open circuit fails fast without touching the book.
	calls := book.calls
	if _, err := g.Fetch(ctx); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("err=%v, want ErrCircuitOpen", err)
	}
	if book.calls != calls {
		t.Fatal("open circuit still called the provider")
	}

	// After the cooldown one probe goes through; success closes it.
	clock.now = clock.now.Add(time.Minute)
	if stats := g.Stats(); stats.State != HalfOpen {
		t.Fatalf("state=%v, want half-open after cooldown", stats.State)
	}
	if _, err := g.Fetch(ctx); err != nil {
		t.Fatal(err)
	}
	if stats := g.Stats(); stats.State != Closed || stats.ConsecutiveFailures != 0 {
		t.Fatalf("stats=%+v, want closed after good probe", stats)
	}
}

func TestFailedProbeReopensImmediately(t *testing.T) {
	policy := testPolicy()
	policy.MaxAttempts = 1
	book := &flaky{name: "booka", failTimes: 99}
	g, clock := newGuarded(t, book, policy)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		g.Fetch(ctx)
	}
	clock.now = clock.now.Add(time.Minute)
	if _, err := g.Fetch(ctx); err == nil || errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("probe err=%v, want the real failure", err)
	}
	if stats := g.Stats(); stats.State != Open {
		t.Fatalf("state=%v, want reopened after failed probe", stats.State)
	}
	if _, err := g.Fetch(ctx); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("err=%v, want ErrCircuitOpen during second cooldown", err)
	}
}

func TestRateLimitSpacesFetchStarts(t *testing.T) {
	policy := testPolicy()
	policy.MinInterval = time.Second
	book := &flaky{name: "booka"}
	g, clock := newGuarded(t, book, policy)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if _, err := g.Fetch(ctx); err != nil {
			t.Fatal(err)
		}
	}
	// First fetch is immediate; the next two each wait a full second.
	if len(clock.sleeps) != 2 || clock.sleeps[0] != time.Second || clock.sleeps[1] != time.Second {
		t.Fatalf("sleeps=%v, want two 1s waits", clock.sleeps)
	}
}

func TestCancelledContextIsNotABookFailure(t *testing.T) {
	book := &flaky{name: "booka", failTimes: 99}
	g, _ := newGuarded(t, book, testPolicy())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := g.Fetch(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err=%v, want context.Canceled", err)
	}
	if stats := g.Stats(); stats.Failures != 0 || stats.ConsecutiveFailures != 0 || stats.State != Closed {
		t.Fatalf("stats=%+v, cancellation must not count against the book", stats)
	}
}

func TestNewRejectsBadPolicy(t *testing.T) {
	book := &flaky{name: "booka"}
	for _, policy := range []Policy{
		{},
		{MaxAttempts: 1, FailureThreshold: 0},
		{MaxAttempts: 1, FailureThreshold: 1, BaseDelay: time.Second, MaxDelay: time.Millisecond},
	} {
		if _, err := New(book, policy); err == nil {
			t.Fatalf("policy %+v accepted", policy)
		}
	}
	if _, err := New(nil, testPolicy()); err == nil {
		t.Fatal("nil provider accepted")
	}
}
