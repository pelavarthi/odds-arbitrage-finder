// Package provider is where odds come from.
//
// Every sportsbook is a Provider: something with a name that can hand back
// its current markets. The rest of the system only ever sees odds.Market
// values, so a real book's API, a recorded feed, and the fake provider used
// in tests are interchangeable. Nothing here needs an API key; a real
// provider plugs into the same interface later and only has to translate
// its book's wire format into markets, the way ParseFeed does for JSON.
package provider

import (
	"context"
	"fmt"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// Feed is one fetch from one book: its markets as of FetchedAt. The
// timestamp matters because a price is only useful while it is fresh;
// later chunks use it to spot stale odds.
type Feed struct {
	Book      string
	FetchedAt time.Time
	Markets   []odds.Market
}

// Provider is one source of odds. Fetch returns the book's current
// markets, or an error if the book could not be read. Implementations
// must honor ctx cancellation.
type Provider interface {
	Name() string
	Fetch(ctx context.Context) (Feed, error)
}

// Fake is a Provider that replays canned snapshots, one per Fetch. After
// the last snapshot it keeps returning that one, the way a book whose
// prices stopped moving would. It stands in for a real book in tests and
// demos, and the moving snapshots let polling code be exercised without
// a network.
type Fake struct {
	name      string
	snapshots [][]odds.Market
	next      int
	calls     int
}

// NewFake builds a Fake from one or more snapshots. Every market is
// validated and stamped with the fake's name as its book, so a snapshot
// cannot quietly belong to a different book than the provider claims.
func NewFake(name string, snapshots ...[]odds.Market) (*Fake, error) {
	if name == "" {
		return nil, fmt.Errorf("provider name is required")
	}
	if len(snapshots) == 0 {
		return nil, fmt.Errorf("fake provider %q needs at least one snapshot", name)
	}
	copied := make([][]odds.Market, len(snapshots))
	for i, snapshot := range snapshots {
		if len(snapshot) == 0 {
			return nil, fmt.Errorf("fake provider %q snapshot %d has no markets", name, i)
		}
		copied[i] = cloneMarkets(snapshot)
		for j := range copied[i] {
			copied[i][j].Book = name
			if err := copied[i][j].Validate(); err != nil {
				return nil, fmt.Errorf("fake provider %q snapshot %d: %w", name, i, err)
			}
		}
	}
	return &Fake{name: name, snapshots: copied}, nil
}

func (f *Fake) Name() string { return f.name }

// Fetch returns the next snapshot, sticking on the last one once the
// canned prices run out. The markets are a fresh copy each time, so a
// caller mutating them cannot corrupt the next fetch.
func (f *Fake) Fetch(ctx context.Context) (Feed, error) {
	if err := ctx.Err(); err != nil {
		return Feed{}, err
	}
	snapshot := f.snapshots[f.next]
	if f.next < len(f.snapshots)-1 {
		f.next++
	}
	f.calls++
	return Feed{
		Book:      f.name,
		FetchedAt: time.Now(),
		Markets:   cloneMarkets(snapshot),
	}, nil
}

// Calls is how many fetches have succeeded. Tests use it to check that
// polling actually asked the book, not just that it returned something.
func (f *Fake) Calls() int { return f.calls }

func cloneMarkets(markets []odds.Market) []odds.Market {
	out := make([]odds.Market, len(markets))
	for i, m := range markets {
		out[i] = m
		out[i].Outcomes = append([]odds.Outcome(nil), m.Outcomes...)
	}
	return out
}
