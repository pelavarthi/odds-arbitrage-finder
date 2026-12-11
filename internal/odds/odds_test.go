package odds

import (
	"math"
	"testing"
)

func close(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestNewDecimal(t *testing.T) {
	if _, err := NewDecimal(2.5); err != nil {
		t.Fatalf("2.5 should be valid: %v", err)
	}
	for _, bad := range []float64{1.0, 0.95, 0, -2, math.NaN(), math.Inf(1)} {
		if _, err := NewDecimal(bad); err == nil {
			t.Errorf("NewDecimal(%v) should fail", bad)
		}
	}
}

func TestFromAmerican(t *testing.T) {
	cases := map[int]float64{100: 2.0, 150: 2.5, 250: 3.5, -100: 2.0, -200: 1.5, -110: 1 + 100.0/110}
	for american, want := range cases {
		got, err := FromAmerican(american)
		if err != nil {
			t.Fatalf("FromAmerican(%d): %v", american, err)
		}
		if !close(float64(got), want) {
			t.Errorf("FromAmerican(%d) = %v, want %v", american, got, want)
		}
	}
	for _, bad := range []int{0, 50, -50, 99, -99} {
		if _, err := FromAmerican(bad); err == nil {
			t.Errorf("FromAmerican(%d) should fail", bad)
		}
	}
}

func TestAmericanRoundTrip(t *testing.T) {
	for _, american := range []int{100, 150, 320, -110, -200, -450} {
		d, err := FromAmerican(american)
		if err != nil {
			t.Fatal(err)
		}
		if got := d.American(); got != american {
			t.Errorf("round trip %d -> %v -> %d", american, d, got)
		}
	}
}

func TestImpliedProbabilityAndPayout(t *testing.T) {
	d := Decimal(2.5)
	if !close(d.ImpliedProbability(), 0.4) {
		t.Errorf("implied = %v, want 0.4", d.ImpliedProbability())
	}
	if !close(d.Payout(10), 25) || !close(d.Profit(10), 15) {
		t.Errorf("payout/profit = %v/%v, want 25/15", d.Payout(10), d.Profit(10))
	}
}

func TestFromProbability(t *testing.T) {
	d, err := FromProbability(0.25)
	if err != nil || !close(float64(d), 4.0) {
		t.Errorf("FromProbability(0.25) = %v, %v; want 4.0", d, err)
	}
	for _, bad := range []float64{0, 1, -0.1, 1.5, math.NaN()} {
		if _, err := FromProbability(bad); err == nil {
			t.Errorf("FromProbability(%v) should fail", bad)
		}
	}
}

func twoWay() Market {
	home, _ := FromAmerican(-110)
	away, _ := FromAmerican(-110)
	return Market{
		ID: "game1-ml", Book: "book-a", Event: "Home vs Away",
		Outcomes: []Outcome{{Name: "home", Odds: home}, {Name: "away", Odds: away}},
	}
}

func TestMarketOverroundAndVig(t *testing.T) {
	m := twoWay()
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	// -110 both sides: each implies 110/210, so the book holds ~4.76%.
	if !close(m.Overround(), 2*110.0/210) {
		t.Errorf("overround = %v, want %v", m.Overround(), 2*110.0/210)
	}
	if !close(m.Vig(), m.Overround()-1) {
		t.Errorf("vig = %v", m.Vig())
	}
	probs := m.ImpliedProbabilities()
	if len(probs) != 2 || !close(probs[0], 110.0/210) {
		t.Errorf("probs = %v", probs)
	}
}

func TestFairMarketHasNoVig(t *testing.T) {
	m := Market{
		ID: "fair", Book: "book-a",
		Outcomes: []Outcome{{Name: "home", Odds: 2.0}, {Name: "away", Odds: 2.0}},
	}
	if !close(m.Overround(), 1.0) || !close(m.Vig(), 0) {
		t.Errorf("overround/vig = %v/%v, want 1/0", m.Overround(), m.Vig())
	}
}

func TestThreeWayMarket(t *testing.T) {
	m := Market{
		ID: "soccer", Book: "book-a",
		Outcomes: []Outcome{
			{Name: "home", Odds: 2.0},
			{Name: "draw", Odds: 3.0},
			{Name: "away", Odds: 4.0},
		},
	}
	if err := m.Validate(); err != nil {
		t.Fatal(err)
	}
	if !close(m.Overround(), 0.5+1.0/3+0.25) {
		t.Errorf("overround = %v", m.Overround())
	}
	if o, ok := m.Outcome("draw"); !ok || o.Odds != 3.0 {
		t.Errorf("draw outcome = %v, %v", o, ok)
	}
	if _, ok := m.Outcome("missing"); ok {
		t.Error("missing outcome should not be found")
	}
}

func TestMarketValidate(t *testing.T) {
	bad := []Market{
		{Book: "b", Outcomes: twoWay().Outcomes},
		{ID: "x", Outcomes: twoWay().Outcomes},
		{ID: "x", Book: "b", Outcomes: []Outcome{{Name: "only", Odds: 2.0}}},
		{ID: "x", Book: "b", Outcomes: []Outcome{{Name: "a", Odds: 2.0}, {Name: "a", Odds: 2.0}}},
		{ID: "x", Book: "b", Outcomes: []Outcome{{Name: "a", Odds: 1.0}, {Name: "b", Odds: 2.0}}},
		{ID: "x", Book: "b", Outcomes: []Outcome{{Name: "", Odds: 2.0}, {Name: "b", Odds: 2.0}}},
	}
	for i, m := range bad {
		if err := m.Validate(); err == nil {
			t.Errorf("case %d should fail validation", i)
		}
	}
}
