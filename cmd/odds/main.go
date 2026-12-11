package main

import (
	"fmt"
	"log"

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
	for _, o := range market.Outcomes {
		fmt.Printf("%s: decimal %s (%+d), implied %.2f%%\n",
			o.Name, o.Odds, o.Odds.American(), o.Odds.ImpliedProbability()*100)
	}
	fmt.Printf("overround %.4f, vig %.2f%%\n", market.Overround(), market.Vig()*100)
}
