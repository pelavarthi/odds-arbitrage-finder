package compare

import (
	"math"
	"testing"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

func market(book string, home, away odds.Decimal) odds.Market {
	return odds.Market{
		ID:    "game1-ml",
		Book:  book,
		Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: home},
			{Name: "away", Odds: away},
		},
	}
}

// Three books on the same game. Book-b is longest on home, book-c is
// longest on away, and the two best prices together imply less than 1.
func threeBooks() []odds.Market {
	return []odds.Market{
		market("book-c", 2.00, 1.95),
		market("book-a", 1.91, 1.91),
		market("book-b", 2.10, 1.80),
	}
}

func approx(t *testing.T, name string, got, want float64) {
	t.Helper()
	if math.Abs(got-want) > 1e-9 {
		t.Errorf("%s = %v, want %v", name, got, want)
	}
}

func TestCompareBestPriceTable(t *testing.T) {
	table, err := Compare(threeBooks())
	if err != nil {
		t.Fatal(err)
	}
	if table.MarketID != "game1-ml" || len(table.Books) != 3 {
		t.Fatalf("table = %+v, want game1-ml across 3 books", table)
	}
	// Books and prices come out sorted, not in input order.
	if table.Books[0] != "book-a" || table.Books[2] != "book-c" {
		t.Errorf("books = %v, want sorted", table.Books)
	}
	home, away := table.Lines[0], table.Lines[1]
	if home.Outcome != "home" || away.Outcome != "away" {
		t.Fatalf("lines = %q, %q, want home then away", home.Outcome, away.Outcome)
	}
	if best := home.Best(); best.Book != "book-b" || best.Odds != 2.10 {
		t.Errorf("best home = %s %v, want book-b 2.10", best.Book, best.Odds)
	}
	if best := away.Best(); best.Book != "book-c" || best.Odds != 1.95 {
		t.Errorf("best away = %s %v, want book-c 1.95", best.Book, best.Odds)
	}
	// Prices on a line run best to worst.
	for _, line := range table.Lines {
		for i := 1; i < len(line.Prices); i++ {
			if line.Prices[i].Odds > line.Prices[i-1].Odds {
				t.Errorf("%s prices not best-first: %v", line.Outcome, line.Prices)
			}
		}
	}
	approx(t, "home spread", home.Spread, 2.10-1.91)
	approx(t, "best implied sum", table.BestImpliedSum, 1.0/2.10+1.0/1.95)
	if !table.HasArbitrage() {
		t.Errorf("best implied sum %v is below 1, want HasArbitrage", table.BestImpliedSum)
	}
}

func TestConsensusAndBestEdge(t *testing.T) {
	table, err := Compare(threeBooks())
	if err != nil {
		t.Fatal(err)
	}
	// No-vig home probabilities: book-a 0.5, book-b (1/2.10)/(1/2.10+1/1.80),
	// book-c (1/2.00)/(1/2.00+1/1.95). The consensus is their average.
	fairB := (1.0 / 2.10) / (1.0/2.10 + 1.0/1.80)
	fairC := (1.0 / 2.00) / (1.0/2.00 + 1.0/1.95)
	consensus := (0.5 + fairB + fairC) / 3
	home := table.Lines[0]
	approx(t, "home consensus", home.Consensus, consensus)
	approx(t, "home best edge", home.BestEdge, consensus*2.10-1)
	if home.BestEdge <= 0 {
		t.Errorf("best home price beats the consensus, want positive edge, got %v", home.BestEdge)
	}
	// Consensus probabilities still sum to 1 across outcomes.
	approx(t, "consensus sum", table.Lines[0].Consensus+table.Lines[1].Consensus, 1)
	// Each price carries its own book's fair probability.
	for _, p := range home.Prices {
		if p.Book == "book-b" {
			approx(t, "book-b fair home", p.Fair, fairB)
			approx(t, "book-b implied home", p.Implied, 1.0/2.10)
		}
	}
}

