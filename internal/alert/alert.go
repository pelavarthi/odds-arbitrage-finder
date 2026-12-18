// Package alert decides which arbitrages are worth interrupting someone
// for, and makes sure each one only interrupts them once.
//
// Detection runs on every poll, so the same arbitrage shows up again and
// again while the prices hold. Alerting on every sighting would bury the
// signal. Instead an Alerter remembers what it already sent: a market
// alerts when an arbitrage at or above the minimum profit first appears,
// again if the legs change (a different book or a moved price is a
// different trade), and again after a cooldown if it is still sitting
// there. When the arbitrage disappears the memory clears, so if it comes
// back later that is news again.
package alert

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
)

// Alert is one arbitrage worth acting on, with the stake split already
// worked out by detection.
type Alert struct {
	MarketID    string
	Event       string
	Opportunity arbitrage.Opportunity
	DetectedAt  time.Time
	// Reminder is true when this repeats an unchanged arbitrage whose
	// cooldown expired, rather than reporting a new or changed one.
	Reminder bool
}

// String is the one-message form a sink would send: the profit first,
// then where each leg goes.
func (a Alert) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "arbitrage %s (%s): %.2f%% profit, $%.2f guaranteed on $%.2f staked",
		a.MarketID, a.Event, a.Opportunity.ProfitPercent,
		a.Opportunity.GuaranteedPayout, a.Opportunity.TotalStake)
	for _, leg := range a.Opportunity.Legs {
		fmt.Fprintf(&b, "\n  bet $%.2f on %s at %s (%s)", leg.Stake, leg.Outcome, leg.Book, leg.Odds)
	}
	return b.String()
}

// Sink receives alerts. A log line, a chat message, and a test recorder
// are all sinks; the alerter does not care which.
type Sink interface {
	Send(Alert) error
}

// SinkFunc adapts a plain function to a Sink.
type SinkFunc func(Alert) error

func (f SinkFunc) Send(a Alert) error { return f(a) }

// Config is the alerting policy. MinProfitPercent filters out
// arbitrages too thin to be worth the trouble of placing every leg
// before a price moves. Cooldown is how long an unchanged arbitrage
// stays quiet before it is repeated as a reminder; zero means it never
// repeats until it changes or disappears and returns.
type Config struct {
	MinProfitPercent float64
	Cooldown         time.Duration
	TotalStake       float64
}

func (c Config) validate() error {
	if math.IsNaN(c.MinProfitPercent) || math.IsInf(c.MinProfitPercent, 0) || c.MinProfitPercent < 0 {
		return fmt.Errorf("minimum profit percent must be zero or more, got %v", c.MinProfitPercent)
	}
	if c.Cooldown < 0 {
		return fmt.Errorf("cooldown must not be negative, got %v", c.Cooldown)
	}
	if math.IsNaN(c.TotalStake) || math.IsInf(c.TotalStake, 0) || c.TotalStake <= 0 {
		return fmt.Errorf("total stake must be positive, got %v", c.TotalStake)
	}
	return nil
}

// Stats counts what the alerter has seen, so a quiet run can tell
// "nothing qualified" apart from "everything was a repeat".
type Stats struct {
	Scans      int
	Qualifying int // arbitrages at or above the minimum profit
	Sent       int
	Suppressed int // qualifying sightings already alerted and unchanged
}

type sent struct {
	fingerprint string
	at          time.Time
}

// Alerter is stateful and safe for concurrent scans, though one poller
// feeding it in order is the intended use.
type Alerter struct {
	config Config
	sink   Sink

	mu      sync.Mutex
	active  map[string]sent // market id -> last alert sent for it
	history []Alert
	stats   Stats
}

func New(config Config, sink Sink) (*Alerter, error) {
	if err := config.validate(); err != nil {
		return nil, err
	}
	if sink == nil {
		return nil, fmt.Errorf("alert sink is required")
	}
	return &Alerter{config: config, sink: sink, active: make(map[string]sent)}, nil
}

// Scan checks one round of comparison tables and sends an alert for
// every qualifying arbitrage that is new, changed, or due a reminder.
// Alerts come back most profitable first. A market missing from this
// round, or present without a qualifying arbitrage, is forgotten, so
// its next arbitrage alerts fresh.
//
// If the sink rejects an alert, Scan stops and returns the alerts sent
// before it with the error. The failed alert is not remembered, so the
// next scan retries it instead of silently dropping it.
func (a *Alerter) Scan(tables []compare.Table, now time.Time) ([]Alert, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stats.Scans++

	var fresh []Alert
	qualifying := make(map[string]bool, len(tables))
	for _, table := range tables {
		opp, found, err := arbitrage.Detect(table.BestQuotes(), a.config.TotalStake)
		if err != nil {
			return nil, fmt.Errorf("market %q: %w", table.MarketID, err)
		}
		if !found || opp.ProfitPercent < a.config.MinProfitPercent {
			continue
		}
		a.stats.Qualifying++
		qualifying[table.MarketID] = true

		alert := Alert{MarketID: table.MarketID, Event: table.Event, Opportunity: opp, DetectedAt: now}
		if prev, seen := a.active[table.MarketID]; seen && prev.fingerprint == fingerprint(opp) {
			if a.config.Cooldown == 0 || now.Sub(prev.at) < a.config.Cooldown {
				a.stats.Suppressed++
				continue
			}
			alert.Reminder = true
		}
		fresh = append(fresh, alert)
	}

	// Forget markets that stopped qualifying, including ones that
	// vanished from the snapshot entirely.
	for id := range a.active {
		if !qualifying[id] {
			delete(a.active, id)
		}
	}

	sort.Slice(fresh, func(i, j int) bool {
		if fresh[i].Opportunity.ProfitPercent != fresh[j].Opportunity.ProfitPercent {
			return fresh[i].Opportunity.ProfitPercent > fresh[j].Opportunity.ProfitPercent
		}
		return fresh[i].MarketID < fresh[j].MarketID
	})

	var delivered []Alert
	for _, alert := range fresh {
		if err := a.sink.Send(alert); err != nil {
			return delivered, fmt.Errorf("send alert for market %q: %w", alert.MarketID, err)
		}
		a.active[alert.MarketID] = sent{fingerprint: fingerprint(alert.Opportunity), at: now}
		a.history = append(a.history, alert)
		a.stats.Sent++
		delivered = append(delivered, alert)
	}
	return delivered, nil
}

// History is every alert sent, oldest first.
func (a *Alerter) History() []Alert {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]Alert(nil), a.history...)
}

func (a *Alerter) Stats() Stats {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.stats
}

// fingerprint identifies the trade itself: which book and price for
// every outcome. Stake sizes are left out, so re-sizing the same trade
// is not a new alert, but any price move is.
func fingerprint(opp arbitrage.Opportunity) string {
	legs := append([]arbitrage.Leg(nil), opp.Legs...)
	sort.Slice(legs, func(i, j int) bool { return legs[i].Outcome < legs[j].Outcome })
	var b strings.Builder
	for _, leg := range legs {
		fmt.Fprintf(&b, "%s@%s=%s;", leg.Outcome, leg.Book, leg.Odds)
	}
	return b.String()
}
