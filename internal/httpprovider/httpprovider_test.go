package httpprovider

import (
	"context"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

const testKey = "test-key-do-not-leak"

// fixtureServer serves the recorded feed fixture and records the
// last request it saw, so tests can check what auth actually sent.
func fixtureServer(t *testing.T) (*httptest.Server, *http.Request) {
	t.Helper()
	data, err := os.ReadFile("testdata/feed.json")
	if err != nil {
		t.Fatal(err)
	}
	last := &http.Request{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*last = *r
		w.Header().Set("Content-Type", "application/json")
		w.Write(data)
	}))
	t.Cleanup(srv.Close)
	return srv, last
}

func newClient(t *testing.T, cfg Config) *Client {
	t.Helper()
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestFetchDecodesRecordedFixture(t *testing.T) {
	srv, last := fixtureServer(t)
	t.Setenv("TEST_ODDS_KEY", testKey)
	client := newClient(t, Config{
		Name: "book-a", BaseURL: srv.URL,
		APIKeyEnv: "TEST_ODDS_KEY", Auth: AuthQuery,
	})
	p, err := NewProvider(client, "/v4/sports/upcoming/odds", url.Values{"regions": {"us"}})
	if err != nil {
		t.Fatal(err)
	}
	var _ provider.Provider = p

	feed, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if feed.Book != "book-a" || len(feed.Markets) != 2 {
		t.Fatalf("feed = %+v", feed)
	}
	if feed.FetchedAt.IsZero() {
		t.Error("FetchedAt not stamped")
	}
	// -110 American normalized to decimal on the way in.
	if got := float64(feed.Markets[0].Outcomes[0].Odds); math.Abs(got-(1+100.0/110)) > 1e-9 {
		t.Errorf("home odds = %v, want %v", got, 1+100.0/110)
	}
	if got := last.URL.Query().Get("apiKey"); got != testKey {
		t.Errorf("apiKey query param = %q, want the env key", got)
	}
	if got := last.URL.Query().Get("regions"); got != "us" {
		t.Errorf("regions query param = %q, want us", got)
	}
	if last.URL.Path != "/v4/sports/upcoming/odds" {
		t.Errorf("path = %q", last.URL.Path)
	}
}

func TestAuthHeaderAndBearer(t *testing.T) {
	srv, last := fixtureServer(t)
	t.Setenv("TEST_ODDS_KEY", testKey)

	headerClient := newClient(t, Config{
		Name: "book-a", BaseURL: srv.URL,
		APIKeyEnv: "TEST_ODDS_KEY", Auth: AuthHeader,
	})
	if _, err := headerClient.Get(context.Background(), "/feed", nil); err != nil {
		t.Fatal(err)
	}
	if got := last.Header.Get("X-API-Key"); got != testKey {
		t.Errorf("X-API-Key = %q", got)
	}
	if strings.Contains(last.URL.RawQuery, testKey) {
		t.Error("key leaked into query string for header auth")
	}

	bearerClient := newClient(t, Config{
		Name: "book-a", BaseURL: srv.URL,
		APIKeyEnv: "TEST_ODDS_KEY", Auth: AuthBearer,
	})
	if _, err := bearerClient.Get(context.Background(), "/feed", nil); err != nil {
		t.Fatal(err)
	}
	if got := last.Header.Get("Authorization"); got != "Bearer "+testKey {
		t.Errorf("Authorization = %q", got)
	}
}

func TestNewClientRejectsBadConfig(t *testing.T) {
	t.Setenv("TEST_ODDS_KEY", "")
	cases := []Config{
		{Name: "", BaseURL: "https://example.com"},
		{Name: "book-a", BaseURL: "not-a-url"},
		{Name: "book-a", BaseURL: "https://example.com/?apiKey=abc"},
		{Name: "book-a", BaseURL: "https://example.com", Auth: AuthQuery},
		{Name: "book-a", BaseURL: "https://example.com", Auth: AuthQuery, APIKeyEnv: "TEST_ODDS_KEY"},
		{Name: "book-a", BaseURL: "https://example.com", Auth: AuthMode(99)},
	}
	for i, cfg := range cases {
		if _, err := NewClient(cfg); err == nil {
			t.Errorf("case %d: NewClient(%+v) succeeded, want error", i, cfg)
		}
	}
}

// statusServer answers every request with the given status and
// counts how many it saw.
func statusServer(t *testing.T, status int, headers map[string]string, body string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		for k, v := range headers {
			w.Header().Set(k, v)
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

func TestPermanentStatusesAreNotRetried(t *testing.T) {
	for _, status := range []int{400, 401, 403, 404, 422} {
		srv, calls := statusServer(t, status, nil, `{"message":"bad key `+testKey+`"}`)
		t.Setenv("TEST_ODDS_KEY", testKey)
		client := newClient(t, Config{
			Name: "book-a", BaseURL: srv.URL,
			APIKeyEnv: "TEST_ODDS_KEY", Auth: AuthQuery,
		})
		p, _ := NewProvider(client, "/feed", nil)
		guarded, err := resilience.New(p, resilience.Policy{
			MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond,
			FailureThreshold: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = guarded.Fetch(context.Background())
		if err == nil {
			t.Fatalf("status %d: fetch succeeded, want error", status)
		}
		if !resilience.IsPermanent(err) {
			t.Errorf("status %d: error not permanent: %v", status, err)
		}
		if calls.Load() != 1 {
			t.Errorf("status %d: %d requests, want 1 (no retries)", status, calls.Load())
		}
		if strings.Contains(err.Error(), testKey) {
			t.Errorf("status %d: key leaked into error: %v", status, err)
		}
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.Status != status {
			t.Errorf("status %d: HTTPError = %+v", status, httpErr)
		}
	}
}

func TestTransientStatusesAreRetried(t *testing.T) {
	for _, status := range []int{429, 500, 502, 503} {
		srv, calls := statusServer(t, status, map[string]string{"Retry-After": "30"}, "slow down")
		client := newClient(t, Config{Name: "book-a", BaseURL: srv.URL})
		p, _ := NewProvider(client, "/feed", nil)
		guarded, err := resilience.New(p, resilience.Policy{
			MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond,
			FailureThreshold: 10,
		})
		if err != nil {
			t.Fatal(err)
		}
		_, err = guarded.Fetch(context.Background())
		if err == nil || resilience.IsPermanent(err) {
			t.Errorf("status %d: err = %v, want transient", status, err)
		}
		if calls.Load() != 3 {
			t.Errorf("status %d: %d requests, want 3 attempts", status, calls.Load())
		}
		var httpErr *HTTPError
		if !errors.As(err, &httpErr) || httpErr.RetryAfter != 30*time.Second {
			t.Errorf("status %d: RetryAfter = %v, want 30s", status, httpErr)
		}
	}
}

func TestTimeoutIsTransientAndKeyFree(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)
	t.Setenv("TEST_ODDS_KEY", testKey)
	client := newClient(t, Config{
		Name: "book-a", BaseURL: srv.URL, Timeout: 20 * time.Millisecond,
		APIKeyEnv: "TEST_ODDS_KEY", Auth: AuthQuery,
	})
	_, err := client.Get(context.Background(), "/feed", nil)
	if err == nil {
		t.Fatal("slow server: Get succeeded, want timeout")
	}
	if resilience.IsPermanent(err) {
		t.Errorf("timeout marked permanent: %v", err)
	}
	// Guarded must count this as the book failing, so it must not
	// look like a caller cancellation.
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		t.Errorf("timeout wraps a context error: %v", err)
	}
	if strings.Contains(err.Error(), testKey) {
		t.Errorf("key leaked into timeout error: %v", err)
	}
}

func TestCallerCancellationPassesThrough(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(200 * time.Millisecond)
	}))
	t.Cleanup(srv.Close)
	client := newClient(t, Config{Name: "book-a", BaseURL: srv.URL})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err := client.Get(ctx, "/feed", nil)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
}

