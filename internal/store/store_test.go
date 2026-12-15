package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
)

var t0 = time.Date(2026, 12, 15, 17, 0, 0, 0, time.UTC)

func market(book, id string, home, away odds.Decimal) odds.Market {
	return odds.Market{
		ID:    id,
		Book:  book,
		Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: home},
			{Name: "away", Odds: away},
		},
	}
}

func feed(book string, at time.Time, markets ...odds.Market) provider.Feed {
	return provider.Feed{Book: book, FetchedAt: at, Markets: markets}
}

func TestUpdateAndSnapshot(t *testing.T) {
	s := New()
	changed, err := s.Update(feed("book-b", t0, market("book-b", "game1-ml", 2.10, 1.80)))
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Errorf("changed = %d, want 1 new market", changed)
	}
	if _, err := s.Update(feed("book-a", t0,
		market("book-a", "game2-ml", 1.91, 1.91),
		market("book-a", "game1-ml", 1.91, 1.91),
	)); err != nil {
		t.Fatal(err)
	}

	snap := s.Snapshot(t0.Add(10*time.Second), time.Minute)
	if len(snap.Entries) != 3 {
		t.Fatalf("snapshot has %d entries, want 3", len(snap.Entries))
	}
	// Sorted by book, then market id, whatever order feeds arrived in.
	want := []string{"book-a/game1-ml", "book-a/game2-ml", "book-b/game1-ml"}
	for i, e := range snap.Entries {
		if got := e.Market.Book + "/" + e.Market.ID; got != want[i] {
			t.Errorf("entry %d = %s, want %s", i, got, want[i])
		}
	}
	if books := s.Books(); len(books) != 2 || books[0] != "book-a" || books[1] != "book-b" {
		t.Errorf("books = %v", books)
	}
	if last, ok := s.LastSeen("book-a"); !ok || !last.Equal(t0) {
		t.Errorf("last seen book-a = %v, %v", last, ok)
	}
	if _, ok := s.LastSeen("book-c"); ok {
		t.Error("book-c should not be seen")
	}
}

func TestUpdateCountsOnlyRealChanges(t *testing.T) {
	s := New()
	if _, err := s.Update(feed("book-a", t0, market("book-a", "game1-ml", 1.91, 1.91))); err != nil {
		t.Fatal(err)
	}
	// Same prices again: the entry refreshes but nothing changed.
	changed, err := s.Update(feed("book-a", t0.Add(time.Minute), market("book-a", "game1-ml", 1.91, 1.91)))
	if err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Errorf("changed = %d, want 0 for identical prices", changed)
	}
	// A moved price counts.
	changed, err = s.Update(feed("book-a", t0.Add(2*time.Minute), market("book-a", "game1-ml", 2.00, 1.83)))
	if err != nil {
		t.Fatal(err)
	}
	if changed != 1 {
		t.Errorf("changed = %d, want 1 for a moved price", changed)
	}
}

func TestOlderFeedDoesNotRewind(t *testing.T) {
	s := New()
	if _, err := s.Update(feed("book-a", t0.Add(time.Minute), market("book-a", "game1-ml", 2.00, 1.83))); err != nil {
		t.Fatal(err)
	}
	// A slow poll finishing late carries older prices; they must lose.
	changed, err := s.Update(feed("book-a", t0, market("book-a", "game1-ml", 1.91, 1.91)))
	if err != nil {
		t.Fatal(err)
	}
	if changed != 0 {
		t.Errorf("changed = %d, want 0", changed)
	}
	e, ok := s.Get("book-a", "game1-ml")
	if !ok || e.Market.Outcomes[0].Odds != 2.00 {
		t.Errorf("stored market = %+v, want the newer 2.00 price", e.Market)
	}
}

func TestStaleFilteringAndPrune(t *testing.T) {
	s := New()
	if _, err := s.Update(feed("book-a", t0, market("book-a", "game1-ml", 1.91, 1.91))); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(feed("book-b", t0.Add(50*time.Second), market("book-b", "game1-ml", 2.10, 1.80))); err != nil {
		t.Fatal(err)
	}
	now := t0.Add(time.Minute)
	// book-a is exactly maxAge old: still fresh. One second later: stale.
	if got := len(s.Snapshot(now, time.Minute).Entries); got != 2 {
		t.Errorf("snapshot at exactly maxAge = %d entries, want 2", got)
	}
	now = now.Add(time.Second)
	if got := len(s.Snapshot(now, time.Minute).Entries); got != 1 {
		t.Errorf("snapshot past maxAge = %d entries, want 1", got)
	}
	stale := s.Stale(now, time.Minute)
	if len(stale) != 1 || stale[0].Market.Book != "book-a" {
		t.Fatalf("stale = %+v, want just book-a", stale)
	}
	if removed := s.Prune(now, time.Minute); removed != 1 {
		t.Errorf("pruned %d, want 1", removed)
	}
	if s.Len() != 1 {
		t.Errorf("len = %d, want 1 after prune", s.Len())
	}
}

