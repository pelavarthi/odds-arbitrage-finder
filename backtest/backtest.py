"""Replay recorded odds and measure how often arbitrage showed up.

The live service polls books and detects arbitrage on every poll, so the
same opportunity is sighted again and again while prices hold. Counting
sightings would mostly measure the poll interval. This backtest counts
episodes instead: one continuous run of the same legs (same book and
price per outcome) in one market. A price move is a new episode, because
it is a different trade, and an arbitrage that disappears and later
returns is a new episode too.

Input is a recorded feed, one JSON snapshot per line, in the same shape
the Go providers publish, grouped by poll:

    {"at": "2026-12-19T17:00:00Z", "feeds": [
      {"book": "book-a", "markets": [
        {"id": "game1-ml", "event": "Home vs Away", "outcomes": [
          {"name": "home", "decimal": 1.91},
          {"name": "away", "american": -110}]}]}]}

Profit assumes a flat stake split across the legs of each episode, the
same split arbitrage detection uses live, so every leg pays out the same
amount whichever outcome wins. It is the profit if every leg was placed
at the recorded prices; it does not model a book moving or refusing a
leg between polls, which is exactly the gap a backtest cannot see.
"""

import argparse
import json
import math
import sys
from dataclasses import dataclass, field
from datetime import datetime


@dataclass
class Market:
    id: str
    book: str
    event: str
    # normalized outcome name -> (display name, decimal odds)
    outcomes: dict


@dataclass
class Snapshot:
    at: datetime
    markets: list


@dataclass
class Leg:
    outcome: str
    book: str
    odds: float
    stake: float


@dataclass
class Episode:
    market_id: str
    event: str
    legs: list
    implied_sum: float
    profit_percent: float
    profit: float
    first_seen: datetime
    last_seen: datetime
    sightings: int = 1

    @property
    def duration_seconds(self):
        # A lower bound: the arbitrage may have started before the poll
        # that first saw it and ended after the poll that last saw it.
        return (self.last_seen - self.first_seen).total_seconds()

    def fingerprint(self):
        return tuple(sorted(
            (leg.outcome.lower(), leg.book, leg.odds) for leg in self.legs))


@dataclass
class Report:
    snapshots: int = 0
    market_checks: int = 0
    sightings: int = 0
    episodes: list = field(default_factory=list)
    stake_per_episode: float = 100.0
    min_profit_percent: float = 0.0

    @property
    def total_staked(self):
        return self.stake_per_episode * len(self.episodes)

    @property
    def total_profit(self):
        return sum(ep.profit for ep in self.episodes)

    @property
    def roi_percent(self):
        if not self.episodes:
            return 0.0
        return self.total_profit / self.total_staked * 100

    @property
    def sighting_rate(self):
        """Share of market checks that showed a qualifying arbitrage."""
        if not self.market_checks:
            return 0.0
        return self.sightings / self.market_checks

    @property
    def episodes_per_100_checks(self):
        if not self.market_checks:
            return 0.0
        return len(self.episodes) / self.market_checks * 100

    @property
    def average_profit_percent(self):
        if not self.episodes:
            return 0.0
        return sum(ep.profit_percent for ep in self.episodes) / len(self.episodes)

    @property
    def best_profit_percent(self):
        if not self.episodes:
            return 0.0
        return max(ep.profit_percent for ep in self.episodes)

    @property
    def average_duration_seconds(self):
        if not self.episodes:
            return 0.0
        return sum(ep.duration_seconds for ep in self.episodes) / len(self.episodes)

    def episodes_by_market(self):
        counts = {}
        for ep in self.episodes:
            counts[ep.market_id] = counts.get(ep.market_id, 0) + 1
        return dict(sorted(counts.items()))


def _is_number(value):
    return isinstance(value, (int, float)) and not isinstance(value, bool)


def _decimal_odds(outcome, where):
    has_decimal = "decimal" in outcome
    has_american = "american" in outcome
    if has_decimal == has_american:
        raise ValueError(f"{where}: quote american or decimal odds, not both or neither")
    if has_decimal:
        odds = outcome["decimal"]
        if not _is_number(odds) or not math.isfinite(odds) or odds <= 1.0:
            raise ValueError(f"{where}: decimal odds must be above 1.0, got {odds!r}")
        return float(odds)
    american = outcome["american"]
    if not isinstance(american, int) or isinstance(american, bool):
        raise ValueError(f"{where}: american odds must be an integer, got {american!r}")
    if american >= 100:
        return 1 + american / 100
    if american <= -100:
        return 1 + 100 / -american
    raise ValueError(f"{where}: american odds must be at least 100 or at most -100")


