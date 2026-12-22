# Odds Arbitrage Finder

Watches odds across sportsbooks, spots prices that disagree enough that
betting every outcome still profits, and sizes the stakes.

Go service for polling, the market store, arbitrage detection, and staking,
with Python tooling for backtesting and reports. Bookmakers are pluggable
providers with fake implementations for tests, so nothing needs an API key.
Markets and found arbitrages persist to an append-only JSONL log
(`internal/persist`), so a restart rebuilds the market store from disk and
keeps the record of what was found. The CLI (`internal/cli`) is the read
side of that log — query markets, list arbitrages, daily report — and
never writes to it, so it is safe to run while polling continues.
Providers run behind `internal/resilience`: transient failures retry with
backoff and jitter, fetches are spaced to respect each book's rate limit,
and a circuit breaker stops polling a book that keeps failing — its last
prices age into staleness, which detection already ignores, until a probe
fetch shows the book is back.

## Run

```sh
go test ./...
go run ./cmd/odds
python3 -m unittest backtest.test_backtest
python3 -m backtest.backtest backtest/sample_feed.jsonl --min-profit 1
```

## Query the log

```sh
go run ./cmd/odds -log odds.jsonl markets                 # latest prices, stale marked
go run ./cmd/odds -log odds.jsonl markets -market game1-ml # + best-price table
go run ./cmd/odds -log odds.jsonl arbs -min-profit 1 -since 24h
go run ./cmd/odds -log odds.jsonl report                  # today's summary
go run ./cmd/odds -log odds.jsonl report -date 2026-12-21 -json
```
