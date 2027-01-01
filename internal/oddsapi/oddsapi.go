// Package oddsapi maps The Odds API's wire format into the markets
// the rest of the system already understands.
//
// The API is an aggregator: one response carries every bookmaker's
// price for an event. The store, though, takes one feed per book, so
// Odds returns one provider.Feed per bookmaker key, all stamped with
// the same fetch time. Every book's version of an event shares one
// market id ("<event id>:h2h"), which is what lets compare line the
// books up against each other and spot a best-price table whose
// implied probabilities sum below 1.
//
// Prices are normalized at this border, like everywhere else: ask
// the API for American odds (the default, since US books quote them
// and the conversion is exact) or decimal, and either way markets
// come out holding decimal odds. Outcome order is normalized too —
// home, away, then any extra outcome such as soccer's Draw — so two
// books listing outcomes in different orders still produce the same
// market shape.
//
// A response that does not fit the model (a missing team, a price in
// the wrong format, a duplicated book) is a permanent error: the
// feed's shape changed and retrying the same poll will not change it
// back. An empty response is not an error; an off-season sport
// simply has no games.
package oddsapi

import (
	"context"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/quota"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

const (
	// DefaultBaseURL is The Odds API's v4 root.
	DefaultBaseURL = "https://api.the-odds-api.com"
	// DefaultAPIKeyEnv names the environment variable NewFromEnv
	// reads the key from when the caller does not name one.
	DefaultAPIKeyEnv = "ODDS_API_KEY"
)

// OddsFormat is how the API should quote prices. It only changes
// what crosses the wire; markets always hold decimal odds.
type OddsFormat string

const (
	American OddsFormat = "american"
	Decimal  OddsFormat = "decimal"
)

// Config tunes which prices Odds asks for.
type Config struct {
	// Regions are the bookmaker regions to include, e.g. "us".
	// Empty means just "us". Each region multiplies the API credit
	// cost of a call, so this stays short on purpose.
	Regions []string
	// Format is the wire price format. Empty means American.
	Format OddsFormat
}

// Sport is one entry from the API's sports list: a league whose odds
// can be fetched by Key, e.g. "basketball_nba".
type Sport struct {
	Key          string
	Group        string
	Title        string
	Description  string
	Active       bool
	HasOutrights bool
}

// Client is The Odds API on top of the shared HTTP core, which
// carries the key, timeout, and error sorting.
type Client struct {
	http    *httpprovider.Client
	regions string
	format  OddsFormat
	now     func() time.Time

	// usage is the last credit accounting the API reported in its
	// response headers, kept for the quota budget. Guarded because
	// the poller writes it while the report printer reads it.
	mu       sync.Mutex
	usage    quota.Usage
	hasUsage bool
}

// New builds a Client over an httpprovider client the caller
// configured (tests point it at a fixture server). The API key, if
// any, lives in that client, never here.
func New(httpClient *httpprovider.Client, cfg Config) (*Client, error) {
	if httpClient == nil {
		return nil, fmt.Errorf("http client is required")
	}
	regions := cfg.Regions
	if len(regions) == 0 {
		regions = []string{"us"}
	}
	for _, r := range regions {
		if r == "" || strings.ContainsAny(r, ", /") {
			return nil, fmt.Errorf("invalid region %q", r)
		}
	}
	format := cfg.Format
	if format == "" {
		format = American
	}
	if format != American && format != Decimal {
		return nil, fmt.Errorf("invalid odds format %q", cfg.Format)
	}
	return &Client{
		http:    httpClient,
		regions: strings.Join(regions, ","),
		format:  format,
		now:     time.Now,
	}, nil
}

// NewFromEnv is the production constructor: the key comes from the
// named environment variable (DefaultAPIKeyEnv when empty) and
// travels as the apiKey query parameter the API expects. A missing
// key fails here, at startup, not as a 401 on every poll.
func NewFromEnv(apiKeyEnv string, cfg Config) (*Client, error) {
	if apiKeyEnv == "" {
		apiKeyEnv = DefaultAPIKeyEnv
	}
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name:      "the-odds-api",
		BaseURL:   DefaultBaseURL,
		APIKeyEnv: apiKeyEnv,
		Auth:      httpprovider.AuthQuery,
	})
	if err != nil {
		return nil, err
	}
	return New(httpClient, cfg)
}

func (c *Client) Name() string { return c.http.Name() }

// Usage returns the credit accounting from the most recent
// response's x-requests-* headers. ok is false until a response
// actually carries them. It is recorded on error responses too: a
// 429's headers are exactly when the budget most needs the truth.
func (c *Client) Usage() (quota.Usage, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.usage, c.hasUsage
}