func TestBestQuotesFeedArbitrage(t *testing.T) {
	table, err := Compare(threeBooks())
	if err != nil {
		t.Fatal(err)
	}
	opp, found, err := arbitrage.Detect(table.BestQuotes(), 100)
	if err != nil {
		t.Fatal(err)
	}
	if !found {
		t.Fatal("best prices imply below 1, want an arbitrage")
	}
	if len(opp.Legs) != 2 || opp.Legs[0].Book != "book-b" || opp.Legs[1].Book != "book-c" {
		t.Errorf("legs = %+v, want home at book-b and away at book-c", opp.Legs)
	}
	approx(t, "guaranteed payout", opp.GuaranteedPayout, 100/table.BestImpliedSum)
}

func TestCompareNormalizesOutcomeNames(t *testing.T) {
	// Same outcomes, quoted with different case, padding, and order.
	other := odds.Market{
		ID: "game1-ml", Book: "book-b", Event: "Away @ Home",
		Outcomes: []odds.Outcome{
			{Name: " Away", Odds: 1.95},
			{Name: "HOME ", Odds: 2.05},
		},
	}
	table, err := Compare([]odds.Market{market("book-a", 1.91, 1.91), other})
	if err != nil {
		t.Fatal(err)
	}
	if best := table.Lines[0].Best(); table.Lines[0].Outcome != "home" || best.Book != "book-b" || best.Odds != 2.05 {
		t.Errorf("home line = %+v, want book-b 2.05 under the name home", table.Lines[0])
	}
	if best := table.Lines[1].Best(); best.Book != "book-b" || best.Odds != 1.95 {
		t.Errorf("best away = %s %v, want book-b 1.95", best.Book, best.Odds)
	}
}

func TestCompareSingleBook(t *testing.T) {
	table, err := Compare([]odds.Market{market("book-a", 1.91, 1.91)})
	if err != nil {
		t.Fatal(err)
	}
	if table.HasArbitrage() {
		t.Error("one book's own prices carry vig, want no arbitrage")
	}
	for _, line := range table.Lines {
		if line.Spread != 0 || len(line.Prices) != 1 {
			t.Errorf("%s line = %+v, want one price and no spread", line.Outcome, line)
		}
		approx(t, line.Outcome+" consensus", line.Consensus, 0.5)
	}
}

func TestCompareAllGroupsByMarket(t *testing.T) {
	game2a := market("book-a", 1.80, 2.10)
	game2a.ID = "game2-ml"
	game2b := market("book-b", 1.85, 2.00)
	game2b.ID = "game2-ml"
	tables, err := CompareAll(append(threeBooks(), game2b, game2a))
	if err != nil {
		t.Fatal(err)
	}
	if len(tables) != 2 || tables[0].MarketID != "game1-ml" || tables[1].MarketID != "game2-ml" {
		t.Fatalf("tables = %+v, want game1-ml then game2-ml", tables)
	}
	if len(tables[1].Books) != 2 {
		t.Errorf("game2 books = %v, want 2", tables[1].Books)
	}
	if tables, err := CompareAll(nil); err != nil || len(tables) != 0 {
		t.Errorf("CompareAll(nil) = %v, %v, want no tables and no error", tables, err)
	}
}

func TestCompareErrors(t *testing.T) {
	otherID := market("book-b", 2.00, 1.90)
	otherID.ID = "game2-ml"
	missing := odds.Market{
		ID: "game1-ml", Book: "book-b", Event: "Home vs Away",
		Outcomes: []odds.Outcome{{Name: "home", Odds: 2.00}, {Name: "draw", Odds: 3.20}},
	}
	threeWay := odds.Market{
		ID: "game1-ml", Book: "book-b", Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: 2.00}, {Name: "draw", Odds: 3.20}, {Name: "away", Odds: 3.40},
		},
	}
	cases := map[string][]odds.Market{
		"no markets":        nil,
		"different markets": {market("book-a", 1.91, 1.91), otherID},
		"same book twice":   {market("book-a", 1.91, 1.91), market("book-a", 2.00, 1.90)},
		"outcome mismatch":  {market("book-a", 1.91, 1.91), missing},
		"outcome count":     {market("book-a", 1.91, 1.91), threeWay},
		"invalid odds":      {market("book-a", 1.00, 1.91)},
	}
	for name, markets := range cases {
		if _, err := Compare(markets); err == nil {
			t.Errorf("%s: want an error, got none", name)
		}
	}
}
