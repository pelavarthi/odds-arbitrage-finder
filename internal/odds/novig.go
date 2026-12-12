package odds

import (
	"fmt"
	"math"
)

// VigMethod picks how the book's margin is spread across outcomes when it
// is removed. The book never says where it hid the margin, so removing it
// is an estimate either way; the methods differ in that assumption.
type VigMethod int

const (
	// Proportional scales every implied probability down by the same
	// factor, the overround. Simple, and the usual default.
	Proportional VigMethod = iota
	// Power raises every implied probability to one exponent k, chosen so
	// they sum to 1. Longshots shrink relatively more than favorites,
	// which matches how books tend to shade longshot prices hardest.
	Power
)

func (v VigMethod) String() string {
	switch v {
	case Proportional:
		return "proportional"
	case Power:
		return "power"
	default:
		return fmt.Sprintf("VigMethod(%d)", int(v))
	}
}

// NoVigProbabilities removes the vig and returns a fair probability per
// outcome, in outcome order, summing to 1. These are the book's own best
// guess at the true chances, with its margin taken back out — the number
// to compare another book's price against.
func (m Market) NoVigProbabilities(method VigMethod) ([]float64, error) {
	if err := m.Validate(); err != nil {
		return nil, err
	}
	implied := m.ImpliedProbabilities()
	switch method {
	case Proportional:
		overround := m.Overround()
		fair := make([]float64, len(implied))
		for i, p := range implied {
			fair[i] = p / overround
		}
		return fair, nil
	case Power:
		k := powerExponent(implied)
		fair := make([]float64, len(implied))
		for i, p := range implied {
			fair[i] = math.Pow(p, k)
		}
		return fair, nil
	default:
		return nil, fmt.Errorf("unknown vig method %v", method)
	}
}

// powerExponent finds k with sum(p_i^k) = 1 by bisection. Each p_i is in
// (0, 1), so the sum falls as k grows: at k=0 it is the outcome count,
// and it drops below 1 for large k. A market with vig needs k > 1; an
// underround market (implied probabilities summing below 1, the arbitrage
// case) needs k < 1, and the same search finds it.
func powerExponent(implied []float64) float64 {
	sum := func(k float64) float64 {
		total := 0.0
		for _, p := range implied {
			total += math.Pow(p, k)
		}
		return total
	}
	lo, hi := 0.0, 1.0
	for sum(hi) > 1 {
		hi *= 2
	}
	for range 100 {
		mid := (lo + hi) / 2
		if sum(mid) > 1 {
			lo = mid
		} else {
			hi = mid
		}
	}
	return (lo + hi) / 2
}

// FairOutcome pairs a book's price with what that price looks like once
// the vig is removed.
type FairOutcome struct {
	Name            string
	BookOdds        Decimal
	Implied         float64
	FairProbability float64
	FairOdds        Decimal
}

// FairOutcomes returns every outcome with its no-vig probability and the
// fair odds that probability implies, in outcome order.
func (m Market) FairOutcomes(method VigMethod) ([]FairOutcome, error) {
	fair, err := m.NoVigProbabilities(method)
	if err != nil {
		return nil, err
	}
	out := make([]FairOutcome, len(m.Outcomes))
	for i, o := range m.Outcomes {
		fairOdds, err := FromProbability(fair[i])
		if err != nil {
			return nil, fmt.Errorf("outcome %q: %w", o.Name, err)
		}
		out[i] = FairOutcome{
			Name:            o.Name,
			BookOdds:        o.Odds,
			Implied:         o.Odds.ImpliedProbability(),
			FairProbability: fair[i],
			FairOdds:        fairOdds,
		}
	}
	return out, nil
}

// FairProbability is one outcome's no-vig probability, by name.
func (m Market) FairProbability(name string, method VigMethod) (float64, bool, error) {
	fair, err := m.NoVigProbabilities(method)
	if err != nil {
		return 0, false, err
	}
	for i, o := range m.Outcomes {
		if o.Name == name {
			return fair[i], true, nil
		}
	}
	return 0, false, nil
}

// Edge is the expected return per unit staked if the fair probability is
// right and another book offers the given price: positive means the price
// is better than fair. Edge(offered, p) = p * offered - 1.
func Edge(offered Decimal, fairProbability float64) float64 {
	return fairProbability*float64(offered) - 1
}
