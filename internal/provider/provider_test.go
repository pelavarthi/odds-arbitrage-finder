package provider

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

const sampleFeed = `{
  "book": "book-a",
  "markets": [
    {"id": "game1-ml", "event": "Home vs Away", "outcomes": [
      {"name": "home", "american": -110},
      {"name": "away", "decimal": 1.91}
    ]},
    {"id": "game2-ml", "event": "Cats vs Dogs", "outcomes": [
      {"name": "cats", "american": 150},
      {"name": "draw", "american": 220},
      {"name": "dogs", "american": -200}
    ]}
  ]
}`

func TestParseFeed(t *testing.T) {
	markets, err := ParseFeed([]byte(sampleFeed))
	if err != nil {
		t.Fatal(err)
	}
	if len(markets) != 2 {
		t.Fatalf("markets = %d, want 2", len(markets))
	}
	home := markets[0]
	if home.Book != "book-a" || home.Event != "Home vs Away" {
		t.Errorf("market = %+v", home)
	}
	// -110 American is 1 + 100/110 decimal, whatever the feed called it.
	if got := float64(home.Outcomes[0].Odds); math.Abs(got-(1+100.0/110)) > 1e-9 {
		t.Errorf("home odds = %v, want %v", got, 1+100.0/110)
	}
	if got := float64(home.Outcomes[1].Odds); got != 1.91 {
		t.Errorf("away odds = %v, want 1.91", got)
	}
	// The three-way market keeps all three outcomes, in feed order.
	if len(markets[1].Outcomes) != 3 || markets[1].Outcomes[1].Name != "draw" {
		t.Errorf("game2 outcomes = %+v", markets[1].Outcomes)
	}
	if got := markets[1].Outcomes[0].Odds; got != 2.5 {
		t.Errorf("+150 should parse to 2.5, got %v", got)
	}
}

func TestParseFeedRejectsBadInput(t *testing.T) {
	cases := []struct {
		name string
		feed string
	}{
		{"not json", `{`},
		{"missing book", `{"markets":[{"id":"m","outcomes":[{"name":"a","decimal":2},{"name":"b","decimal":2}]}]}`},
		{"no markets", `{"book":"book-a","markets":[]}`},
		{"unknown field", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a","decimal":2},{"name":"b","decimal":2}]}],"extra":1}`},
		{"both formats", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a","american":-110,"decimal":1.91},{"name":"b","decimal":2}]}]}`},
		{"no price", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a"},{"name":"b","decimal":2}]}]}`},
		{"american zero", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a","american":0},{"name":"b","decimal":2}]}]}`},
		{"decimal at 1", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a","decimal":1.0},{"name":"b","decimal":2}]}]}`},
		{"one outcome", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a","decimal":2}]}]}`},
		{"duplicate outcome", `{"book":"book-a","markets":[{"id":"m","outcomes":[{"name":"a","decimal":2},{"name":"a","decimal":2}]}]}`},
		{"duplicate market", `{"book":"book-a","markets":[
			{"id":"m","outcomes":[{"name":"a","decimal":2},{"name":"b","decimal":2}]},
			{"id":"m","outcomes":[{"name":"a","decimal":2},{"name":"b","decimal":2}]}]}`},
	}
	for _, tc := range cases {
		if _, err := ParseFeed([]byte(tc.feed)); err == nil {
			t.Errorf("%s should fail to parse", tc.name)
		}
	}
}

func TestParseFeedErrorNamesTheOutcome(t *testing.T) {
	feed := `{"book":"book-a","markets":[{"id":"game1-ml","outcomes":[
		{"name":"home","american":-50},{"name":"away","decimal":2}]}]}`
	_, err := ParseFeed([]byte(feed))
	if err == nil || !strings.Contains(err.Error(), "game1-ml") || !strings.Contains(err.Error(), "home") {
		t.Errorf("err = %v, want it to name the market and outcome", err)
	}
}

func snapshot(homeOdds odds.Decimal) []odds.Market {
	return []odds.Market{{
		ID:    "game1-ml",
		Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: homeOdds},
			{Name: "away", Odds: 1.91},
		},
	}}
}

func TestFakeReplaysSnapshotsThenSticks(t *testing.T) {
	fake, err := NewFake("book-a", snapshot(1.91), snapshot(2.10))
	if err != nil {
		t.Fatal(err)
	}
	if fake.Name() != "book-a" {
		t.Errorf("name = %q", fake.Name())
	}
	// Prices move once, then hold: the third fetch repeats the last
	// snapshot instead of wrapping or running dry.
	want := []odds.Decimal{1.91, 2.10, 2.10}
	for i, w := range want {
		feed, err := fake.Fetch(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if feed.Book != "book-a" || feed.FetchedAt.IsZero() {
			t.Errorf("fetch %d feed = %+v", i, feed)
		}
		market := feed.Markets[0]
		if market.Book != "book-a" {
			t.Errorf("fetch %d market book = %q, want the provider's name", i, market.Book)
		}
		if got := market.Outcomes[0].Odds; got != w {
			t.Errorf("fetch %d home odds = %v, want %v", i, got, w)
		}
	}
	if fake.Calls() != 3 {
		t.Errorf("calls = %d, want 3", fake.Calls())
	}
}

func TestFakeFetchReturnsACopy(t *testing.T) {
	fake, err := NewFake("book-a", snapshot(1.91))
	if err != nil {
		t.Fatal(err)
	}
	feed, err := fake.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	feed.Markets[0].Outcomes[0].Odds = 99
	again, err := fake.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got := again.Markets[0].Outcomes[0].Odds; got != 1.91 {
		t.Errorf("mutating a fetched market leaked into the fake: odds = %v", got)
	}
}

func TestFakeValidationAndCancellation(t *testing.T) {
	if _, err := NewFake("", snapshot(1.91)); err == nil {
		t.Error("empty name should fail")
	}
	if _, err := NewFake("book-a"); err == nil {
		t.Error("no snapshots should fail")
	}
	if _, err := NewFake("book-a", nil); err == nil {
		t.Error("empty snapshot should fail")
	}
	bad := snapshot(1.0) // odds of 1.0 return only the stake
	if _, err := NewFake("book-a", bad); err == nil {
		t.Error("invalid market in a snapshot should fail")
	}

	fake, err := NewFake("book-a", snapshot(1.91))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := fake.Fetch(ctx); err == nil {
		t.Error("cancelled context should fail the fetch")
	}
	if fake.Calls() != 0 {
		t.Errorf("calls = %d, want 0 after a cancelled fetch", fake.Calls())
	}
}

// A parsed feed drops straight into a fake provider, which is how a
// recorded book gets replayed in tests and backtests.
func TestParsedFeedFeedsFakeProvider(t *testing.T) {
	markets, err := ParseFeed([]byte(sampleFeed))
	if err != nil {
		t.Fatal(err)
	}
	var book Provider
	book, err = NewFake("book-a", markets)
	if err != nil {
		t.Fatal(err)
	}
	feed, err := book.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(feed.Markets) != 2 {
		t.Errorf("markets = %d, want 2", len(feed.Markets))
	}
}
