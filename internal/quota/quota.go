// Package quota budgets a metered API's credits across the month
// so a poller left running does not burn the whole allowance in a
// day. The free The Odds API tier is 500 credits a month and one
// h2h call for one sport in one region costs 1, so polling every
// minute spends the month in about eight hours. Spread evenly, 500
// credits is a poll roughly every 90 minutes.
//
// The budget is a gate, not a timer: Check says whether the metered
// source may poll now, and if not, how long to wait and why. The
// caller keeps its own cadence for free sources and simply skips
// the metered one while the gate is shut, so detection and alerting
// on whatever is already fresh never stop.
//
// Server truth beats the local estimate. Until the API reports its
// remaining credits in response headers, the budget assumes the
// full monthly allowance and charges each poll against it; once a
// Usage is observed, the server's number replaces the estimate.
package quota

import (
	"fmt"
	"sync"
	"time"
)

// Usage is what the API reported about the allowance, from its
// rate-limit headers: credits Remaining and Used this month, and
// LastCost, what the call that carried these headers cost. At is
// when the response arrived.
type Usage struct {
	Remaining int
	Used      int
	LastCost  int
	At        time.Time
}

// Config sizes the budget. MonthlyCredits is the allowance (500 on
// the free tier); CostPerPoll is what one poll spends — sports x
// markets x regions for The Odds API, so 1 per sport for h2h in the
// US. Reserve credits are held back and never spent, for a manual
// check late in the month. MinInterval is the fastest cadence the
// user asked for; the budget only ever slows polling below it, it
// never speeds polling up. MaxBackoff caps the 429 backoff.
type Config struct {
	MonthlyCredits int
	CostPerPoll    int
	Reserve        int
	MinInterval    time.Duration
	MaxBackoff     time.Duration
}

func (c *Config) validate() error {
	if c.MonthlyCredits <= 0 {
		return fmt.Errorf("monthly credits must be positive, got %d", c.MonthlyCredits)
	}
	if c.CostPerPoll <= 0 {
		c.CostPerPoll = 1
	}
	if c.Reserve < 0 || c.Reserve >= c.MonthlyCredits {
		return fmt.Errorf("reserve must be between 0 and the monthly credits, got %d", c.Reserve)
	}
	if c.MinInterval <= 0 {
		c.MinInterval = time.Minute
	}
	if c.MaxBackoff <= 0 {
		c.MaxBackoff = time.Hour
	}
	if c.MaxBackoff < c.MinInterval {
		c.MaxBackoff = c.MinInterval
	}
	return nil
}

// Decision is the gate's answer for one moment. When Allowed is
// false, Wait is how long until it may open and Reason says which
// limit shut it, in words fit for a log line.
type Decision struct {
	Allowed bool
	Wait    time.Duration
	Reason  string
}

// Status is a snapshot for display: credits left (the server's
// number once Known, the local estimate before that) and the wait
// until the next poll is allowed.
type Status struct {
	Remaining int
	Known     bool
	Wait      time.Duration
	Reason    string
}

// Budget tracks one metered API's allowance. Safe for concurrent
// use; the poller and the report printer read it from different
// moments of the same goroutine today, but nothing here relies on
// that.
type Budget struct {
	cfg Config

	mu           sync.Mutex
	remaining    int
	known        bool
	nextPoll     time.Time // earliest the budget allows the next poll
	blockedUntil time.Time // 429 backoff, if any
	strikes      int       // consecutive 429s, for the backoff exponent
}

// New builds a Budget assuming the full allowance is unspent. The
// first observed Usage corrects that if the key was already used.
func New(cfg Config) (*Budget, error) {
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return &Budget{cfg: cfg, remaining: cfg.MonthlyCredits}, nil
}

// Observe records the server's own accounting. It replaces the
// local estimate outright: the server knows about calls this
// process never made.
func (b *Budget) Observe(u Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.remaining = u.Remaining
	b.known = true
}

