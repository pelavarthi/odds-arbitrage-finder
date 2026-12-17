// Package compare lines up every book's price for the same market.
//
// Each book quotes the same event its own way, so before prices can be
// compared they have to be normalized: outcome names are matched ignoring
// case and padding (" Home " and "home" are the same outcome), and every
// price is shown both as the book quoted it and as that book's no-vig
// probability. The result is a best-price table: for each outcome, every
// book's price best-first, the consensus fair probability across books,
// and how much better the best price is than that consensus. The best
// prices also hand straight to arbitrage detection, which is where a
// table whose best implied probabilities sum below 1 turns into a trade.
package compare

import (
	"fmt"
	"sort"
	"strings"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// Price is one book's normalized quote for one outcome. Fair is the
// book's no-vig probability for the outcome: what the book itself thinks
// the chance is once its margin is taken back out.
type Price struct {
	Book    string
	Odds    odds.Decimal
	Implied float64
	Fair    float64
}

// Line is every book's price for one outcome, best price first.
type Line struct {
	Outcome string
	Prices  []Price
	// Consensus is the average no-vig probability across books. One
	// book's fair line is an opinion; the average is the market's.
	Consensus float64
	// BestEdge is the expected return per unit staked at the best price
	// if the consensus is right: Consensus*bestOdds - 1.
	BestEdge float64
	// Spread is best odds minus worst odds: how much line shopping
	// across these books is worth on this outcome.
	Spread float64
}

// Best is the highest price offered for the outcome. Ties go to the
// alphabetically first book so the table is deterministic.
func (l Line) Best() Price { return l.Prices[0] }

// Worst is the lowest price offered for the outcome.
func (l Line) Worst() Price { return l.Prices[len(l.Prices)-1] }

// Table is the best-price table for one market across every book that
// quoted it. Lines follow the outcome order of the alphabetically first
// book, so the same input always produces the same table.
type Table struct {
	MarketID string
	Event    string
	Books    []string
	Lines    []Line
	// BestImpliedSum adds up the implied probability of the best price
	// for every outcome. Below 1 is exactly the arbitrage condition.
	BestImpliedSum float64
}

// HasArbitrage reports whether the best prices can be bet on every
// outcome for a guaranteed profit.
func (t Table) HasArbitrage() bool { return t.BestImpliedSum < 1 }

// BestQuotes is the best price per outcome in the shape arbitrage
// detection takes.
func (t Table) BestQuotes() []arbitrage.Quote {
	quotes := make([]arbitrage.Quote, len(t.Lines))
	for i, line := range t.Lines {
		best := line.Best()
		quotes[i] = arbitrage.Quote{Outcome: line.Outcome, Book: best.Book, Odds: best.Odds}
	}
	return quotes
}

// Compare builds the table for one market from each book's version of
// it. Every market must carry the same id, come from a different book,
// and cover the same outcomes; a book missing an outcome cannot be
// lined up against the others, so that is an error, not a partial row.
func Compare(markets []odds.Market) (Table, error) {
	if len(markets) == 0 {
		return Table{}, fmt.Errorf("compare needs at least one book's market")
	}
	sorted := append([]odds.Market(nil), markets...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Book < sorted[j].Book })

	first := sorted[0]
	if err := first.Validate(); err != nil {
		return Table{}, fmt.Errorf("book %q: %w", first.Book, err)
	}
	// Outcome order and display names come from the first book; other
	// books are matched onto them by normalized name.
	names := make([]string, len(first.Outcomes))
	index := make(map[string]int, len(first.Outcomes))
	for i, o := range first.Outcomes {
		names[i] = strings.TrimSpace(o.Name)
		index[normalize(o.Name)] = i
	}

	lines := make([]Line, len(names))
	for i, name := range names {
		lines[i].Outcome = name
	}
	books := make([]string, 0, len(sorted))
	seenBooks := make(map[string]bool, len(sorted))
	for _, m := range sorted {
		if err := m.Validate(); err != nil {
			return Table{}, fmt.Errorf("book %q: %w", m.Book, err)
		}
		if m.ID != first.ID {
			return Table{}, fmt.Errorf("market %q is not market %q: compare one market at a time", m.ID, first.ID)
		}
		if seenBooks[m.Book] {
			return Table{}, fmt.Errorf("book %q quoted market %q twice", m.Book, m.ID)
		}
		seenBooks[m.Book] = true
		books = append(books, m.Book)
		if len(m.Outcomes) != len(names) {
			return Table{}, fmt.Errorf("book %q has %d outcomes, want %d to line up with %q",
				m.Book, len(m.Outcomes), len(names), first.Book)
		}
		fair, err := m.NoVigProbabilities(odds.Proportional)
		if err != nil {
			return Table{}, fmt.Errorf("book %q: %w", m.Book, err)
		}
		for i, o := range m.Outcomes {
			at, ok := index[normalize(o.Name)]
			if !ok {
				return Table{}, fmt.Errorf("book %q outcome %q does not match any outcome from %q",
					m.Book, o.Name, first.Book)
			}
			lines[at].Prices = append(lines[at].Prices, Price{
				Book:    m.Book,
				Odds:    o.Odds,
				Implied: o.Odds.ImpliedProbability(),
				Fair:    fair[i],
			})
		}
	}

	table := Table{MarketID: first.ID, Event: first.Event, Books: books}
	for i := range lines {
		line := &lines[i]
		sort.Slice(line.Prices, func(a, b int) bool {
			if line.Prices[a].Odds != line.Prices[b].Odds {
				return line.Prices[a].Odds > line.Prices[b].Odds
			}
			return line.Prices[a].Book < line.Prices[b].Book
		})
		for _, p := range line.Prices {
			line.Consensus += p.Fair
		}
		line.Consensus /= float64(len(line.Prices))
		line.BestEdge = odds.Edge(line.Best().Odds, line.Consensus)
		line.Spread = float64(line.Best().Odds - line.Worst().Odds)
		table.BestImpliedSum += line.Best().Implied
	}
	table.Lines = lines
	return table, nil
}

// CompareAll groups markets by id and builds one table per market,
// sorted by market id. This is the shape a store snapshot arrives in:
// every book's fresh markets mixed together.
func CompareAll(markets []odds.Market) ([]Table, error) {
	byID := make(map[string][]odds.Market)
	for _, m := range markets {
		byID[m.ID] = append(byID[m.ID], m)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	tables := make([]Table, 0, len(ids))
	for _, id := range ids {
		table, err := Compare(byID[id])
		if err != nil {
			return nil, fmt.Errorf("market %q: %w", id, err)
		}
		tables = append(tables, table)
	}
	return tables, nil
}

func normalize(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
