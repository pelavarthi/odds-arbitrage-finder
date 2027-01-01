package cli

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestRunNeedsASource(t *testing.T) {
	var stdout, stderr strings.Builder
	code := Run(context.Background(), []string{"run"}, &stdout, &stderr, time.Now())
	if code != 2 || !strings.Contains(stderr.String(), "-sport") {
		t.Fatalf("code %d stderr %q, want usage error naming -sport",
			code, stderr.String())
	}
}

func TestRunSportWithoutKeyFailsAtStartup(t *testing.T) {
	t.Setenv("ODDS_API_KEY", "")
	var stdout, stderr strings.Builder
	code := Run(context.Background(),
		[]string{"run", "-once", "-sport", "basketball_nba"},
		&stdout, &stderr, time.Now())
	if code != 1 || !strings.Contains(stderr.String(), "ODDS_API_KEY") {
		t.Fatalf("code %d stderr %q, want missing-key error",
			code, stderr.String())
	}
}

func TestRunRejectsBadFlags(t *testing.T) {
	for _, args := range [][]string{
		{"run", "-bogus"},
		{"run", "-sport", "basketball_nba,,bad"},
		{"run", "-kalshi-series", "lowercase"},
		{"run", "-interval", "0", "-kalshi-series", "KXFEDDECISION"},
		{"run", "-monthly-credits", "-1", "-sport", "basketball_nba"},
	} {
		var stdout, stderr strings.Builder
		if code := Run(context.Background(), args, &stdout, &stderr, time.Now()); code != 2 {
			t.Fatalf("%v: code %d stderr %q, want 2", args, code, stderr.String())
		}
	}
}