// recordUsage lifts the credit headers off a response. A response
// without a parseable remaining count leaves the last known usage
// in place rather than overwriting truth with a guess.
func (c *Client) recordUsage(resp httpprovider.Response) {
	remaining, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-Requests-Remaining")))
	if err != nil {
		return
	}
	used, _ := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-Requests-Used")))
	last, _ := strconv.Atoi(strings.TrimSpace(resp.Header.Get("X-Requests-Last")))
	c.mu.Lock()
	defer c.mu.Unlock()
	c.usage = quota.Usage{Remaining: remaining, Used: used, LastCost: last, At: c.now()}
	c.hasUsage = true
}

// Sports lists the leagues currently in season. The list changes
// rarely, so callers should cache it rather than spend a call (and
// the credits) on every poll.
func (c *Client) Sports(ctx context.Context) ([]Sport, error) {
	var wire []sportJSON
	resp, err := c.http.GetJSON(ctx, "/v4/sports/", nil, &wire)
	c.recordUsage(resp)
	if err != nil {
		return nil, err
	}
	sports := make([]Sport, 0, len(wire))
	seen := make(map[string]bool, len(wire))
	for _, s := range wire {
		if s.Key == "" || s.Title == "" {
			return nil, resilience.Permanent(fmt.Errorf(
				"provider %q: sport with empty key or title: %+v", c.Name(), s))
		}
		if seen[s.Key] {
			return nil, resilience.Permanent(fmt.Errorf(
				"provider %q: duplicate sport key %q", c.Name(), s.Key))
		}
		seen[s.Key] = true
		sports = append(sports, Sport(s))
	}
	return sports, nil
}

// Odds fetches head-to-head (moneyline) prices for one sport and
// returns one feed per bookmaker, sorted by book key. Events with
// no bookmakers and books quoting no h2h market are skipped — no
// price is not a bad price — but an h2h market that is present and
// malformed fails the whole fetch, because a silently incomplete
// outcome set would poison the arbitrage math downstream.
func (c *Client) Odds(ctx context.Context, sport string) ([]provider.Feed, error) {
	if sport == "" || strings.ContainsAny(sport, "/ ?") {
		return nil, resilience.Permanent(fmt.Errorf("invalid sport key %q", sport))
	}
	query := url.Values{
		"regions":    {c.regions},
		"markets":    {"h2h"},
		"oddsFormat": {string(c.format)},
	}
	var wire []eventJSON
	path := "/v4/sports/" + sport + "/odds/"
	resp, err := c.http.GetJSON(ctx, path, query, &wire)
	c.recordUsage(resp)
	if err != nil {
		return nil, err
	}
	feeds, err := mapEvents(wire, sport, c.format, c.now())
	if err != nil {
		return nil, resilience.Permanent(fmt.Errorf("provider %q: %w", c.Name(), err))
	}
	return feeds, nil
}

// The wire shapes, trimmed to what the mapping reads. last_update
// becomes the market's UpdatedAt: it is when the book priced the
// market, which can lag the fetch by minutes on a quiet game.
type sportJSON struct {
	Key          string `json:"key"`
	Group        string `json:"group"`
	Title        string `json:"title"`
	Description  string `json:"description"`
	Active       bool   `json:"active"`
	HasOutrights bool   `json:"has_outrights"`
}

type eventJSON struct {
	ID           string          `json:"id"`
	SportKey     string          `json:"sport_key"`
	SportTitle   string          `json:"sport_title"`
	CommenceTime time.Time       `json:"commence_time"`
	HomeTeam     string          `json:"home_team"`
	AwayTeam     string          `json:"away_team"`
	Bookmakers   []bookmakerJSON `json:"bookmakers"`
}

type bookmakerJSON struct {
	Key        string       `json:"key"`
	Title      string       `json:"title"`
	LastUpdate time.Time    `json:"last_update"`
	Markets    []marketJSON `json:"markets"`
}

type marketJSON struct {
	Key        string        `json:"key"`
	LastUpdate time.Time     `json:"last_update"`
	Outcomes   []outcomeJSON `json:"outcomes"`
}

type outcomeJSON struct {
	Name  string  `json:"name"`
	Price float64 `json:"price"`
	// Point is the line for spreads and totals; h2h has none. It is
	// decoded so those markets can land later without a wire change.
	Point *float64 `json:"point"`
}

