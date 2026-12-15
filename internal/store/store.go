// Package store keeps the latest odds from every book in memory.
//
// Providers hand back one book's markets at a time; the store is where
// those feeds land so the rest of the system can ask "what does every
// book say right now?" Each entry remembers when its feed was fetched,
// because a price is only worth acting on while it is fresh: snapshots
// filter out anything older than a caller-chosen age, and stale entries
// can be listed or pruned instead of quietly poisoning the arbitrage
// math with a price nobody will still honor.
package store

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
)

// Entry is one book's market plus when that price was fetched.
type Entry struct {
	Market    odds.Market
	FetchedAt time.Time
}

// Age is how old the price is at now.
func (e Entry) Age(now time.Time) time.Duration {
	return now.Sub(e.FetchedAt)
}

// Stale reports whether the price is older than maxAge at now. A price
// exactly maxAge old still counts as fresh.
func (e Entry) Stale(now time.Time, maxAge time.Duration) bool {
	return e.Age(now) > maxAge
}

// Snapshot is the store's fresh entries at one moment, sorted by book
// then market id so output and tests are deterministic.
type Snapshot struct {
	TakenAt time.Time
	Entries []Entry
}

// Store is a concurrency-safe map of the newest market per book and id.
// Pollers write while detection reads, so every method locks.
type Store struct {
	mu      sync.RWMutex
	entries map[string]Entry
}

func New() *Store {
	return &Store{entries: make(map[string]Entry)}
}

func key(book, id string) string { return book + "\x00" + id }

// Update folds one book's feed into the store and returns how many
// markets are new or changed price. A feed older than what is already
// stored for a market is ignored for that market: polls can finish out
// of order, and a slow fetch must not rewind a newer price.
func (s *Store) Update(feed provider.Feed) (int, error) {
	if feed.Book == "" {
		return 0, fmt.Errorf("feed book is required")
	}
	if feed.FetchedAt.IsZero() {
		return 0, fmt.Errorf("feed from %q has no fetch time", feed.Book)
	}
	for _, m := range feed.Markets {
		if m.Book != feed.Book {
			return 0, fmt.Errorf("market %q belongs to %q, not feed book %q", m.ID, m.Book, feed.Book)
		}
		if err := m.Validate(); err != nil {
			return 0, fmt.Errorf("market %q: %w", m.ID, err)
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	changed := 0
	for _, m := range feed.Markets {
		k := key(m.Book, m.ID)
		old, exists := s.entries[k]
		if exists && feed.FetchedAt.Before(old.FetchedAt) {
			continue
		}
		if !exists || !samePrices(old.Market, m) {
			changed++
		}
		s.entries[k] = Entry{Market: cloneMarket(m), FetchedAt: feed.FetchedAt}
	}
	return changed, nil
}

// Get returns one book's stored market, fresh or not.
func (s *Store) Get(book, id string) (Entry, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.entries[key(book, id)]
	if !ok {
		return Entry{}, false
	}
	e.Market = cloneMarket(e.Market)
	return e, true
}

// Snapshot returns every entry no older than maxAge at now. This is
// what arbitrage detection should read: stale prices never make it in.
func (s *Store) Snapshot(now time.Time, maxAge time.Duration) Snapshot {
	return Snapshot{TakenAt: now, Entries: s.filter(now, maxAge, false)}
}

// Stale returns every entry older than maxAge at now, oldest first, so
// a caller can log which books have gone quiet.
func (s *Store) Stale(now time.Time, maxAge time.Duration) []Entry {
	entries := s.filter(now, maxAge, true)
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].FetchedAt.Before(entries[j].FetchedAt)
	})
	return entries
}

// Prune drops entries older than maxAge at now and returns how many
// went. Markets for finished games would otherwise sit here forever.
func (s *Store) Prune(now time.Time, maxAge time.Duration) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	removed := 0
	for k, e := range s.entries {
		if e.Stale(now, maxAge) {
			delete(s.entries, k)
			removed++
		}
	}
	return removed
}

// Len is how many markets are stored, fresh or stale.
func (s *Store) Len() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.entries)
}

// Books lists the books with at least one stored market, sorted.
func (s *Store) Books() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	seen := make(map[string]bool)
	for _, e := range s.entries {
		seen[e.Market.Book] = true
	}
	books := make([]string, 0, len(seen))
	for b := range seen {
		books = append(books, b)
	}
	sort.Strings(books)
	return books
}

// LastSeen is the newest fetch time stored for a book, or false if the
// book has never landed a market. A book whose LastSeen stops moving
// is a book whose feed is down, even if its old prices still sit here.
func (s *Store) LastSeen(book string) (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var latest time.Time
	found := false
	for _, e := range s.entries {
		if e.Market.Book == book && (!found || e.FetchedAt.After(latest)) {
			latest, found = e.FetchedAt, true
		}
	}
	return latest, found
}

func (s *Store) filter(now time.Time, maxAge time.Duration, stale bool) []Entry {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []Entry
	for _, e := range s.entries {
		if e.Stale(now, maxAge) == stale {
			e.Market = cloneMarket(e.Market)
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Market.Book != out[j].Market.Book {
			return out[i].Market.Book < out[j].Market.Book
		}
		return out[i].Market.ID < out[j].Market.ID
	})
	return out
}

func samePrices(a, b odds.Market) bool {
	if len(a.Outcomes) != len(b.Outcomes) {
		return false
	}
	for i := range a.Outcomes {
		if a.Outcomes[i] != b.Outcomes[i] {
			return false
		}
	}
	return true
}

func cloneMarket(m odds.Market) odds.Market {
	m.Outcomes = append([]odds.Outcome(nil), m.Outcomes...)
	return m
}
