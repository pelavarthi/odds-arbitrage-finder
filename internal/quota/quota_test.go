package quota

import (
	"testing"
	"time"
)

var jan1 = time.Date(2027, 1, 1, 17, 0, 0, 0, time.UTC)

func newBudget(t *testing.T, cfg Config) *Budget {
	t.Helper()
	if cfg.MonthlyCredits == 0 {
		cfg.MonthlyCredits = 500
	}
	if cfg.MinInterval == 0 {
		cfg.MinInterval = time.Minute
	}
	b, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestFirstPollAllowedThenSpreadAcrossMonth(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 1})
	if d := b.Check(jan1); !d.Allowed {
		t.Fatalf("first poll blocked: %+v", d)
	}
	b.Charge(jan1)
	// 499 estimated credits left, ~30.3 days to spread them over:
	// roughly a poll every 87 minutes, not every minute.
	d := b.Check(jan1.Add(time.Minute))
	if d.Allowed {
		t.Fatal("poll a minute later allowed; the month would burn in hours")
	}
	if d.Wait < 80*time.Minute || d.Wait > 95*time.Minute {
		t.Errorf("wait %v, want about 86m (the even spread)", d.Wait)
	}
	if d.Reason == "" {
		t.Error("blocked decision carries no reason for the log line")
	}
	if d := b.Check(jan1.Add(2 * time.Hour)); !d.Allowed {
		t.Errorf("poll two hours later still blocked: %+v", d)
	}
}

func TestCostPerPollScalesTheSpread(t *testing.T) {
	one := newBudget(t, Config{CostPerPoll: 1})
	three := newBudget(t, Config{CostPerPoll: 3}) // h2h+spreads+totals
	one.Charge(jan1)
	three.Charge(jan1)
	w1 := one.Check(jan1).Wait
	w3 := three.Check(jan1).Wait
	if w3 < 2*w1 {
		t.Errorf("cost 3 wait %v, want roughly triple the cost 1 wait %v", w3, w1)
	}
}

func TestObservedUsageReplacesEstimate(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 1})
	// The key was already half spent before this process started.
	b.Observe(Usage{Remaining: 250, Used: 250, LastCost: 1, At: jan1})
	b.Charge(jan1)
	st := b.Status(jan1)
	if !st.Known || st.Remaining != 250 {
		t.Errorf("status %+v, want the server's 250 remaining, known", st)
	}
	// Server remaining already reflects the poll, so Charge must
	// not subtract a second credit, and the spread doubles.
	if st.Wait < 160*time.Minute {
		t.Errorf("wait %v, want the doubled spread for 250 credits", st.Wait)
	}
}

func TestEstimateChargesLocallyUntilHeadersArrive(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 2})
	b.Charge(jan1)
	st := b.Status(jan1)
	if st.Known {
		t.Error("estimate reported as server-known")
	}
	if st.Remaining != 498 {
		t.Errorf("remaining %d, want 498 after charging the estimate", st.Remaining)
	}
}

func TestExhaustedWaitsForMonthlyReset(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 1, Reserve: 10})
	b.Observe(Usage{Remaining: 10, Used: 490, At: jan1}) // reserve only
	d := b.Check(jan1)
	if d.Allowed {
		t.Fatal("poll allowed with only the reserve left")
	}
	want := time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC).Sub(jan1)
	if d.Wait != want {
		t.Errorf("wait %v, want %v (until Feb 1)", d.Wait, want)
	}
}

func TestLateMonthSurplusRelaxesToMinInterval(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 1})
	jan31 := time.Date(2027, 1, 31, 23, 0, 0, 0, time.UTC)
	b.Observe(Usage{Remaining: 400, Used: 100, At: jan31})
	b.Charge(jan31)
	// 400 credits and one hour left: hoarding helps nobody, poll
	// at the user's cadence.
	if d := b.Check(jan31.Add(time.Minute)); !d.Allowed {
		t.Errorf("surplus late in the month still throttled: %+v", d)
	}
}

func TestRateLimitedBackoffDoublesAndHonorsRetryAfter(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 1, MaxBackoff: 10 * time.Minute})
	if wait := b.NoteRateLimited(0, jan1); wait != time.Minute {
		t.Errorf("first 429 wait %v, want MinInterval", wait)
	}
	if d := b.Check(jan1.Add(30 * time.Second)); d.Allowed || d.Reason != "rate limited by the API" {
		t.Errorf("during backoff: %+v, want blocked as rate limited", d)
	}
	if wait := b.NoteRateLimited(0, jan1); wait != 2*time.Minute {
		t.Errorf("second 429 wait %v, want doubled", wait)
	}
	// Retry-After longer than the cap wins; the server named it.
	if wait := b.NoteRateLimited(time.Hour, jan1); wait != time.Hour {
		t.Errorf("Retry-After wait %v, want the server's hour", wait)
	}
	b.NoteSuccess()
	if wait := b.NoteRateLimited(0, jan1.Add(2*time.Hour)); wait != time.Minute {
		t.Errorf("429 after a success wait %v, want the streak reset", wait)
	}
}

func TestBackoffCapsAtMaxBackoff(t *testing.T) {
	b := newBudget(t, Config{CostPerPoll: 1, MaxBackoff: 3 * time.Minute})
	waits := []time.Duration{time.Minute, 2 * time.Minute, 3 * time.Minute, 3 * time.Minute}
	for i, want := range waits {
		if got := b.NoteRateLimited(0, jan1); got != want {
			t.Errorf("429 #%d wait %v, want %v", i+1, got, want)
		}
	}
}

func TestNewValidation(t *testing.T) {
	for _, cfg := range []Config{
		{MonthlyCredits: 0},
		{MonthlyCredits: -5},
		{MonthlyCredits: 500, Reserve: 500},
		{MonthlyCredits: 500, Reserve: -1},
	} {
		if _, err := New(cfg); err == nil {
			t.Errorf("New(%+v) succeeded, want error", cfg)
		}
	}
	b, err := New(Config{MonthlyCredits: 500})
	if err != nil {
		t.Fatal(err)
	}
	if d := b.Check(jan1); !d.Allowed {
		t.Errorf("defaults block the first poll: %+v", d)
	}
}
