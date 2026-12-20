import io
import json
import os
import unittest
from contextlib import redirect_stderr, redirect_stdout

from backtest.backtest import (
    format_report,
    load_feed,
    main,
    parse_feed,
    report_to_dict,
    run_backtest,
)

SAMPLE = os.path.join(os.path.dirname(__file__), "sample_feed.jsonl")


def snapshot(at, books, market_id="game1-ml"):
    """books: {book: [(outcome, decimal), ...]} for one market."""
    feeds = []
    for book, outcomes in books.items():
        feeds.append({"book": book, "markets": [{
            "id": market_id,
            "event": "Home vs Away",
            "outcomes": [{"name": name, "decimal": odds} for name, odds in outcomes],
        }]})
    return json.dumps({"at": at, "feeds": feeds})


def feed(*lines):
    return parse_feed("\n".join(lines))


ARB = {"book-a": [("home", 1.91), ("away", 1.95)],
       "book-b": [("home", 2.10), ("away", 1.80)]}
NO_ARB = {"book-a": [("home", 1.91), ("away", 1.91)],
          "book-b": [("home", 1.91), ("away", 1.91)]}


class TestSampleFeed(unittest.TestCase):
    def test_sample_numbers(self):
        # game1 arbitrages at 17:01, holds at 17:02, improves at 17:03,
        # vanishes at 17:04, returns at 17:05. game2's best prices sum
        # to exactly 1 every poll, which is not an arbitrage.
        report = run_backtest(load_feed(SAMPLE), min_profit_percent=1)
        self.assertEqual(report.snapshots, 6)
        self.assertEqual(report.market_checks, 12)
        self.assertEqual(report.sightings, 4)
        self.assertEqual(len(report.episodes), 3)
        self.assertAlmostEqual(report.sighting_rate, 4 / 12)
        self.assertAlmostEqual(report.episodes_per_100_checks, 25.0)
        # 1.11% + 3.37% + 1.11% at $100 an episode.
        self.assertAlmostEqual(report.total_staked, 300.0)
        self.assertAlmostEqual(report.total_profit, 5.60, places=2)
        self.assertAlmostEqual(report.roi_percent, 1.87, places=2)
        self.assertAlmostEqual(report.best_profit_percent, 3.37, places=2)
        self.assertEqual(report.episodes_by_market(), {"game1-ml": 3})
        first = report.episodes[0]
        self.assertEqual(first.sightings, 2)
        self.assertEqual(first.duration_seconds, 60)
        self.assertAlmostEqual(report.average_duration_seconds, 20.0)


class TestEpisodes(unittest.TestCase):
    def test_repeat_sightings_are_one_episode(self):
        report = run_backtest(feed(
            snapshot("2026-12-19T17:00:00Z", ARB),
            snapshot("2026-12-19T17:01:00Z", ARB),
            snapshot("2026-12-19T17:02:00Z", ARB),
        ))
        self.assertEqual(report.sightings, 3)
        self.assertEqual(len(report.episodes), 1)
        self.assertEqual(report.episodes[0].sightings, 3)
        self.assertEqual(report.episodes[0].duration_seconds, 120)
        # Profit is counted once, not once per poll.
        self.assertAlmostEqual(report.total_profit, report.episodes[0].profit)

    def test_price_move_starts_a_new_episode(self):
        moved = {"book-a": [("home", 1.91), ("away", 1.95)],
                 "book-b": [("home", 2.20), ("away", 1.75)]}
        report = run_backtest(feed(
            snapshot("2026-12-19T17:00:00Z", ARB),
            snapshot("2026-12-19T17:01:00Z", moved),
        ))
        self.assertEqual(len(report.episodes), 2)
        self.assertGreater(report.episodes[1].profit_percent,
                           report.episodes[0].profit_percent)

    def test_return_after_disappearing_is_a_new_episode(self):
        report = run_backtest(feed(
            snapshot("2026-12-19T17:00:00Z", ARB),
            snapshot("2026-12-19T17:01:00Z", NO_ARB),
            snapshot("2026-12-19T17:02:00Z", ARB),
        ))
        self.assertEqual(len(report.episodes), 2)
        self.assertEqual(report.sightings, 2)

    def test_min_profit_filters_thin_arbitrages(self):
        # Best prices 2.01/2.01 imply 0.995 together: about 0.5% profit.
        thin = {"book-a": [("home", 2.01), ("away", 1.80)],
                "book-b": [("home", 1.80), ("away", 2.01)]}
        snapshots = feed(snapshot("2026-12-19T17:00:00Z", thin))
        self.assertEqual(len(run_backtest(snapshots).episodes), 1)
        filtered = run_backtest(snapshots, min_profit_percent=1)
        self.assertEqual(len(filtered.episodes), 0)
        self.assertEqual(filtered.sightings, 0)

    def test_stake_split_pays_the_same_on_every_leg(self):
        report = run_backtest(
            feed(snapshot("2026-12-19T17:00:00Z", ARB)), stake_per_episode=250)
        episode = report.episodes[0]
        self.assertAlmostEqual(sum(leg.stake for leg in episode.legs), 250.0)
        payouts = [leg.stake * leg.odds for leg in episode.legs]
        self.assertAlmostEqual(payouts[0], payouts[1])
        self.assertAlmostEqual(payouts[0] - 250.0, episode.profit)
        legs = {leg.outcome: leg for leg in episode.legs}
        self.assertEqual(legs["home"].book, "book-b")
        self.assertEqual(legs["away"].book, "book-a")

    def test_three_way_market(self):
        books = {"book-a": [("home", 3.10), ("draw", 3.00), ("away", 3.00)],
                 "book-b": [("home", 3.00), ("draw", 3.10), ("away", 3.00)],
                 "book-c": [("home", 3.00), ("draw", 3.00), ("away", 3.10)]}
        report = run_backtest(feed(snapshot("2026-12-19T17:00:00Z", books)))
        self.assertEqual(len(report.episodes), 1)
        self.assertEqual(len(report.episodes[0].legs), 3)
        self.assertAlmostEqual(report.episodes[0].implied_sum, 3 / 3.10)

    def test_no_arbitrage_anywhere(self):
        report = run_backtest(feed(
            snapshot("2026-12-19T17:00:00Z", NO_ARB),
            snapshot("2026-12-19T17:01:00Z", NO_ARB),
        ))
        self.assertEqual(report.sightings, 0)
        self.assertEqual(report.episodes, [])
        self.assertEqual(report.total_profit, 0.0)
        self.assertEqual(report.roi_percent, 0.0)
        self.assertIn("episodes: 0", format_report(report))