func TestMalformedFeedIsPermanent(t *testing.T) {
	for name, body := range map[string]string{
		"not json":      `this is not json`,
		"wrong book":    `{"book":"book-b","markets":[{"id":"g","event":"A vs B","outcomes":[{"name":"a","decimal":2.0},{"name":"b","decimal":2.0}]}]}`,
		"bad price":     `{"book":"book-a","markets":[{"id":"g","event":"A vs B","outcomes":[{"name":"a","decimal":0.5},{"name":"b","decimal":2.0}]}]}`,
		"empty markets": `{"book":"book-a","markets":[]}`,
	} {
		srv, _ := statusServer(t, 200, nil, body)
		client := newClient(t, Config{Name: "book-a", BaseURL: srv.URL})
		p, _ := NewProvider(client, "/feed", nil)
		_, err := p.Fetch(context.Background())
		if err == nil || !resilience.IsPermanent(err) {
			t.Errorf("%s: err = %v, want permanent", name, err)
		}
	}
}

func TestOversizedBodyIsPermanent(t *testing.T) {
	srv, _ := statusServer(t, 200, nil, strings.Repeat("x", 1000))
	client := newClient(t, Config{Name: "book-a", BaseURL: srv.URL, MaxBodyBytes: 100})
	_, err := client.Get(context.Background(), "/feed", nil)
	if err == nil || !resilience.IsPermanent(err) {
		t.Errorf("err = %v, want permanent size error", err)
	}
}

func TestGetJSON(t *testing.T) {
	srv, _ := statusServer(t, 200, map[string]string{"X-Requests-Remaining": "499"},
		`{"sports":[{"key":"basketball_nba"}]}`)
	client := newClient(t, Config{Name: "book-a", BaseURL: srv.URL})
	var out struct {
		Sports []struct {
			Key string `json:"key"`
		} `json:"sports"`
	}
	resp, err := client.GetJSON(context.Background(), "/sports", nil, &out)
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Sports) != 1 || out.Sports[0].Key != "basketball_nba" {
		t.Errorf("decoded = %+v", out)
	}
	// Quota headers ride back with the response for later chunks.
	if got := resp.Header.Get("X-Requests-Remaining"); got != "499" {
		t.Errorf("remaining header = %q", got)
	}

	badSrv, _ := statusServer(t, 200, nil, `{"sports":`)
	badClient := newClient(t, Config{Name: "book-a", BaseURL: badSrv.URL})
	if _, err := badClient.GetJSON(context.Background(), "/sports", nil, &out); !resilience.IsPermanent(err) {
		t.Errorf("malformed JSON err = %v, want permanent", err)
	}
}
