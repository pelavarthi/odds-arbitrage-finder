package staking

import (
	"fmt"
	"math"
	"sync"

	"github.com/pelavarthi/odds-arbitrage-finder/internal/odds"
)

// Bet is one placed wager. Its stake leaves the balance the moment it
// is placed, so the same money can never be promised to two bets.
type Bet struct {
	ID    int
	Stake float64
	Odds  odds.Decimal
	// Payout is the total returned if the bet wins, stake included.
	Payout float64
}

// Settlement is the outcome of a settled bet. Profit is what the bet
// added to the bankroll: payout minus stake on a win, the lost stake
// on a loss.
type Settlement struct {
	Bet    Bet
	Won    bool
	Profit float64
}

// Stats is a snapshot of the bankroll. Balance is money not tied up in
// open bets; Equity adds open stakes back, which is the number drawdown
// is measured against, since an open bet has not lost anything yet.
type Stats struct {
	Starting      float64
	Balance       float64
	OpenStake     float64
	Equity        float64
	PeakEquity    float64
	Drawdown      float64
	TotalStaked   float64
	TotalReturned float64
	Profit        float64
	OpenBets      int
	Won           int
	Lost          int
}

// Bankroll tracks the money behind the bets. It is safe for concurrent
// use: the poller can find opportunities on several goroutines while
// settlements land from another.
type Bankroll struct {
	mu            sync.Mutex
	starting      float64
	balance       float64
	peakEquity    float64
	totalStaked   float64
	totalReturned float64
	open          map[int]Bet
	nextID        int
	won           int
	lost          int
}

func NewBankroll(starting float64) (*Bankroll, error) {
	if math.IsNaN(starting) || math.IsInf(starting, 0) || starting <= 0 {
		return nil, fmt.Errorf("starting bankroll must be positive, got %v", starting)
	}
	return &Bankroll{
		starting:   starting,
		balance:    starting,
		peakEquity: starting,
		open:       make(map[int]Bet),
		nextID:     1,
	}, nil
}

// Balance is the money available for new bets.
func (b *Bankroll) Balance() float64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.balance
}

// Deposit adds money from outside. It raises the peak too, so a deposit
// never looks like betting profit or masks a drawdown.
func (b *Bankroll) Deposit(amount float64) error {
	if math.IsNaN(amount) || math.IsInf(amount, 0) || amount <= 0 {
		return fmt.Errorf("deposit must be positive, got %v", amount)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.starting += amount
	b.balance += amount
	b.peakEquity += amount
	return nil
}

// Place reserves a stake and returns the open bet. A stake larger than
// the balance is rejected outright rather than partially filled, since
// a half-placed arbitrage leg is just an unhedged bet.
func (b *Bankroll) Place(stake float64, price odds.Decimal) (Bet, error) {
	if math.IsNaN(stake) || math.IsInf(stake, 0) || stake <= 0 {
		return Bet{}, fmt.Errorf("stake must be positive, got %v", stake)
	}
	if !price.Valid() {
		return Bet{}, fmt.Errorf("invalid odds %v", float64(price))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.placeLocked(stake, price)
}

func (b *Bankroll) placeLocked(stake float64, price odds.Decimal) (Bet, error) {
	if stake > b.balance {
		return Bet{}, fmt.Errorf("stake %.2f exceeds balance %.2f", stake, b.balance)
	}
	bet := Bet{ID: b.nextID, Stake: stake, Odds: price, Payout: price.Payout(stake)}
	b.nextID++
	b.balance -= stake
	b.totalStaked += stake
	b.open[bet.ID] = bet
	return bet, nil
}

// Settle closes an open bet. A win credits the full payout; a loss
// credits nothing, because the stake already left at placement.
func (b *Bankroll) Settle(id int, won bool) (Settlement, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	bet, ok := b.open[id]
	if !ok {
		return Settlement{}, fmt.Errorf("no open bet with id %d", id)
	}
	delete(b.open, id)
	profit := -bet.Stake
	if won {
		b.balance += bet.Payout
		b.totalReturned += bet.Payout
		b.won++
		profit = bet.Payout - bet.Stake
	} else {
		b.lost++
	}
	b.updatePeakLocked()
	return Settlement{Bet: bet, Won: won, Profit: profit}, nil
}

// Recommend sizes a bet with the sizer against the current balance and
// places it in one step, so the balance cannot move between sizing and
// staking. A plan with Bet false places nothing and returns no bet.
func (b *Bankroll) Recommend(sizer Sizer, probability float64, price odds.Decimal) (Plan, Bet, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	plan, err := sizer.Recommend(probability, price, b.balance)
	if err != nil || !plan.Bet {
		return plan, Bet{}, err
	}
	bet, err := b.placeLocked(plan.Stake, price)
	return plan, bet, err
}

func (b *Bankroll) Stats() Stats {
	b.mu.Lock()
	defer b.mu.Unlock()
	openStake := b.openStakeLocked()
	equity := b.balance + openStake
	drawdown := 0.0
	if b.peakEquity > 0 {
		drawdown = (b.peakEquity - equity) / b.peakEquity
	}
	return Stats{
		Starting:      b.starting,
		Balance:       b.balance,
		OpenStake:     openStake,
		Equity:        equity,
		PeakEquity:    b.peakEquity,
		Drawdown:      drawdown,
		TotalStaked:   b.totalStaked,
		TotalReturned: b.totalReturned,
		Profit:        equity - b.starting,
		OpenBets:      len(b.open),
		Won:           b.won,
		Lost:          b.lost,
	}
}

func (b *Bankroll) openStakeLocked() float64 {
	total := 0.0
	for _, bet := range b.open {
		total += bet.Stake
	}
	return total
}

func (b *Bankroll) updatePeakLocked() {
	if equity := b.balance + b.openStakeLocked(); equity > b.peakEquity {
		b.peakEquity = equity
	}
}
