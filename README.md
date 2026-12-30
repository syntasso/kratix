# Kratix manifests rollout

Each point is the median of three 100-request rollouts. Change compares total time with the previous 14 days (minimum five builds).

```mermaid
xychart-beta
    title "Time to update all Works (seconds)"
    x-axis [2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15]
    line [19.28, 21.66, 20.57, 18.36, 22.81, 18.95, 16.19, 24.42, 19.95, 18.00, 20.08, 17.33, 19.30, 26.09]
```

Run | Commit | UTC | p50 (s) | p95 (s) | Total (s) | Works/s | Change
---|---|---|---:|---:|---:|---:|---:
[15](https://github.com/syntasso/kratix/actions/runs/52647997889) | [94e3adf2](https://github.com/syntasso/kratix/commit/94e3adf230f7298689d45507ad9ae1ee90561e74) | 2026-12-30T00:41 | 10.11 | 24.35 | 26.09 | 3.83 | +35.2% 🟠
[14](https://github.com/syntasso/kratix/actions/runs/51636459130) | [8b71edba](https://github.com/syntasso/kratix/commit/8b71edba4a5647d4bfb87458b92eecab22666c31) | 2026-12-24T17:40 | 7.80 | 17.70 | 19.30 | 5.18 | -1.6%
[13](https://github.com/syntasso/kratix/actions/runs/51608933042) | [f6abaa6f](https://github.com/syntasso/kratix/commit/f6abaa6fe42ebb7c699408b986a9dcc8b728eb02) | 2026-12-24T14:53 | 6.83 | 15.73 | 17.33 | 5.77 | -13.2%
[12](https://github.com/syntasso/kratix/actions/runs/51571915535) | [d2ca9b2c](https://github.com/syntasso/kratix/commit/d2ca9b2c487a061e64c3cc111094015a5667bec1) | 2026-12-24T11:06 | 8.45 | 18.42 | 20.08 | 4.98 | +2.4%
[11](https://github.com/syntasso/kratix/actions/runs/51448519074) | [5001e43d](https://github.com/syntasso/kratix/commit/5001e43da9100772cd31832de27ef9f3c430a014) | 2026-12-23T22:02 | 7.47 | 16.61 | 18.00 | 5.56 | -9.8%
[10](https://github.com/syntasso/kratix/actions/runs/51350129933) | [f693a049](https://github.com/syntasso/kratix/commit/f693a049429672c2af0d9ffe462b0d7235c985a7) | 2026-12-23T13:59 | 7.76 | 18.35 | 19.95 | 5.01 | +0.1%
[9](https://github.com/syntasso/kratix/actions/runs/51346535922) | [fc77bb95](https://github.com/syntasso/kratix/commit/fc77bb95a8312ec140c62a3db135fa90af0add68) | 2026-12-23T13:41 | 9.48 | 22.32 | 24.42 | 4.09 | +26.7% 🟠
[8](https://github.com/syntasso/kratix/actions/runs/51346440917) | [ccd9be8f](https://github.com/syntasso/kratix/commit/ccd9be8ffcce2e1011827e049c3bbca8abcd46ed) | 2026-12-23T13:40 | 6.78 | 14.99 | 16.19 | 6.18 | -18.7%
[7](https://github.com/syntasso/kratix/actions/runs/51330040000) | [91ab4e5a](https://github.com/syntasso/kratix/commit/91ab4e5ad6625633d91f94f61c70d79b0ab55a8e) | 2026-12-23T12:16 | 7.63 | 17.63 | 18.95 | 5.28 | -7.9%
[6](https://github.com/syntasso/kratix/actions/runs/51312541978) | [9a47656e](https://github.com/syntasso/kratix/commit/9a47656e4cf50662f249ea8f560ef1e44dff5c8b) | 2026-12-23T10:44 | 9.40 | 21.12 | 22.81 | 4.38 | Warming up
[5](https://github.com/syntasso/kratix/actions/runs/51107424764) | [0215bd1f](https://github.com/syntasso/kratix/commit/0215bd1f88429e9445572d47c1094845c212bca0) | 2026-12-22T16:18 | 7.32 | 16.62 | 18.36 | 5.45 | Warming up
[4](https://github.com/syntasso/kratix/actions/runs/51098451367) | [178bd472](https://github.com/syntasso/kratix/commit/178bd4722bd8524a13a76bb92ee0a2d8a0a5f998) | 2026-12-22T15:39 | 8.16 | 18.66 | 20.57 | 4.86 | Warming up
[3](https://github.com/syntasso/kratix/actions/runs/51086394041) | [e84c46b4](https://github.com/syntasso/kratix/commit/e84c46b4bcd3e5e45ac2f2350fd9d3db024e1d9a) | 2026-12-22T14:46 | 8.60 | 20.14 | 21.66 | 4.62 | Warming up
[2](https://github.com/syntasso/kratix/actions/runs/50845199319) | [a2227ffb](https://github.com/syntasso/kratix/commit/a2227ffbbdce2ce97f5f6cc883c126ec8528e2d1) | 2026-12-21T16:22 | 8.04 | 17.81 | 19.28 | 5.19 | Warming up
