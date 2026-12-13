package main

import (
	"fmt"
	"log"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

func main() {
	home, err := odds.FromAmerican(-110)
	if err != nil {
		log.Fatal(err)
	}
	away, err := odds.FromAmerican(-110)
	if err != nil {
		log.Fatal(err)
	}
	market := odds.Market{
		ID:    "example-ml",
		Book:  "book-a",
		Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: home},
			{Name: "away", Odds: away},
		},
	}
	if err := market.Validate(); err != nil {
		log.Fatal(err)
	}
	fair, err := market.FairOutcomes(odds.Proportional)
	if err != nil {
		log.Fatal(err)
	}
	for _, o := range fair {
		fmt.Printf("%s: decimal %s (%+d), implied %.2f%%, fair %.2f%% at %s\n",
			o.Name, o.BookOdds, o.BookOdds.American(), o.Implied*100,
			o.FairProbability*100, o.FairOdds)
	}
	fmt.Printf("overround %.4f, vig %.2f%%\n", market.Overround(), market.Vig()*100)

	// Best prices from two books disagree enough to arbitrage: 2.10 on
	// each side implies 0.952 in total, below 1.
	quotes := []arbitrage.Quote{
		{Outcome: "home", Book: "book-a", Odds: 2.10},
		{Outcome: "away", Book: "book-b", Odds: 2.10},
	}
	opp, found, err := arbitrage.Detect(quotes, 100)
	if err != nil {
		log.Fatal(err)
	}
	if found {
		for _, leg := range opp.Legs {
			fmt.Printf("bet $%.2f on %s at %s (%s) -> $%.2f\n",
				leg.Stake, leg.Outcome, leg.Book, leg.Odds, leg.Payout)
		}
		fmt.Printf("guaranteed $%.2f on $%.2f staked, profit $%.2f (%.2f%%)\n",
			opp.GuaranteedPayout, opp.TotalStake, opp.Profit, opp.ProfitPercent)
	}
}
