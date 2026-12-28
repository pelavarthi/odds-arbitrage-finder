// Package httpprovider is the shared HTTP core real odds feeds plug
// into: one client with auth from the environment, a per-request
// timeout, a bounded body read, and errors already sorted into the
// kinds resilience.Guarded understands.
//
// The sorting is the point. A 401 means the API key is wrong and no
// amount of retrying fixes it, so it comes back wrapped in
// resilience.Permanent. A 429 or a 500 is the book having a bad
// minute, so it comes back plain and Guarded retries it with
// backoff. Callers never have to re-derive that from a status code.
//
// The API key is read from an environment variable named in the
// config, never passed around as a literal, and it is scrubbed out
// of every error: Go's http errors embed the full request URL, query
// string included, which is exactly where query-param auth puts the
// key.
package httpprovider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/resilience"
)

// AuthMode is how the API key travels with each request. Books
// disagree: The Odds API wants a query parameter, others want a
// header, Kalshi's public reads want nothing.
type AuthMode int

const (
	AuthNone AuthMode = iota
	AuthQuery
	AuthHeader
	AuthBearer
)

// Config describes one feed's HTTP endpoint. Name is the book name
// the rest of the system knows this provider by.
type Config struct {
	Name    string
	BaseURL string

	// APIKeyEnv names the environment variable holding the key.
	// Empty means no key. If it is set but the variable is empty,
	// NewClient fails: a feed configured for auth but missing its
	// key should say so at startup, not 401 on every poll.
	APIKeyEnv string
	Auth      AuthMode
	// AuthName is the query parameter or header name carrying the
	// key. Defaults: "apiKey" for AuthQuery, "X-API-Key" for
	// AuthHeader. Ignored for AuthNone and AuthBearer.
	AuthName string

	// Timeout bounds one request end to end. Zero means 10s.
	Timeout time.Duration
	// MaxBodyBytes caps how much of a response is read, so a broken
	// feed cannot stream unbounded data into memory. Zero means 4MiB.
	MaxBodyBytes int64
	// Client overrides the http.Client, mainly for tests. The
	// per-request Timeout still applies on top of it.
	Client *http.Client
}

// Response is one completed HTTP exchange. It is returned alongside
// the error for HTTP error statuses too, because the headers still
// matter there — a 429's rate-limit headers are how the quota
// budgeting chunk will know how long to back off.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// HTTPError is a non-2xx response. Permanent says whether retrying
// could ever help; the error returned by Get is already wrapped in
// resilience.Permanent when it is true, this field is for callers
// that want the fact without unwrapping. RetryAfter carries the
// server's Retry-After hint on a 429, zero when it sent none.
type HTTPError struct {
	Status     int
	Permanent  bool
	RetryAfter time.Duration
	Body       string
}

func (e *HTTPError) Error() string {
	if e.Body == "" {
		return fmt.Sprintf("http %d", e.Status)
	}
	return fmt.Sprintf("http %d: %s", e.Status, e.Body)
}

// Client is one feed's HTTP endpoint with its auth and limits baked
// in. Safe for concurrent use.
type Client struct {
	name    string
	base    *url.URL
	apiKey  string
	auth    AuthMode
	authKey string
	timeout time.Duration
	maxBody int64
	http    *http.Client
	now     func() time.Time
}

// NewClient validates the config and reads the API key from the
// environment. The key value is never included in any error.
func NewClient(cfg Config) (*Client, error) {
	if cfg.Name == "" {
		return nil, fmt.Errorf("provider name is required")
	}
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return nil, fmt.Errorf("provider %q: base URL must be http(s) with a host, got %q", cfg.Name, cfg.BaseURL)
	}
	if base.RawQuery != "" || base.User != nil {
		// Credentials belong in the env var, not baked into a URL
		// that ends up in logs and error messages.
		return nil, fmt.Errorf("provider %q: base URL must not carry a query string or userinfo", cfg.Name)
	}
	c := &Client{
		name:    cfg.Name,
		base:    base,
		auth:    cfg.Auth,
		timeout: cfg.Timeout,
		maxBody: cfg.MaxBodyBytes,
		http:    cfg.Client,
		now:     time.Now,
	}
	if c.timeout <= 0 {
		c.timeout = 10 * time.Second
	}
	if c.maxBody <= 0 {
		c.maxBody = 4 << 20
	}
	if c.http == nil {
		c.http = &http.Client{}
	}
	switch cfg.Auth {
	case AuthNone:
	case AuthQuery:
		c.authKey = cfg.AuthName
		if c.authKey == "" {
			c.authKey = "apiKey"
		}
	case AuthHeader:
		c.authKey = cfg.AuthName
		if c.authKey == "" {
			c.authKey = "X-API-Key"
		}
	case AuthBearer:
	default:
		return nil, fmt.Errorf("provider %q: unknown auth mode %d", cfg.Name, cfg.Auth)
	}
	if cfg.Auth != AuthNone {
		if cfg.APIKeyEnv == "" {
			return nil, fmt.Errorf("provider %q: auth needs APIKeyEnv naming the env var with the key", cfg.Name)
		}
		c.apiKey = os.Getenv(cfg.APIKeyEnv)
		if c.apiKey == "" {
			return nil, fmt.Errorf("provider %q: %s is not set", cfg.Name, cfg.APIKeyEnv)
		}
	}
	return c, nil
}

