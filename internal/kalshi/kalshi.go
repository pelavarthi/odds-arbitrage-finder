// Package kalshi maps Kalshi's public market data into the markets
// the rest of the system already understands.
//
// Kalshi is not a sportsbook quoting odds; it is an exchange where a
// yes/no contract pays $1 if it resolves your way. The price is the
// probability: a yes contract offered at 89 cents breaks even at an
// 89% win rate, which is decimal odds of 1/0.89. That conversion
// happens here, at the border, and nowhere else.
//
// Two details matter. First, the price used is the ask — what a
// buyer actually pays — not the bid or the last trade. Arbitrage
// math on prices nobody will sell at finds profit that does not
// exist. Second, the current API quotes fixed-point dollar strings
// ("0.8900", sometimes sub-cent) in *_dollars fields; the older
// integer-cent fields (yes_ask: 89) are still accepted as a
// fallback so recorded fixtures from either era parse the same.
//
// Public reads need no key, so the client is AuthNone on Kalshi's
// read host. A market with no offer on either side is skipped — no
// price is not a bad price — but a malformed price fails the whole
// fetch permanently, because silently dropping one side of a market
// would poison the arbitrage math downstream.
package kalshi

import (
	"context"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

const (
	// DefaultBaseURL is Kalshi's read-only host. GETs on the
	// trading host are being deprecated; new read code belongs here.
	DefaultBaseURL = "https://external-api-read.kalshi.com/trade-api/v2"
	// Book is the name this provider's markets carry in the store.
	Book = "kalshi"
)

// Config tunes the markets fetch.
type Config struct {
	// PageLimit is markets per page. Zero means 1000, the API max,
	// so a series usually lands in one request.
	PageLimit int
}

// Series is one recurring question family, e.g. KXFEDDECISION.
type Series struct {
	Ticker   string
	Title    string
	Category string
}

// Client is Kalshi's public API on top of the shared HTTP core,
// which carries the timeout and error sorting. No key: public
// market data is unauthenticated.
type Client struct {
	http  *httpprovider.Client
	limit int
	now   func() time.Time
}

// New builds a Client over an httpprovider client the caller
// configured (tests point it at a fixture server).
func New(httpClient *httpprovider.Client, cfg Config) (*Client, error) {
	if httpClient == nil {
		return nil, fmt.Errorf("http client is required")
	}
	limit := cfg.PageLimit
	if limit == 0 {
		limit = 1000
	}
	if limit < 1 || limit > 1000 {
		return nil, fmt.Errorf("page limit must be 1-1000, got %d", cfg.PageLimit)
	}
	return &Client{http: httpClient, limit: limit, now: time.Now}, nil
}

// NewPublic is the production constructor: the read host, no auth.
func NewPublic(cfg Config) (*Client, error) {
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name:    Book,
		BaseURL: DefaultBaseURL,
		Auth:    httpprovider.AuthNone,
	})
	if err != nil {
		return nil, err
	}
	return New(httpClient, cfg)
}

func (c *Client) Name() string { return c.http.Name() }

// Series fetches one series' metadata. It doubles as a check that a
// series ticker is real before polling it: a mistyped ticker 404s
// here instead of returning empty market pages forever.
func (c *Client) Series(ctx context.Context, ticker string) (Series, error) {
	if err := validTicker(ticker); err != nil {
		return Series{}, resilience.Permanent(err)
	}
	var wire struct {
		Series seriesJSON `json:"series"`
	}
	if _, err := c.http.GetJSON(ctx, "/series/"+ticker, nil, &wire); err != nil {
		return Series{}, err
	}
	if wire.Series.Ticker != ticker {
		return Series{}, resilience.Permanent(fmt.Errorf(
			"provider %q: series %q came back as %q", c.Name(), ticker, wire.Series.Ticker))
	}
	return Series(wire.Series), nil
}

