// Package persist keeps markets and found arbitrages on disk.
//
// Everything before this lived in memory: restart and the market store and
// alert history were gone. The log is append-only JSONL, one record per
// line, on purpose: appending never rewrites old data, so a crash can only
// tear the record being written; that torn final line is skipped on load
// while corruption earlier in the file is an error. It is plain text a
// human can inspect, in the same shape the Python backtest replays, and at
// one poll every few seconds a synced append needs no database.
//
// Two record types share the log: market snapshots that landed in the
// store, and arbitrages that alerted. Loading replays both, so a restarted
// process rebuilds the store and can still answer what was found today.
package persist

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

// MarketRecord is one book's market as fetched at one moment: the same
// entry the in-memory store holds, written down.
type MarketRecord struct {
	Market    odds.Market
	FetchedAt time.Time
}

// ArbRecord is one arbitrage that was found and alerted, with the stake
// split detection worked out at the time.
type ArbRecord struct {
	MarketID    string
	Event       string
	DetectedAt  time.Time
	Opportunity arbitrage.Opportunity
}

// Records is everything loaded from a log, in the order it was written.
type Records struct {
	Markets []MarketRecord
	Arbs    []ArbRecord
}

// LatestMarkets folds the market history down to the newest record per
// book and market id, sorted by book then id. Older records for the same
// market are history; only the latest is a current price.
func (r Records) LatestMarkets() []MarketRecord {
	latest := make(map[string]MarketRecord)
	for _, m := range r.Markets {
		k := m.Market.Book + "\x00" + m.Market.ID
		if old, ok := latest[k]; !ok || !m.FetchedAt.Before(old.FetchedAt) {
			latest[k] = m
		}
	}
	out := make([]MarketRecord, 0, len(latest))
	for _, m := range latest {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Market.Book != out[j].Market.Book {
			return out[i].Market.Book < out[j].Market.Book
		}
		return out[i].Market.ID < out[j].Market.ID
	})
	return out
}

// ArbsSince returns the arbitrages detected at or after t, oldest first.
// This is the query a daily report runs.
func (r Records) ArbsSince(t time.Time) []ArbRecord {
	var out []ArbRecord
	for _, a := range r.Arbs {
		if !a.DetectedAt.Before(t) {
			out = append(out, a)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DetectedAt.Before(out[j].DetectedAt) })
	return out
}

// Restore rebuilds the in-memory market store from the loaded history, the
// way a restarted process picks up where it left off. Records replay in
// fetch order, and the store itself ignores anything older than what it
// already holds, so replaying the full log lands on the latest prices.
// Freshness is not judged here: Snapshot's max age still decides what is
// too old to act on, so a price restored from yesterday is stored but
// never mistaken for a live one.
func (r Records) Restore() (*store.Store, error) {
	markets := append([]MarketRecord(nil), r.Markets...)
	sort.Slice(markets, func(i, j int) bool { return markets[i].FetchedAt.Before(markets[j].FetchedAt) })
	s := store.New()
	for _, m := range markets {
		feed := provider.Feed{
			Book:      m.Market.Book,
			FetchedAt: m.FetchedAt,
			Markets:   []odds.Market{m.Market},
		}
		if _, err := s.Update(feed); err != nil {
			return nil, fmt.Errorf("restore market %q from %q: %w", m.Market.ID, m.Market.Book, err)
		}
	}
	return s, nil
}

// Log is an open append-only record file. It is safe for concurrent use:
// the poller appending markets and the alerter appending arbs share one
// log, and each append lands as whole lines or not at all.
type Log struct {
	mu   sync.Mutex
	path string
	f    *os.File
}

// Open creates the log file (and its directory) if needed and positions
// for appending. Existing records are kept; Open never truncates.
func Open(path string) (*Log, error) {
	if path == "" {
		return nil, fmt.Errorf("persist path is required")
	}
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, fmt.Errorf("create persist directory: %w", err)
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open persist log %q: %w", path, err)
	}
	return &Log{path: path, f: f}, nil
}

func (l *Log) Path() string { return l.path }

func (l *Log) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	return err
}

// AppendMarket records one stored market entry.
func (l *Log) AppendMarket(entry store.Entry) error {
	return l.AppendMarkets([]store.Entry{entry})
}

