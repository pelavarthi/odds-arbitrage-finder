package bench

import (
	"testing"
	"time"
)

func TestSlateIsDeterministic(t *testing.T) {
	w := DefaultWorkload()
	first, planted, err := w.Slate()
	if err != nil {
		t.Fatal(err)
	}
	second, plantedAgain, err := w.Slate()
	if err != nil {
		t.Fatal(err)
	}
	if len(first) != w.Books*w.Markets {
		t.Errorf("slate has %d markets, want %d", len(first), w.Books*w.Markets)
	}
	if planted != 10 || plantedAgain != planted {
		t.Errorf("planted %d then %d, want 10 both times", planted, plantedAgain)
	}
	for i := range first {
		if err := first[i].Validate(); err != nil {
			t.Fatalf("market %d invalid: %v", i, err)
		}
		if first[i].Outcomes[0].Odds != second[i].Outcomes[0].Odds ||
			first[i].Outcomes[1].Odds != second[i].Outcomes[1].Odds {
			t.Fatalf("market %d differs between runs with the same seed", i)
		}
	}
}

func TestEvaluateFindsEveryPlantedArbitrage(t *testing.T) {
	report, err := Evaluate(DefaultWorkload(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if report.Found != report.Planted {
		t.Errorf("found %d arbitrages, planted %d", report.Found, report.Planted)
	}
	if report.MeanProfitPercent < 5 || report.MeanProfitPercent > 8 {
		t.Errorf("mean profit %.2f%%, want roughly 6.4%% from the planted prices",
			report.MeanProfitPercent)
	}
	if report.Scan.Samples != 20 {
		t.Errorf("scan samples %d, want 20", report.Scan.Samples)
	}
	if report.Scan.P99 < report.Scan.P50 || report.Scan.Max < report.Scan.P99 {
		t.Errorf("percentiles out of order: %+v", report.Scan)
	}
	if report.ScansPerSecond <= 0 || report.MarketsPerSecond <= 0 {
		t.Errorf("throughput not derived: %+v", report)
	}
	t.Log("\n" + report.String())
}

func TestEvaluateNoFalsePositives(t *testing.T) {
	w := DefaultWorkload()
	w.ArbEvery = 0
	report, err := Evaluate(w, 5)
	if err != nil {
		t.Fatal(err)
	}
	if report.Planted != 0 || report.Found != 0 {
		t.Errorf("planted %d, found %d; vig alone must never look like an arbitrage",
			report.Planted, report.Found)
	}
}

func TestSummarizePercentiles(t *testing.T) {
	samples := make([]time.Duration, 100)
	for i := range samples {
		samples[i] = time.Duration(i+1) * time.Millisecond
	}
	got := Summarize(samples)
	if got.Samples != 100 || got.P50 != 50*time.Millisecond ||
		got.P95 != 95*time.Millisecond || got.P99 != 99*time.Millisecond ||
		got.Max != 100*time.Millisecond {
		t.Errorf("Summarize(1..100ms) = %+v", got)
	}
	if got.Mean != 50500*time.Microsecond {
		t.Errorf("mean %v, want 50.5ms", got.Mean)
	}
	if empty := Summarize(nil); empty != (Latency{}) {
		t.Errorf("Summarize(nil) = %+v, want zero", empty)
	}
}

func TestWorkloadValidation(t *testing.T) {
	for _, w := range []Workload{
		{Books: 1, Markets: 10},
		{Books: 2, Markets: 0},
		{Books: 2, Markets: 10, ArbEvery: -1},
	} {
		if _, _, err := w.Slate(); err == nil {
			t.Errorf("Slate(%+v) succeeded, want error", w)
		}
	}
	if _, err := Evaluate(DefaultWorkload(), 0); err == nil {
		t.Error("Evaluate with 0 rounds succeeded, want error")
	}
}
