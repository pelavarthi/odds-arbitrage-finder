package arbitrage

import (
	"math"
	"testing"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

func close(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestDetectTwoWayArbitrage(t *testing.T) {
	// Each book shades its own side, but the best price on each outcome
	// comes from a different book: 2.10 and 2.10 imply 0.952 in total.
	quotes := []Quote{
		{Outcome: "home", Book: "book-a", Odds: 2.10},
		{Outcome: "away", Book: "book-b", Odds: 2.10},
	}
	opp, found, err := Detect(quotes, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("expected an arbitrage")
	}
	if !close(opp.ImpliedSum, 2.0/2.10) {
		t.Errorf("implied sum = %v, want %v", opp.ImpliedSum, 2.0/2.10)
	}
	if !close(opp.GuaranteedPayout, 105) || !close(opp.Profit, 5) {
		t.Errorf("payout/profit = %v/%v, want 105/5", opp.GuaranteedPayout, opp.Profit)
	}
	if !close(opp.ProfitPercent, 5) {
		t.Errorf("profit percent = %v, want 5", opp.ProfitPercent)
	}
	for _, leg := range opp.Legs {
		if !close(leg.Stake, 50) || !close(leg.Payout, 105) {
			t.Errorf("leg %s stake/payout = %v/%v, want 50/105", leg.Outcome, leg.Stake, leg.Payout)
		}
	}
}

func TestDetectUnevenPricesSplitUnevenly(t *testing.T) {
	// A favorite at 1.50 and an underdog at 3.50: implied sum is
	// 2/3 + 2/7 = 20/21, so $210 staked returns $220.50 either way.
	// More money goes on the favorite, because its price returns less
	// per dollar and the payouts have to match.
	quotes := []Quote{
		{Outcome: "fav", Book: "book-a", Odds: 1.50},
		{Outcome: "dog", Book: "book-b", Odds: 3.50},
	}
	opp, found, err := Detect(quotes, 210)
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if !close(opp.GuaranteedPayout, 220.5) {
		t.Errorf("payout = %v, want 220.5", opp.GuaranteedPayout)
	}
	if !close(opp.Legs[0].Stake, 147) || !close(opp.Legs[1].Stake, 63) {
		t.Errorf("stakes = %v/%v, want 147/63", opp.Legs[0].Stake, opp.Legs[1].Stake)
	}
	staked := opp.Legs[0].Stake + opp.Legs[1].Stake
	if !close(staked, opp.TotalStake) {
		t.Errorf("stakes sum to %v, want %v", staked, opp.TotalStake)
	}
	for _, leg := range opp.Legs {
		if !close(leg.Payout, opp.GuaranteedPayout) {
			t.Errorf("leg %s pays %v, want %v", leg.Outcome, leg.Payout, opp.GuaranteedPayout)
		}
	}
}

func TestDetectThreeWayArbitrage(t *testing.T) {
	// Soccer moneyline: home, draw, away. Best prices 2.20, 3.60, 4.20
	// imply about 0.970 in total.
	quotes := []Quote{
		{Outcome: "home", Book: "book-a", Odds: 2.20},
		{Outcome: "draw", Book: "book-b", Odds: 3.60},
		{Outcome: "away", Book: "book-c", Odds: 4.20},
	}
	opp, found, err := Detect(quotes, 1000)
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if len(opp.Legs) != 3 {
		t.Fatalf("legs = %d, want 3", len(opp.Legs))
	}
	staked := 0.0
	for _, leg := range opp.Legs {
		staked += leg.Stake
		if !close(leg.Payout, opp.GuaranteedPayout) {
			t.Errorf("leg %s pays %v, want %v", leg.Outcome, leg.Payout, opp.GuaranteedPayout)
		}
	}
	if !close(staked, 1000) {
		t.Errorf("stakes sum to %v, want 1000", staked)
	}
	if opp.Profit <= 0 || !close(opp.ProfitPercent, opp.Profit/10) {
		t.Errorf("profit/percent = %v/%v", opp.Profit, opp.ProfitPercent)
	}
	// The shortest price needs the biggest stake to reach the same payout.
	if !(opp.Legs[0].Stake > opp.Legs[1].Stake && opp.Legs[1].Stake > opp.Legs[2].Stake) {
		t.Errorf("stakes = %v, want home > draw > away", opp.Legs)
	}
}

func TestDetectNoArbitrage(t *testing.T) {
	// One book's -110 both ways: implied sum above 1, no arbitrage,
	// and that is a normal result rather than an error.
	price, _ := odds.FromAmerican(-110)
	quotes := []Quote{
		{Outcome: "home", Book: "book-a", Odds: price},
		{Outcome: "away", Book: "book-a", Odds: price},
	}
	opp, found, err := Detect(quotes, 100)
	if err != nil {
		t.Fatal(err)
	}
	if found {
		t.Errorf("found arbitrage in a vigged market: %+v", opp)
	}
	if opp.ImpliedSum <= 1 {
		t.Errorf("implied sum = %v, want above 1", opp.ImpliedSum)
	}
}

func TestDetectExactlyFairIsNotArbitrage(t *testing.T) {
	// 2.00 both ways sums to exactly 1: break-even, not profit.
	quotes := []Quote{
		{Outcome: "home", Book: "book-a", Odds: 2.0},
		{Outcome: "away", Book: "book-b", Odds: 2.0},
	}
	if _, found, err := Detect(quotes, 100); err != nil || found {
		t.Errorf("found = %v, err = %v; want false, nil", found, err)
	}
}

func TestDetectMarket(t *testing.T) {
	market := odds.Market{
		ID: "game-ml", Book: "best-prices", Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: 2.10},
			{Name: "away", Odds: 2.10},
		},
	}
	opp, found, err := DetectMarket(market, 100)
	if err != nil || !found {
		t.Fatalf("found = %v, err = %v", found, err)
	}
	if opp.Legs[0].Book != "best-prices" || !close(opp.Profit, 5) {
		t.Errorf("opportunity = %+v", opp)
	}

	bad := odds.Market{ID: "x", Book: "b", Outcomes: []odds.Outcome{{Name: "only", Odds: 2.0}}}
	if _, _, err := DetectMarket(bad, 100); err == nil {
		t.Error("invalid market should fail")
	}
}

func TestDetectValidation(t *testing.T) {
	good := []Quote{
		{Outcome: "home", Book: "book-a", Odds: 2.10},
		{Outcome: "away", Book: "book-b", Odds: 2.10},
	}
	cases := []struct {
		name   string
		quotes []Quote
		stake  float64
	}{
		{"one outcome", good[:1], 100},
		{"no outcomes", nil, 100},
		{"duplicate outcome", []Quote{good[0], good[0]}, 100},
		{"missing outcome name", []Quote{{Book: "book-a", Odds: 2.1}, good[1]}, 100},
		{"missing book", []Quote{{Outcome: "home", Odds: 2.1}, good[1]}, 100},
		{"invalid odds", []Quote{{Outcome: "home", Book: "book-a", Odds: 1.0}, good[1]}, 100},
		{"zero stake", good, 0},
		{"negative stake", good, -50},
		{"nan stake", good, math.NaN()},
	}
	for _, tc := range cases {
		if _, _, err := Detect(tc.quotes, tc.stake); err == nil {
			t.Errorf("%s should fail validation", tc.name)
		}
	}
}