// AppendMarkets records a batch of market entries in one write, so a
// snapshot lands together. Every entry is validated before anything is
// written: a bad record must not leave half a batch in the log.
func (l *Log) AppendMarkets(entries []store.Entry) error {
	var buf bytes.Buffer
	for _, e := range entries {
		rec := MarketRecord{Market: e.Market, FetchedAt: e.FetchedAt}
		if err := rec.validate(); err != nil {
			return err
		}
		line, err := encodeMarket(rec)
		if err != nil {
			return err
		}
		buf.Write(line)
	}
	return l.append(buf.Bytes())
}

// AppendArb records one alerted arbitrage.
func (l *Log) AppendArb(a alert.Alert) error {
	rec := ArbRecord{
		MarketID:    a.MarketID,
		Event:       a.Event,
		DetectedAt:  a.DetectedAt,
		Opportunity: a.Opportunity,
	}
	if err := rec.validate(); err != nil {
		return err
	}
	line, err := encodeArb(rec)
	if err != nil {
		return err
	}
	return l.append(line)
}

// append writes whole lines and syncs before returning. Polls are seconds
// apart, so paying an fsync per append is cheap, and it is what makes
// "recorded" mean the record survives a crash, not just a clean exit.
func (l *Log) append(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return fmt.Errorf("persist log %q is closed", l.path)
	}
	if _, err := l.f.Write(data); err != nil {
		return fmt.Errorf("append to persist log %q: %w", l.path, err)
	}
	if err := l.f.Sync(); err != nil {
		return fmt.Errorf("sync persist log %q: %w", l.path, err)
	}
	return nil
}

// Load reads back everything in this log.
func (l *Log) Load() (Records, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return Load(l.path)
}

// Compact rewrites the log keeping only the latest record per market plus
// every arbitrage. Market history is the bulk of the file and only the
// newest price per market matters for a restart; arbs are the record of
// what was found, so none are dropped. The rewrite goes to a temp file in
// the same directory and is renamed over the log, so a crash mid-compact
// leaves either the old log or the new one, never a half-written mix.
func (l *Log) Compact() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return fmt.Errorf("persist log %q is closed", l.path)
	}
	records, err := Load(l.path)
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, m := range records.LatestMarkets() {
		line, err := encodeMarket(m)
		if err != nil {
			return err
		}
		buf.Write(line)
	}
	for _, a := range records.Arbs {
		line, err := encodeArb(a)
		if err != nil {
			return err
		}
		buf.Write(line)
	}

	tmp, err := os.CreateTemp(filepath.Dir(l.path), ".persist-*.tmp")
	if err != nil {
		return fmt.Errorf("compact persist log %q: %w", l.path, err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) // no-op once the rename lands
	if _, err := tmp.Write(buf.Bytes()); err != nil {
		tmp.Close()
		return fmt.Errorf("compact persist log %q: %w", l.path, err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fmt.Errorf("compact persist log %q: %w", l.path, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("compact persist log %q: %w", l.path, err)
	}
	if err := l.f.Close(); err != nil {
		return fmt.Errorf("compact persist log %q: %w", l.path, err)
	}
	if err := os.Rename(tmpName, l.path); err != nil {
		// The old log is still in place; reopen it so the Log stays usable.
		l.f, _ = os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		return fmt.Errorf("compact persist log %q: %w", l.path, err)
	}
	f, err := os.OpenFile(l.path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		l.f = nil
		return fmt.Errorf("reopen persist log %q after compact: %w", l.path, err)
	}
	l.f = f
	return nil
}

// Load reads a log file without opening it for appending, which is all a
// report or a restart check needs. A missing file loads as no records:
// first run and "nothing recorded yet" are the same state.
func Load(path string) (Records, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return Records{}, nil
	}
	if err != nil {
		return Records{}, fmt.Errorf("open persist log %q: %w", path, err)
	}
	defer f.Close()

	var lines [][]byte
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		lines = append(lines, append([]byte(nil), scanner.Bytes()...))
	}
	if err := scanner.Err(); err != nil {
		return Records{}, fmt.Errorf("read persist log %q: %w", path, err)
	}
	last := -1
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) > 0 {
			last = i
		}
	}

	var records Records
	for i, line := range lines {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		err := decodeLine(line, &records)
		if err != nil {
			// Only the final line may be a torn write from a crash
			// mid-append. Anything earlier was synced whole, so
			// damage there means real corruption and is reported.
			if i == last && isTorn(err) {
				break
			}
			return Records{}, fmt.Errorf("persist log %q line %d: %w", path, i+1, err)
		}
	}
	return records, nil
}

// tornError marks a line that is not even well-formed JSON, the signature
// of a crash during append. A well-formed line with bad values is a
// different problem and is never excused, even on the last line.
type tornError struct{ err error }

