# System tests

These specs run against a real Kratix on kind clusters. There are two suites:

- `test/system/` tests Kratix with v1alpha1 Promises.
- `test/system/v1/` tests Kratix with v1 Promises.

```sh
make system-test                         # recreate the clusters, then run both suites
make run-system-test                     # run both suites against clusters that are already up
make run-system-test-v1                  # run only the v1 suite
make run-system-test-v1alpha1            # run only the v1alpha1 suite
GINKGO_PROCS=--procs=4 make system-test  # cap parallelism
```

The suite runs in parallel, one ginkgo process per core. On a machine with many
cores that may overload the kind apiserver. `GINKGO_PROCS` caps this.

## Measure a manifests rollout

Run the benchmark alone on a disposable Kind cluster with Kratix installed.
The context name must start with `kind-`. The benchmark temporarily enables
the cluster-wide v1 Promise API if needed.

```sh
make perf-test                                    # 100 requests on kind-platform
PLATFORM_CONTEXT=kind-bench PERF_N=10 make perf-test
```

Each run reserves the `kratix-manifests-benchmark` namespace and creates a
unique Promise and request API. Once all Works contain the blue ConfigMap,
the benchmark patches the Promise to green. It watches for the new content
on each original Work and counts each UID once. Scheduling attempts and
unscheduled status writes can affect timings. The selector matches no
Destination, so there is no downstream delivery. No pipeline Jobs run.

The table and JSON line show elapsed time from the start of the patch to the
50th percentile, 95th percentile and last observed update, plus Works per
second. Set `PERF_RESULT_PATH` to an absolute file path to save the JSON.
The `perf` build tag keeps the benchmark out of ordinary system tests.

Cleanup removes the Promise and namespace and restores the v1 serving flag.
After a hard kill, first confirm no benchmark is running. Recreate the
disposable cluster, or delete the run's `perf-…` Promise from the log, restore
the previous v1 serving flag, and remove the stale namespace with
`kubectl --context kind-platform delete namespace kratix-manifests-benchmark`
(substitute the context used for the run).

### Tracking regressions

Each push to `main` runs three 100-request rollouts on a fresh Kind cluster.
The [performance history](https://github.com/syntasso/kratix/tree/perf-history)
shows the last 30 builds with links to commits and runs. The branch's
`results.json` keeps every sample. Rerunning a build replaces its entry.

After five previous builds within 14 days, compare the median total time
with the median of the preceding 14 days' build medians. Orange marks a
slowdown of at least 10%. Red marks a slowdown over 40% or two consecutive
builds over 20% slower. A red result fails the regression job after publishing
the report, so CI Signal alerts Slack. This check runs after merge.
PR checks compile and vet the tagged benchmark and test the report logic.

## Adding a spec

Default to parallel and unlabelled. Give every resource a unique name (promise,
CRD kind, requests) and scope assertions to your own objects — an unscoped
`kubectl get workplacement` matches whatever other specs have running.

A test Destination needs `strictMatchLabels: true` and a label unique to the
spec. Without it, works from a promise with no `destinationSelectors` are
scheduled to every matching Destination, so another spec's files land in yours.

`Serial` is for specs that genuinely cannot coexist with others. Use the
following guidance for adding new specs:

| If the spec…                                                                             | Mark the top-level Describe        |
| ---------------------------------------------------------------------------------------- | ---------------------------------- |
| replaces the `kratix` ConfigMap, or restarts the controller                              | `Label("config-mutating"), Serial` |
| mutates shared state store infrastructure — Destination secrets, the Gitea repo, buckets | `Label("destination"), Serial`     |
| is Serial for some other reason (fixed names, global assertions)                         | `Serial`, no label                 |
| is in the v1 suite (`test/system/v1/`)                                                   | nothing: the suite labels every spec `promise-v1` |

Labels group specs so CI can split the suite across runners, so put them on the
top-level Describe and keep a feature's specs together.

The controller reads the `kratix` ConfigMap only at boot, so a spec that changes
it must also `restartController()`. Nothing puts the default back afterwards: a
Serial spec runs with whatever config the previous one left, and only Serial
specs are exposed, since the parallel pool always runs first. If your spec
depends on the default config, apply `assets/kratix-config.yaml` yourself.

## CI shards

In CI the suites are split into four shards via `--label-filter`, each on its
own runner with its own kind clusters:

| Shard          | Filter                                                       | Contains                                            |
| -------------- | ------------------------------------------------------------ | --------------------------------------------------- |
| `config`       | `config-mutating && !promise-v1`                             | tests that change platform-wide config              |
| `destinations` | `(destination \|\| git-recovery \|\| compound-promise) && !promise-v1` | tests that mutate shared state-store infrastructure |
| `promise-v1`   | `promise-v1`                                                 | the v1 suite, against one state store only          |
| `rest`         | `!config-mutating && !destination && !git-recovery && !compound-promise && !promise-v1` | everything else           |

The other shards run against both the bucket and the git state store. The v1
suite runs against one, because the v1 engine doesn't change the scheduler,
Destinations or state store writers.

The `rest` filter is a pure negation, so a Describe with no label always runs
there — a forgotten label can never drop a test from CI.

`Serial` serialises specs within a shard, and each shard runs on its own
clusters, so a wrong label costs shard balance, not correctness. If a shard
grows past ~15 minutes of test time, rebalance by moving whole Describes
(swap labels — never split a Describe across shards).

### Running a shard locally

```sh
GINKGO_FLAGS="--label-filter='destination || git-recovery || compound-promise'" \
  make -j4 run-system-test
```

The inner single quotes are required: the Makefile expands `GINKGO_FLAGS`
unquoted, and an unquoted `&&` in the filter is split by the shell, making
ginkgo fail with "Found no test suites".
