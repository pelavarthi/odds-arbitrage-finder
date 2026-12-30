// Package cli is the read side of the finder: query the markets on
// record, list the arbitrages found, and print a daily report.
//
// It reads the same append-only log the poller and alerter write
// (internal/persist) and never writes to it, so it is safe to run while
// the service is running: loading already tolerates a torn final line
// from an append in flight. A missing log is not an error either — it
// just means nothing has been recorded yet.
//
//	odds [-log odds.jsonl] markets [-book b] [-market id] [-fresh]
//	odds [-log odds.jsonl] arbs [-min-profit 1] [-since 24h] [-limit 20]
//	odds [-log odds.jsonl] report [-date 2026-12-21]
//	odds run [-interval 1m] [-sport basketball_nba] [-kalshi-series KX...]
//
// run is the exception: it polls the live feeds and prints alerts
// instead of reading the log, and stops cleanly when ctx ends.
//
// Every command takes -json for machine-readable output instead of the
// human tables.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/persist"
)

const usageText = `usage: odds [-log path] <command> [flags]

commands:
  markets   latest price per book and market; -market id adds the
            best-price table across books
  arbs      arbitrages found, newest first
  report    one day's summary: snapshots, books, arbitrages, profit
  run       poll live feeds and print arbitrage alerts as they fire

flags:
  -log path   record log to read (default "odds.jsonl")
  -json       machine-readable output (per command)

run "odds <command> -h" for a command's flags; no arguments runs the demo
`

// Run executes one CLI invocation and returns the process exit code:
// 0 on success, 1 when the log cannot be read, 2 on a usage error.
// now is passed in so ages, -since, and the report's default day are
// testable without waiting on a clock. ctx only matters to run,
// which polls until ctx is cancelled and then exits 0.
func Run(ctx context.Context, args []string, stdout, stderr io.Writer, now time.Time) int {
	logPath := "odds.jsonl"
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "-h" || args[0] == "-help" || args[0] == "--help":
			fmt.Fprint(stdout, usageText)
			return 0
		case args[0] == "-log" && len(args) > 1:
			logPath, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "-log="):
			logPath, args = strings.TrimPrefix(args[0], "-log="), args[1:]
		default:
			fmt.Fprintf(stderr, "unknown flag %q\n\n%s", args[0], usageText)
			return 2
		}
	}
	if len(args) == 0 {
		fmt.Fprint(stderr, usageText)
		return 2
	}
	if args[0] == "help" {
		fmt.Fprint(stdout, usageText)
		return 0
	}

	if args[0] == "run" {
		return runLive(ctx, args[1:], stdout, stderr)
	}

	records, err := persist.Load(logPath)
	if err != nil {
		fmt.Fprintf(stderr, "odds: %v\n", err)
		return 1
	}
	switch args[0] {
	case "markets":
		return runMarkets(records, args[1:], stdout, stderr, now)
	case "arbs":
		return runArbs(records, args[1:], stdout, stderr, now)
	case "report":
		return runReport(records, args[1:], stdout, stderr, now)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n%s", args[0], usageText)
		return 2
	}
}

