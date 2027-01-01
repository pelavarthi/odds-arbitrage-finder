package oddsapi

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

const testKey = "test-key-do-not-leak"

// fixtureServer serves one recorded response body and remembers the
// last request, so tests can check the path and query actually sent.
func fixtureServer(t *testing.T, body []byte) (*httptest.Server, *http.Request) {
	t.Helper()
	last := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*last = *r
		w.Header().Set("Content-Type", "application/json")
		w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return srv, last
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func newClient(t *testing.T, baseURL string, cfg Config) *Client {
	t.Helper()
	t.Setenv("TEST_ODDS_API_KEY", testKey)
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name: "the-odds-api", BaseURL: baseURL,
		APIKeyEnv: "TEST_ODDS_API_KEY", Auth: httpprovider.AuthQuery,
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(httpClient, cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestSportsDecodesRecordedFixture(t *testing.T) {
	srv, last := fixtureServer(t, fixture(t, "sports.json"))
	sports, err := newClient(t, srv.URL, Config{}).Sports(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(sports) != 3 {
		t.Fatalf("sports = %+v", sports)
	}
	if sports[0].Key != "basketball_nba" || sports[0].Title != "NBA" || !sports[0].Active {
		t.Errorf("first sport = %+v", sports[0])
	}
	if sports[2].Active || !sports[2].HasOutrights {
		t.Errorf("outrights sport = %+v", sports[2])
	}
	if last.URL.Path != "/v4/sports/" {
		t.Errorf("path = %q", last.URL.Path)
	}
	if got := last.URL.Query().Get("apiKey"); got != testKey {
		t.Errorf("apiKey query param = %q, want the env key", got)
	}
}

func TestOddsMapsAmericanFixtureByBook(t *testing.T) {
	srv, last := fixtureServer(t, fixture(t, "odds_h2h_american.json"))
	feeds, err := newClient(t, srv.URL, Config{}).Odds(context.Background(), "basketball_nba")
	if err != nil {
		t.Fatal(err)
	}
	// betmgm quoted no h2h market and the second event has no
	// bookmakers, so only draftkings and fanduel produce feeds.
	if len(feeds) != 2 || feeds[0].Book != "draftkings" || feeds[1].Book != "fanduel" {
		t.Fatalf("feeds = %+v", feeds)
	}
	for _, feed := range feeds {
		if feed.FetchedAt.IsZero() || len(feed.Markets) != 1 {
			t.Fatalf("feed = %+v", feed)
		}
		m := feed.Markets[0]
		if m.ID != "evt-lal-bos:h2h" || m.Book != feed.Book {
			t.Errorf("market = %+v", m)
		}
		if m.Event != "Los Angeles Lakers @ Boston Celtics" {
			t.Errorf("event = %q", m.Event)
		}
		// Home first, away second, even though fanduel listed the
		// away team first in the fixture.
		if m.Outcomes[0].Name != "Boston Celtics" || m.Outcomes[1].Name != "Los Angeles Lakers" {
			t.Errorf("outcomes = %+v", m.Outcomes)
		}
	}
	// -110 and +105 at draftkings, normalized to decimal.
	dk := feeds[0].Markets[0].Outcomes
	if got := float64(dk[0].Odds); math.Abs(got-(1+100.0/110)) > 1e-9 {
		t.Errorf("draftkings home odds = %v, want %v", got, 1+100.0/110)
	}
	if got := float64(dk[1].Odds); math.Abs(got-2.05) > 1e-9 {
		t.Errorf("draftkings away odds = %v, want 2.05", got)
	}
	if last.URL.Path != "/v4/sports/basketball_nba/odds/" {
		t.Errorf("path = %q", last.URL.Path)
	}
	q := last.URL.Query()
	if q.Get("regions") != "us" || q.Get("markets") != "h2h" || q.Get("oddsFormat") != "american" {
		t.Errorf("query = %v", q)
	}
}

// The point of the mapping: feeds land in the store as-is and the
// best prices across books (fanduel +102 home, draftkings +105
// away) sum below 1, which is the arbitrage.
func TestOddsFeedsStoreAndCompare(t *testing.T) {
	srv, _ := fixtureServer(t, fixture(t, "odds_h2h_american.json"))
	feeds, err := newClient(t, srv.URL, Config{}).Odds(context.Background(), "basketball_nba")
	if err != nil {
		t.Fatal(err)
	}
	s := store.New()
	for _, feed := range feeds {
		if _, err := s.Update(feed); err != nil {
			t.Fatal(err)
		}
	}
	// Freshness runs on the book's last_update inside the fixture
	// (21:58Z), not on whenever this test fetched it.
	priced := time.Date(2026, 12, 28, 21, 58, 11, 0, time.UTC)
	if got := feeds[0].Markets[0].UpdatedAt; !got.Equal(priced) {
		t.Errorf("draftkings updated_at = %v, want %v", got, priced)
	}
	snap := s.Snapshot(priced.Add(time.Minute), time.Hour)
	if len(snap.Entries) != 2 {
		t.Fatalf("snapshot entries = %d", len(snap.Entries))
	}
	markets := make([]odds.Market, len(snap.Entries))
	for i, e := range snap.Entries {
		markets[i] = e.Market
	}
	table, err := compare.Compare(markets)
	if err != nil {
		t.Fatal(err)
	}
	if !table.HasArbitrage() {
		t.Errorf("best implied sum = %v, want below 1", table.BestImpliedSum)
	}
	best := table.BestQuotes()
	if best[0].Book != "fanduel" || best[1].Book != "draftkings" {
		t.Errorf("best quotes = %+v", best)
	}
}

func TestOddsMapsDecimalSoccerWithDraw(t *testing.T) {
	srv, last := fixtureServer(t, fixture(t, "odds_h2h_decimal.json"))
	c := newClient(t, srv.URL, Config{Regions: []string{"us", "uk"}, Format: Decimal})
	feeds, err := c.Odds(context.Background(), "soccer_epl")
	if err != nil {
		t.Fatal(err)
	}
	if len(feeds) != 1 || feeds[0].Book != "pinnacle" {
		t.Fatalf("feeds = %+v", feeds)
	}
	outcomes := feeds[0].Markets[0].Outcomes
	want := []struct {
		name string
		odds float64
	}{{"Arsenal", 2.1}, {"Chelsea", 3.6}, {"Draw", 3.4}}
	if len(outcomes) != len(want) {
		t.Fatalf("outcomes = %+v", outcomes)
	}
	for i, w := range want {
		if outcomes[i].Name != w.name || math.Abs(float64(outcomes[i].Odds)-w.odds) > 1e-9 {
			t.Errorf("outcome %d = %+v, want %s at %v", i, outcomes[i], w.name, w.odds)
		}
	}
	q := last.URL.Query()
	if q.Get("regions") != "us,uk" || q.Get("oddsFormat") != "decimal" {
		t.Errorf("query = %v", q)
	}
}

func TestOddsEmptyResponseIsNotAnError(t *testing.T) {
	srv, _ := fixtureServer(t, []byte("[]"))
	feeds, err := newClient(t, srv.URL, Config{}).Odds(context.Background(), "basketball_nba")
	if err != nil {
		t.Fatal(err)
	}
	if len(feeds) != 0 {
		t.Errorf("feeds = %+v", feeds)
	}
}

// A present-but-malformed h2h market fails the fetch permanently:
// retrying the same poll serves the same broken shape.
func TestOddsRejectsMalformedMarkets(t *testing.T) {
	event := func(bookmakers string) string {
		return `[{"id":"e1","sport_key":"basketball_nba","commence_time":"2026-12-29T00:30:00Z",` +
			`"home_team":"Home","away_team":"Away","bookmakers":[` + bookmakers + `]}]`
	}
	book := func(key, outcomes string) string {
		return `{"key":"` + key + `","markets":[{"key":"h2h","outcomes":[` + outcomes + `]}]}`
	}
	cases := map[string]string{
		"missing away outcome": event(book("dk", `{"name":"Home","price":-110}`)),
		"decimal price as american": event(book("dk",
			`{"name":"Home","price":1.91},{"name":"Away","price":1.91}`)),
		"duplicate bookmaker": event(book("dk",
			`{"name":"Home","price":-110},{"name":"Away","price":-110}`) + "," + book("dk",
			`{"name":"Home","price":-105},{"name":"Away","price":-105}`)),
		"duplicate outcome": event(book("dk",
			`{"name":"Home","price":-110},{"name":"Home","price":-105},{"name":"Away","price":-110}`)),
		"wrong sport": `[{"id":"e1","sport_key":"soccer_epl","commence_time":"2026-12-29T00:30:00Z",` +
			`"home_team":"Home","away_team":"Away","bookmakers":[]}]`,
		"missing home team": `[{"id":"e1","sport_key":"basketball_nba",` +
			`"commence_time":"2026-12-29T00:30:00Z","away_team":"Away","bookmakers":[]}]`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv, _ := fixtureServer(t, []byte(body))
			_, err := newClient(t, srv.URL, Config{}).Odds(context.Background(), "basketball_nba")
			if err == nil {
				t.Fatal("expected an error")
			}
			if !resilience.IsPermanent(err) {
				t.Errorf("err = %v, want permanent", err)
			}
			if strings.Contains(err.Error(), testKey) {
				t.Errorf("err leaks the key: %v", err)
			}
		})
	}
}

func TestOddsRejectsBadSportKeyBeforeRequest(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Write([]byte("[]"))
	}))
	t.Cleanup(srv.Close)
	c := newClient(t, srv.URL, Config{})
	for _, sport := range []string{"", "basketball/nba", "basketball nba"} {
		if _, err := c.Odds(context.Background(), sport); err == nil {
			t.Errorf("sport %q: expected an error", sport)
		}
	}
	if hits != 0 {
		t.Errorf("server hit %d times, want 0", hits)
	}
}