class TestParsing(unittest.TestCase):
    def test_american_odds_are_converted(self):
        line = json.dumps({"at": "2026-12-19T17:00:00Z", "feeds": [
            {"book": "book-a", "markets": [{"id": "g", "event": "H vs A", "outcomes": [
                {"name": "home", "american": 110},
                {"name": "away", "american": -110}]}]},
            {"book": "book-b", "markets": [{"id": "g", "event": "H vs A", "outcomes": [
                {"name": "home", "decimal": 1.80},
                {"name": "away", "decimal": 1.95}]}]},
        ]})
        report = run_backtest(parse_feed(line))
        self.assertEqual(len(report.episodes), 1)
        home = report.episodes[0].legs[0]
        self.assertEqual(home.book, "book-a")
        self.assertAlmostEqual(home.odds, 2.10)

    def test_outcome_names_match_ignoring_case_and_padding(self):
        books = {"book-a": [(" Home ", 1.91), ("Away", 1.95)],
                 "book-b": [("home", 2.10), ("away", 1.80)]}
        report = run_backtest(feed(snapshot("2026-12-19T17:00:00Z", books)))
        self.assertEqual(len(report.episodes), 1)

    def test_rejects_bad_recordings(self):
        cases = [
            # out of order
            [snapshot("2026-12-19T17:01:00Z", ARB),
             snapshot("2026-12-19T17:00:00Z", ARB)],
            # no timezone
            [snapshot("2026-12-19T17:00:00", ARB)],
            # decimal odds at or below 1
            [snapshot("2026-12-19T17:00:00Z",
                      {"book-a": [("home", 1.0), ("away", 1.95)]})],
            # only one outcome
            [snapshot("2026-12-19T17:00:00Z",
                      {"book-a": [("home", 2.10)]})],
            ["not json"],
            [""],
        ]
        for lines in cases:
            with self.assertRaises(ValueError, msg=lines[0][:60]):
                parse_feed("\n".join(lines))

    def test_rejects_both_odds_formats(self):
        line = json.dumps({"at": "2026-12-19T17:00:00Z", "feeds": [
            {"book": "book-a", "markets": [{"id": "g", "outcomes": [
                {"name": "home", "decimal": 2.10, "american": 110},
                {"name": "away", "decimal": 1.95}]}]}]})
        with self.assertRaises(ValueError):
            parse_feed(line)

    def test_rejects_mismatched_books(self):
        # A book missing an outcome cannot be lined up with the others.
        books = {"book-a": [("home", 1.91), ("away", 1.95)],
                 "book-b": [("home", 2.10), ("draw", 3.00)]}
        with self.assertRaises(ValueError):
            run_backtest(feed(snapshot("2026-12-19T17:00:00Z", books)))

    def test_rejects_bad_config(self):
        snapshots = feed(snapshot("2026-12-19T17:00:00Z", ARB))
        for kwargs in ({"stake_per_episode": 0}, {"stake_per_episode": -5},
                       {"min_profit_percent": -1}):
            with self.assertRaises(ValueError, msg=str(kwargs)):
                run_backtest(snapshots, **kwargs)


class TestReportOutput(unittest.TestCase):
    def test_json_dict_shape(self):
        report = run_backtest(load_feed(SAMPLE), min_profit_percent=1)
        data = report_to_dict(report)
        json.dumps(data)  # must be serializable as-is
        self.assertEqual(data["episodes"], 3)
        self.assertEqual(len(data["episode_details"]), 3)
        self.assertEqual(data["episode_details"][0]["legs"][0]["book"], "book-b")

    def test_cli(self):
        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(main([SAMPLE, "--min-profit", "1"]), 0)
        self.assertIn("episodes: 3", out.getvalue())

        out = io.StringIO()
        with redirect_stdout(out):
            self.assertEqual(main([SAMPLE, "--json"]), 0)
        self.assertEqual(json.loads(out.getvalue())["snapshots"], 6)

        err = io.StringIO()
        with redirect_stderr(err):
            self.assertEqual(main(["/nonexistent/feed.jsonl"]), 1)
        self.assertIn("backtest:", err.getvalue())


if __name__ == "__main__":
    unittest.main()