func newFlagSet(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parseFlags reports whether parsing succeeded; -h is a success that
// already printed the flags, anything else is a usage error.
func parseFlags(fs *flag.FlagSet, args []string, stdout io.Writer) (ok bool, code int) {
	err := fs.Parse(args)
	if err == flag.ErrHelp {
		return false, 0
	}
	if err != nil {
		return false, 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(fs.Output(), "unexpected argument %q\n", fs.Arg(0))
		return false, 2
	}
	return true, 0
}

type marketOut struct {
	Market    string         `json:"market"`
	Event     string         `json:"event"`
	Book      string         `json:"book"`
	Outcomes  []odds.Outcome `json:"outcomes"`
	Vig       float64        `json:"vig"`
	FetchedAt time.Time      `json:"fetched_at"`
	Age       string         `json:"age"`
	Stale     bool           `json:"stale"`
}

func runMarkets(records persist.Records, args []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("markets", stderr)
	book := fs.String("book", "", "only this book")
	marketID := fs.String("market", "", "only this market id, with its best-price table")
	maxAge := fs.Duration("max-age", time.Minute, "prices older than this are marked stale")
	fresh := fs.Bool("fresh", false, "hide stale prices instead of marking them")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if ok, code := parseFlags(fs, args, stdout); !ok {
		return code
	}
	if *maxAge <= 0 {
		fmt.Fprintln(stderr, "markets: -max-age must be positive")
		return 2
	}

	var latest []persist.MarketRecord
	for _, rec := range records.LatestMarkets() {
		if *book != "" && rec.Market.Book != *book {
			continue
		}
		if *marketID != "" && rec.Market.ID != *marketID {
			continue
		}
		if *fresh && now.Sub(rec.FetchedAt) > *maxAge {
			continue
		}
		latest = append(latest, rec)
	}

	if *asJSON {
		out := make([]marketOut, 0, len(latest))
		for _, rec := range latest {
			out = append(out, toMarketOut(rec, now, *maxAge))
		}
		return writeJSON(stdout, stderr, out)
	}
	if len(latest) == 0 {
		fmt.Fprintln(stdout, "no markets recorded")
		return 0
	}
	for _, rec := range latest {
		m := rec.Market
		var prices strings.Builder
		for _, o := range m.Outcomes {
			fmt.Fprintf(&prices, " %s %s", o.Name, o.Odds)
		}
		stale := ""
		if now.Sub(rec.FetchedAt) > *maxAge {
			stale = " (stale)"
		}
		fmt.Fprintf(stdout, "%s %s (%s):%s, vig %.2f%%, fetched %s ago%s\n",
			m.Book, m.ID, m.Event, prices.String(), m.Vig()*100,
			now.Sub(rec.FetchedAt).Round(time.Second), stale)
	}
	if *marketID != "" {
		return printBestTable(latest, stdout, stderr)
	}
	return 0
}

// printBestTable lines the filtered books up for one market: the best
// price per outcome and whether those best prices arbitrage. Stale
// prices are included only if the caller did not pass -fresh, and they
// were already marked stale in the listing above.
func printBestTable(latest []persist.MarketRecord, stdout, stderr io.Writer) int {
	markets := make([]odds.Market, len(latest))
	for i, rec := range latest {
		markets[i] = rec.Market
	}
	table, err := compare.Compare(markets)
	if err != nil {
		fmt.Fprintf(stderr, "markets: %v\n", err)
		return 1
	}
	fmt.Fprintf(stdout, "best prices for %s across %d books:\n", table.MarketID, len(table.Books))
	for _, line := range table.Lines {
		best := line.Best()
		fmt.Fprintf(stdout, "  %s: best %s at %s (worst %s, consensus fair %.2f%%, edge %+.2f%%)\n",
			line.Outcome, best.Odds, best.Book, line.Worst().Odds,
			line.Consensus*100, line.BestEdge*100)
	}
	fmt.Fprintf(stdout, "  best implied sum %.4f, arbitrage: %v\n",
		table.BestImpliedSum, table.HasArbitrage())
	if opp, found, err := arbitrage.Detect(table.BestQuotes(), 100); err != nil {
		fmt.Fprintf(stderr, "markets: %v\n", err)
		return 1
	} else if found {
		for _, leg := range opp.Legs {
			fmt.Fprintf(stdout, "  bet $%.2f on %s at %s (%s)\n",
				leg.Stake, leg.Outcome, leg.Book, leg.Odds)
		}
		fmt.Fprintf(stdout, "  guaranteed $%.2f on $%.2f staked, profit $%.2f (%.2f%%)\n",
			opp.GuaranteedPayout, opp.TotalStake, opp.Profit, opp.ProfitPercent)
	}
	return 0
}

func toMarketOut(rec persist.MarketRecord, now time.Time, maxAge time.Duration) marketOut {
	age := now.Sub(rec.FetchedAt)
	return marketOut{
		Market:    rec.Market.ID,
		Event:     rec.Market.Event,
		Book:      rec.Market.Book,
		Outcomes:  rec.Market.Outcomes,
		Vig:       rec.Market.Vig(),
		FetchedAt: rec.FetchedAt,
		Age:       age.Round(time.Second).String(),
		Stale:     age > maxAge,
	}
}

type arbOut struct {
	Market      string                `json:"market"`
	Event       string                `json:"event"`
	DetectedAt  time.Time             `json:"detected_at"`
	Opportunity arbitrage.Opportunity `json:"opportunity"`
}

func runArbs(records persist.Records, args []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("arbs", stderr)
	minProfit := fs.Float64("min-profit", 0, "only arbitrages at or above this profit percent")
	since := fs.Duration("since", 0, "only arbitrages detected within this window (e.g. 24h)")
	limit := fs.Int("limit", 20, "newest N to show; 0 means all")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if ok, code := parseFlags(fs, args, stdout); !ok {
		return code
	}
	if *minProfit < 0 || *since < 0 || *limit < 0 {
		fmt.Fprintln(stderr, "arbs: -min-profit, -since, and -limit cannot be negative")
		return 2
	}

	var arbs []persist.ArbRecord
	for _, rec := range records.Arbs {
		if rec.Opportunity.ProfitPercent < *minProfit {
			continue
		}
		if *since > 0 && rec.DetectedAt.Before(now.Add(-*since)) {
			continue
		}
		arbs = append(arbs, rec)
	}
	sort.Slice(arbs, func(i, j int) bool { return arbs[i].DetectedAt.After(arbs[j].DetectedAt) })
	if *limit > 0 && len(arbs) > *limit {
		arbs = arbs[:*limit]
	}

	if *asJSON {
		out := make([]arbOut, 0, len(arbs))
		for _, rec := range arbs {
			out = append(out, arbOut{rec.MarketID, rec.Event, rec.DetectedAt, rec.Opportunity})
		}
		return writeJSON(stdout, stderr, out)
	}
	if len(arbs) == 0 {
		fmt.Fprintln(stdout, "no arbitrages recorded")
		return 0
	}
	for _, rec := range arbs {
		opp := rec.Opportunity
		fmt.Fprintf(stdout, "%s %s (%s): %.2f%% profit, $%.2f guaranteed on $%.2f staked\n",
			rec.DetectedAt.Format("2006-01-02 15:04"), rec.MarketID, rec.Event,
			opp.ProfitPercent, opp.GuaranteedPayout, opp.TotalStake)
		for _, leg := range opp.Legs {
			fmt.Fprintf(stdout, "  bet $%.2f on %s at %s (%s)\n",
				leg.Stake, leg.Outcome, leg.Book, leg.Odds)
		}
	}
	return 0
}

func writeJSON(stdout, stderr io.Writer, v any) int {
	enc := json.NewEncoder(stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		fmt.Fprintf(stderr, "odds: %v\n", err)
		return 1
	}
	return 0
}