func TestNewRejectsBadConfig(t *testing.T) {
	if _, err := New(nil, Config{}); err == nil {
		t.Error("nil http client: expected an error")
	}
	srv, _ := fixtureServer(t, []byte("[]"))
	t.Setenv("TEST_ODDS_API_KEY", testKey)
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name: "the-odds-api", BaseURL: srv.URL,
		APIKeyEnv: "TEST_ODDS_API_KEY", Auth: httpprovider.AuthQuery,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, cfg := range []Config{
		{Format: "fractional"},
		{Regions: []string{"us,uk"}},
		{Regions: []string{""}},
	} {
		if _, err := New(httpClient, cfg); err == nil {
			t.Errorf("cfg %+v: expected an error", cfg)
		}
	}
}

func TestNewFromEnvNeedsKey(t *testing.T) {
	t.Setenv("TEST_ODDS_API_KEY", "")
	if _, err := NewFromEnv("TEST_ODDS_API_KEY", Config{}); err == nil {
		t.Fatal("expected an error when the key env var is empty")
	} else if !strings.Contains(err.Error(), "TEST_ODDS_API_KEY") {
		t.Errorf("err = %v, want it to name the env var", err)
	}
	t.Setenv("TEST_ODDS_API_KEY", testKey)
	c, err := NewFromEnv("TEST_ODDS_API_KEY", Config{})
	if err != nil {
		t.Fatal(err)
	}
	if c.Name() != "the-odds-api" {
		t.Errorf("name = %q", c.Name())
	}
}

