# Odds Arbitrage Finder

Watches odds across sportsbooks, spots prices that disagree enough that
betting every outcome still profits, and sizes the stakes.

Go service for polling, the market store, arbitrage detection, and
staking, with Python tooling for backtesting and reports. Bookmakers
are pluggable providers with fake implementations for tests and the
demo, so nothing needs an API key or a network connection — and real
feeds (The Odds API, Kalshi's public data) plug into the same loop
when a key is available.

## The idea

Every price implies a probability: decimal odds of 2.10 imply
1 / 2.10 = 47.62%. A single book prices all outcomes so the implied
probabilities sum to more than 100% — the excess is the vig, and it is
why betting both sides at one book always loses.

Across books the picture changes. If the best price on each outcome,
taken from different books, implies less than 100% in total, covering
every outcome locks in a profit no matter who wins. That gap is an
arbitrage, and it exists only until one of the books moves its price.

Worked example, from the demo below. Three books price the same game:

| outcome | book-a | book-b | book-c | best |
|---------|--------|--------|--------|------|
| home    | 1.909  | 2.100  | 2.000  | 2.100 at book-b |
| away    | 1.909  | 1.800  | 1.950  | 1.950 at book-c |

Best implied sum: 1/2.100 + 1/1.950 = 0.4762 + 0.5128 = 0.9890, under
1. Splitting $100 in proportion to the implied probabilities —
$48.15 on home, $51.85 on away — pays $101.11 either way: $1.11
guaranteed, a 1.11% profit on the stake. The stake split is the whole
trick; equal stakes would leave one outcome paying less than $100.

## How it works

```
providers          store             compare            arbitrage
(one per book) --> poll + snapshot --> best-price  -->  detect + stake
   ^               stale excluded      tables           split
   |                                                      |
resilience                                          alert (threshold,
(retry, rate limit,                                 dedupe, cooldown)
 circuit breaker)                                         |
                                                    persist (append-only
                                                    JSONL log) --> CLI
```

- **Providers** (`internal/provider`) are where odds come from. Each
  book publishes a JSON feed, American or decimal; parsing normalizes
  to decimal odds and validates at the border, so bad input fails
  with the market and outcome named instead of surfacing as a nonsense
  price in the math. A fake provider replays canned snapshots for
  tests and the demo; a real book plugs into the same interface.
- **Resilience** (`internal/resilience`) wraps every provider:
  transient failures retry with exponential backoff and jitter,
  permanent ones (a bad API key) do not, fetch starts are spaced to
  respect each book's rate limit, and a circuit breaker stops polling
  a book that keeps failing until a probe fetch shows it is back.
- **Store** (`internal/store`) polls all books into an in-memory
  market store. Snapshots exclude anything older than a max age, so
  detection never acts on a price a book stopped honoring — a down
  book's last prices age into staleness and drop out on their own.
  Age runs on the book's own priced time (`last_update`) when the
  feed carries one, not on fetch time, so a lagging book whose
  prices stopped moving drops out even while its fetches succeed,
  and re-polling an unchanged price never makes it fresh again.
- **Compare** (`internal/compare`) lines every book's version of a
  market up into a best-price table: prices best-first per outcome,
  each book's vig stripped to a fair probability (`internal/odds`),
  and a consensus fair probability across books, so a best price can
  be judged against what the market collectively thinks.
- **Arbitrage** (`internal/arbitrage`) checks the best prices: if
  their implied probabilities sum under 1, it splits a stake across
  the legs so every outcome pays the same. Two-way and three-way
  markets both work.
- **Alert** (`internal/alert`) fires only at or above a minimum
  profit, and only once per opportunity: legs are fingerprinted, so
  repeat polls stay quiet while prices hold, a moved price alerts
  again, and a cooldown keeps a flapping price from spamming.
- **Persist** (`internal/persist`) records market snapshots and
  alerted arbitrages to an append-only JSONL log, fsynced per append.
  A crash can only tear the final line, which loading skips, and a
  restart rebuilds the market store from disk alone.
- **Staking** (`internal/staking`) sizes a single bet against a
  bankroll with fractional Kelly: full Kelly assumes the fair
  probability is exact, and it never is, so the demo stakes half.
- **Live feeds** (`internal/httpprovider`, `internal/oddsapi`,
  `internal/kalshi`, `internal/live`) poll real prices through the
  same store/compare/alert path. The Odds API returns a feed per
  bookmaker per call, so the live loop polls *sources* (many feeds)
  rather than single-book providers, each behind the resilience
  guard; Kalshi's public yes/no prices convert to decimal odds at
  the ask. A failing source never blocks the others, and a partial
  result (one sport of several answering) is used, not discarded.
- **Backtest** (`backtest/backtest.py`) replays a recorded feed in
  Python and measures arbitrage frequency and profit. It counts
  episodes, not sightings — polling twice as fast should not double
  the measured profit of the same opportunity.

## Run

```sh
go test ./...
go run ./cmd/odds
python3 -m unittest backtest.test_backtest
python3 -m backtest.backtest backtest/sample_feed.jsonl --min-profit 1
```

`go run ./cmd/odds` is the demo: three fake books, one arbitrage,
found, alerted once, persisted, restored, and queried back through
the CLI, then a Kelly-sized bet settled. It checks its own guarantees
as it goes — equal payouts on every leg, the second alert scan
sending nothing, the restored store matching what was written — and
exits nonzero if any of them break, so a clean run means the numbers
above are real, not just printed.

## Poll live feeds

```sh
ODDS_API_KEY=... go run ./cmd/odds run -sport basketball_nba
go run ./cmd/odds run -kalshi-series KXFEDDECISION -interval 30s
go run ./cmd/odds run -sport basketball_nba -once   # one poll, then exit
```

`run` polls on `-interval` (default 1m), scans the fresh snapshot,
and prints alerts as they fire; Ctrl-C stops it cleanly. Each poll
line reports stale markets and names the stale books, and `-max-age`
(default twice the interval, at least 10m) is the oldest priced
time detection will use. Each
`-sport` is one The Odds API call per poll, so the interval is a
credit decision: the free tier is 500 credits a month, and polling
one sport every minute would burn that in about eight hours. A
quota budget keeps it safe to leave running: it reads the credits
left off the API's `x-requests-remaining` header and spreads them
over the rest of the month (500 credits is a poll roughly every 90
minutes for one sport), skipping the odds source between its
allowed polls while Kalshi — free, no key — and the alert scan keep
the base cadence. A 429 backs the odds source off, honoring
`Retry-After`, without stopping detection on prices already fresh.
`-monthly-credits` sets the allowance (default 500; 0 disables the
budget and polls at the raw interval). Each poll line reports the
credits left and when the next odds poll is allowed.

## Query the log

With arguments, the same binary is a read-only CLI over the record
log. It never writes, so it is safe to run while polling continues;
at worst it misses the record being appended.

```sh
go run ./cmd/odds -log odds.jsonl markets                 # latest prices, stale marked
go run ./cmd/odds -log odds.jsonl markets -market game1-ml # + best-price table
go run ./cmd/odds -log odds.jsonl arbs -min-profit 1 -since 24h
go run ./cmd/odds -log odds.jsonl report                  # today's summary
go run ./cmd/odds -log odds.jsonl report -date 2026-12-21 -json
```

## Benchmarks

`internal/bench` generates a deterministic slate (10 books x 200
markets, an arbitrage planted in every twentieth market) and scores a
full detection scan against it: latency percentiles, throughput, and
found vs planted, so a scan is checked for correctness, not just
timed.

```sh
go test ./internal/bench/ -run '^$' -bench . -benchmem
go test ./internal/bench/ -run TestEvaluateFinds -v   # evaluation report
```

On the dev VM (numbers will differ elsewhere): one scan of 2,000
quotes takes about 2.4 ms (p95 about 3.2 ms), roughly 400 scans/s,
and finds all 10 planted arbitrages. Building the best-price tables
is nearly all of that cost; detection itself is about 0.5 us per
market, an alert scan about 67 us, and polling ten fake books into
the store about 0.94 ms. So at this scale the poll interval and the
books' own latency decide how fresh a price is, not the scan.

## Limitations

- The quota budget spreads credits evenly over the month; it does
  not yet save them for game time, when prices move most. Polling
  faster near tip-off is part of the watch-mode work still to come.
- Detection assumes the quoted prices can actually be bet at the
  computed stakes. Real books limit stakes, move prices, and
  sometimes void bets, so a found arbitrage is a price gap, not a
  guaranteed fill.
- Nothing here places bets. The system finds and sizes; acting on a
  price is a human decision.
