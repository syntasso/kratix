# Kratix manifests rollout

Each point is the median of three 100-request rollouts. Change compares total time with the previous 14 days (minimum five builds).

```mermaid
xychart-beta
    title "Time to update all Works (seconds)"
    x-axis [2]
    line [19.28]
```

Run | Commit | UTC | p50 (s) | p95 (s) | Total (s) | Works/s | Change
---|---|---|---:|---:|---:|---:|---:
[2](https://github.com/syntasso/kratix/actions/runs/50845199319) | [a2227ffb](https://github.com/syntasso/kratix/commit/a2227ffbbdce2ce97f5f6cc883c126ec8528e2d1) | 2026-12-21T16:22 | 8.04 | 17.81 | 19.28 | 5.19 | Warming up