func (c *Client) Name() string { return c.name }

// Get fetches path (joined onto the base URL) with the given query
// parameters plus auth. A 2xx returns the response and no error. A
// non-2xx returns the response and an *HTTPError, wrapped in
// resilience.Permanent when the status is one retrying cannot fix
// (400/401/403/404/422 and friends); 429 and 5xx come back plain so
// Guarded retries them. Transport failures and timeouts are plain
// errors too: transient by definition. A cancelled caller context
// returns the context's error untouched, so Guarded does not count
// a shutdown as the book failing.
func (c *Client) Get(ctx context.Context, path string, query url.Values) (Response, error) {
	u := *c.base
	u.Path = strings.TrimSuffix(c.base.Path, "/") + "/" + strings.TrimPrefix(path, "/")
	q := url.Values{}
	for k, vs := range query {
		q[k] = append([]string(nil), vs...)
	}
	if c.auth == AuthQuery {
		q.Set(c.authKey, c.apiKey)
	}
	u.RawQuery = q.Encode()

	reqCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, u.String(), nil)
	if err != nil {
		return Response{}, resilience.Permanent(fmt.Errorf("provider %q: build request: %w", c.name, err))
	}
	req.Header.Set("Accept", "application/json")
	switch c.auth {
	case AuthHeader:
		req.Header.Set(c.authKey, c.apiKey)
	case AuthBearer:
		req.Header.Set("Authorization", "Bearer "+c.apiKey)
	}

	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		// Unwrap *url.Error: its message embeds the full URL,
		// key included. The inner error says what actually broke.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		if errors.Is(err, context.DeadlineExceeded) {
			// Our own timeout, not the caller's cancellation.
			// Deliberately not wrapping DeadlineExceeded: Guarded
			// treats that as "not the book's fault", and a book
			// that cannot answer in time is exactly its fault.
			return Response{}, fmt.Errorf("provider %q: request timed out after %v", c.name, c.timeout)
		}
		return Response{}, fmt.Errorf("provider %q: %s", c.name, c.scrub(err.Error()))
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, c.maxBody+1))
	if err != nil {
		if ctx.Err() != nil {
			return Response{}, ctx.Err()
		}
		return Response{}, fmt.Errorf("provider %q: read body: %s", c.name, c.scrub(err.Error()))
	}
	out := Response{Status: resp.StatusCode, Header: resp.Header, Body: body}
	if int64(len(body)) > c.maxBody {
		return out, resilience.Permanent(fmt.Errorf("provider %q: response over %d byte limit", c.name, c.maxBody))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		httpErr := &HTTPError{
			Status:     resp.StatusCode,
			Permanent:  permanentStatus(resp.StatusCode),
			RetryAfter: retryAfter(resp.Header, c.now()),
			Body:       c.snippet(body),
		}
		if httpErr.Permanent {
			return out, resilience.Permanent(fmt.Errorf("provider %q: %w", c.name, httpErr))
		}
		return out, fmt.Errorf("provider %q: %w", c.name, httpErr)
	}
	return out, nil
}

// GetJSON is Get plus a JSON decode into out. A body that is not
// the JSON the caller asked for is permanent: the feed's shape
// changed, and retrying the same poll will not change it back.
func (c *Client) GetJSON(ctx context.Context, path string, query url.Values, out any) (Response, error) {
	resp, err := c.Get(ctx, path, query)
	if err != nil {
		return resp, err
	}
	dec := json.NewDecoder(bytes.NewReader(resp.Body))
	if err := dec.Decode(out); err != nil {
		return resp, resilience.Permanent(fmt.Errorf("provider %q: decode response: %w", c.name, err))
	}
	if dec.More() {
		return resp, resilience.Permanent(fmt.Errorf("provider %q: trailing data after JSON response", c.name))
	}
	return resp, nil
}

// permanentStatus sorts HTTP statuses by whether a retry could
// plausibly succeed: client errors are the request's fault (bad
// key, bad parameters, wrong path) and stay broken; 429 and server
// errors are the book's bad minute. 408 is the server timing the
// request out, which a retry may well get through.
func permanentStatus(status int) bool {
	if status == http.StatusTooManyRequests || status == http.StatusRequestTimeout {
		return false
	}
	return status >= 400 && status < 500
}

// retryAfter reads the Retry-After header in either form HTTP
// allows: whole seconds, or an HTTP date.
func retryAfter(h http.Header, now time.Time) time.Duration {
	v := strings.TrimSpace(h.Get("Retry-After"))
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil && secs > 0 {
		return time.Duration(secs) * time.Second
	}
	if when, err := http.ParseTime(v); err == nil && when.After(now) {
		return when.Sub(now)
	}
	return 0
}

// snippet is a short, key-free excerpt of an error body for the
// error message. Some APIs echo the request back in errors, key
// and all, so the scrub runs before the excerpt is taken.
func (c *Client) snippet(body []byte) string {
	s := strings.Join(strings.Fields(c.scrub(string(body))), " ")
	if len(s) > 200 {
		s = s[:200] + "..."
	}
	return s
}

func (c *Client) scrub(s string) string {
	if c.apiKey == "" {
		return s
	}
	return strings.ReplaceAll(s, c.apiKey, "[redacted]")
}
