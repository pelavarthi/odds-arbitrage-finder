// Package bench measures how fast a full detection scan runs at slate
// scale, and checks it finds the arbitrages it should.
//
// An arbitrage only lives until a book moves its price, so the number
// that matters is not whether detection works on one market but how
// long one pass over every book and market takes: that pass, plus the
// poll interval, is the oldest a price can be when an alert fires.
// The workload here is generated, not recorded, for two reasons. It is
// deterministic (same seed, same slate), so timings are comparable
// across runs and machines. And it plants a known number of
// arbitrages, so a scan can be scored against ground truth instead of
// just timed: found should equal planted, every time.
package bench

import (
	"fmt"
	"math/rand"
	"sort"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/arbitrage"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/compare"
	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// Workload is the shape of a generated slate: Books quoting Markets
// two-way markets each. Every ArbEvery-th market has an arbitrage
// planted in it; zero means plant none, which is how the no-false-
// positive case is measured.
type Workload struct {
	Books    int
	Markets  int
	ArbEvery int
	Seed     int64
}

// DefaultWorkload is a busy slate: ten books, two hundred games, an
// arbitrage hiding in every twentieth market.
func DefaultWorkload() Workload {
	return Workload{Books: 10, Markets: 200, ArbEvery: 20, Seed: 1}
}

func (w Workload) validate() error {
	if w.Books < 2 {
		return fmt.Errorf("workload needs at least 2 books, got %d", w.Books)
	}
	if w.Markets < 1 {
		return fmt.Errorf("workload needs at least 1 market, got %d", w.Markets)
	}
	if w.ArbEvery < 0 {
		return fmt.Errorf("arb interval must not be negative, got %d", w.ArbEvery)
	}
	return nil
}

// Slate generates the workload's markets, every book's version of every
// market mixed together the way a store snapshot arrives, and reports
// how many arbitrages were planted.
//
// Each market starts from a fair home probability. A book shades both
// sides up by its vig (4-6%) with a little jitter, so the best prices
// across books still sum above 1 and no arbitrage appears by accident.
// A planted market breaks that on purpose: one book prices home 6%
// under fair implied probability and another does the same for away,
// the stale-book disagreement detection exists to catch. The best
// implied sum is then 0.94, a roughly 6.4% arbitrage.
func (w Workload) Slate() (markets []odds.Market, planted int, err error) {
	if err := w.validate(); err != nil {
		return nil, 0, err
	}
	rng := rand.New(rand.NewSource(w.Seed))
	markets = make([]odds.Market, 0, w.Books*w.Markets)
	for i := 0; i < w.Markets; i++ {
		fairHome := 0.25 + 0.5*rng.Float64()
		plant := w.ArbEvery > 0 && i%w.ArbEvery == w.ArbEvery-1
		if plant {
			planted++
		}
		for b := 0; b < w.Books; b++ {
			vig := 1.04 + 0.02*rng.Float64()
			home := fairHome * vig * (0.995 + 0.01*rng.Float64())
			away := (1 - fairHome) * vig * (0.995 + 0.01*rng.Float64())
			if plant && b == 0 {
				home = fairHome * 0.94
			}
			if plant && b == 1 {
				away = (1 - fairHome) * 0.94
			}
			markets = append(markets, odds.Market{
				ID:    fmt.Sprintf("game-%04d", i),
				Book:  fmt.Sprintf("book-%02d", b),
				Event: fmt.Sprintf("Team %d vs Team %d", i, i+1),
				Outcomes: []odds.Outcome{
					{Name: "Home", Odds: odds.Decimal(1 / home)},
					{Name: "Away", Odds: odds.Decimal(1 / away)},
				},
			})
		}
	}
	return markets, planted, nil
}

// Latency summarizes scan durations. The tail is the point: a mean
// hides the slow pass, and the slow pass is the one whose prices moved
// before the alert went out.
type Latency struct {
	Samples int
	Mean    time.Duration
	P50     time.Duration
	P95     time.Duration
	P99     time.Duration
	Max     time.Duration
}

// Summarize reduces duration samples to a Latency, using nearest-rank
// percentiles: p95 is the sample 95% of samples are at or below.
func Summarize(samples []time.Duration) Latency {
	if len(samples) == 0 {
		return Latency{}
	}
	sorted := append([]time.Duration(nil), samples...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	var total time.Duration
	for _, s := range sorted {
		total += s
	}
	at := func(p float64) time.Duration {
		rank := int(p*float64(len(sorted)) + 0.999999)
		if rank < 1 {
			rank = 1
		}
		if rank > len(sorted) {
			rank = len(sorted)
		}
		return sorted[rank-1]
	}
	return Latency{
		Samples: len(sorted),
		Mean:    total / time.Duration(len(sorted)),
		P50:     at(0.50),
		P95:     at(0.95),
		P99:     at(0.99),
		Max:     sorted[len(sorted)-1],
	}
}

// Report is one evaluation of a workload: what the scan cost, and
// whether it found what was planted.
type Report struct {
	Books   int
	Markets int
	Quotes  int // books x markets: prices examined per scan
	Planted int
	Found   int
	Scan    Latency
	// Throughput derived from mean scan time.
	ScansPerSecond   float64
	MarketsPerSecond float64
	// Profit of the arbitrages found, as a percent of stake.
	MeanProfitPercent float64
	BestProfitPercent float64
}

// Evaluate runs rounds full detection scans over the workload's slate
// and scores them. One scan is the live path minus the network:
// group every book's markets, build the best-price tables, run
// detection on each. A warmup scan runs first so one-time costs do
// not land in the samples.
func Evaluate(w Workload, rounds int) (Report, error) {
	if rounds < 1 {
		return Report{}, fmt.Errorf("rounds must be positive, got %d", rounds)
	}
	slate, planted, err := w.Slate()
	if err != nil {
		return Report{}, err
	}

	scan := func() (found int, profitSum, best float64, err error) {
		tables, err := compare.CompareAll(slate)
		if err != nil {
			return 0, 0, 0, err
		}
		for _, table := range tables {
			opp, ok, err := arbitrage.Detect(table.BestQuotes(), 100)
			if err != nil {
				return 0, 0, 0, err
			}
			if ok {
				found++
				profitSum += opp.ProfitPercent
				if opp.ProfitPercent > best {
					best = opp.ProfitPercent
				}
			}
		}
		return found, profitSum, best, nil
	}

	if _, _, _, err := scan(); err != nil {
		return Report{}, err
	}
	samples := make([]time.Duration, 0, rounds)
	var found int
	var profitSum, best float64
	for i := 0; i < rounds; i++ {
		start := time.Now()
		found, profitSum, best, err = scan()
		samples = append(samples, time.Since(start))
		if err != nil {
			return Report{}, err
		}
	}

	report := Report{
		Books:             w.Books,
		Markets:           w.Markets,
		Quotes:            len(slate),
		Planted:           planted,
		Found:             found,
		Scan:              Summarize(samples),
		BestProfitPercent: best,
	}
	if report.Scan.Mean > 0 {
		report.ScansPerSecond = float64(time.Second) / float64(report.Scan.Mean)
		report.MarketsPerSecond = report.ScansPerSecond * float64(w.Markets)
	}
	if found > 0 {
		report.MeanProfitPercent = profitSum / float64(found)
	}
	return report, nil
}

func (r Report) String() string {
	return fmt.Sprintf(
		"slate: %d books x %d markets (%d quotes)\n"+
			"arbitrages: found %d of %d planted, mean profit %.2f%%, best %.2f%%\n"+
			"scan latency over %d rounds: mean %v, p50 %v, p95 %v, p99 %v, max %v\n"+
			"throughput: %.0f scans/s, %.0f markets/s",
		r.Books, r.Markets, r.Quotes,
		r.Found, r.Planted, r.MeanProfitPercent, r.BestProfitPercent,
		r.Scan.Samples, r.Scan.Mean, r.Scan.P50, r.Scan.P95, r.Scan.P99, r.Scan.Max,
		r.ScansPerSecond, r.MarketsPerSecond)
}