func TestUsageCapturedFromCreditHeaders(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Requests-Remaining", "487")
		w.Header().Set("X-Requests-Used", "13")
		w.Header().Set("X-Requests-Last", "1")
		w.Write(fixture(t, "odds_h2h_american.json"))
	}))
	t.Cleanup(srv.Close)
	client := newClient(t, srv.URL, Config{})
	if _, ok := client.Usage(); ok {
		t.Fatal("usage reported before any response")
	}
	if _, err := client.Odds(context.Background(), "basketball_nba"); err != nil {
		t.Fatal(err)
	}
	usage, ok := client.Usage()
	if !ok || usage.Remaining != 487 || usage.Used != 13 || usage.LastCost != 1 {
		t.Errorf("usage %+v ok %v, want 487/13/1 from the headers", usage, ok)
	}
	if usage.At.IsZero() {
		t.Error("usage carries no arrival time")
	}
}

func TestUsageCapturedOnRateLimitAndKeptWithoutHeaders(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("X-Requests-Remaining", "0")
			w.Header().Set("X-Requests-Used", "500")
			w.Header().Set("Retry-After", "60")
			http.Error(w, "quota exceeded", http.StatusTooManyRequests)
			return
		}
		w.Write(fixture(t, "odds_h2h_american.json")) // no credit headers
	}))
	t.Cleanup(srv.Close)
	client := newClient(t, srv.URL, Config{})
	if _, err := client.Odds(context.Background(), "basketball_nba"); err == nil {
		t.Fatal("429 swallowed")
	}
	usage, ok := client.Usage()
	if !ok || usage.Remaining != 0 {
		t.Fatalf("usage %+v ok %v, want the 429's remaining 0", usage, ok)
	}
	// A later response without the headers must not erase the truth.
	if _, err := client.Odds(context.Background(), "basketball_nba"); err != nil {
		t.Fatal(err)
	}
	if usage, _ := client.Usage(); usage.Remaining != 0 || usage.Used != 500 {
		t.Errorf("usage %+v, want the last reported values kept", usage)
	}
}
