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

// A book that lags: fetched just now, priced ten minutes ago. The
// price is ten minutes old and must not enter a one-minute snapshot
// just because our fetch was quick.
func TestLaggingBookIsStaleByPricedTime(t *testing.T) {
	s := New()
	m := market("book-a", "game1-ml", 2.10, 1.80)
	m.UpdatedAt = t0
	if _, err := s.Update(feed("book-a", t0.Add(10*time.Minute), m)); err != nil {
		t.Fatal(err)
	}
	e, ok := s.Get("book-a", "game1-ml")
	if !ok {
		t.Fatal("entry missing")
	}
	if e.Lag() != 10*time.Minute {
		t.Errorf("lag = %v, want 10m", e.Lag())
	}
	if got := len(s.Snapshot(t0.Add(10*time.Minute), time.Minute).Entries); got != 0 {
		t.Errorf("snapshot = %d entries, want the lagging price kept out", got)
	}
	if got := len(s.Stale(t0.Add(10*time.Minute), time.Minute)); got != 1 {
		t.Errorf("stale = %d, want 1", got)
	}
	// Heard from recently, priced long ago: the lagging signature.
	seen, _ := s.LastSeen("book-a")
	priced, _ := s.LastPriced("book-a")
	if !seen.Equal(t0.Add(10*time.Minute)) || !priced.Equal(t0) {
		t.Errorf("last seen %v last priced %v", seen, priced)
	}
}

// Re-polling the same price at the same priced time dedupes: it
// counts as unchanged and does not refresh the priced clock, so a
// stale price cannot be kept alive by fetching it again.
func TestUnchangedPollDoesNotRefreshPricedTime(t *testing.T) {
	s := New()
	m := market("book-a", "game1-ml", 1.91, 1.91)
	m.UpdatedAt = t0
	if _, err := s.Update(feed("book-a", t0, m)); err != nil {
		t.Fatal(err)
	}
	stats, err := s.UpdateDetailed(feed("book-a", t0.Add(5*time.Minute), m))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Changed != 0 || stats.Unchanged != 1 {
		t.Errorf("stats = %+v, want 0 changed 1 unchanged", stats)
	}
	e, _ := s.Get("book-a", "game1-ml")
	if !e.PricedAt.Equal(t0) || !e.FetchedAt.Equal(t0.Add(5*time.Minute)) {
		t.Errorf("priced %v fetched %v, want priced pinned at t0", e.PricedAt, e.FetchedAt)
	}
	if got := len(s.Snapshot(t0.Add(5*time.Minute), time.Minute).Entries); got != 0 {
		t.Errorf("snapshot = %d, want re-fetching not to revive the price", got)
	}
	// Same price, newer priced time: the book repriced and held.
	// That is fresh again, still not a change.
	m.UpdatedAt = t0.Add(6 * time.Minute)
	stats, err = s.UpdateDetailed(feed("book-a", t0.Add(6*time.Minute), m))
	if err != nil {
		t.Fatal(err)
	}
	if stats.Changed != 0 || stats.Unchanged != 0 {
		t.Errorf("stats = %+v, want repriced-and-held counted as neither", stats)
	}
	if got := len(s.Snapshot(t0.Add(6*time.Minute), time.Minute).Entries); got != 1 {
		t.Errorf("snapshot = %d, want the repriced price back in", got)
	}
}

// An older priced time loses even when its fetch lands last, and a
// priced time ahead of our clock is clamped to the fetch.
func TestOlderPricedTimeLosesAndFutureClamps(t *testing.T) {
	s := New()
	newer := market("book-a", "game1-ml", 2.00, 1.83)
	newer.UpdatedAt = t0.Add(time.Minute)
	if _, err := s.Update(feed("book-a", t0.Add(time.Minute), newer)); err != nil {
		t.Fatal(err)
	}
	older := market("book-a", "game1-ml", 1.91, 1.91)
	older.UpdatedAt = t0
	stats, err := s.UpdateDetailed(feed("book-a", t0.Add(2*time.Minute), older))
	if err != nil {
		t.Fatal(err)
	}
	if stats.IgnoredOlder != 1 || stats.Changed != 0 {
		t.Errorf("stats = %+v, want the older price ignored", stats)
	}
	e, _ := s.Get("book-a", "game1-ml")
	if e.Market.Outcomes[0].Odds != 2.00 {
		t.Errorf("stored odds = %v, want the newer 2.00 kept", e.Market.Outcomes[0].Odds)
	}

	future := market("book-b", "game1-ml", 1.91, 1.91)
	future.UpdatedAt = t0.Add(time.Hour) // book clock ahead of ours
	if _, err := s.Update(feed("book-b", t0, future)); err != nil {
		t.Fatal(err)
	}
	e, _ = s.Get("book-b", "game1-ml")
	if !e.PricedAt.Equal(t0) || e.Lag() != 0 {
		t.Errorf("priced %v lag %v, want clamped to fetch", e.PricedAt, e.Lag())
	}
}
