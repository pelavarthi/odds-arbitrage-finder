package odds

import (
	"math"
	"testing"
)

func sum(probs []float64) float64 {
	total := 0.0
	for _, p := range probs {
		total += p
	}
	return total
}

func TestNoVigSymmetricMarket(t *testing.T) {
	// -110 both sides is a coin flip once the vig comes out.
	for _, method := range []VigMethod{Proportional, Power} {
		fair, err := twoWay().NoVigProbabilities(method)
		if err != nil {
			t.Fatal(err)
		}
		if !close(fair[0], 0.5) || !close(fair[1], 0.5) {
			t.Errorf("%v: fair = %v, want [0.5 0.5]", method, fair)
		}
	}
}

func TestNoVigProportionalFavorite(t *testing.T) {
	favorite, _ := FromAmerican(-200) // implied 2/3
	underdog, _ := FromAmerican(170)  // implied 100/270
	m := Market{
		ID: "game", Book: "book-a",
		Outcomes: []Outcome{{Name: "fav", Odds: favorite}, {Name: "dog", Odds: underdog}},
	}
	fair, err := m.NoVigProbabilities(Proportional)
	if err != nil {
		t.Fatal(err)
	}
	overround := 2.0/3 + 100.0/270
	if !close(fair[0], (2.0/3)/overround) || !close(fair[1], (100.0/270)/overround) {
		t.Errorf("fair = %v", fair)
	}
	if !close(sum(fair), 1) {
		t.Errorf("fair sums to %v, want 1", sum(fair))
	}
	// Fair odds are longer than the book's price on both sides: the book
	// kept a cut on each.
	outcomes, err := m.FairOutcomes(Proportional)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range outcomes {
		if o.FairOdds <= o.BookOdds {
			t.Errorf("%s: fair odds %v should beat book odds %v", o.Name, o.FairOdds, o.BookOdds)
		}
		if !close(o.FairOdds.ImpliedProbability(), o.FairProbability) {
			t.Errorf("%s: fair odds %v do not imply %v", o.Name, o.FairOdds, o.FairProbability)
		}
	}
}

func TestNoVigThreeWaySumsToOne(t *testing.T) {
	m := Market{
		ID: "soccer", Book: "book-a",
		Outcomes: []Outcome{
			{Name: "home", Odds: 2.0},
			{Name: "draw", Odds: 3.0},
			{Name: "away", Odds: 4.0},
		},
	}
	for _, method := range []VigMethod{Proportional, Power} {
		fair, err := m.NoVigProbabilities(method)
		if err != nil {
			t.Fatal(err)
		}
		if math.Abs(sum(fair)-1) > 1e-9 {
			t.Errorf("%v: fair sums to %v, want 1", method, sum(fair))
		}
		// Removing vig must not reorder the outcomes.
		if !(fair[0] > fair[1] && fair[1] > fair[2]) {
			t.Errorf("%v: fair = %v, want home > draw > away", method, fair)
		}
	}
}

func TestPowerShadesLongshotsMore(t *testing.T) {
	// A heavy favorite and a longshot: the power method takes relatively
	// more probability off the longshot than proportional does.
	m := Market{
		ID: "game", Book: "book-a",
		Outcomes: []Outcome{{Name: "fav", Odds: 1.25}, {Name: "dog", Odds: 4.5}},
	}
	prop, err := m.NoVigProbabilities(Proportional)
	if err != nil {
		t.Fatal(err)
	}
	power, err := m.NoVigProbabilities(Power)
	if err != nil {
		t.Fatal(err)
	}
	if power[1] >= prop[1] {
		t.Errorf("power dog = %v, proportional dog = %v; want power lower", power[1], prop[1])
	}
	if power[0] <= prop[0] {
		t.Errorf("power fav = %v, proportional fav = %v; want power higher", power[0], prop[0])
	}
}

func TestNoVigFairMarketUnchanged(t *testing.T) {
	m := Market{
		ID: "fair", Book: "book-a",
		Outcomes: []Outcome{{Name: "home", Odds: 2.0}, {Name: "away", Odds: 2.0}},
	}
	for _, method := range []VigMethod{Proportional, Power} {
		fair, err := m.NoVigProbabilities(method)
		if err != nil {
			t.Fatal(err)
		}
		if !close(fair[0], 0.5) || !close(fair[1], 0.5) {
			t.Errorf("%v: fair = %v, want [0.5 0.5]", method, fair)
		}
	}
}

func TestNoVigUnderroundMarket(t *testing.T) {
	// Implied probabilities sum below 1: prices so generous that betting
	// every side profits. No-vig still has to land on a sum of 1.
	m := Market{
		ID: "arb", Book: "book-a",
		Outcomes: []Outcome{{Name: "home", Odds: 2.2}, {Name: "away", Odds: 2.2}},
	}
	for _, method := range []VigMethod{Proportional, Power} {
		fair, err := m.NoVigProbabilities(method)
		if err != nil {
			t.Fatal(err)
		}
		if !close(fair[0], 0.5) || !close(sum(fair), 1) {
			t.Errorf("%v: fair = %v, want [0.5 0.5]", method, fair)
		}
	}
}

func TestNoVigErrors(t *testing.T) {
	if _, err := twoWay().NoVigProbabilities(VigMethod(99)); err == nil {
		t.Error("unknown method should fail")
	}
	bad := Market{ID: "x", Book: "b", Outcomes: []Outcome{{Name: "only", Odds: 2.0}}}
	if _, err := bad.NoVigProbabilities(Proportional); err == nil {
		t.Error("invalid market should fail")
	}
	if _, err := bad.FairOutcomes(Power); err == nil {
		t.Error("invalid market should fail in FairOutcomes")
	}
}

func TestFairProbabilityByName(t *testing.T) {
	p, ok, err := twoWay().FairProbability("home", Proportional)
	if err != nil || !ok || !close(p, 0.5) {
		t.Errorf("home = %v, %v, %v; want 0.5, true, nil", p, ok, err)
	}
	if _, ok, err := twoWay().FairProbability("missing", Proportional); err != nil || ok {
		t.Errorf("missing = ok %v, err %v; want false, nil", ok, err)
	}
}

func TestEdge(t *testing.T) {
	// Fair coin flip offered at 2.10: 5% expected return per unit.
	if !close(Edge(2.10, 0.5), 0.05) {
		t.Errorf("edge = %v, want 0.05", Edge(2.10, 0.5))
	}
	// The book's own -110 price against its fair 50% is negative: that
	// gap is the vig.
	bookPrice, _ := FromAmerican(-110)
	if Edge(bookPrice, 0.5) >= 0 {
		t.Errorf("edge at book price = %v, want negative", Edge(bookPrice, 0.5))
	}
	if !close(Edge(2.0, 0.5), 0) {
		t.Errorf("edge at fair price = %v, want 0", Edge(2.0, 0.5))
	}
}
