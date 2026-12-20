# Odds Arbitrage Finder

Watches odds across sportsbooks, spots prices that disagree enough that
betting every outcome still profits, and sizes the stakes.

Go service for polling, the market store, arbitrage detection, and staking,
with Python tooling for backtesting and reports. Bookmakers are pluggable
providers with fake implementations for tests, so nothing needs an API key.

## Run

```sh
go test ./...
go run ./cmd/odds
python3 -m unittest backtest.test_backtest
python3 -m backtest.backtest backtest/sample_feed.jsonl --min-profit 1
```
