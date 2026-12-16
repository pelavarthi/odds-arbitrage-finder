package staking

import (
	"math"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
	"sync"
	"testing"
)

func close(a, b float64) bool { return math.Abs(a-b) < 1e-9 }

func TestKellyFraction(t *testing.T) {
	// Even money at 55% true probability: edge is 10 cents per dollar,
	// and Kelly stakes that same 10% of bankroll.
	edge, err := Edge(0.55, 2.0)
	if err != nil || !close(edge, 0.10) {
		t.Fatalf("edge = %v, err = %v, want 0.10", edge, err)
	}
	f, err := KellyFraction(0.55, 2.0)
	if err != nil || !close(f, 0.10) {
		t.Fatalf("kelly = %v, err = %v, want 0.10", f, err)
	}
	// 60% at 2.10: edge 0.26, profit per unit 1.10, so f = 0.26/1.10.
	f, err = KellyFraction(0.60, 2.10)
	if err != nil || !close(f, 0.26/1.10) {
		t.Fatalf("kelly = %v, err = %v, want %v", f, err, 0.26/1.10)
	}
	// A coin flip at -110 (1.909) has no edge, so Kelly goes negative:
	// the formula's way of saying pass.
	price := 1 + 100.0/110
	f, err = KellyFraction(0.50, odds.Decimal(price))
	if err != nil || f >= 0 {
		t.Fatalf("kelly = %v, err = %v, want negative", f, err)
	}
}

func TestKellyRejectsBadInput(t *testing.T) {
	for _, p := range []float64{-0.1, 1.1, math.NaN()} {
		if _, err := KellyFraction(p, 2.0); err == nil {
			t.Errorf("probability %v accepted", p)
		}
	}
	for _, price := range []float64{1.0, 0.5, math.NaN()} {
		if _, err := KellyFraction(0.55, odds.Decimal(price)); err == nil {
			t.Errorf("odds %v accepted", price)
		}
	}
}

func TestHalfKellyKeepsMostOfTheGrowth(t *testing.T) {
	// The reason fractional Kelly is the default: half Kelly keeps
	// roughly three quarters of the growth rate with half the stake,
	// while double Kelly grows at about zero despite the real edge.
	full, _ := KellyFraction(0.55, 2.0)
	gFull, err := GrowthRate(0.55, 2.0, full)
	if err != nil {
		t.Fatal(err)
	}
	gHalf, _ := GrowthRate(0.55, 2.0, full/2)
	if gHalf < 0.7*gFull {
		t.Errorf("half-kelly growth %v, want at least 70%% of full %v", gHalf, gFull)
	}
	gDouble, _ := GrowthRate(0.55, 2.0, 2*full)
	if gDouble > 0.001 {
		t.Errorf("double-kelly growth %v, want about zero or worse", gDouble)
	}
	if _, err := GrowthRate(0.55, 2.0, 1.0); err == nil {
		t.Error("staking the whole bankroll accepted")
	}
}

