// Package arbitrage detects guaranteed-profit opportunities across books.
//
// The whole test is one number: add up the implied probability of the best
// price for every outcome. A single book prices that sum above 1 (the vig),
// but the best prices picked from different books can sum to less than 1.
// When they do, betting every outcome in the right proportions pays out
// more than the total staked no matter which outcome wins.
package arbitrage

import (
	"fmt"
	"math"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// Quote is the best known price for one outcome, and which book offers it.
// Quotes for one detection must cover every outcome of the event exactly
// once; a missing outcome is a hole the guarantee falls through.
type Quote struct {
	Outcome string
	Book    string
	Odds    odds.Decimal
}

// Leg is one bet in an arbitrage: how much to stake on an outcome, at
// which book, and what it returns if that outcome wins.
type Leg struct {
	Outcome string       `json:"outcome"`
	Book    string       `json:"book"`
	Odds    odds.Decimal `json:"decimal"`
	Stake   float64      `json:"stake"`
	Payout  float64      `json:"payout"`
}

// Opportunity is a set of legs that profits on every outcome. Every leg
// pays out the same GuaranteedPayout, which is what makes the profit
// independent of the result.
type Opportunity struct {
	Legs             []Leg   `json:"legs"`
	TotalStake       float64 `json:"total_stake"`
	GuaranteedPayout float64 `json:"guaranteed_payout"`
	Profit           float64 `json:"profit"`
	// ProfitPercent is profit as a percentage of the total stake:
	// 2.5 means a $100 total stake returns $102.50 guaranteed.
	ProfitPercent float64 `json:"profit_percent"`
	// ImpliedSum is the sum of implied probabilities across the quotes.
	// Below 1 is exactly the arbitrage condition.
	ImpliedSum float64 `json:"implied_sum"`
}

// ImpliedSum adds the implied probabilities of the quotes.
func ImpliedSum(quotes []Quote) float64 {
	total := 0.0
	for _, q := range quotes {
		total += q.Odds.ImpliedProbability()
	}
	return total
}

// Detect checks whether the quotes form an arbitrage and, if they do,
// splits totalStake across the outcomes so every leg pays out the same.
//
// The split is proportional to implied probability: stake_i is
// totalStake * implied_i / impliedSum. Then payout_i = stake_i * odds_i
// = totalStake / impliedSum for every i, so the payout no longer depends
// on which outcome wins, and it beats the stake exactly when the implied
// sum is below 1.
//
// The second return value is false when there is no arbitrage; that is a
// normal result, not an error. Errors are for malformed input.
func Detect(quotes []Quote, totalStake float64) (Opportunity, bool, error) {
	if err := validate(quotes, totalStake); err != nil {
		return Opportunity{}, false, err
	}
	impliedSum := ImpliedSum(quotes)
	if impliedSum >= 1 {
		return Opportunity{ImpliedSum: impliedSum}, false, nil
	}
	payout := totalStake / impliedSum
	legs := make([]Leg, len(quotes))
	for i, q := range quotes {
		stake := totalStake * q.Odds.ImpliedProbability() / impliedSum
		legs[i] = Leg{
			Outcome: q.Outcome,
			Book:    q.Book,
			Odds:    q.Odds,
			Stake:   stake,
			Payout:  q.Odds.Payout(stake),
		}
	}
	profit := payout - totalStake
	return Opportunity{
		Legs:             legs,
		TotalStake:       totalStake,
		GuaranteedPayout: payout,
		Profit:           profit,
		ProfitPercent:    profit / totalStake * 100,
		ImpliedSum:       impliedSum,
	}, true, nil
}

// DetectMarket runs Detect on one market's prices, treating that book as
// the source of every quote. A single book rarely arbitrages itself, but
// the same code path covers a synthetic market built from best prices.
func DetectMarket(market odds.Market, totalStake float64) (Opportunity, bool, error) {
	if err := market.Validate(); err != nil {
		return Opportunity{}, false, err
	}
	quotes := make([]Quote, len(market.Outcomes))
	for i, o := range market.Outcomes {
		quotes[i] = Quote{Outcome: o.Name, Book: market.Book, Odds: o.Odds}
	}
	return Detect(quotes, totalStake)
}

func validate(quotes []Quote, totalStake float64) error {
	if len(quotes) < 2 {
		return fmt.Errorf("arbitrage needs at least 2 outcomes, got %d", len(quotes))
	}
	if math.IsNaN(totalStake) || math.IsInf(totalStake, 0) || totalStake <= 0 {
		return fmt.Errorf("total stake must be positive, got %v", totalStake)
	}
	seen := make(map[string]bool, len(quotes))
	for _, q := range quotes {
		if q.Outcome == "" {
			return fmt.Errorf("quote outcome is required")
		}
		if seen[q.Outcome] {
			return fmt.Errorf("duplicate outcome %q", q.Outcome)
		}
		seen[q.Outcome] = true
		if q.Book == "" {
			return fmt.Errorf("quote for %q is missing its book", q.Outcome)
		}
		if !q.Odds.Valid() {
			return fmt.Errorf("quote for %q has invalid odds %v", q.Outcome, float64(q.Odds))
		}
	}
	return nil
}
