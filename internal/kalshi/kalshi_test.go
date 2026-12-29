package kalshi

import (
	"context"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/httpprovider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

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
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name: Book, BaseURL: baseURL, Auth: httpprovider.AuthNone,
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

// fixtureServer serves the recorded series and both market pages,
// remembering every request so tests can check what was asked.
func fixtureServer(t *testing.T) (*httptest.Server, *[]*http.Request) {
	t.Helper()
	var requests []*http.Request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cp := *r
		requests = append(requests, &cp)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/series/KXFEDDECISION":
			w.Write(fixture(t, "series.json"))
		case r.URL.Path == "/markets" && r.URL.Query().Get("cursor") == "page2":
			w.Write(fixture(t, "markets_page2.json"))
		case r.URL.Path == "/markets":
			w.Write(fixture(t, "markets_page1.json"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &requests
}

func TestSeriesDecodesRecordedFixture(t *testing.T) {
	srv, requests := fixtureServer(t)
	series, err := newClient(t, srv.URL, Config{}).Series(context.Background(), "KXFEDDECISION")
	if err != nil {
		t.Fatal(err)
	}
	if series.Ticker != "KXFEDDECISION" || series.Title != "Fed meeting" || series.Category != "Economics" {
		t.Errorf("series = %+v", series)
	}
	if got := (*requests)[0].URL.Path; got != "/series/KXFEDDECISION" {
		t.Errorf("path = %q", got)
	}
	// Public reads carry no credential of any kind.
	if h := (*requests)[0].Header.Get("Authorization"); h != "" {
		t.Errorf("Authorization header = %q, want none", h)
	}
}

// The ask is the price: yes at 89 cents is decimal 1/0.89, no at
// 12 cents is 1/0.12, and the two implied probabilities sum to the
// spread over 1 — the exchange's version of vig. The no-offer and
// settled markets on page one are skipped, the legacy integer-cent
// market on page two still parses, and the cursor is followed.
func TestMarketsMapsAskPricesAcrossPages(t *testing.T) {
	srv, requests := fixtureServer(t)
	markets, err := newClient(t, srv.URL, Config{}).Markets(context.Background(), "KXFEDDECISION")
	if err != nil {
		t.Fatal(err)
	}
	if len(markets) != 2 {
		t.Fatalf("markets = %+v", markets)
	}
	hike := markets[0]
	if hike.ID != "KXFEDDECISION-27JAN-H25" || hike.Book != Book {
		t.Errorf("market = %+v", hike)
	}
	if hike.Outcomes[0].Name != "Hike 25bps" || hike.Outcomes[1].Name != "Not hike 25bps" {
		t.Errorf("outcomes = %+v", hike.Outcomes)
	}
	if got := float64(hike.Outcomes[0].Odds); math.Abs(got-1/0.89) > 1e-9 {
		t.Errorf("yes odds = %v, want %v", got, 1/0.89)
	}
	if got := float64(hike.Outcomes[1].Odds); math.Abs(got-1/0.12) > 1e-9 {
		t.Errorf("no odds = %v, want %v", got, 1/0.12)
	}
	if got := hike.Overround(); math.Abs(got-1.01) > 1e-9 {
		t.Errorf("overround = %v, want 1.01 (the 1-cent spread)", got)
	}
	legacy := markets[1]
	if legacy.Outcomes[0].Name != "Yes" || legacy.Outcomes[1].Name != "No" {
		t.Errorf("legacy outcomes = %+v", legacy.Outcomes)
	}
	if got := float64(legacy.Outcomes[0].Odds); math.Abs(got-20) > 1e-9 {
		t.Errorf("legacy yes odds = %v, want 20 (5 cents)", got)
	}
	if len(*requests) != 2 {
		t.Fatalf("requests = %d, want 2 pages", len(*requests))
	}
	q := (*requests)[0].URL.Query()
	if q.Get("series_ticker") != "KXFEDDECISION" || q.Get("status") != "open" || q.Get("limit") != "1000" {
		t.Errorf("query = %v", q)
	}
	if got := (*requests)[1].URL.Query().Get("cursor"); got != "page2" {
		t.Errorf("second page cursor = %q", got)
	}
}

// A missing ask falls back to the other side's bid: a no bid at 11
// cents is a yes offer at 89. Sub-cent dollar strings parse too.
func TestMarketsDerivesAskFromOppositeBid(t *testing.T) {
	body := `{"markets":[{"ticker":"KXTEST-1","title":"Test?","status":"active",` +
		`"no_bid_dollars":"0.1150","no_ask_dollars":"0.1250","yes_bid_dollars":"0.8750"}],"cursor":""}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	markets, err := newClient(t, srv.URL, Config{}).Markets(context.Background(), "KXTEST")
	if err != nil {
		t.Fatal(err)
	}
	if len(markets) != 1 {
		t.Fatalf("markets = %+v", markets)
	}
	if got := float64(markets[0].Outcomes[0].Odds); math.Abs(got-1/0.885) > 1e-9 {
		t.Errorf("yes odds = %v, want %v (derived from the 11.5-cent no bid)", got, 1/0.885)
	}
}

// The provider is just another book to the store.
func TestProviderFeedLandsInStore(t *testing.T) {
	srv, _ := fixtureServer(t)
	p, err := NewProvider(newClient(t, srv.URL, Config{}), "KXFEDDECISION")
	if err != nil {
		t.Fatal(err)
	}
	feed, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if feed.Book != Book || feed.FetchedAt.IsZero() || len(feed.Markets) != 2 {
		t.Fatalf("feed = %+v", feed)
	}
	s := store.New()
	if _, err := s.Update(feed); err != nil {
		t.Fatal(err)
	}
	if s.Len() != 2 {
		t.Errorf("store len = %d", s.Len())
	}
	if _, ok := s.Get(Book, "KXFEDDECISION-27JAN-H25"); !ok {
		t.Error("hike market not in store")
	}
}

func TestMarketsEmptyIsNotAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"markets":[],"cursor":""}`))
	}))
	t.Cleanup(srv.Close)
	markets, err := newClient(t, srv.URL, Config{}).Markets(context.Background(), "KXTEST")
	if err != nil {
		t.Fatal(err)
	}
	if len(markets) != 0 {
		t.Errorf("markets = %+v", markets)
	}
}

