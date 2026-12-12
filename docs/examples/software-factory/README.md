# Promote an order service from a protected main branch

Try the release policy locally with Node 24 on Linux or macOS.

```sh
node --test docs/examples/software-factory/release.test.mjs
```

The tests run the actual [release script](release.mjs) against a temporary
executable that records traffic changes in files. They need no network,
cloud account or credentials.

## Policy in this example

A customer may correct a delivery address until fulfillment locks the order.
Stage the image produced by CI and test both sides of the lock. Route **5%**
of production traffic to that same digest. Measure the **canary alone** for
at least five minutes. Within ten minutes, require at least 100 eligible
corrections, at least 99% success and **zero address changes after lock**.
If the sample is small, missing, stale or unhealthy, restore the prior image.
Choose values appropriate to your traffic and risk. These numbers are
illustrative.

## Supply your deployment adapter

Copy `release.mjs` and `release.test.mjs` into `ci/` in your repository.
Implement an executable `./ci/release-adapter` against your deployment
system, order service and telemetry. Each call receives positional arguments.

```text
./ci/release-adapter ACTION RUN_ID GIT_SHA IMAGE [PERCENT]
```

Exit nonzero if verification fails or data is unavailable. Write diagnostics
to stderr. Except for `tip` and `unlock`, print one JSON object to stdout
with `run` equal to the release ID and `image` equal to the candidate
repository and digest, plus the fields below. Report observed state from
your system. Echoing inputs cannot verify a deployment.

| Action | Operation and additional output |
| --- | --- |
| `acquire` | Atomically reserve staging and production. Reject another owner or unresolved rollback. Persist the current production digest and traffic configuration, return the full prior image as `previous`. |
| `tip` | Print the live SHA of protected `main` as plain text. The script checks before staging, shifting traffic and promoting. |
| `stage` | Deploy the candidate to staging and confirm the running digest. |
| `accept` | Use synthetic orders. Correct the address on an unlocked order and read it back. Lock an order, try another correction, verify the documented rejection and read back the unchanged address. Return booleans `correctedBeforeLock`, `rejectedAfterLock` and `unchangedAfterLock`. |
| `canary` | Limit exposure to the supplied percentage. Verify the digest and traffic split. Return actual numeric `percent`. |
| `observe` | Wait for a complete window since this shift. Return `cohort: "canary"` plus integer `seconds`, `eligible`, `corrected` and `changesAfterLock`. Count distinct eligible requests and confirmed successful corrections. Check committed address mutations against lock times across all canary orders. Missing audit data must fail. |
| `promote` | Send all traffic to the candidate and confirm rollout and readiness. |
| `rollback` | Idempotently restore the saved production traffic and verify it. Include the actual restored image as `restored`. |
| `unlock` | Release only this run's reservation. No stdout required. |

Enforce the reservation and expected SHA at each forward mutation in the
deployment system. Refuse writes by superseded runs. A branch check alone
can race a newer merge. Allow rollback by the current owner even if main
advanced. The script limits `observe` to ten minutes and other commands to
three minutes each. It attempts rollback even when a traffic change loses
its reply. An unconfirmed restore leaves the reservation held for intervention.

A successful `acquire` exit means this run holds the reservation. An invalid
receipt then triggers an owner-checked unlock before staging. On a nonzero
exit the runner cannot assume ownership. Have the adapter release any
partial reservation or expire it through an independent recovery process.

Configure the deployment system to recover abandoned runs and page an
operator if recovery fails. A killed runner cannot execute cleanup. Ensure
the previous application can read any migrated data. Rolling back traffic
cannot undo an incorrect order update.

## Wire it into GitHub Actions

This example assumes a root Dockerfile, GHCR access, a protected production
environment and a trusted adapter that can authenticate to your deployment
system. Run your normal merge checks first. Protect the workflow and adapter
with required reviews. Keep deployment access out of pull request jobs.
Configure the deployment role for the protected repository and environment
using your provider's workload identity integration. Add any required
provider login in the release job.

```yaml
name: Release orders
on:
  push:
    branches: [main]
permissions: {}
concurrency:
  group: orders-production
  cancel-in-progress: false

jobs:
  build:
    runs-on: ubuntu-latest
    permissions:
      contents: read
      packages: write
    outputs:
      image: ${{ steps.build.outputs.image }}
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          persist-credentials: false
      - uses: actions/setup-node@8fccf151e3ba8038c300f83b40c8fd1e94f9c5ce
        with:
          node-version: 24
      - run: node --test ci/release.test.mjs
      - uses: docker/setup-buildx-action@f87e5991a6d7451dcb8d9637bfbc97413f497069
      - uses: docker/login-action@8aa5831fb8d48d8f76594c7ddde61ae58019f550
        with:
          registry: ghcr.io
          username: ${{ github.actor }}
          password: ${{ secrets.GITHUB_TOKEN }}
      - id: build
        shell: bash
        run: |
          set -euo pipefail
          name="ghcr.io/${GITHUB_REPOSITORY,,}"
          docker buildx build --push --tag "$name:$GITHUB_SHA" \
            --metadata-file "$RUNNER_TEMP/image.json" .
          digest=$(jq -er '."containerimage.digest"' "$RUNNER_TEMP/image.json")
          echo "image=$name@$digest" >> "$GITHUB_OUTPUT"

  release:
    needs: build
    runs-on: ubuntu-latest
    timeout-minutes: 50
    environment: production
    permissions:
      contents: read
      id-token: write
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
        with:
          persist-credentials: false
      - uses: actions/setup-node@8fccf151e3ba8038c300f83b40c8fd1e94f9c5ce
        with:
          node-version: 24
      - run: node ci/release.mjs
        env:
          RELEASE_IMAGE: ${{ needs.build.outputs.image }}
          GH_TOKEN: ${{ secrets.GITHUB_TOKEN }}
```

For `tip`, the adapter can run
`gh api "repos/$GITHUB_REPOSITORY/git/ref/heads/main" --jq .object.sha`.
The release job consumes the build's digest directly. Your deployment
system needs pull access to that image. GitHub environment rules still
control whether a human must approve the release job.