// Check answers whether a poll may spend credits at now. Three
// limits can shut the gate — the adapted cadence, a 429 backoff,
// and an exhausted allowance that only the monthly reset refills —
// and the wait is whichever opens last.
func (b *Budget) Check(now time.Time) Decision {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.checkLocked(now)
}

func (b *Budget) checkLocked(now time.Time) Decision {
	wait, reason := time.Duration(0), ""
	if b.remaining-b.cfg.Reserve < b.cfg.CostPerPoll {
		// Not enough left for one more poll. Credits reset on
		// the first of the month; until then the metered source
		// stays shut and free sources carry on.
		if w := resetAt(now).Sub(now); w > wait {
			wait, reason = w, "credits exhausted until the monthly reset"
		}
	}
	if w := b.blockedUntil.Sub(now); w > wait {
		wait, reason = w, "rate limited by the API"
	}
	if w := b.nextPoll.Sub(now); w > wait {
		wait, reason = w, "spreading credits across the month"
	}
	if wait <= 0 {
		return Decision{Allowed: true}
	}
	return Decision{Wait: wait, Reason: reason}
}

// Charge records a poll that just spent credits and sets when the
// next one may go. The next poll is placed by spreading what is
// left over the rest of the month: affordable polls = remaining /
// cost, interval = time left / affordable polls, never faster than
// MinInterval. Early in the month that is the even spread; late in
// the month with credits to spare it relaxes back to MinInterval
// instead of hoarding credits that are about to expire.
//
// When the server has reported usage, its Remaining already
// reflects this poll, so Charge does not subtract again. Before
// any report, the estimate is charged locally.
func (b *Budget) Charge(now time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.known {
		b.remaining -= b.cfg.CostPerPoll
		if b.remaining < 0 {
			b.remaining = 0
		}
	}
	b.nextPoll = now.Add(b.intervalLocked(now))
}

// intervalLocked is the adapted cadence after a poll at now.
func (b *Budget) intervalLocked(now time.Time) time.Duration {
	usable := b.remaining - b.cfg.Reserve
	polls := usable / b.cfg.CostPerPoll
	if polls <= 0 {
		// Nothing left to spread; Check holds the gate until
		// the reset, this just keeps nextPoll sane.
		return resetAt(now).Sub(now)
	}
	spread := resetAt(now).Sub(now) / time.Duration(polls)
	if spread < b.cfg.MinInterval {
		return b.cfg.MinInterval
	}
	return spread
}

// NoteRateLimited records a 429 and returns the wait it imposes:
// the server's Retry-After when it sent one, otherwise exponential
// backoff from MinInterval, doubling per consecutive 429 and
// capped at MaxBackoff. A Retry-After longer than the cap wins —
// the server named its price.
func (b *Budget) NoteRateLimited(retryAfter time.Duration, now time.Time) time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	backoff := b.cfg.MinInterval << b.strikes
	if backoff > b.cfg.MaxBackoff || backoff <= 0 {
		backoff = b.cfg.MaxBackoff
	}
	b.strikes++
	wait := max(retryAfter, backoff)
	if until := now.Add(wait); until.After(b.blockedUntil) {
		b.blockedUntil = until
	}
	return wait
}

// NoteSuccess clears the 429 streak: the API answered, so the next
// 429 starts the backoff from the bottom again.
func (b *Budget) NoteSuccess() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.strikes = 0
}

// Status snapshots the budget for a log line.
func (b *Budget) Status(now time.Time) Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	d := b.checkLocked(now)
	return Status{
		Remaining: b.remaining,
		Known:     b.known,
		Wait:      d.Wait,
		Reason:    d.Reason,
	}
}

// resetAt is the first moment of next month in now's location,
// when a monthly allowance refills.
func resetAt(now time.Time) time.Time {
	return time.Date(now.Year(), now.Month()+1, 1, 0, 0, 0, 0, now.Location())
}