func TestSizerRecommend(t *testing.T) {
	half, err := NewSizer(0.5, 0.25, 0.01)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := half.Recommend(0.55, 2.0, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Bet || !close(plan.Fraction, 0.05) || !close(plan.Stake, 50) {
		t.Errorf("plan = %+v, want half of 10%% kelly = $50 on $1000", plan)
	}
	// Stakes scale with the bankroll, so the same bet after a drawdown
	// to $400 is $20, not another $50.
	plan, _ = half.Recommend(0.55, 2.0, 400)
	if !close(plan.Stake, 20) {
		t.Errorf("stake = %v, want 20", plan.Stake)
	}
}

func TestSizerCapAndMinEdge(t *testing.T) {
	// Full Kelly here is about 23.6%, but the cap holds any single bet
	// to 5% of bankroll.
	capped, _ := NewSizer(1.0, 0.05, 0)
	plan, err := capped.Recommend(0.60, 2.10, 1000)
	if err != nil {
		t.Fatal(err)
	}
	if !close(plan.Fraction, 0.05) || !close(plan.Stake, 50) {
		t.Errorf("plan = %+v, want capped at 5%%", plan)
	}
	// A 2% edge is real but below the 3% the sizer trusts, so it
	// passes and still reports the edge it passed on.
	picky, _ := NewSizer(0.5, 0.25, 0.03)
	plan, _ = picky.Recommend(0.51, 2.0, 1000)
	if plan.Bet || plan.Stake != 0 || !close(plan.Edge, 0.02) {
		t.Errorf("plan = %+v, want a pass on a 2%% edge", plan)
	}
	// No edge at all is also a pass, never a negative stake.
	plan, _ = picky.Recommend(0.50, 1.909, 1000)
	if plan.Bet || plan.FullKelly >= 0 {
		t.Errorf("plan = %+v, want a pass with negative kelly", plan)
	}
}

func TestSizerRejectsBadConfig(t *testing.T) {
	for _, cfg := range [][3]float64{{0, 0.25, 0}, {1.5, 0.25, 0}, {0.5, 0, 0}, {0.5, 0.25, -0.01}} {
		if _, err := NewSizer(cfg[0], cfg[1], cfg[2]); err == nil {
			t.Errorf("config %v accepted", cfg)
		}
	}
	sizer, _ := NewSizer(0.5, 0.25, 0)
	if _, err := sizer.Recommend(0.55, 2.0, 0); err == nil {
		t.Error("empty bankroll accepted")
	}
}

func TestBankrollPlaceAndSettleWin(t *testing.T) {
	bank, err := NewBankroll(1000)
	if err != nil {
		t.Fatal(err)
	}
	bet, err := bank.Place(50, 2.0)
	if err != nil {
		t.Fatal(err)
	}
	stats := bank.Stats()
	if !close(stats.Balance, 950) || !close(stats.OpenStake, 50) || !close(stats.Equity, 1000) {
		t.Errorf("stats = %+v, want 950 balance, 50 open, 1000 equity", stats)
	}
	settled, err := bank.Settle(bet.ID, true)
	if err != nil {
		t.Fatal(err)
	}
	if !close(settled.Profit, 50) {
		t.Errorf("profit = %v, want 50", settled.Profit)
	}
	stats = bank.Stats()
	if !close(stats.Balance, 1050) || !close(stats.Profit, 50) || stats.Won != 1 || stats.OpenBets != 0 {
		t.Errorf("stats = %+v, want 1050 balance and 50 profit", stats)
	}
	if _, err := bank.Settle(bet.ID, true); err == nil {
		t.Error("settling the same bet twice accepted")
	}
}

func TestBankrollLossAndDrawdown(t *testing.T) {
	bank, _ := NewBankroll(1000)
	win, _ := bank.Place(100, 2.0)
	bank.Settle(win.ID, true) // balance 1100, the peak
	lose, _ := bank.Place(110, 2.0)
	settled, _ := bank.Settle(lose.ID, false)
	if !close(settled.Profit, -110) {
		t.Errorf("profit = %v, want -110", settled.Profit)
	}
	stats := bank.Stats()
	if !close(stats.Balance, 990) || !close(stats.PeakEquity, 1100) {
		t.Errorf("stats = %+v, want 990 balance off an 1100 peak", stats)
	}
	if !close(stats.Drawdown, 110.0/1100) || stats.Lost != 1 {
		t.Errorf("drawdown = %v, lost = %d, want 10%% and 1", stats.Drawdown, stats.Lost)
	}
	if !close(stats.TotalStaked, 210) || !close(stats.TotalReturned, 200) {
		t.Errorf("staked/returned = %v/%v, want 210/200", stats.TotalStaked, stats.TotalReturned)
	}
}

func TestBankrollRejectsOverstake(t *testing.T) {
	bank, _ := NewBankroll(100)
	if _, err := bank.Place(150, 2.0); err == nil {
		t.Error("stake above balance accepted")
	}
	if _, err := bank.Place(0, 2.0); err == nil {
		t.Error("zero stake accepted")
	}
	if _, err := NewBankroll(0); err == nil {
		t.Error("zero starting bankroll accepted")
	}
	// Reserved money is gone from the balance: after placing 80 of 100,
	// another 30 no longer fits even though nothing has settled.
	if _, err := bank.Place(80, 2.0); err != nil {
		t.Fatal(err)
	}
	if _, err := bank.Place(30, 2.0); err == nil {
		t.Error("second stake double-spent reserved money")
	}
}

func TestBankrollRecommendPlacesSizedBet(t *testing.T) {
	bank, _ := NewBankroll(1000)
	half, _ := NewSizer(0.5, 0.25, 0.01)
	plan, bet, err := bank.Recommend(half, 0.55, 2.0)
	if err != nil {
		t.Fatal(err)
	}
	if !plan.Bet || !close(bet.Stake, 50) || !close(bank.Balance(), 950) {
		t.Errorf("plan = %+v bet = %+v balance = %v, want a $50 bet placed", plan, bet, bank.Balance())
	}
	// A pass places nothing.
	plan, bet, err = bank.Recommend(half, 0.50, 1.909)
	if err != nil || plan.Bet || bet.ID != 0 || !close(bank.Balance(), 950) {
		t.Errorf("plan = %+v bet = %+v err = %v, want a clean pass", plan, bet, err)
	}
}

func TestBankrollDeposit(t *testing.T) {
	bank, _ := NewBankroll(1000)
	lose, _ := bank.Place(200, 2.0)
	bank.Settle(lose.ID, false)
	if err := bank.Deposit(200); err != nil {
		t.Fatal(err)
	}
	stats := bank.Stats()
	// Topping back up to 1000 is not profit and does not erase that
	// the peak was 1000 on 1200 put in.
	if !close(stats.Balance, 1000) || !close(stats.Starting, 1200) || !close(stats.Profit, -200) || !close(stats.Drawdown, 200.0/1200) {
		t.Errorf("stats = %+v, want deposit kept out of profit", stats)
	}
	if err := bank.Deposit(-5); err == nil {
		t.Error("negative deposit accepted")
	}
}

func TestBankrollConcurrentPlaces(t *testing.T) {
	bank, _ := NewBankroll(1000)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := bank.Place(10, 2.0); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	stats := bank.Stats()
	if !close(stats.Balance, 500) || !close(stats.OpenStake, 500) || stats.OpenBets != 50 {
		t.Errorf("stats = %+v, want 50 bets of 10 reserved", stats)
	}
}
