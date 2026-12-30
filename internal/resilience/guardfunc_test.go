package resilience

import (
	"context"
	"errors"
	"testing"
	"time"
)

func newGuardedFunc[T any](t *testing.T, name string,
	fetch func(ctx context.Context) (T, error), policy Policy) *GuardedFunc[T] {
	t.Helper()
	g, err := GuardFunc(name, fetch, policy)
	if err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: time.Date(2026, 12, 30, 17, 0, 0, 0, time.UTC)}
	g.core.now = func() time.Time { return clock.now }
	g.core.sleep = func(ctx context.Context, d time.Duration) error {
		clock.sleeps = append(clock.sleeps, d)
		clock.now = clock.now.Add(d)
		return ctx.Err()
	}
	g.core.jitter = func(time.Duration) time.Duration { return 0 }
	return g
}

func TestGuardFuncRetriesTransient(t *testing.T) {
	calls := 0
	g := newGuardedFunc(t, "aggregator", func(ctx context.Context) ([]string, error) {
		calls++
		if calls < 3 {
			return nil, errors.New("http 500")
		}
		return []string{"book-a", "book-b"}, nil
	}, testPolicy())

	feeds, err := g.Fetch(context.Background())
	if err != nil || len(feeds) != 2 {
		t.Fatalf("feeds %v err %v, want both books", feeds, err)
	}
	if calls != 3 || g.Stats().Attempts != 3 || g.Stats().Successes != 1 {
		t.Fatalf("calls %d stats %+v", calls, g.Stats())
	}
}

func TestGuardFuncPermanentAndPartialResult(t *testing.T) {
	calls := 0
	g := newGuardedFunc(t, "aggregator", func(ctx context.Context) ([]string, error) {
		calls++
		// Partial success: one sport answered, then a permanent
		// failure. The partial result comes back with the error and
		// is not retried.
		return []string{"book-a"}, Permanent(errors.New("bad api key"))
	}, testPolicy())

	feeds, err := g.Fetch(context.Background())
	if !IsPermanent(err) {
		t.Fatalf("err %v, want permanent", err)
	}
	if len(feeds) != 1 || calls != 1 {
		t.Fatalf("feeds %v calls %d, want partial kept, no retry", feeds, calls)
	}
}

func TestGuardFuncCircuitOpens(t *testing.T) {
	calls := 0
	policy := testPolicy()
	policy.MaxAttempts = 1
	policy.FailureThreshold = 2
	g := newGuardedFunc(t, "aggregator", func(ctx context.Context) (int, error) {
		calls++
		return 0, errors.New("http 500")
	}, policy)

	for i := 0; i < 2; i++ {
		if _, err := g.Fetch(context.Background()); err == nil {
			t.Fatal("failing fetch returned nil error")
		}
	}
	if _, err := g.Fetch(context.Background()); !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("err %v, want circuit open", err)
	}
	if calls != 2 {
		t.Fatalf("calls %d, want fail-fast without calling fetch", calls)
	}
	if g.Stats().State != Open {
		t.Fatalf("state %v, want open", g.Stats().State)
	}
}