// Markets fetches every open market in one series, following the
// cursor until it runs out, and returns them as two-way markets
// sorted by ticker. Inactive markets and markets with no offer on
// a side are skipped.
func (c *Client) Markets(ctx context.Context, series string) ([]odds.Market, error) {
	if err := validTicker(series); err != nil {
		return nil, resilience.Permanent(err)
	}
	var markets []odds.Market
	seen := make(map[string]bool)
	seenCursors := make(map[string]bool)
	cursor := ""
	for {
		query := url.Values{
			"series_ticker": {series},
			"status":        {"open"},
			"limit":         {strconv.Itoa(c.limit)},
		}
		if cursor != "" {
			query.Set("cursor", cursor)
		}
		var wire marketsJSON
		if _, err := c.http.GetJSON(ctx, "/markets", query, &wire); err != nil {
			return nil, err
		}
		for _, m := range wire.Markets {
			market, ok, err := m.toMarket()
			if err != nil {
				return nil, resilience.Permanent(fmt.Errorf("provider %q: %w", c.Name(), err))
			}
			if !ok {
				continue
			}
			if seen[market.ID] {
				return nil, resilience.Permanent(fmt.Errorf(
					"provider %q: duplicate market %q", c.Name(), market.ID))
			}
			seen[market.ID] = true
			markets = append(markets, market)
		}
		if wire.Cursor == "" {
			break
		}
		// Kalshi serves page one again on a damaged cursor, so a
		// repeated cursor would loop forever. Treat it as the
		// broken response it is.
		if seenCursors[wire.Cursor] {
			return nil, resilience.Permanent(fmt.Errorf(
				"provider %q: cursor repeated while paging series %q", c.Name(), series))
		}
		seenCursors[wire.Cursor] = true
		cursor = wire.Cursor
	}
	sort.Slice(markets, func(i, j int) bool { return markets[i].ID < markets[j].ID })
	return markets, nil
}

// Provider adapts a Client to provider.Provider for a fixed set of
// series, so Kalshi polls through the same Guarded resilience layer
// as every sportsbook. Fetch merges the series into one feed.
type Provider struct {
	client *Client
	series []string
}

func NewProvider(client *Client, series ...string) (*Provider, error) {
	if client == nil {
		return nil, fmt.Errorf("client is required")
	}
	if len(series) == 0 {
		return nil, fmt.Errorf("kalshi provider needs at least one series")
	}
	seen := make(map[string]bool, len(series))
	for _, s := range series {
		if err := validTicker(s); err != nil {
			return nil, err
		}
		if seen[s] {
			return nil, fmt.Errorf("duplicate series %q", s)
		}
		seen[s] = true
	}
	return &Provider{client: client, series: append([]string(nil), series...)}, nil
}

func (p *Provider) Name() string { return Book }

// Fetch pulls every configured series. One series failing fails the
// fetch: a partial feed would leave stale prices for the missing
// series looking fresh in the store.
func (p *Provider) Fetch(ctx context.Context) (provider.Feed, error) {
	var markets []odds.Market
	for _, series := range p.series {
		got, err := p.client.Markets(ctx, series)
		if err != nil {
			return provider.Feed{}, err
		}
		markets = append(markets, got...)
	}
	sort.Slice(markets, func(i, j int) bool { return markets[i].ID < markets[j].ID })
	return provider.Feed{
		Book:      Book,
		FetchedAt: p.client.now(),
		Markets:   markets,
	}, nil
}

var _ provider.Provider = (*Provider)(nil)

// validTicker keeps a ticker safe to splice into a path or query:
// Kalshi tickers are uppercase letters, digits, and hyphens.
func validTicker(ticker string) error {
	if ticker == "" {
		return fmt.Errorf("ticker is required")
	}
	for _, r := range ticker {
		if (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' {
			return fmt.Errorf("invalid ticker %q", ticker)
		}
	}
	return nil
}

// The wire shapes, trimmed to what the mapping reads. Prices arrive
// as fixed-point dollar strings; the integer-cent fields are the
// pre-2026 shape, kept as a fallback. Pointers on the cent fields
// tell "absent" apart from a quoted zero.
type seriesJSON struct {
	Ticker   string `json:"ticker"`
	Title    string `json:"title"`
	Category string `json:"category"`
}

type marketsJSON struct {
	Markets []marketJSON `json:"markets"`
	Cursor  string       `json:"cursor"`
}

