import unittest

from rollout import aggregate, assess, record


class RolloutTest(unittest.TestCase):
    def test_median_ignores_a_slow_sample(self):
        samples = [
            dict(scenario="manifests-update", requests=100, p50_seconds=t / 2,
                 p95_seconds=t, total_seconds=t, works_per_second=100 / t)
            for t in (10, 100, 8)
        ]
        result = aggregate(samples)
        self.assertEqual(result["total_seconds"], 10)
        self.assertEqual(result["works_per_second"], 10)
        with self.assertRaises(ValueError):
            aggregate(samples[:2])

    def test_regression_thresholds(self):
        rows = []
        for total, expected in [
            (10, False), (10, False), (10, False), (10, False), (10, False),
            (12, False), (13, False), (13, True), (10, False), (15, True),
        ]:
            row = dict(date="2026-12-01", total_seconds=total)
            rows.append(row)
            row["change"], alert = assess(rows)
            self.assertEqual(alert, expected, rows)

    def test_warmup_and_expiry(self):
        prior = [dict(date="2026-12-01", total_seconds=10, change=None)] * 5
        current = dict(date="2026-12-15", total_seconds=20)
        self.assertEqual(assess(prior[:4] + [current]), (None, False))
        self.assertEqual(assess(prior + [current]), (100, True))
        current["date"] = "2026-12-16"
        self.assertEqual(assess(prior + [current]), (None, False))

    def test_late_result_can_confirm_a_regression_and_reruns_replace_it(self):
        def point(run, seconds):
            return dict(run=run, sha=str(run), date="2026-12-01", total_seconds=seconds)

        rows = []
        for run in range(1, 6):
            rows, _ = record(rows, point(run, 10))
        rows, alerts = record(rows, point(7, 13))
        self.assertFalse(alerts)
        rows, alerts = record(rows, point(6, 13))
        self.assertEqual(alerts, ["7 took 13.00s (+30.0%)"])
        rows, alerts = record(rows, point(6, 10))
        self.assertEqual(len(rows), 7)
        self.assertFalse(rows[-1]["alert"])
        self.assertFalse(alerts)
