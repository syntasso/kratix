#!/usr/bin/env bash
set -euo pipefail

history="$RUNNER_TEMP/history"
git worktree add --detach "$history" HEAD
git -C "$history" switch --orphan perf-history
git config user.name "github-actions[bot]"
git config user.email "41898282+github-actions[bot]@users.noreply.github.com"

# Another merge can publish while this run is measuring. Recalculate against
# its results on a rejected push, without dropping either measurement.
for attempt in 1 2 3; do
  if git ls-remote --exit-code origin refs/heads/perf-history >/dev/null; then
    git fetch --depth=1 origin refs/heads/perf-history
    git -C "$history" reset --hard "$(git rev-parse FETCH_HEAD)"
  fi
  python3 .github/performance/rollout.py
  git -C "$history" add README.md results.json
  git -C "$history" commit -m "Record manifests rollout for $GITHUB_SHA"
  if git push origin perf-history; then
    exit 0
  fi
  echo "History push attempt $attempt failed"
done
exit 1
