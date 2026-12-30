package live

import (
	"context"
	"fmt"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/oddsapi"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
)

// OddsAPISource polls The Odds API for a fixed set of sports. Each
// sport is one API call returning a feed per bookmaker, so the
// sports list is the credit knob: every sport added costs a call
// per poll. Sports are fetched in order and a failure partway
// returns the feeds already gathered with the error, so one bad
// league does not waste the calls that succeeded. Wrap the result
// in Guarded for the circuit breaker; MaxAttempts 1 there, since a
// retry would re-spend credits on every sport.
func OddsAPISource(client *oddsapi.Client, sports ...string) (Source, error) {
	if client == nil {
		return nil, fmt.Errorf("odds api client is required")
	}
	if len(sports) == 0 {
		return nil, fmt.Errorf("odds api source needs at least one sport")
	}
	seen := make(map[string]bool, len(sports))
	for _, sport := range sports {
		if sport == "" {
			return nil, fmt.Errorf("sport key is required")
		}
		if seen[sport] {
			return nil, fmt.Errorf("duplicate sport %q", sport)
		}
		seen[sport] = true
	}
	sports = append([]string(nil), sports...)
	return sourceFunc{
		name: client.Name(),
		fetch: func(ctx context.Context) ([]provider.Feed, error) {
			var feeds []provider.Feed
			for _, sport := range sports {
				got, err := client.Odds(ctx, sport)
				if err != nil {
					return feeds, fmt.Errorf("sport %q: %w", sport, err)
				}
				feeds = append(feeds, got...)
			}
			return feeds, nil
		},
	}, nil
}
