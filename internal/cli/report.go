package cli

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"time"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/persist"
)

// dailyReport is one calendar day's summary of the log. Profit figures
// are on the stakes detection recorded, so they answer "what was on
// offer" rather than claiming anything was actually bet.
type dailyReport struct {
	Date          string   `json:"date"`
	Snapshots     int      `json:"snapshots"`
	Books         []string `json:"books"`
	Markets       int      `json:"markets"`
	Arbitrages    int      `json:"arbitrages"`
	AverageProfit float64  `json:"average_profit_percent"`
	BestProfit    float64  `json:"best_profit_percent"`
	TotalProfit   float64  `json:"total_profit"`
	Best          *arbOut  `json:"best,omitempty"`
}

// summarize folds the records inside [start, start+24h) into a report.
// The day boundary is the caller's location, so "today" means the
// operator's today, not UTC's.
func summarize(records persist.Records, start time.Time) dailyReport {
	end := start.AddDate(0, 0, 1)
	report := dailyReport{Date: start.Format("2006-01-02"), Books: []string{}}
	books := map[string]bool{}
	markets := map[string]bool{}
	for _, rec := range records.Markets {
		if rec.FetchedAt.Before(start) || !rec.FetchedAt.Before(end) {
			continue
		}
		report.Snapshots++
		books[rec.Market.Book] = true
		markets[rec.Market.ID] = true
	}
	for book := range books {
		report.Books = append(report.Books, book)
	}
	sort.Strings(report.Books)
	report.Markets = len(markets)

	var profitSum float64
	for _, rec := range records.Arbs {
		if rec.DetectedAt.Before(start) || !rec.DetectedAt.Before(end) {
			continue
		}
		report.Arbitrages++
		profitSum += rec.Opportunity.ProfitPercent
		report.TotalProfit += rec.Opportunity.Profit
		if report.Best == nil || rec.Opportunity.ProfitPercent > report.BestProfit {
			report.BestProfit = rec.Opportunity.ProfitPercent
			best := arbOut{rec.MarketID, rec.Event, rec.DetectedAt, rec.Opportunity}
			report.Best = &best
		}
	}
	if report.Arbitrages > 0 {
		report.AverageProfit = profitSum / float64(report.Arbitrages)
	}
	return report
}

func plural(n int, word string) string {
	if n == 1 {
		return word
	}
	return word + "s"
}

func runReport(records persist.Records, args []string, stdout, stderr io.Writer, now time.Time) int {
	fs := newFlagSet("report", stderr)
	date := fs.String("date", "", "day to report, YYYY-MM-DD (default today)")
	asJSON := fs.Bool("json", false, "machine-readable output")
	if ok, code := parseFlags(fs, args, stdout); !ok {
		return code
	}

	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	if *date != "" {
		parsed, err := time.ParseInLocation("2006-01-02", *date, now.Location())
		if err != nil {
			fmt.Fprintf(stderr, "report: bad -date %q, want YYYY-MM-DD\n", *date)
			return 2
		}
		day = parsed
	}
	report := summarize(records, day)

	if *asJSON {
		return writeJSON(stdout, stderr, report)
	}
	fmt.Fprintf(stdout, "report for %s\n", report.Date)
	fmt.Fprintf(stdout, "  snapshots recorded: %d across %d %s, %d %s\n",
		report.Snapshots, len(report.Books), plural(len(report.Books), "book"),
		report.Markets, plural(report.Markets, "market"))
	if len(report.Books) > 0 {
		fmt.Fprintf(stdout, "  books: %s\n", strings.Join(report.Books, ", "))
	}
	fmt.Fprintf(stdout, "  arbitrages found: %d\n", report.Arbitrages)
	if report.Arbitrages > 0 {
		fmt.Fprintf(stdout, "  profit: average %.2f%%, best %.2f%%, $%.2f total on recorded stakes\n",
			report.AverageProfit, report.BestProfit, report.TotalProfit)
		best := report.Best
		fmt.Fprintf(stdout, "  best: %s %s (%s), %.2f%% profit\n",
			best.DetectedAt.Format("15:04"), best.Market, best.Event,
			best.Opportunity.ProfitPercent)
		for _, leg := range best.Opportunity.Legs {
			fmt.Fprintf(stdout, "    bet $%.2f on %s at %s (%s)\n",
				leg.Stake, leg.Outcome, leg.Book, leg.Odds)
		}
	}
	return 0
}
