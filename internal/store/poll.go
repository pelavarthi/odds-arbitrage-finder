package store

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
)

// Poller fetches every provider on an interval and folds the feeds
// into a Store. Books are fetched concurrently so one slow book does
// not delay the others' prices.
type Poller struct {
	store     *Store
	providers []provider.Provider
	interval  time.Duration
}

// NewPoller builds a Poller. Duplicate book names are rejected: two
// providers claiming to be the same book would fight over its entries.
func NewPoller(s *Store, interval time.Duration, providers ...provider.Provider) (*Poller, error) {
	if s == nil {
		return nil, fmt.Errorf("store is required")
	}
	if interval <= 0 {
		return nil, fmt.Errorf("poll interval must be positive, got %v", interval)
	}
	if len(providers) == 0 {
		return nil, fmt.Errorf("at least one provider is required")
	}
	seen := make(map[string]bool, len(providers))
	for _, p := range providers {
		if p == nil || p.Name() == "" {
			return nil, fmt.Errorf("provider name is required")
		}
		if seen[p.Name()] {
			return nil, fmt.Errorf("duplicate provider %q", p.Name())
		}
		seen[p.Name()] = true
	}
	return &Poller{store: s, providers: providers, interval: interval}, nil
}

// Result is what one poll did, per book. A book that failed to fetch
// lands in Errors and keeps its previous prices in the store, aging
// until they go stale; the other books still update.
type Result struct {
	// Changed counts new or repriced markets per book.
	Changed map[string]int
	Errors  map[string]error
}

// OK reports whether every book fetched cleanly.
func (r Result) OK() bool { return len(r.Errors) == 0 }

// PollOnce fetches every book once, concurrently, and updates the store.
func (p *Poller) PollOnce(ctx context.Context) Result {
	result := Result{
		Changed: make(map[string]int),
		Errors:  make(map[string]error),
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, prov := range p.providers {
		wg.Add(1)
		go func(prov provider.Provider) {
			defer wg.Done()
			feed, err := prov.Fetch(ctx)
			changed := 0
			if err == nil {
				changed, err = p.store.Update(feed)
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				result.Errors[prov.Name()] = err
			} else {
				result.Changed[prov.Name()] = changed
			}
		}(prov)
	}
	wg.Wait()
	return result
}

// Run polls immediately, then every interval, until ctx is cancelled.
// onPoll, if set, sees each result; it runs on Run's goroutine, so it
// should be quick. Run returns ctx.Err() when it stops.
func (p *Poller) Run(ctx context.Context, onPoll func(Result)) error {
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()
	for {
		result := p.PollOnce(ctx)
		if onPoll != nil {
			onPoll(result)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
