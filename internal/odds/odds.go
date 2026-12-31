// Package odds models bookmaker prices and markets.
//
// Every price is stored as decimal odds internally, no matter how a book
// quoted it. Decimal odds are the total return per unit staked, stake
// included: 2.50 means a $10 bet returns $25. That one representation makes
// implied probability, vig, and later arbitrage math simple divisions.
package odds

import (
	"errors"
	"fmt"
	"math"
	"time"
)

// Decimal is a price in decimal format. Valid prices are above 1.0, since
// odds of 1.0 or less would return no more than the stake.
type Decimal float64

func NewDecimal(v float64) (Decimal, error) {
	if math.IsNaN(v) || math.IsInf(v, 0) || v <= 1.0 {
		return 0, fmt.Errorf("decimal odds must be above 1.0, got %v", v)
	}
	return Decimal(v), nil
}

// FromAmerican converts American odds, the format US books quote.
// Positive odds are profit on a 100 stake (+150 wins 150), negative odds
// are the stake needed to win 100 (-200 risks 200 to win 100).
func FromAmerican(american int) (Decimal, error) {
	switch {
	case american >= 100:
		return Decimal(1 + float64(american)/100), nil
	case american <= -100:
		return Decimal(1 + 100/float64(-american)), nil
	default:
		return 0, fmt.Errorf("american odds must be at least 100 or at most -100, got %d", american)
	}
}

// FromProbability builds fair decimal odds for a probability in (0, 1).
func FromProbability(p float64) (Decimal, error) {
	if math.IsNaN(p) || p <= 0 || p >= 1 {
		return 0, fmt.Errorf("probability must be between 0 and 1, got %v", p)
	}
	return Decimal(1 / p), nil
}

func (d Decimal) Valid() bool {
	return !math.IsNaN(float64(d)) && !math.IsInf(float64(d), 0) && d > 1.0
}

// ImpliedProbability is the break-even win rate the price assumes.
// A book shades this above the true probability, which is the vig.
func (d Decimal) ImpliedProbability() float64 {
	return 1 / float64(d)
}

// American converts back to American odds, rounded to a whole number.
func (d Decimal) American() int {
	if d >= 2.0 {
		return int(math.Round((float64(d) - 1) * 100))
	}
	return -int(math.Round(100 / (float64(d) - 1)))
}

// Payout is the total returned if the bet wins, stake included.
func (d Decimal) Payout(stake float64) float64 {
	return stake * float64(d)
}

// Profit is the winnings if the bet wins, stake excluded.
func (d Decimal) Profit(stake float64) float64 {
	return stake * (float64(d) - 1)
}

func (d Decimal) String() string {
	return fmt.Sprintf("%.3f", float64(d))
}

// Outcome is one possible result of a market at one book's price.
type Outcome struct {
	Name string  `json:"name"`
	Odds Decimal `json:"decimal"`
}

// Market is one book's prices for every outcome of one event, e.g. the
// moneyline for a game. Outcomes must cover the whole event, or the
// overround math below means nothing.
type Market struct {
	ID       string    `json:"id"`
	Book     string    `json:"book"`
	Event    string    `json:"event"`
	Outcomes []Outcome `json:"outcomes"`
	// UpdatedAt is when the book last priced this market, as the
	// feed itself reports it. Zero means the feed did not say, and
	// freshness falls back to when the feed was fetched. The two
	// differ exactly when a book lags: we fetched a second ago, but
	// the price inside is minutes old.
	UpdatedAt time.Time `json:"updated_at,omitempty"`
}

func (m Market) Validate() error {
	if m.ID == "" {
		return errors.New("market id is required")
	}
	if m.Book == "" {
		return errors.New("market book is required")
	}
	if len(m.Outcomes) < 2 {
		return fmt.Errorf("market needs at least 2 outcomes, got %d", len(m.Outcomes))
	}
	seen := make(map[string]bool, len(m.Outcomes))
	for _, o := range m.Outcomes {
		if o.Name == "" {
			return errors.New("outcome name is required")
		}
		if seen[o.Name] {
			return fmt.Errorf("duplicate outcome %q", o.Name)
		}
		seen[o.Name] = true
		if !o.Odds.Valid() {
			return fmt.Errorf("outcome %q has invalid odds %v", o.Name, float64(o.Odds))
		}
	}
	return nil
}

// ImpliedProbabilities returns each outcome's implied probability, in
// outcome order. For a real book these sum to more than 1.
func (m Market) ImpliedProbabilities() []float64 {
	probs := make([]float64, len(m.Outcomes))
	for i, o := range m.Outcomes {
		probs[i] = o.Odds.ImpliedProbability()
	}
	return probs
}

// Overround is the sum of implied probabilities. A fair market sums to
// exactly 1; books price above 1 so they keep a margin either way.
func (m Market) Overround() float64 {
	total := 0.0
	for _, o := range m.Outcomes {
		total += o.Odds.ImpliedProbability()
	}
	return total
}

// Vig is the book's margin as a fraction: an overround of 1.05 is a 5% vig.
func (m Market) Vig() float64 {
	return m.Overround() - 1
}

// Outcome returns the named outcome, if present.
func (m Market) Outcome(name string) (Outcome, bool) {
	for _, o := range m.Outcomes {
		if o.Name == name {
			return o, true
		}
	}
	return Outcome{}, false
}
