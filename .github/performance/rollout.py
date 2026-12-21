"""Record one main build and render the benchmark branch's README."""

import json
import os
from datetime import datetime, timedelta, timezone
from pathlib import Path
from statistics import median

METRICS = ("p50_seconds", "p95_seconds", "total_seconds", "works_per_second")


def aggregate(samples):
    if len(samples) != 3 or any(
        s["scenario"] != "manifests-update" or s["requests"] != 100 for s in samples
    ):
        raise ValueError("expected three manifests-update runs of 100 requests")
    return {key: median(s[key] for s in samples) for key in METRICS}


def assess(rows):
    current = rows[-1]
    cutoff = datetime.fromisoformat(current["date"]) - timedelta(days=14)
    prior = [r for r in rows[:-1] if datetime.fromisoformat(r["date"]) >= cutoff]
    if len(prior) < 5:
        return None, False
    baseline = median(r["total_seconds"] for r in prior)
    change = 100 * (current["total_seconds"] - baseline) / baseline
    previous = prior[-1]["change"]
    alert = change > 40 or (change > 20 and previous is not None and previous > 20)
    return change, alert


def record(rows, row):
    # Reruns replace their own point. Concurrent builds can finish out of order.
    rows = [r for r in rows if r["sha"] != row["sha"]] + [row]
    rows.sort(key=lambda r: r["run"])
    alerts = []
    for i in range(rows.index(row), len(rows)):
        point = rows[i]
        was_alert = point.get("alert", False)
        point["change"], point["alert"] = assess(rows[:i + 1])
        if point["alert"] and not was_alert:
            alerts.append(f'{point["sha"][:8]} took {point["total_seconds"]:.2f}s ({point["change"]:+.1f}%)')
    return rows, alerts


def dashboard(rows, repo):
    recent = rows[-30:]
    lines = [
        "# Kratix manifests rollout", "",
        "Each point is the median of three 100-request rollouts. "
        "Change compares total time with the previous 14 days (minimum five builds).",
        "", "```mermaid", "xychart-beta", '    title "Time to update all Works (seconds)"',
        "    x-axis [" + ", ".join(str(r["run"]) for r in recent) + "]",
        "    line [" + ", ".join(f'{r["total_seconds"]:.2f}' for r in recent) + "]",
        "```", "", "Run | Commit | UTC | p50 (s) | p95 (s) | Total (s) | Works/s | Change",
        "---|---|---|---:|---:|---:|---:|---:",
    ]
    for r in reversed(recent):
        change = "Warming up" if r["change"] is None else f'{r["change"]:+.1f}%'
        if r["alert"]:
            change += " 🔴"
        elif r["change"] is not None and r["change"] >= 10:
            change += " 🟠"
        lines.append(
            f'[{r["run"]}]({repo}/actions/runs/{r["id"]}) | '
            f'[{r["sha"][:8]}]({repo}/commit/{r["sha"]}) | {r["date"][:16]} | '
            f'{r["p50_seconds"]:.2f} | {r["p95_seconds"]:.2f} | '
            f'{r["total_seconds"]:.2f} | {r["works_per_second"]:.2f} | {change}'
        )
    return "\n".join(lines) + "\n"


def main():
    env = os.environ
    root = Path(env["RUNNER_TEMP"])
    history = root / "history" / "results.json"
    rows = json.loads(history.read_text()) if history.exists() else []
    samples = [json.loads((root / f"run-{i}.json").read_text()) for i in range(1, 4)]
    row = {
        **aggregate(samples),
        "samples": samples,
        "sha": env["GITHUB_SHA"],
        "date": datetime.fromisoformat(env["PUSH_DATE"]).astimezone(timezone.utc).isoformat(),
        "run": int(env["GITHUB_RUN_NUMBER"]),
        "id": env["GITHUB_RUN_ID"],
    }
    rows, alerts = record(rows, row)
    repo = f'{env["GITHUB_SERVER_URL"]}/{env["GITHUB_REPOSITORY"]}'
    history.write_text(json.dumps(rows, indent=2) + "\n")
    history.with_name("README.md").write_text(dashboard(rows, repo))
    result = "Warming up" if row["change"] is None else f'{row["change"]:+.1f}%'
    summary = f'{row["sha"][:8]} updated 100 Works in {row["total_seconds"]:.2f}s ({result})'
    print(summary)
    (root / "summary").write_text(f'{summary} · [History]({repo}/tree/perf-history)\n')
    (root / "alert").write_text(", ".join(alerts))


if __name__ == "__main__":
    main()