func TestUpdateRejectsBadFeeds(t *testing.T) {
	s := New()
	cases := []provider.Feed{
		{Book: "", FetchedAt: t0},
		{Book: "book-a"}, // no fetch time
		feed("book-a", t0, market("book-b", "game1-ml", 1.91, 1.91)), // wrong book
		feed("book-a", t0, market("book-a", "game1-ml", 0.5, 1.91)),  // invalid odds
	}
	for i, f := range cases {
		if _, err := s.Update(f); err == nil {
			t.Errorf("case %d: expected error, got none", i)
		}
	}
	if s.Len() != 0 {
		t.Errorf("bad feeds stored %d markets, want 0", s.Len())
	}
}

func TestSnapshotIsACopy(t *testing.T) {
	s := New()
	if _, err := s.Update(feed("book-a", t0, market("book-a", "game1-ml", 1.91, 1.91))); err != nil {
		t.Fatal(err)
	}
	snap := s.Snapshot(t0, time.Minute)
	snap.Entries[0].Market.Outcomes[0].Odds = 9.99
	e, _ := s.Get("book-a", "game1-ml")
	if e.Market.Outcomes[0].Odds != 1.91 {
		t.Errorf("mutating a snapshot changed the store: %v", e.Market.Outcomes[0].Odds)
	}
}

type failingProvider struct{ name string }

func (f failingProvider) Name() string { return f.name }
func (f failingProvider) Fetch(context.Context) (provider.Feed, error) {
	return provider.Feed{}, errors.New("book is down")
}

func TestPollOncePartialFailure(t *testing.T) {
	good, err := provider.NewFake("book-a",
		[]odds.Market{market("book-a", "game1-ml", 1.91, 1.91)},
		[]odds.Market{market("book-a", "game1-ml", 2.00, 1.83)},
	)
	if err != nil {
		t.Fatal(err)
	}
	s := New()
	p, err := NewPoller(s, time.Second, good, failingProvider{name: "book-b"})
	if err != nil {
		t.Fatal(err)
	}

	result := p.PollOnce(context.Background())
	if result.OK() {
		t.Error("result should not be OK with a failing book")
	}
	if result.Changed["book-a"] != 1 {
		t.Errorf("changed book-a = %d, want 1", result.Changed["book-a"])
	}
	if result.Errors["book-b"] == nil {
		t.Error("book-b error missing")
	}
	// The good book still landed despite the other book failing.
	if s.Len() != 1 {
		t.Errorf("store len = %d, want 1", s.Len())
	}

	// Second poll picks up the fake's moved price.
	result = p.PollOnce(context.Background())
	if result.Changed["book-a"] != 1 {
		t.Errorf("second poll changed = %d, want 1", result.Changed["book-a"])
	}
	e, _ := s.Get("book-a", "game1-ml")
	if e.Market.Outcomes[0].Odds != 2.00 {
		t.Errorf("stored home odds = %v, want 2.00", e.Market.Outcomes[0].Odds)
	}
}

func TestPollerRejectsBadSetup(t *testing.T) {
	good, err := provider.NewFake("book-a", []odds.Market{market("book-a", "game1-ml", 1.91, 1.91)})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewPoller(nil, time.Second, good); err == nil {
		t.Error("nil store should fail")
	}
	if _, err := NewPoller(New(), 0, good); err == nil {
		t.Error("zero interval should fail")
	}
	if _, err := NewPoller(New(), time.Second); err == nil {
		t.Error("no providers should fail")
	}
	if _, err := NewPoller(New(), time.Second, good, good); err == nil {
		t.Error("duplicate provider should fail")
	}
}

func TestRunPollsUntilCancelled(t *testing.T) {
	good, err := provider.NewFake("book-a", []odds.Market{market("book-a", "game1-ml", 1.91, 1.91)})
	if err != nil {
		t.Fatal(err)
	}
	p, err := NewPoller(New(), 5*time.Millisecond, good)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	polls := 0
	err = p.Run(ctx, func(Result) { polls++ })
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("run err = %v, want deadline exceeded", err)
	}
	if polls < 3 {
		t.Errorf("polls = %d, want at least 3 (immediate plus ticks)", polls)
	}
	// The last poll may start after cancellation and never reach the
	// provider, so calls can trail polls by one.
	if good.Calls() < polls-1 || good.Calls() > polls {
		t.Errorf("provider calls = %d, polls = %d", good.Calls(), polls)
	}
}

func TestConcurrentPollAndRead(t *testing.T) {
	s := New()
	var wg sync.WaitGroup
	for b := 0; b < 4; b++ {
		book := fmt.Sprintf("book-%d", b)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				at := t0.Add(time.Duration(i) * time.Second)
				if _, err := s.Update(feed(book, at, market(book, "game1-ml", 1.91, 1.91))); err != nil {
					t.Error(err)
					return
				}
				_ = s.Snapshot(at, time.Minute)
			}
		}()
	}
	wg.Wait()
	if s.Len() != 4 {
		t.Errorf("len = %d, want 4 books", s.Len())
	}
}