def _parse_market(raw, book, where):
    market_id = raw.get("id")
    if not market_id:
        raise ValueError(f"{where}: market id is required")
    outcomes = {}
    for outcome in raw.get("outcomes") or []:
        name = (outcome.get("name") or "").strip()
        if not name:
            raise ValueError(f"{where} market {market_id!r}: outcome name is required")
        key = name.lower()
        if key in outcomes:
            raise ValueError(f"{where} market {market_id!r}: duplicate outcome {name!r}")
        odds = _decimal_odds(outcome, f"{where} market {market_id!r} outcome {name!r}")
        outcomes[key] = (name, odds)
    if len(outcomes) < 2:
        raise ValueError(f"{where} market {market_id!r}: needs at least 2 outcomes")
    return Market(id=market_id, book=book, event=raw.get("event", ""), outcomes=outcomes)


def parse_feed(text):
    """Parse recorded snapshots, one JSON object per line.

    Snapshots must be in chronological order. Sorting silently would
    hide a broken recording, and episode boundaries depend on order.
    """
    snapshots = []
    for lineno, line in enumerate(text.splitlines(), start=1):
        if not line.strip():
            continue
        where = f"line {lineno}"
        try:
            raw = json.loads(line)
        except json.JSONDecodeError as err:
            raise ValueError(f"{where}: invalid JSON: {err}") from err
        at_raw = raw.get("at")
        if not at_raw:
            raise ValueError(f"{where}: snapshot time 'at' is required")
        try:
            at = datetime.fromisoformat(at_raw.replace("Z", "+00:00"))
        except (ValueError, AttributeError) as err:
            raise ValueError(f"{where}: bad snapshot time {at_raw!r}") from err
        if at.tzinfo is None:
            raise ValueError(f"{where}: snapshot time {at_raw!r} needs a timezone")
        if snapshots and at < snapshots[-1].at:
            raise ValueError(f"{where}: snapshots out of order ({at_raw} after "
                             f"{snapshots[-1].at.isoformat()})")
        markets = []
        for feed in raw.get("feeds") or []:
            book = feed.get("book")
            if not book:
                raise ValueError(f"{where}: feed book is required")
            for raw_market in feed.get("markets") or []:
                markets.append(_parse_market(raw_market, book, where))
        if not markets:
            raise ValueError(f"{where}: snapshot has no markets")
        snapshots.append(Snapshot(at=at, markets=markets))
    if not snapshots:
        raise ValueError("recorded feed has no snapshots")
    return snapshots


def load_feed(path):
    with open(path, encoding="utf-8") as handle:
        return parse_feed(handle.read())


def _best_legs(markets, stake):
    """Best price per outcome across books, or None if no arbitrage.

    Every book must cover the same outcomes; a missing outcome is a
    hole the guarantee falls through, so it is an error, not a skip.
    """
    first = markets[0]
    seen_books = set()
    best = {}  # normalized outcome -> Leg with stake filled in later
    for market in markets:
        if market.book in seen_books:
            raise ValueError(
                f"book {market.book!r} quoted market {market.id!r} twice in one snapshot")
        seen_books.add(market.book)
        if set(market.outcomes) != set(first.outcomes):
            raise ValueError(
                f"book {market.book!r} outcomes for market {market.id!r} do not "
                f"line up with book {first.book!r}")
        for key, (name, odds) in market.outcomes.items():
            current = best.get(key)
            # Ties go to the alphabetically first book, as in compare.
            if current is None or odds > current.odds or (
                    odds == current.odds and market.book < current.book):
                best[key] = Leg(outcome=name, book=market.book, odds=odds, stake=0.0)
    legs = [best[key] for key in first.outcomes]
    implied_sum = sum(1 / leg.odds for leg in legs)
    if implied_sum >= 1:
        return None, implied_sum
    for leg in legs:
        leg.stake = stake * (1 / leg.odds) / implied_sum
    return legs, implied_sum


def run_backtest(snapshots, stake_per_episode=100.0, min_profit_percent=0.0):
    if not _is_number(stake_per_episode) or not math.isfinite(stake_per_episode) \
            or stake_per_episode <= 0:
        raise ValueError(f"stake per episode must be positive, got {stake_per_episode!r}")
    if not _is_number(min_profit_percent) or not math.isfinite(min_profit_percent) \
            or min_profit_percent < 0:
        raise ValueError(
            f"minimum profit percent must be zero or more, got {min_profit_percent!r}")

    report = Report(stake_per_episode=float(stake_per_episode),
                    min_profit_percent=float(min_profit_percent))
    active = {}  # market id -> Episode still being sighted
    for snapshot in snapshots:
        report.snapshots += 1
        by_id = {}
        for market in snapshot.markets:
            by_id.setdefault(market.id, []).append(market)
        qualifying = set()
        for market_id in sorted(by_id):
            markets = by_id[market_id]
            report.market_checks += 1
            legs, implied_sum = _best_legs(markets, report.stake_per_episode)
            if legs is None:
                continue
            profit_percent = (1 / implied_sum - 1) * 100
            if profit_percent < report.min_profit_percent:
                continue
            report.sightings += 1
            qualifying.add(market_id)
            episode = Episode(
                market_id=market_id,
                event=markets[0].event,
                legs=legs,
                implied_sum=implied_sum,
                profit_percent=profit_percent,
                profit=report.stake_per_episode / implied_sum - report.stake_per_episode,
                first_seen=snapshot.at,
                last_seen=snapshot.at,
            )
            current = active.get(market_id)
            if current is not None and current.fingerprint() == episode.fingerprint():
                current.last_seen = snapshot.at
                current.sightings += 1
            else:
                report.episodes.append(episode)
                active[market_id] = episode
        # An arbitrage that stopped qualifying, or vanished from the
        # recording, is over; if it returns it is a new episode.
        for market_id in list(active):
            if market_id not in qualifying:
                del active[market_id]
    return report


