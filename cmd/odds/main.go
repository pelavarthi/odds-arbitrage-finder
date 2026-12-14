package main

import (
	"context"
	"fmt"
	"log"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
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

	// Odds arrive through providers. Each book publishes a JSON feed in
	// its own format; ParseFeed normalizes it, and the fake provider
	// replays it the way a real book would answer a poll. Book-a quotes
	// American, book-b quotes decimal, and downstream cannot tell.
	feeds := []string{
		`{"book":"book-a","markets":[{"id":"game1-ml","event":"Home vs Away","outcomes":[
			{"name":"home","american":-110},{"name":"away","american":-110}]}]}`,
		`{"book":"book-b","markets":[{"id":"game1-ml","event":"Home vs Away","outcomes":[
			{"name":"home","decimal":2.10},{"name":"away","decimal":1.80}]}]}`,
	}
	for _, raw := range feeds {
		markets, err := provider.ParseFeed([]byte(raw))
		if err != nil {
			log.Fatal(err)
		}
		book, err := provider.NewFake(markets[0].Book, markets)
		if err != nil {
			log.Fatal(err)
		}
		feed, err := book.Fetch(context.Background())
		if err != nil {
			log.Fatal(err)
		}
		for _, m := range feed.Markets {
			fmt.Printf("%s %s (%s):", feed.Book, m.ID, m.Event)
			for _, o := range m.Outcomes {
				fmt.Printf(" %s %s", o.Name, o.Odds)
			}
			fmt.Println()
		}
	}
}
