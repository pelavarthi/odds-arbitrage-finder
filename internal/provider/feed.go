package provider

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// The JSON feed format one book publishes. Prices may be quoted either
// way a book quotes them, American or decimal, but each outcome picks
// exactly one; everything is converted to decimal odds on the way in, so
// no other package has to care which format a book used.
//
//	{
//	  "book": "book-a",
//	  "markets": [
//	    {"id": "game1-ml", "event": "Home vs Away", "outcomes": [
//	      {"name": "home", "american": -110},
//	      {"name": "away", "decimal": 1.91}
//	    ]}
//	  ]
//	}
type feedJSON struct {
	Book    string       `json:"book"`
	Markets []marketJSON `json:"markets"`
}

type marketJSON struct {
	ID       string        `json:"id"`
	Event    string        `json:"event"`
	Outcomes []outcomeJSON `json:"outcomes"`
}

type outcomeJSON struct {
	Name string `json:"name"`
	// Pointers, so a missing price is told apart from a quoted zero.
	American *int     `json:"american"`
	Decimal  *float64 `json:"decimal"`
}

// ParseFeed turns one book's JSON feed into validated markets. Bad input
// fails here, at the border, with the market and outcome named, instead
// of surfacing later as a nonsense price in the arbitrage math.
func ParseFeed(data []byte) ([]odds.Market, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	var feed feedJSON
	if err := dec.Decode(&feed); err != nil {
		return nil, fmt.Errorf("parse feed: %w", err)
	}
	if feed.Book == "" {
		return nil, fmt.Errorf("feed book is required")
	}
	if len(feed.Markets) == 0 {
		return nil, fmt.Errorf("feed from %q has no markets", feed.Book)
	}
	markets := make([]odds.Market, len(feed.Markets))
	seen := make(map[string]bool, len(feed.Markets))
	for i, m := range feed.Markets {
		if seen[m.ID] {
			return nil, fmt.Errorf("duplicate market id %q in feed from %q", m.ID, feed.Book)
		}
		seen[m.ID] = true
		market, err := m.toMarket(feed.Book)
		if err != nil {
			return nil, err
		}
		markets[i] = market
	}
	return markets, nil
}

func (m marketJSON) toMarket(book string) (odds.Market, error) {
	market := odds.Market{ID: m.ID, Book: book, Event: m.Event}
	for _, o := range m.Outcomes {
		price, err := o.price()
		if err != nil {
			return odds.Market{}, fmt.Errorf("market %q outcome %q: %w", m.ID, o.Name, err)
		}
		market.Outcomes = append(market.Outcomes, odds.Outcome{Name: o.Name, Odds: price})
	}
	if err := market.Validate(); err != nil {
		return odds.Market{}, fmt.Errorf("market %q: %w", m.ID, err)
	}
	return market, nil
}

func (o outcomeJSON) price() (odds.Decimal, error) {
	switch {
	case o.American != nil && o.Decimal != nil:
		return 0, fmt.Errorf("quote american or decimal odds, not both")
	case o.American != nil:
		return odds.FromAmerican(*o.American)
	case o.Decimal != nil:
		return odds.NewDecimal(*o.Decimal)
	default:
		return 0, fmt.Errorf("no odds quoted")
	}
}