def format_report(report):
    lines = [
        f"replayed {report.snapshots} snapshots, {report.market_checks} market checks",
        f"arbitrage sightings: {report.sightings} "
        f"({report.sighting_rate * 100:.1f}% of checks)",
        f"episodes: {len(report.episodes)} "
        f"({report.episodes_per_100_checks:.1f} per 100 checks, "
        f"min profit {report.min_profit_percent:.2f}%)",
    ]
    if report.episodes:
        lines += [
            f"profit at ${report.stake_per_episode:.2f} per episode: "
            f"${report.total_profit:.2f} on ${report.total_staked:.2f} staked "
            f"({report.roi_percent:.2f}% roi)",
            f"profit percent: average {report.average_profit_percent:.2f}%, "
            f"best {report.best_profit_percent:.2f}%",
            f"average episode duration: {report.average_duration_seconds:.0f}s "
            f"(first to last sighting)",
        ]
        for market_id, count in report.episodes_by_market().items():
            lines.append(f"  {market_id}: {count} episode(s)")
        for ep in report.episodes:
            legs = ", ".join(
                f"${leg.stake:.2f} on {leg.outcome} at {leg.book} ({leg.odds:.3f})"
                for leg in ep.legs)
            lines.append(
                f"  {ep.first_seen.isoformat()} {ep.market_id}: "
                f"{ep.profit_percent:.2f}% (${ep.profit:.2f}), "
                f"{ep.sightings} sighting(s) over {ep.duration_seconds:.0f}s; {legs}")
    return "\n".join(lines)


def report_to_dict(report):
    return {
        "snapshots": report.snapshots,
        "market_checks": report.market_checks,
        "sightings": report.sightings,
        "sighting_rate": report.sighting_rate,
        "episodes": len(report.episodes),
        "episodes_per_100_checks": report.episodes_per_100_checks,
        "stake_per_episode": report.stake_per_episode,
        "min_profit_percent": report.min_profit_percent,
        "total_staked": report.total_staked,
        "total_profit": report.total_profit,
        "roi_percent": report.roi_percent,
        "average_profit_percent": report.average_profit_percent,
        "best_profit_percent": report.best_profit_percent,
        "average_duration_seconds": report.average_duration_seconds,
        "episodes_by_market": report.episodes_by_market(),
        "episode_details": [
            {
                "market_id": ep.market_id,
                "event": ep.event,
                "first_seen": ep.first_seen.isoformat(),
                "last_seen": ep.last_seen.isoformat(),
                "sightings": ep.sightings,
                "duration_seconds": ep.duration_seconds,
                "implied_sum": ep.implied_sum,
                "profit_percent": ep.profit_percent,
                "profit": ep.profit,
                "legs": [
                    {"outcome": leg.outcome, "book": leg.book,
                     "odds": leg.odds, "stake": leg.stake}
                    for leg in ep.legs
                ],
            }
            for ep in report.episodes
        ],
    }


def main(argv=None):
    parser = argparse.ArgumentParser(
        description="Replay recorded odds and measure arbitrage frequency and profit.")
    parser.add_argument("feed", help="recorded feed, one JSON snapshot per line")
    parser.add_argument("--stake", type=float, default=100.0,
                        help="flat stake split across each episode's legs (default 100)")
    parser.add_argument("--min-profit", type=float, default=0.0,
                        help="ignore arbitrages below this profit percent (default 0)")
    parser.add_argument("--json", action="store_true", help="print the report as JSON")
    args = parser.parse_args(argv)
    try:
        report = run_backtest(load_feed(args.feed),
                              stake_per_episode=args.stake,
                              min_profit_percent=args.min_profit)
    except (OSError, ValueError) as err:
        print(f"backtest: {err}", file=sys.stderr)
        return 1
    if args.json:
        print(json.dumps(report_to_dict(report), indent=2))
    else:
        print(format_report(report))
    return 0


if __name__ == "__main__":
    sys.exit(main())
