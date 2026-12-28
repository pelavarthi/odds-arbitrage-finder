package httpprovider

import (
	"context"
	"fmt"
	"net/url"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

// Provider adapts a Client to provider.Provider for feeds that
// already publish the JSON feed shape provider.ParseFeed reads.
// Feeds with their own wire format (The Odds API, Kalshi) get their
// own mapping on top of Client in later chunks; this is the plain
// case and the proof the core works end to end.
type Provider struct {
	client *Client
	path   string
	query  url.Values
}

// NewProvider builds a Provider fetching path on the client's base
// URL. The query values are copied, so later mutation by the caller
// cannot change what gets polled.
func NewProvider(client *Client, path string, query url.Values) (*Provider, error) {
	if client == nil {
		return nil, fmt.Errorf("client is required")
	}
	q := url.Values{}
	for k, vs := range query {
		q[k] = append([]string(nil), vs...)
	}
	return &Provider{client: client, path: path, query: q}, nil
}

func (p *Provider) Name() string { return p.client.Name() }

// Fetch pulls the feed and decodes it into markets. A body that
// does not parse, or that claims to be a different book than this
// provider, is permanent: the endpoint is serving the wrong thing
// and retrying will serve it again.
func (p *Provider) Fetch(ctx context.Context) (provider.Feed, error) {
	resp, err := p.client.Get(ctx, p.path, p.query)
	if err != nil {
		return provider.Feed{}, err
	}
	markets, err := provider.ParseFeed(resp.Body)
	if err != nil {
		return provider.Feed{}, resilience.Permanent(fmt.Errorf("provider %q: %w", p.Name(), err))
	}
	if markets[0].Book != p.Name() {
		return provider.Feed{}, resilience.Permanent(fmt.Errorf(
			"provider %q: feed says book %q", p.Name(), markets[0].Book))
	}
	return provider.Feed{
		Book:      p.Name(),
		FetchedAt: p.client.now(),
		Markets:   markets,
	}, nil
}