// mapEvents groups every bookmaker's h2h market by book. It is pure
// — no network, no clock beyond the fetch stamp — so the mapping
// rules are testable against recorded fixtures alone.
func mapEvents(events []eventJSON, sport string, format OddsFormat, fetchedAt time.Time) ([]provider.Feed, error) {
	byBook := make(map[string][]odds.Market)
	seenEvents := make(map[string]bool, len(events))
	for _, ev := range events {
		if ev.ID == "" || ev.HomeTeam == "" || ev.AwayTeam == "" || ev.CommenceTime.IsZero() {
			return nil, fmt.Errorf("event missing id, teams, or commence time: %+v", ev)
		}
		if seenEvents[ev.ID] {
			return nil, fmt.Errorf("duplicate event id %q", ev.ID)
		}
		seenEvents[ev.ID] = true
		if ev.SportKey != "" && ev.SportKey != sport {
			return nil, fmt.Errorf("event %q is sport %q, not %q", ev.ID, ev.SportKey, sport)
		}
		seenBooks := make(map[string]bool, len(ev.Bookmakers))
		for _, book := range ev.Bookmakers {
			if book.Key == "" {
				return nil, fmt.Errorf("event %q: bookmaker with empty key", ev.ID)
			}
			if seenBooks[book.Key] {
				return nil, fmt.Errorf("event %q: duplicate bookmaker %q", ev.ID, book.Key)
			}
			seenBooks[book.Key] = true
			market, ok, err := book.h2hMarket(ev, format)
			if err != nil {
				return nil, err
			}
			if ok {
				byBook[book.Key] = append(byBook[book.Key], market)
			}
		}
	}
	books := make([]string, 0, len(byBook))
	for book := range byBook {
		books = append(books, book)
	}
	sort.Strings(books)
	feeds := make([]provider.Feed, 0, len(books))
	for _, book := range books {
		feeds = append(feeds, provider.Feed{
			Book:      book,
			FetchedAt: fetchedAt,
			Markets:   byBook[book],
		})
	}
	return feeds, nil
}

// h2hMarket converts one book's h2h market for an event. ok is
// false when the book quotes no h2h market for the event at all.
func (b bookmakerJSON) h2hMarket(ev eventJSON, format OddsFormat) (odds.Market, bool, error) {
	var found *marketJSON
	for i := range b.Markets {
		if b.Markets[i].Key != "h2h" {
			continue // spreads/totals land in a later chunk
		}
		if found != nil {
			return odds.Market{}, false, fmt.Errorf(
				"event %q book %q: duplicate h2h market", ev.ID, b.Key)
		}
		found = &b.Markets[i]
	}
	if found == nil {
		return odds.Market{}, false, nil
	}
	prices := make(map[string]odds.Decimal, len(found.Outcomes))
	for _, o := range found.Outcomes {
		if o.Name == "" {
			return odds.Market{}, false, fmt.Errorf(
				"event %q book %q: outcome with empty name", ev.ID, b.Key)
		}
		if _, dup := prices[o.Name]; dup {
			return odds.Market{}, false, fmt.Errorf(
				"event %q book %q: duplicate outcome %q", ev.ID, b.Key, o.Name)
		}
		price, err := convertPrice(o.Price, format)
		if err != nil {
			return odds.Market{}, false, fmt.Errorf(
				"event %q book %q outcome %q: %w", ev.ID, b.Key, o.Name, err)
		}
		prices[o.Name] = price
	}
	// Home and away must both be priced. Anything else the book
	// lists (soccer's Draw) is a real third outcome and stays.
	for _, team := range []string{ev.HomeTeam, ev.AwayTeam} {
		if _, ok := prices[team]; !ok {
			return odds.Market{}, false, fmt.Errorf(
				"event %q book %q: h2h market missing %q", ev.ID, b.Key, team)
		}
	}
	updatedAt := found.LastUpdate
	if updatedAt.IsZero() {
		updatedAt = b.LastUpdate
	}
	market := odds.Market{
		ID:        ev.ID + ":h2h",
		Book:      b.Key,
		Event:     ev.AwayTeam + " @ " + ev.HomeTeam,
		UpdatedAt: updatedAt,
		Outcomes: []odds.Outcome{
			{Name: ev.HomeTeam, Odds: prices[ev.HomeTeam]},
			{Name: ev.AwayTeam, Odds: prices[ev.AwayTeam]},
		},
	}
	for _, o := range found.Outcomes {
		if o.Name != ev.HomeTeam && o.Name != ev.AwayTeam {
			market.Outcomes = append(market.Outcomes,
				odds.Outcome{Name: o.Name, Odds: prices[o.Name]})
		}
	}
	if err := market.Validate(); err != nil {
		return odds.Market{}, false, fmt.Errorf("event %q book %q: %w", ev.ID, b.Key, err)
	}
	return market, true, nil
}

// convertPrice normalizes one wire price to decimal odds. An
// American price that is not a whole number means the response is
// not in the format that was asked for, which is exactly the kind
// of silent mismatch that turns into nonsense arbitrage math.
func convertPrice(price float64, format OddsFormat) (odds.Decimal, error) {
	switch format {
	case American:
		if price != math.Trunc(price) {
			return 0, fmt.Errorf("american price %v is not a whole number", price)
		}
		return odds.FromAmerican(int(price))
	case Decimal:
		return odds.NewDecimal(price)
	default:
		return 0, fmt.Errorf("invalid odds format %q", format)
	}
}