func (e tornError) Error() string { return e.err.Error() }

func isTorn(err error) bool {
	_, ok := err.(tornError)
	return ok
}

func (m MarketRecord) validate() error {
	if m.FetchedAt.IsZero() {
		return fmt.Errorf("market %q record has no fetch time", m.Market.ID)
	}
	if err := m.Market.Validate(); err != nil {
		return fmt.Errorf("market record: %w", err)
	}
	return nil
}

func (a ArbRecord) validate() error {
	if a.MarketID == "" {
		return fmt.Errorf("arbitrage record has no market id")
	}
	if a.DetectedAt.IsZero() {
		return fmt.Errorf("arbitrage record for %q has no detection time", a.MarketID)
	}
	opp := a.Opportunity
	if len(opp.Legs) < 2 {
		return fmt.Errorf("arbitrage record for %q needs at least 2 legs, got %d", a.MarketID, len(opp.Legs))
	}
	for _, leg := range opp.Legs {
		if leg.Outcome == "" || leg.Book == "" {
			return fmt.Errorf("arbitrage record for %q has a leg missing its outcome or book", a.MarketID)
		}
		if !leg.Odds.Valid() {
			return fmt.Errorf("arbitrage record for %q leg %q has invalid odds %v", a.MarketID, leg.Outcome, float64(leg.Odds))
		}
		if !positive(leg.Stake) || !positive(leg.Payout) {
			return fmt.Errorf("arbitrage record for %q leg %q has a non-positive stake or payout", a.MarketID, leg.Outcome)
		}
	}
	if !positive(opp.TotalStake) || !positive(opp.GuaranteedPayout) || !positive(opp.Profit) {
		return fmt.Errorf("arbitrage record for %q has non-positive stake, payout, or profit", a.MarketID)
	}
	if !(opp.ImpliedSum > 0 && opp.ImpliedSum < 1) {
		return fmt.Errorf("arbitrage record for %q has implied sum %v, not below 1", a.MarketID, opp.ImpliedSum)
	}
	return nil
}

func positive(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && v > 0
}

// The on-disk shape: an envelope with a version and a type tag around the
// domain values, so a future format change is detected at load instead of
// misread. Decimal odds store as plain numbers, as feeds quote them.
type marketLine struct {
	Version   int         `json:"v"`
	Type      string      `json:"type"`
	FetchedAt time.Time   `json:"fetched_at"`
	Market    odds.Market `json:"market"`
}

type arbLine struct {
	Version     int                   `json:"v"`
	Type        string                `json:"type"`
	DetectedAt  time.Time             `json:"detected_at"`
	MarketID    string                `json:"market_id"`
	Event       string                `json:"event"`
	Opportunity arbitrage.Opportunity `json:"opportunity"`
}

func encodeMarket(rec MarketRecord) ([]byte, error) {
	return marshalLine(marketLine{Version: 1, Type: "market", FetchedAt: rec.FetchedAt, Market: rec.Market})
}

func encodeArb(rec ArbRecord) ([]byte, error) {
	return marshalLine(arbLine{
		Version: 1, Type: "arb", DetectedAt: rec.DetectedAt,
		MarketID: rec.MarketID, Event: rec.Event, Opportunity: rec.Opportunity,
	})
}

func marshalLine(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encode persist record: %w", err)
	}
	return append(data, '\n'), nil
}

func decodeLine(line []byte, records *Records) error {
	var head struct {
		Version int    `json:"v"`
		Type    string `json:"type"`
	}
	if err := json.Unmarshal(line, &head); err != nil {
		return tornError{err}
	}
	if head.Version != 1 {
		return fmt.Errorf("unsupported record version %d", head.Version)
	}
	switch head.Type {
	case "market":
		var raw marketLine
		if err := json.Unmarshal(line, &raw); err != nil {
			return tornError{err}
		}
		rec := MarketRecord{Market: raw.Market, FetchedAt: raw.FetchedAt}
		if err := rec.validate(); err != nil {
			return err
		}
		records.Markets = append(records.Markets, rec)
	case "arb":
		var raw arbLine
		if err := json.Unmarshal(line, &raw); err != nil {
			return tornError{err}
		}
		rec := ArbRecord{
			MarketID: raw.MarketID, Event: raw.Event,
			DetectedAt: raw.DetectedAt, Opportunity: raw.Opportunity,
		}
		if err := rec.validate(); err != nil {
			return err
		}
		records.Arbs = append(records.Arbs, rec)
	default:
		return fmt.Errorf("unknown record type %q", head.Type)
	}
	return nil
}
