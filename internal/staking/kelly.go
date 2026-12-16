// Package staking decides how much to bet and tracks the money.
//
// Finding an edge is only half the job: bet too much of the bankroll on
// one outcome and a normal losing streak wipes you out before the edge
// pays. The Kelly criterion sizes each bet as the fraction of bankroll
// that maximizes long-run growth, and fractional Kelly bets a fixed
// share of that fraction to trade a little growth for much smaller
// swings, because the true probability is always an estimate.
package staking

import (
	"fmt"
	"math"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// Edge is the expected profit per unit staked: probability times the
// decimal odds, minus the stake. Positive means the price is better
// than fair for that probability; zero is break-even.
func Edge(probability float64, price odds.Decimal) (float64, error) {
	if err := validateBet(probability, price); err != nil {
		return 0, err
	}
	return probability*float64(price) - 1, nil
}

// KellyFraction is the growth-optimal fraction of bankroll to stake:
//
//	f = (p * odds - 1) / (odds - 1)
//
// The numerator is the edge; the denominator is the profit per unit
// staked. It is negative when there is no edge, which is the formula
// saying do not bet, so callers should treat anything at or below zero
// as a pass rather than a stake.
func KellyFraction(probability float64, price odds.Decimal) (float64, error) {
	edge, err := Edge(probability, price)
	if err != nil {
		return 0, err
	}
	return edge / (float64(price) - 1), nil
}

// GrowthRate is the expected log growth of the bankroll per bet when
// staking the given fraction. Log growth is what Kelly maximizes: it
// punishes big losses harder than it rewards equal-sized wins, which
// is why overbetting past full Kelly eventually turns growth negative
// even on a genuinely good bet.
func GrowthRate(probability float64, price odds.Decimal, fraction float64) (float64, error) {
	if err := validateBet(probability, price); err != nil {
		return 0, err
	}
	if math.IsNaN(fraction) || fraction < 0 || fraction >= 1 {
		return 0, fmt.Errorf("fraction must be in [0, 1), got %v", fraction)
	}
	win := 1 + fraction*(float64(price)-1)
	lose := 1 - fraction
	return probability*math.Log(win) + (1-probability)*math.Log(lose), nil
}

// Sizer turns a probability and a price into a stake. Fraction is the
// share of full Kelly to bet (0.5 is half Kelly, the usual choice),
// MaxFraction caps any single bet as a share of bankroll no matter
// what Kelly says, and MinEdge ignores edges too small to trust.
type Sizer struct {
	Fraction    float64
	MaxFraction float64
	MinEdge     float64
}

func NewSizer(fraction, maxFraction, minEdge float64) (Sizer, error) {
	if math.IsNaN(fraction) || fraction <= 0 || fraction > 1 {
		return Sizer{}, fmt.Errorf("kelly fraction must be in (0, 1], got %v", fraction)
	}
	if math.IsNaN(maxFraction) || maxFraction <= 0 || maxFraction > 1 {
		return Sizer{}, fmt.Errorf("max fraction must be in (0, 1], got %v", maxFraction)
	}
	if math.IsNaN(minEdge) || minEdge < 0 || minEdge >= 1 {
		return Sizer{}, fmt.Errorf("min edge must be in [0, 1), got %v", minEdge)
	}
	return Sizer{Fraction: fraction, MaxFraction: maxFraction, MinEdge: minEdge}, nil
}

// Plan is a staking decision. Bet is false when there is no stake worth
// placing; Edge and FullKelly still report why, so a pass on a negative
// edge looks different from a pass on a small positive one.
type Plan struct {
	Probability float64
	Odds        odds.Decimal
	Edge        float64
	FullKelly   float64
	// Fraction is the share of bankroll actually staked, after the
	// fractional-Kelly multiplier and the cap. Zero when Bet is false.
	Fraction float64
	Stake    float64
	Bet      bool
}

// Recommend sizes a bet against a bankroll balance. The stake is a
// fraction of the current bankroll, never a fixed amount, so stakes
// shrink automatically after losses and grow after wins.
func (s Sizer) Recommend(probability float64, price odds.Decimal, bankroll float64) (Plan, error) {
	if _, err := NewSizer(s.Fraction, s.MaxFraction, s.MinEdge); err != nil {
		return Plan{}, err
	}
	if math.IsNaN(bankroll) || math.IsInf(bankroll, 0) || bankroll <= 0 {
		return Plan{}, fmt.Errorf("bankroll must be positive, got %v", bankroll)
	}
	edge, err := Edge(probability, price)
	if err != nil {
		return Plan{}, err
	}
	full, err := KellyFraction(probability, price)
	if err != nil {
		return Plan{}, err
	}
	plan := Plan{Probability: probability, Odds: price, Edge: edge, FullKelly: full}
	if edge <= s.MinEdge || full <= 0 {
		return plan, nil
	}
	plan.Fraction = math.Min(s.Fraction*full, s.MaxFraction)
	plan.Stake = plan.Fraction * bankroll
	plan.Bet = plan.Stake > 0
	return plan, nil
}

func validateBet(probability float64, price odds.Decimal) error {
	if math.IsNaN(probability) || probability < 0 || probability > 1 {
		return fmt.Errorf("probability must be in [0, 1], got %v", probability)
	}
	if !price.Valid() {
		return fmt.Errorf("invalid odds %v", float64(price))
	}
	return nil
}
