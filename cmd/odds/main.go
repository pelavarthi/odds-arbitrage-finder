package main

import (
	"context"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/cli"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/persist"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/staking"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

// check is the demo's seatbelt: the printed numbers are only worth
// reading if the guarantees behind them hold, so a broken one stops
// the demo instead of scrolling past.
func check(ok bool, what string) {
	if !ok {
		log.Fatalf("demo check failed: %s", what)
	}
}

func main() {
	// With arguments this is the CLI: query commands over the record
	// log (markets, arbs, report) or run, which polls the live feeds
	// until interrupted. With none it runs the demo below.
	if len(os.Args) > 1 {
		ctx, stop := signal.NotifyContext(context.Background(),
			os.Interrupt, syscall.SIGTERM)
		code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, time.Now())
		stop()
		os.Exit(code)
	}
	home, err := odds.FromAmerican(-110)
	if err != nil {
		log.Fatal(err)
	}
	away, err := odds.FromAmerican(-110)
	if err != nil {
		log.Fatal(err)
	}
	market := odds.Market{
		ID:    "example-ml",
		Book:  "book-a",
		Event: "Home vs Away",
		Outcomes: []odds.Outcome{
			{Name: "home", Odds: home},
			{Name: "away", Odds: away},
		},
	}
	if err := market.Validate(); err != nil {
		log.Fatal(err)
	}
	fair, err := market.FairOutcomes(odds.Proportional)
	if err != nil {
		log.Fatal(err)
	}
	for _, o := range fair {
		fmt.Printf("%s: decimal %s (%+d), implied %.2f%%, fair %.2f%% at %s\n",
			o.Name, o.BookOdds, o.BookOdds.American(), o.Implied*100,
			o.FairProbability*100, o.FairOdds)
	}
	fmt.Printf("overround %.4f, vig %.2f%%\n", market.Overround(), market.Vig()*100)

	// Best prices from two books disagree enough to arbitrage: 2.10 on
	// each side implies 0.952 in total, below 1.
	quotes := []arbitrage.Quote{
		{Outcome: "home", Book: "book-a", Odds: 2.10},
		{Outcome: "away", Book: "book-b", Odds: 2.10},
	}
	opp, found, err := arbitrage.Detect(quotes, 100)
	if err != nil {
		log.Fatal(err)
	}
	check(found && opp.Profit > 0, "2.10 on both sides is an arbitrage")
	for _, leg := range opp.Legs {
		check(math.Abs(leg.Payout-opp.GuaranteedPayout) < 0.01,
			"every leg pays the guaranteed amount")
	}
	if found {
		for _, leg := range opp.Legs {
			fmt.Printf("bet $%.2f on %s at %s (%s) -> $%.2f\n",
				leg.Stake, leg.Outcome, leg.Book, leg.Odds, leg.Payout)
		}
		fmt.Printf("guaranteed $%.2f on $%.2f staked, profit $%.2f (%.2f%%)\n",
			opp.GuaranteedPayout, opp.TotalStake, opp.Profit, opp.ProfitPercent)
	}

	// Odds arrive through providers. Each book publishes a JSON feed in
	// its own format; ParseFeed normalizes it, and the fake provider
	// replays it the way a real book would answer a poll. Book-a quotes
	// American, book-b quotes decimal, and downstream cannot tell.
	feeds := []string{
		`{"book":"book-a","markets":[{"id":"game1-ml","event":"Home vs Away","outcomes":[
			{"name":"home","american":-110},{"name":"away","american":-110}]}]}`,
		`{"book":"book-b","markets":[{"id":"game1-ml","event":"Home vs Away","outcomes":[
			{"name":"home","decimal":2.10},{"name":"away","decimal":1.80}]}]}`,
		`{"book":"book-c","markets":[{"id":"game1-ml","event":"Home vs Away","outcomes":[
			{"name":"home","decimal":2.00},{"name":"away","decimal":1.95}]}]}`,
	}
	var books []provider.Provider
	for _, raw := range feeds {
		markets, err := provider.ParseFeed([]byte(raw))
		if err != nil {
			log.Fatal(err)
		}
		book, err := provider.NewFake(markets[0].Book, markets)
		if err != nil {
			log.Fatal(err)
		}
		books = append(books, book)
	}

	// The poller fetches every book into the store; a snapshot is the
	// fresh prices across all of them at one moment. Anything older
	// than the max age is left out as stale, so detection never acts
	// on a price a book stopped honoring.
	markets := store.New()
	poller, err := store.NewPoller(markets, 5*time.Second, books...)
	if err != nil {
		log.Fatal(err)
	}
	result := poller.PollOnce(context.Background())
	for book, err := range result.Errors {
		log.Fatalf("poll %s: %v", book, err)
	}
	snap := markets.Snapshot(time.Now(), time.Minute)
	for _, e := range snap.Entries {
		fmt.Printf("%s %s (%s):", e.Market.Book, e.Market.ID, e.Market.Event)
		for _, o := range e.Market.Outcomes {
			fmt.Printf(" %s %s", o.Name, o.Odds)
		}
		fmt.Printf(" (fetched %s ago)\n", time.Since(e.FetchedAt).Round(time.Millisecond))
	}
	check(len(snap.Entries) == 3 && len(markets.Stale(time.Now(), time.Minute)) == 0,
		"all three books poll fresh")
	fmt.Printf("%d fresh markets from %d books, %d stale\n",
		len(snap.Entries), len(markets.Books()),
		len(markets.Stale(time.Now(), time.Minute)))

	// Comparison lines the snapshot up market by market: every book's
	// price per outcome, best first, against the consensus fair
	// probability. Book-b is longest on home and book-c on away, and
	// those two best prices imply less than 1 together, so the table
	// hands straight to arbitrage detection.
	fresh := make([]odds.Market, len(snap.Entries))
	for i, e := range snap.Entries {
		fresh[i] = e.Market
	}
	tables, err := compare.CompareAll(fresh)
	if err != nil {
		log.Fatal(err)
	}
	for _, table := range tables {
		fmt.Printf("best prices for %s across %d books:\n", table.MarketID, len(table.Books))
		for _, line := range table.Lines {
			best := line.Best()
			fmt.Printf("  %s: best %s at %s (worst %s, consensus fair %.2f%%, edge %+.2f%%)\n",
				line.Outcome, best.Odds, best.Book, line.Worst().Odds,
				line.Consensus*100, line.BestEdge*100)
		}
		fmt.Printf("  best implied sum %.4f, arbitrage: %v\n",
			table.BestImpliedSum, table.HasArbitrage())
		check(table.HasArbitrage() && table.BestImpliedSum < 1,
			"best prices across books imply under 100%")
		if opp, found, err := arbitrage.Detect(table.BestQuotes(), 100); err != nil {
			log.Fatal(err)
		} else if found {
			for _, leg := range opp.Legs {
				fmt.Printf("  bet $%.2f on %s at %s (%s)\n",
					leg.Stake, leg.Outcome, leg.Book, leg.Odds)
			}
			fmt.Printf("  guaranteed $%.2f on $%.2f staked, profit $%.2f (%.2f%%)\n",
				opp.GuaranteedPayout, opp.TotalStake, opp.Profit, opp.ProfitPercent)
		}
	}

	// Alerting sits on top of the tables: anything at or above 1%
	// profit is worth a message, but only when it first appears. The
	// second scan sees the same prices and sends nothing, which is the
	// point — detection runs every poll, alerts should not.
	alerter, err := alert.New(alert.Config{
		MinProfitPercent: 1,
		Cooldown:         10 * time.Minute,
		TotalStake:       100,
	}, alert.SinkFunc(func(a alert.Alert) error {
		fmt.Println(a)
		return nil
	}))
	if err != nil {
		log.Fatal(err)
	}
	for scan := 1; scan <= 2; scan++ {
		sent, err := alerter.Scan(tables, time.Now())
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("alert scan %d: %d sent\n", scan, len(sent))
		// First scan alerts, second sees the same prices and stays quiet.
		check(len(sent) == 2-scan, "alerts fire once per opportunity")
	}

	// Persistence writes the snapshot and the alerted arbitrage to an
	// append-only log, then loads it back and rebuilds the store from
	// disk alone — what a restarted process does. A temp file stands in
	// for the real log path here so the demo leaves nothing behind.
	dir, err := os.MkdirTemp("", "odds-demo-*")
	if err != nil {
		log.Fatal(err)
	}
	defer os.RemoveAll(dir)
	logPath := filepath.Join(dir, "odds.jsonl")
	recordLog, err := persist.Open(logPath)
	if err != nil {
		log.Fatal(err)
	}
	if err := recordLog.AppendMarkets(snap.Entries); err != nil {
		log.Fatal(err)
	}
	for _, sent := range alerter.History() {
		if err := recordLog.AppendArb(sent); err != nil {
			log.Fatal(err)
		}
	}
	records, err := recordLog.Load()
	if err != nil {
		log.Fatal(err)
	}
	restored, err := records.Restore()
	if err != nil {
		log.Fatal(err)
	}
	check(len(records.Markets) == 3 && len(records.Arbs) == 1 &&
		restored.Len() == 3 && len(restored.Books()) == 3,
		"the log restores what was written")
	fmt.Printf("persisted %d markets and %d arbitrage(s); restored store holds %d markets from %d books\n",
		len(records.Markets), len(records.Arbs), restored.Len(), len(restored.Books()))
	if err := recordLog.Close(); err != nil {
		log.Fatal(err)
	}

	// The CLI is the read side of that log: same file, queried three
	// ways. It never writes, so it can run while polling continues.
	for _, args := range [][]string{
		{"-log", logPath, "markets", "-market", "game1-ml"},
		{"-log", logPath, "arbs"},
		{"-log", logPath, "report"},
	} {
		if code := cli.Run(context.Background(), args, os.Stdout, os.Stderr, time.Now()); code != 0 {
			log.Fatalf("cli %v: exit %d", args[2], code)
		}
	}

	// Sizing is its own decision. Book-a's no-vig line says home is a
	// coin flip, but book-b offers 2.10, a 5% edge. Full Kelly would
	// stake about 4.5% of the bankroll; half Kelly stakes half that,
	// because the fair probability is itself an estimate.
	bank, err := staking.NewBankroll(1000)
	if err != nil {
		log.Fatal(err)
	}
	halfKelly, err := staking.NewSizer(0.5, 0.05, 0.01)
	if err != nil {
		log.Fatal(err)
	}
	plan, bet, err := bank.Recommend(halfKelly, fair[0].FairProbability, 2.10)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("home at 2.10 vs fair %.2f%%: edge %.2f%%, full kelly %.2f%%, staking $%.2f of $1000\n",
		plan.Probability*100, plan.Edge*100, plan.FullKelly*100, bet.Stake)
	settled, err := bank.Settle(bet.ID, true)
	if err != nil {
		log.Fatal(err)
	}
	stats := bank.Stats()
	fmt.Printf("home wins: profit $%.2f, bankroll $%.2f, drawdown %.2f%%\n",
		settled.Profit, stats.Balance, stats.Drawdown*100)
	check(bet.Stake > 0 && bet.Stake <= 50 && settled.Profit > 0,
		"half Kelly stakes inside the 5% cap and settles in profit")
	fmt.Println("demo ok: arbitrage found, alerted once, persisted, restored, and settled")
}