type marketJSON struct {
	Ticker      string    `json:"ticker"`
	EventTicker string    `json:"event_ticker"`
	Title       string    `json:"title"`
	YesSubTitle string    `json:"yes_sub_title"`
	NoSubTitle  string    `json:"no_sub_title"`
	Status      string    `json:"status"`
	CloseTime   time.Time `json:"close_time"`

	YesBidDollars string `json:"yes_bid_dollars"`
	YesAskDollars string `json:"yes_ask_dollars"`
	NoBidDollars  string `json:"no_bid_dollars"`
	NoAskDollars  string `json:"no_ask_dollars"`

	YesBid *int `json:"yes_bid"`
	YesAsk *int `json:"yes_ask"`
	NoBid  *int `json:"no_bid"`
	NoAsk  *int `json:"no_ask"`
}

// toMarket converts one contract into a two-way market. ok is false
// for markets that are not active or have no offer on a side: they
// exist, but there is no price a buyer could take.
func (m marketJSON) toMarket() (odds.Market, bool, error) {
	if m.Ticker == "" {
		return odds.Market{}, false, fmt.Errorf("market with empty ticker")
	}
	if m.Status == "" {
		return odds.Market{}, false, fmt.Errorf("market %q: empty status", m.Ticker)
	}
	if m.Status != "active" {
		return odds.Market{}, false, nil
	}
	yesAsk, err := m.ask(m.YesAskDollars, m.YesAsk, m.NoBidDollars, m.NoBid)
	if err != nil {
		return odds.Market{}, false, fmt.Errorf("market %q yes side: %w", m.Ticker, err)
	}
	noAsk, err := m.ask(m.NoAskDollars, m.NoAsk, m.YesBidDollars, m.YesBid)
	if err != nil {
		return odds.Market{}, false, fmt.Errorf("market %q no side: %w", m.Ticker, err)
	}
	if yesAsk == 0 || noAsk == 0 {
		return odds.Market{}, false, nil
	}
	yesName, noName := m.YesSubTitle, m.NoSubTitle
	if yesName == "" || noName == "" || yesName == noName {
		yesName, noName = "Yes", "No"
	}
	event := m.Title
	if event == "" {
		event = m.Ticker
	}
	market := odds.Market{
		ID:    m.Ticker,
		Book:  Book,
		Event: event,
		Outcomes: []odds.Outcome{
			{Name: yesName, Odds: odds.Decimal(1 / yesAsk)},
			{Name: noName, Odds: odds.Decimal(1 / noAsk)},
		},
	}
	if err := market.Validate(); err != nil {
		return odds.Market{}, false, fmt.Errorf("market %q: %w", m.Ticker, err)
	}
	return market, true, nil
}

// ask resolves the price a buyer pays for one side, as a fraction
// of the $1 payout. The ask field is authoritative; when it is
// absent or zero (no offer posted), the other side's best bid
// implies it — a no bid at 11 cents is a yes offer at 89 — so that
// is the fallback. Zero means no offer exists at all.
func (m marketJSON) ask(askDollars string, askCents *int, otherBidDollars string, otherBidCents *int) (float64, error) {
	ask, err := price(askDollars, askCents)
	if err != nil {
		return 0, err
	}
	if ask > 0 {
		return ask, nil
	}
	bid, err := price(otherBidDollars, otherBidCents)
	if err != nil {
		return 0, err
	}
	if bid > 0 && bid < 1 {
		return 1 - bid, nil
	}
	return 0, nil
}

// price reads one wire price as a fraction of $1, preferring the
// dollar string. An ask of exactly $1 is no offer worth taking —
// it returns the stake at best — so it reads as zero, the same as
// an absent price. Anything outside [0, 1] is malformed.
func price(dollars string, cents *int) (float64, error) {
	if dollars != "" {
		v, err := strconv.ParseFloat(strings.TrimSpace(dollars), 64)
		if err != nil {
			return 0, fmt.Errorf("unparseable price %q", dollars)
		}
		if v < 0 || v > 1 {
			return 0, fmt.Errorf("price %q outside 0-1 dollars", dollars)
		}
		if v == 1 {
			return 0, nil
		}
		return v, nil
	}
	if cents != nil {
		if *cents < 0 || *cents > 100 {
			return 0, fmt.Errorf("price %d outside 0-100 cents", *cents)
		}
		if *cents == 100 {
			return 0, nil
		}
		return float64(*cents) / 100, nil
	}
	return 0, nil
}
