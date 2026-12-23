package bench

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/alert"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/provider"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/store"
)

// The benchmarks split the live path into its stages so a slow scan
// can be blamed on the right one: detection math, building the
// best-price tables, the alert scan, and polling the books into the
// store. All of them run on the default slate unless noted.

func slate(b *testing.B) []odds.Market {
	b.Helper()
	markets, _, err := DefaultWorkload().Slate()
	if err != nil {
		b.Fatal(err)
	}
	return markets
}

func BenchmarkDetectTwoWay(b *testing.B) {
	quotes := []arbitrage.Quote{
		{Outcome: "Home", Book: "book-00", Odds: 2.10},
		{Outcome: "Away", Book: "book-01", Odds: 2.05},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, err := arbitrage.Detect(quotes, 100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkDetectThreeWay(b *testing.B) {
	quotes := []arbitrage.Quote{
		{Outcome: "Home", Book: "book-00", Odds: 2.80},
		{Outcome: "Draw", Book: "book-01", Odds: 3.60},
		{Outcome: "Away", Book: "book-02", Odds: 3.10},
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if _, _, err := arbitrage.Detect(quotes, 100); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkCompareAll(b *testing.B) {
	markets := slate(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tables, err := compare.CompareAll(markets)
		if err != nil {
			b.Fatal(err)
		}
		if len(tables) != DefaultWorkload().Markets {
			b.Fatalf("got %d tables", len(tables))
		}
	}
}

// BenchmarkScanSlate is the number the evaluation report quotes: one
// full pass from raw markets to arbitrage decisions.
func BenchmarkScanSlate(b *testing.B) {
	markets := slate(b)
	b.ReportAllocs()
	b.ResetTimer()
	found := 0
	for i := 0; i < b.N; i++ {
		tables, err := compare.CompareAll(markets)
		if err != nil {
			b.Fatal(err)
		}
		for _, table := range tables {
			_, ok, err := arbitrage.Detect(table.BestQuotes(), 100)
			if err != nil {
				b.Fatal(err)
			}
			if ok {
				found++
			}
		}
	}
	b.ReportMetric(float64(found)/float64(b.N), "arbs/scan")
}

func BenchmarkAlertScan(b *testing.B) {
	tables, err := compare.CompareAll(slate(b))
	if err != nil {
		b.Fatal(err)
	}
	alerter, err := alert.New(
		alert.Config{MinProfitPercent: 1, TotalStake: 100},
		alert.SinkFunc(func(alert.Alert) error { return nil }))
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Same tables every round, so after the first scan this is
		// the steady state: qualifying arbitrages seen and
		// suppressed as repeats, which is most polls in practice.
		if _, err := alerter.Scan(tables, now); err != nil {
			b.Fatal(err)
		}
	}
}

// BenchmarkPollOnce measures poll throughput with fake books: fetch
// every book concurrently and fold 2,000 markets into the store. Real
// books add network time on top; this is the local cost floor.
func BenchmarkPollOnce(b *testing.B) {
	w := DefaultWorkload()
	markets := slate(b)
	byBook := make(map[string][]odds.Market)
	for _, m := range markets {
		byBook[m.Book] = append(byBook[m.Book], m)
	}
	providers := make([]provider.Provider, 0, w.Books)
	for i := 0; i < w.Books; i++ {
		name := fmt.Sprintf("book-%02d", i)
		fake, err := provider.NewFake(name, byBook[name])
		if err != nil {
			b.Fatal(err)
		}
		providers = append(providers, fake)
	}
	poller, err := store.NewPoller(store.New(), time.Second, providers...)
	if err != nil {
		b.Fatal(err)
	}
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if result := poller.PollOnce(ctx); !result.OK() {
			b.Fatalf("poll errors: %v", result.Errors)
		}
	}
	b.ReportMetric(float64(len(markets)), "quotes/poll")
}