// A present-but-malformed market fails the fetch permanently:
// retrying the same poll serves the same broken shape.
func TestMarketsRejectsMalformed(t *testing.T) {
	market := func(fields string) string {
		return `{"markets":[{"ticker":"KXTEST-1","status":"active",` + fields + `}],"cursor":""}`
	}
	cases := map[string]string{
		"unparseable price": market(`"yes_ask_dollars":"soon","no_ask_dollars":"0.1200"`),
		"price over a dollar": market(
			`"yes_ask_dollars":"1.2000","no_ask_dollars":"0.1200"`),
		"negative cents": market(`"yes_ask":-5,"no_ask":97`),
		"cents over 100": market(`"yes_ask":150,"no_ask":97`),
		"empty status":   `{"markets":[{"ticker":"KXTEST-1","yes_ask":89,"no_ask":12}],"cursor":""}`,
		"empty ticker":   `{"markets":[{"status":"active","yes_ask":89,"no_ask":12}],"cursor":""}`,
		"duplicate market": `{"markets":[` +
			`{"ticker":"KXTEST-1","status":"active","yes_ask":89,"no_ask":12},` +
			`{"ticker":"KXTEST-1","status":"active","yes_ask":88,"no_ask":13}],"cursor":""}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Write([]byte(body))
			}))
			t.Cleanup(srv.Close)
			_, err := newClient(t, srv.URL, Config{}).Markets(context.Background(), "KXTEST")
			if err == nil {
				t.Fatal("want error")
			}
			if !resilience.IsPermanent(err) {
				t.Errorf("error = %v, want permanent", err)
			}
		})
	}
}

// Kalshi re-serves page one on a damaged cursor; a repeated cursor
// must stop the loop, not spin on it.
func TestMarketsStopsOnRepeatedCursor(t *testing.T) {
	body := `{"markets":[],"cursor":"same"}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	_, err := newClient(t, srv.URL, Config{}).Markets(context.Background(), "KXTEST")
	if err == nil || !strings.Contains(err.Error(), "cursor repeated") {
		t.Fatalf("err = %v", err)
	}
	if !resilience.IsPermanent(err) {
		t.Errorf("error = %v, want permanent", err)
	}
}

func TestConfigAndTickerValidation(t *testing.T) {
	srv, _ := fixtureServer(t)
	if _, err := New(nil, Config{}); err == nil {
		t.Error("nil http client accepted")
	}
	httpClient, err := httpprovider.NewClient(httpprovider.Config{
		Name: Book, BaseURL: srv.URL, Auth: httpprovider.AuthNone,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := New(httpClient, Config{PageLimit: 1001}); err == nil {
		t.Error("page limit 1001 accepted")
	}
	c := newClient(t, srv.URL, Config{})
	for _, bad := range []string{"", "kx lowercase", "KX/TEST", "KX?x=1"} {
		if _, err := c.Markets(context.Background(), bad); err == nil {
			t.Errorf("ticker %q accepted", bad)
		}
	}
	if _, err := NewProvider(c); err == nil {
		t.Error("provider with no series accepted")
	}
	if _, err := NewProvider(c, "KXTEST", "KXTEST"); err == nil {
		t.Error("provider with duplicate series accepted")
	}
	if _, err := NewProvider(nil, "KXTEST"); err == nil {
		t.Error("provider with nil client accepted")
	}
}
