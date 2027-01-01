# OpenClaw current build

Octogee uses a released OpenClaw tag or an explicitly selected main snapshot,
plus the smallest overlay justified by demonstrated product gaps. `current.json` selects
the write-once OpenClaw, Mattermost and Linux AOT archives. Build main
downloads them from the pinned release and produces an immutable,
digest-addressed image family. Building
never deploys TEST or PROD.

## Latest Gateway refresh

### January 1, 2027 daily and weekly refresh

OpenClaw 2026.12.26 at [aef006efb2d3e60792b91211bfd52d02ea061a58](https://github.com/openclaw/openclaw/commit/aef006efb2d3e60792b91211bfd52d02ea061a58)
advanced 682 commits. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/53153710213)
was cancelled before any jobs ran. The last [full green run](https://github.com/openclaw/openclaw/actions/runs/52654414488)
found at freeze passed 162 jobs and skipped 16 at `47ca4079385d`.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20270101-converged)
at `0dfbe4b956164693a89556fad3c8d3162e60321b` carries 24 commits.
Range-diff with creation factor 100 pairs all 23 prior commits against
`14236d5224b..212e899d749`, including [fork #18](https://github.com/ceckert/openclaw/pull/18).
Eleven patches are unchanged. Use the native elapsed clock, the existing
lazy cron binder and the upstream config refusal message. Keep the stricter
retained-store restoration check. The overlay has 16 fewer additions and
39 more deletions across 434 files.

[Fork #19](https://github.com/ceckert/openclaw/pull/19) adds an opt-in
convergence receipt only during namespace creation. [Cloud #2077](https://github.com/octogee-ai/octogee-cloud/pull/2077)
supplies the supervisor change. Only first preparation of a fresh isolated
home without recorded host or agent anchors requests it. Interrupted
preparation follows the normal upgrade path. Four PostgreSQL CLI cases and
the supervisor's restore and preboot checks passed.

Native controls failed lazy cron forwarding, one-minute lease expiry,
database-close scheduling and file-kind diagnostics. Native code still lacks
the PostgreSQL suspend function and Mattermost sleep module. Keep the five
sleep RPCs. The bridge now derives its drain allowance from the pool deadline.
A live query completed during suspend, all four workers drained in 903 ms
and a read after resume and second suspend passed. See the
[upstream review](#upstream-contributions) and
[retirement criteria](../../docs/openclaw-compatibility.md).

Node 26.15.1 and SQLite 3.54.1 reproduced all 11 catalogs on both trees.
The clean build, build-info, 17 isolated reload tests, three type lanes,
configuration checks, 114 npm locks, package inventory and Browser and Tool
routes passed. The 16-file plugin package changed only in metadata and
provenance. Stock npm passed five of 29 distribution checks. The vendored
and bundled copies each passed 29.

The 111-file run passed 2,570 cases across 21 shards with two expected
failures and one PostgreSQL skip. A disposable PostgreSQL 16 run covered
that skip and all six detach cases. The separate CLI, process and database checks passed on the same source. The workstation Bun
1.4.5 canary gave different SQLite virtual-table metadata in the catalog
suite. All 265 first-shard cases passed with release Node.

All four Oxlint shards and the preflight timeout check passed.
The SQLite dialect guard still reports
four physical row references in the unchanged legacy cron importer.
They detect edits after conversion. The source comment guard now reports
only the generated `state-retained-cron-custody` label, down from 153 lines.

The [Linux comparison](https://console.cloud.google.com/cloud-build/builds;region=us-central1/f6543c37-5068-4748-8fe7-b8d4b7429c76?project=octogee)
on the first candidate reproduced missing lazy imports and out-of-order
checkpoints. The patched build passed seven Bun checks and 16 planner cases.
Dropping 0007, 0009, 0010 and 0011 independently failed three, three, four
and eight checks respectively. Patch 0006 shrank by 258 lines after
[#233507](https://github.com/openclaw/openclaw/pull/233507) landed.

The [first](https://github.com/octogee-ai/octogee-cloud/actions/runs/53155260493)
and [second](https://github.com/octogee-ai/octogee-cloud/actions/runs/53157353180)
archives were superseded before publication to fix a CLI test expectation
and a shadowed name in the cron proxy. The
[first Cloud Build attempt](https://console.cloud.google.com/cloud-build/builds;region=us-central1/6ebe5353-f94f-4249-8865-1b44556acb10?project=octogee)
hit its one-hour limit after Bun recovered from a compiler abort and
produced the standard executable. Only the archive job limit changed,
from one to two hours. The [resubmission](https://console.cloud.google.com/cloud-build/builds;region=us-central1/78886043-79a1-48fa-b4b0-96c7f9382dd2?project=octogee)
passed after one built-in retry of the standard compile. Bun
`1.5.0+9749a871a` produced 88 embedded plugins. The runner now sets
`UV_THREADPOOL_SIZE=4` for the standalone compilation command. The
[same-source comparison](https://console.cloud.google.com/cloud-build/builds;region=us-central1/cf4787eb-8079-475e-b6f7-4b02108f47a1?project=octogee)
took 53m51s and the
[combined release build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/8e36b4fc-7a0e-4fb7-9f71-634076c19254?project=octogee)
took 48m58s. Both produced standard and support executables on the first attempt.
The earlier [December 31 branch build](https://github.com/octogee-ai/octogee-cloud/actions/runs/53177005744)
and [pre-convergence mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-056631282ab7-20270101)
were superseded by the combined source.

The [combined prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-0dfbe4b95616-20270101)
and all three storage generations matched their SHA-256 hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-e785778d.tgz` | `1798830705156188` | `e785778dc042476ea75d32817872c0ba44ac762506a51dce7d0153bf8703e0bb` |
| `openclaw-mattermost-fb221128.tgz` | `1798830362710497` | `fb221128c284920cd6d45ef0107536cbc9f687586791b37043a10a1ad88cbca9` |
| `openclaw-aot-aca07c6c.tgz` | `1798830660431598` | `aca07c6c9122d1d74969878477877da9da8dd34b3cd485fd6dfd875c0d0e85d4` |

The January 1 snapshot contains 305 tool-capable OpenRouter models.
Only prices changed for Gemma 4 31B, MiniMax M3.1 Flash and Mistral 5
Flash and Nano. Sync-only regeneration reproduced all five files.
The three provider manifests were unchanged. The 13 direct candidates
remain deferred pending provider and price verification.

Installer `0dba8262-9b3e-45ba-858b-48f538afc896` and PostgreSQL
`9bb0c60b-1af8-4c01-a963-4e0f251984f0` passed. Both routine catalogs
changed only in source SHA. The Cloud PR records image qualification
against the clean commit.

## Maintaining the pin

The patch inventory, what each retained patch does for the platform and what
removes it, is in [OpenClaw compatibility](../../docs/openclaw-compatibility.md).
This README is the procedure and the evidence for each refresh.

**Who updates it.** A maintainer opens one Octogee pull request that changes
`current.json` and records the [latest Gateway refresh](#latest-gateway-refresh).
Keep earlier entries in the [overlay history](#current-gateway-overlay).
Nothing updates the pin automatically. The steps below need the overlay fork,
the package bucket and the release mirror, which pull request jobs cannot
reach, so the author runs them and records the results in the pull request.

**What it pins.** `sourceSha` is the exact overlay commit the packages were
built from. `openclawObject` and `mattermostObject` name the two archives, and
`openclawSha256` and `mattermostSha256` are their full hashes; each object name
ends in the first eight characters of its hash. `releaseRepository` and
`releaseTag` name the GitHub release that mirrors both archives.

**How the source revision is verified.** The full build writes
`dist/build-info.json`, whose `commit` must equal the clean overlay checkout's
`HEAD`, and that commit is `sourceSha`. The release tag must point at the same
commit. Installing the root and Mattermost archives together must report that
build-info for core, Codex, Parallel and Mattermost alike.

**Which checks validate it.**

- Build main's "Stage the pinned OpenClaw build" step runs `fetch-release.mjs`,
  which refuses a pin without full hashes or whose object names do not match
  them, and refuses a downloaded archive whose SHA-256 differs from the pin.
  `scripts/go/openclaw/release_test.go` covers those refusals.
- The gateway base image build (`gateway/Dockerfile.base`) installs the staged
  archives and fails unless the bundled Codex and Parallel plugins install from
  the staged OpenClaw package and carry its version.
- The `go-postgres-fleet` check qualifies `fleet-controller/go/catalogs/agent-store-routines.json` and `builder-state-routines.json` against
  `sourceSha` (`scripts/ci/core-postgres.mjs`) and fails on drift.
- Kind smoke installs the resulting images and runs the shared and isolated
  gateway smokes.

## Refresh a tag or selected main snapshot

Reassess the overlay on every recut. Use the selected upstream's unpatched
Control UI/Dashboard as the functional reference, comparing the same agent,
identity, permissions and provider configuration. Prefer native behavior,
configuration and public plugin APIs; adapt Octogee consumers before extending
OpenClaw core. An existing consumer's dependency on a fork-only API is not proof
that the patch is needed.

For each retained patch, the assessment below must answer: what concrete
failure or approved incremental behavior remains after trying the native path;
why it belongs here rather than in an Octogee adapter; and what removes it.
Distinguish reproduced upstream bugs from optional product features and obsolete
integration assumptions. Features we previously built are not automatically
retained. Record upstream contribution status separately from that decision.
Adopt OpenClaw's canonical schemas and migration owners rather than maintaining
an Octogee schema fork. Keep these decisions and consumer adaptations in the
canonical recut, not a parallel runtime update path.

1. Start from current Octogee main in an isolated worktree. Fetch upstream
   OpenClaw (`origin` is `openclaw/openclaw` and `ceckert` is the overlay fork).
   Use separate OpenClaw worktrees for the native baseline and the overlay.
   For a tag, record the annotated tag object and peeled commit. For a main
   refresh, record the selected tip's exact SHA, CI run URL and job coverage.
   Check the most recent successful full CI run for context. When the operator
   selects latest main and the exact tip ran only fast checks, independently
   qualify the frozen tip and record the missing lanes.
2. Lock that full SHA before starting. Rebase only the justified overlay onto it,
   checking each changed boundary. Do not chase a moving tip during the build. Drop
   adopted behavior, unused capabilities and optimizations that change upstream
   correctness. Use native owners when files or APIs move.
   Carry every retained patch in the assessment below, including the
   [retained diagnostics](#retained-failure-diagnostics). Compare the rebased
   series with the previous one (`git range-diff <previous-upstream-base>..<previous-overlay>
   "$UPSTREAM_SHA"..<overlay-branch>`). A patch missing from the result fails the
   refresh unless this README records its removal and the evidence for it.
3. Test affected behavior, with a failing control for new bugs; run applicable
   native type, lint, generated-output and package checks. Reuse upstream
   coverage instead of copying whole suites. Keep real resource/authorization
   boundary tests even when trimming fixtures.
   Materialize both gateway classes through their real policy/pre-boot writers,
   including generated agents, and validate them against the exact built gateway.
   An isolated Doctor comparison must not need to translate default config keys;
   correct their writers during this recut instead. Keep Doctor off every boot:
   Octogee runs no automatic failed-boot repair. Explicit source repair and
   driver-artifact checks stay.
4. Commit the final source and run the full build. `pnpm build package` adds
   `clean:dist` before the same full-build steps, removing E2E/QA artifact residue. Verify
   `dist/build-info.json.commit` equals the clean checkout's HEAD. Use the
   repository-pinned package manager and frozen lockfile. `build:docker` is not
   a substitute: the full build creates the files required by `npm pack`.
5. Check open upstream contributions separately against current main. Remove
   an overlay fix once the selected base contains equivalent behavior and its
   consumer tests pass. An open PR, a merge outside the selected base, or a
   matching package version is not enough.

```bash
git fetch origin main
# Set this to the selected and qualified 40-character SHA, not FETCH_HEAD.
UPSTREAM_SHA=<selected-and-qualified-sha>
git rebase --onto "$UPSTREAM_SHA" <previous-upstream-base> <overlay-branch>
pnpm install --frozen-lockfile
pnpm tsgo:prod
pnpm check
pnpm config:channels:check
pnpm build package
git status --short
cat dist/build-info.json
```

Record incomplete or inherited failing checks precisely; never describe a
partial run as aggregate `pnpm check` success. Install `rg` on the Linux
qualification worker for the native SQLite worker check. If full-tree lint
fails, compare failures on the clean native and overlay trees and record
the remaining gaps. Keep single-purpose patches and concise evidence in the PR.

## Package and publish

Run both maintained packers **sequentially** from a clean Octogee checkout into
a fresh directory. `OPENCLAW_SKIP_BUILD=1` is only for exact source already
built in this cycle. Both packers use the same OpenClaw artifact tree. The root
packer checks every `gateway/verify-*-plugin-contract.mjs` in the tree it
runs from, so a deployment that adds plugins runs it from its overlay tree.
The SDK checks use the test package and the broker runtime check uses the
scripts package. Install their locked dependencies in the packing checkout.

```bash
pnpm install --frozen-lockfile
pnpm run build:libs
ARTIFACT_DIR=$(mktemp -d -t openclaw-current-artifacts-XXXXXX)
ROOT_TGZ=$(OPENCLAW_SKIP_BUILD=1 \
  bash gateway/openclaw-tarball/pack-fork-tarball.sh \
  /path/to/openclaw "$ARTIFACT_DIR")
MATTERMOST_TGZ=$(bash gateway/openclaw-tarball/pack-mattermost-tarball.sh \
  /path/to/openclaw "$ARTIFACT_DIR")
```

Before publication:

- Run upstream's `scripts/check-openclaw-package-tarball.mjs` on the root archive.
- Verify `vendor/npm.tgz` in the root archive and the independent global npm
  installation contain the qualified runtime bytes. The packer stages stock npm
  12.2.3 and applies [its distribution patch](npm-12.2.3.patch) to that temporary
  copy before packing. The root keeps its exact npm 12.2.3 dependency and bundles
  that patched closure in a disposable package stage; a relative tarball
  dependency cannot be resolved before global install extracts the root. The
  normal npm package inventory supplies stage files and modes, with escaping
  paths refused. Installed source dependencies remain unchanged.
  The overlay moves npm from 12.2.1 to 12.2.3. Its bundled Undici 6.29.1 and
  ip-address 10.7.5 replace both backports. The glob 13.0.6 cancellation backport follows upstream commit
  `4682e8c9babee1b385202ede36389634e12076d7`; minimatch 10.2.5 preprocessing limits
  follow `77a0f5c4b80bdc641c3c930a1d9edf5ad2db57f8`. The picomatch 4.0.5
  backport in npm's tinyglobby dependency follows upstream commit
  `c63a5bf4e61dbdb81bc41e97dc2616c30acce337` for CVE-2026-112366.
  Versions remain unchanged
  for these backports, so version-only advisory scans still report them.
  Rebuilding glob with the bundled minimatch also requires its globstar
  search bound to count the remaining components, including the current
  group. Without it, npm can include a workspace excluded by a pattern such
  as `!**/a/b/**/c/**/d`. Retire that correction when the raw and bundled
  matchers both respect the exclusion.
  Both glob public `index.min.js` bundles are regenerated from the patched closure
  with esbuild 0.27.3 using upstream `scripts/build.sh` options (`--minify
  --platform=node --bundle`, each format's `index.js`, matching `--format=cjs`
  or `--format=esm`), omitting source maps absent from npm's distribution.
  Run `node npm-distribution.test.mjs <npm-root>` against the staged and installed
  copies. The 28 raw/public CJS/ESM controls and the tinyglobby matcher control
  must pass. Reassess this patch against
  each selected npm release; retire each backport when the stock installed closure
  supplies the equivalent fix.
  Platform Dockerfiles stage npm 12.2.3 with this same distribution patch and
  run the same 29 controls before copying only the patched npm tree into runtimes;
  the patch and test bytes are platform/site release and per-image fingerprint inputs.
- Let `qualify.mjs installer` (below) install the exact root and Mattermost
  pair in one isolated npm prefix, verify installed build-info and the nested
  npm controls, and build the actual Linux `openclaw-full-plugin-installer`
  target in `gateway/Dockerfile.base`. Core, Codex, Parallel and Mattermost
  must come from the same checkout, not merely share a version. Its native
  registry refresh, bundled-trust check, source-match verification and three
  native-hook imports must pass. Recipe fixtures alone are not installed-image
  proof.
- Confirm the native prepack/postpack lifecycle leaves the source clean.

```bash
node gateway/openclaw-tarball/publish.mjs --root="$ROOT_TGZ" --mattermost="$MATTERMOST_TGZ" \
  --checkout=/path/to/openclaw --release-tag="gateway-$(git -C /path/to/openclaw rev-parse --short=12 HEAD)-$(date -u +%Y%m%d)"
```

`publish.mjs` refuses a dirty checkout, either archive whose `build-info.json`
commit is not the checkout's `HEAD`, and a Mattermost archive whose package
version differs from the root's. With `--aot` it also refuses a compiled archive
whose `manifest.json` does not record exactly the carry patches of this checkout,
and pins that list, name and SHA-256, as `aotCarryPatches`. It names each object after the first eight
characters of its full SHA-256, creates a missing object with
`--if-generation-match=0`, reuses an existing object only after reading back
its complete hash at its exact generation, and refuses a name collision instead
of overwriting. It then creates the GitHub prerelease mirror at the exact
overlay commit, or keeps an existing release only when it is a prerelease
targeting that commit,
downloads every mirror asset through the same URLs `fetch-release.mjs` uses and
checks the hashes, writes `current.json`, refreshes the OpenRouter model catalog
and its copies (`shared/types/openrouter-model-catalog.generated.ts`,
`shared/types/model-catalog-direct.ts`,
`core/go/modelcatalog/catalog.json`,
`gateway-supervisor/go/internal/prebootconfig/openrouter_catalog_data.go`, and
`llm-broker/go/internal/broker/openrouter_catalog.go`) via
`scripts/ops/refresh-models.sh`, which needs Go, checks the OpenClaw checkout's bundled
`anthropic`/`openai`/`google` manifests for newly added direct models not yet in
`scripts/go/cmd/refresh-model-catalog/direct.go`, and prints the object, generation, hash
table and `modelCatalog` summary for the PR and this README. Review any
`untrackedDirectModels` reported by `publish.mjs` before opening the cloud PR
(and run `pnpm run build:libs` so compiled `@octogee/shared` consumers pick up
the refreshed catalog). Pass `--skip-model-catalog` only when diagnosing a
publish issue offline. Never use retired `*-main.tgz` names.

A changed carry patch takes effect only once an archive built with it is pinned,
so its pull request builds the archive from its own branch and pins it too:
`gh workflow run build-openclaw-aot.yml --repo octogee-ai/octogee-cloud --ref <branch> -f source_sha=<sourceSha>`.
Merge main into that branch first, because an archive built without a patch that
is on main has to be built again. The `scripts` check fails while
`aotCarryPatches` in `current.json` differs from the patches in `aot/patches`.

Push the exact overlay branch; use `--force-with-lease` only when rewriting a
previously published branch.

After `current.json` names the new build, qualify it on Cloud Build with
`gateway/openclaw-tarball/qualify.mjs`. The three configs under
`gateway/openclaw-tarball/qualify/` are the committed harness; each submission
stages only the files its build reads and runs in project `octogee`, region
`us-central1`, as the `octogee-ci-build` service account, which reads the
staging bucket. Run the first two together, `--async`, then `qualify.mjs wait`.

```bash
node gateway/openclaw-tarball/qualify.mjs installer --from-pin --checkout=/path/to/openclaw \
  --source-sha="$SOURCE_SHA" --async
node gateway/openclaw-tarball/qualify.mjs postgres --from-pin --checkout=/path/to/openclaw \
  --source-sha="$SOURCE_SHA" --previous-object=<oldest retained root object>#<generation> \
  --previous-sha=<its source sha> --async
node gateway/openclaw-tarball/qualify.mjs wait <installer build id> <postgres build id>
```

Pass `--root="$ROOT_TGZ"` (and `--mattermost="$MATTERMOST_TGZ"` for `installer`)
instead of `--from-pin` only when qualifying unpublished local tarballs before
`publish.mjs`. With `--from-pin`, Cloud Build fetches the published archives
directly from `gs://octogee-openclaw-fork` and verifies the SHA-256 hashes from
`current.json`.

- **installer** installs the exact root and Mattermost pair in one npm prefix
  and checks that core reports the source commit and that core, Codex,
  Parallel and Mattermost report one package version, runs the 29 npm
  distribution controls on the staged and on the nested installed npm (a
  missing nested npm fails the build), then builds the real Linux
  `openclaw-full-plugin-installer` target of `gateway/Dockerfile.base`.
- **postgres** starts PostgreSQL 16 with pgvector 0.8.7 and the restricted
  `gateway_user` role, qualifies `fleet-controller/go/catalogs/agent-store-routines.json` and `builder-state-routines.json` from the
  native DDL that `qualify-store-catalog emit-ddl` in `fleet-controller/go` extracts
  from the checkout, which must be clean at `--source-sha`, and then runs the
  state pin roll. The oldest retained
  pin is the root object of the oldest pin that created any state store still
  retained in the fleet (for the November 28 roll to `5850b4f4`, that was
  `e9c9cd30`, `openclaw-fork-ff0f8c62.tgz#1794261747834210`). The build uploads
  both qualified catalogs as artifacts under
  `gs://octogee-ci-source/openclaw-refresh/<sha12>/postgres-artifacts/`.
  Commit both catalogs even when only `sourceSha` changes. Rebuild the Fleet controller.
  The state catalog covers first-use tables and applies only to the Builder global store.

The pin roll installs the old and new builds in their own npm prefixes and runs
the `TestNative` tests of `gateway-supervisor/go/internal/runtimerestore`, which
`qualify.mjs` compiles for Linux with the local Go toolchain. They reach the
disposable database the way gateways do: a non-superuser role holding only
`CONNECT, CREATE`, like the roles `fleet-controller/go/internal/controller/store.go` provisions.
`TestNativeStateRollsForwardFromTheOldestBuild` creates state with the older pin,
then writes an agent entry with the new build twice. It checks that the setup rows
survive, that `workspace_setup_state.bootstrap_deferred` is a nullable `bigint`
with no default, and that the seal changes when the column was missing or the
schema version advanced and stays stable on the second write.
`TestNativeMemoryStaysWithItsAgentThroughRebuilds` rebuilds three agents' stores
twice and checks that each agent recalls only its own notes and sessions. Both
drop their `native_*` schemas afterwards.

PR CI has no installed builds. Its `go-postgres-fleet` job (`scripts/ci/core-postgres.mjs`)
runs `TestNativeStateOpensAnOlderStore` with a restricted role against the pinned
OpenClaw checkout: it seeds a store from before `bootstrap_deferred` and opens it twice.

`pack-fork-tarball.sh` also runs `gateway/openclaw-tarball/emit-plugin-types.mjs`
to emit and compiler-verify the self-contained `@octogee/openclaw-plugin-types`
declaration package (`gateway/openclaw-plugin-types/`), publishing `exports` and
`typesVersions` for `openclaw/plugin-sdk` and every `openclaw/plugin-sdk/*`
subpath consumed by Octogee gateway extensions. `scripts/go/openclaw/extensions_test.go`
verifies manifest digests, subpath coverage, and strict `tsc --noEmit` consumer
compilation against the emitted declarations.

Gateway-edge now reads Browser resources in Go. The TypeScript projection,
generator and provenance test were retired together. Check the active route
from the cloud checkout with
`(cd gateway-edge/go && go test ./internal/edgeroutes -run 'Test.*(Browser|Tool)')`.

Hosted consumers select their workspace UI source independently of the Gateway
release. During a daily refresh, compare the candidate's consumed UI source and
adapter changes against the consumer's recorded snapshot. If that review finds
a change to shipped component behavior, presentation, or assets, qualify the
result against the complete consumer tree and open a separate product PR.
Retain the existing workspace UI and its provenance when the candidate only
changes the Gateway source, build output metadata, or source notices.

Update the Current overlay assessment below in the same Octogee PR. This README
is deliberately a gateway build input, including for artifact-only recuts.
When qualifying on Linux Cloud Build, skip a redundant local macOS
`pnpm build package` (keep focused local tests, generators and typechecks) and
run PostgreSQL 16 qualification in parallel with the Linux package build so
routine-catalog qualification and conformance overlap with packaging.
A hosted UI update can use `app/openclaw-islands/build.mjs` from its selected
clean source without a separate Control UI build.

Run focused artifact and base-image tests. Then, from the clean final
`octogee-cloud` PR head, build and qualify the complete Shared and Builder
images:

```bash
node gateway/openclaw-tarball/qualify.mjs images
```

It archives exactly `HEAD`, fetches the pinned packages through
`fetch-release.mjs`, bakes `octogee-gateway` and `octogee-gateway-builder` for
`linux/amd64` with the gateway bases built in the same run, and checks each
complete image against its real pre-boot config writer and class policy, native
`config validate`, the strict isolated Doctor comparison, the plugin registry
and bundled plugins, the three native Codex hook imports, the Skills and Memory
workers, and a Gateway `/healthz` answer. For Bun AOT, the installer verifies the
three Node imports. Each image loads bundled Codex in isolated CLI state
and verifies the embedded Codex and native-hook relay manifest entries.
Nothing is pushed: neither Build main
here nor the product's Build gateway consumes a pre-published gateway base, so
the Cloud Build id and log are the evidence. Record the build id in the PR.

Merge after final-head CI and the image qualification pass. Verify the
merge commit on main and track its Checks, Build main and Kind smoke runs
separately before opening the downstream `octogee` pin PR so downstream checks
reuse `octogee-cloud` Checks results.

Once Octogee's independent Gateway publisher is available, dispatch the build
workflow with the verified cloud SHA:

```sh
gh workflow run gateway-release.yml --repo octogee-ai/octogee --ref main -f platform_sha=<verified-cloud-sha>
```

Track `Build gateway` for the hosted Gateway and Builder release. It consumes
the qualified stock images on GHCR, publishes the existing release manifest
under the Cloud SHA, and triggers `Build cloud VM` after success. Keep the
hosted workspace UI snapshot on its own source and send meaningful UI changes
through a separate product PR. Operators can select the published release SHA
once the workflow qualifies it.

## Current Gateway overlay

### December 31 daily refresh

OpenClaw 2026.12.24 at [`14236d5224b4df58a37d524d09a047a7895ef785`](https://github.com/openclaw/openclaw/commit/14236d5224b4df58a37d524d09a047a7895ef785)
advanced 635 commits. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/52978957220)
was cancelled before any jobs ran. The last [full green run](https://github.com/openclaw/openclaw/actions/runs/52654414488)
found at freeze passed 162 jobs and skipped 16 at `47ca4079385d`.

[The overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261231)
at `61abc324b4a119ffc232fe48a72273c0f3b6f579` retains 22 commits.
Against `6e9bb01f2cc..3b167458d00`, range-diff with creation factor 100
pairs all 22, including regenerated inventories. Fourteen are unchanged.
Keep native deferred restart rollback, agent name changes, cron timer
failures, channel routing and the new recovery descriptor. Drop redundant
publication work and the superseded npm 12.2.1 exception. The diff shrank
by one file, 100 additions and 57 deletions. Stock npm 12.2.3 passed five
of 29 distribution controls. The packed npm passed all 29.

Native code failed the abandoned one-minute lease control and lacks the
PostgreSQL suspend function and Mattermost sleep module. Keep the five
operator methods and current membership checks. See the [upstream review](#upstream-contributions)
and [retirement criteria](../../docs/openclaw-compatibility.md).

Node 26.15.1 with SQLite 3.54.1 reproduced all 11 catalogs on native and
overlay. The package build, build-info, isolated reload suite (17), three
type lanes, config checks, archive inventory, Browser and Tool routes and
plugin declarations passed. After packing restored the manifest, all 114
locks and the outstanding focused tests passed. All 111 focused files,
the six extra process and integration files and five database files had
passing runs. PostgreSQL reruns covered the three database-dependent skips.

Aggregate preflight still flags four physical row identifiers in legacy
cron import and the four-second bridge drain inside a five-second budget.
Both files match the previous pin. Oxlint shards passed. The comment guard
reports 153 lines against the frozen base. None also appeared in the direct
comparison with the previous pin.

[Linux AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/52980819672)
uses Bun `1.5.0+9749a871a`, 88 embedded plugins and seven carry patches.
0006 preserves the native clock export used by the read worker. The extra
Linux run `c1b1002d-ff2d-4810-b82a-acb6f01cf281` hit planner timing failures
with direct Vitest. Run `14308571-fe78-46d2-a5a3-4e60001bf72e` passed all
16 planner tests through the project worker compiler and seven direct Bun
controls at unchanged timeouts.

The [prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-61abc324b4a1-20261231)
assets and all three storage generations matched their SHA-256 hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-a7231cb1.tgz` | `1798729817279714` | `a7231cb1784ef92b6961767a0dbe454d6653ade010c0a9f57ba21d054cc1a38d` |
| `openclaw-mattermost-8c2d199c.tgz` | `1798729471376112` | `8c2d199ca152c44cb43862421e920d8f8be9fd68d4e218bb06cc5279452f33e3` |
| `openclaw-aot-e1a9e9ab.tgz` | `1798729778179819` | `e1a9e9ab89c6e7bddd495f2fd7248f6d79b58c97bf6390006908a381208d5b2a` |

The December 31 OpenRouter snapshot contains 304 tool-capable models.
Codestral 2508 left the snapshot. Five prices and two output limits changed.
Sync-only regeneration reproduced the TypeScript and Go mirrors. Keep the
13 direct candidates deferred pending provider and pricing verification.

Installer `b28672d4-c000-401e-94b8-0f7018ed76ff` and PostgreSQL
`4ffba751-80ca-4b69-a345-c194c03e4d48` passed, including the state roll
from `e9c9cd30ff6d` and agent memory isolation. The agent catalog changed
only in provenance. The Builder catalog adds two index fingerprints,
`idx_meeting_transcript_sessions_id` and `idx_state_leases_expiry`,
for [upstream's schema 43 withdrawal](https://github.com/openclaw/openclaw/pull/236485).
See the Cloud PR for the final image build.

### December 30 native Mattermost turn context

The [Linux AOT build](https://github.com/octogee-ai/octogee-cloud/actions/runs/52807611159)
uses the [daily refresh](#december-30-daily-refresh) source `3b167458d007`
and the same 88 embedded plugins. The seventh carry patch,
[0011](aot/patches/0011-mattermost-run-post-context.patch), preserves the
triggering post and thread root for a human message. The hosted chat hook
passes both to Edge so it can check who asked a question even when several
threads share a channel session. The [compatibility table](../../docs/openclaw-compatibility.md)
records when to remove the patch.

The [prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-3b167458d007-20261230-ops1)
uses the same root and Mattermost packages. The embedded Mattermost connector
changes in the compiled runtime. The publisher checked the full SHA-256 of
each storage generation and each release asset against `current.json`.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-d2ff9d47.tgz` | `1798649416363674` | `d2ff9d4747aceb2e783031fbf0b4f3331ecf57dcb62c5abc0632c2f819df836d` |
| `openclaw-mattermost-479afd68.tgz` | `1798646069060094` | `479afd68771b5d906b3e32c68ccbdfd6da1a2e3dd9bd63aac5cbad23966c7740` |
| `openclaw-aot-9851db46.tgz` | `1798656166617286` | `9851db464ab704a1be988cb0b82a1f991bba3d8759176f4084d5f5fcdc39d566` |

Installer `863abf0b-3771-4948-8dde-7254ff4dcbb3` and PostgreSQL `bdb1ba7c-c3dd-4287-a62a-f87f12e6bfcd`
passed on the published package pair and the oldest retained state
baseline `e9c9cd30ff6d`. See the Cloud PR for final image qualification.

### December 30 daily refresh

OpenClaw 2026.12.23 at [`6e9bb01f2cc7557a3a9725d5a2ef4d6d514e43c5`](https://github.com/openclaw/openclaw/commit/6e9bb01f2cc7557a3a9725d5a2ef4d6d514e43c5)
advanced 701 commits. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/52767797470)
passed security-fast and skipped 46 jobs. The [last full green run](https://github.com/openclaw/openclaw/actions/runs/52654414488)
at `47ca4079385d` passed 162 and skipped 16.

[The overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261230)
at `3b167458d0072134cf832ba9cc408e0e40cd5718` has 22 commits.
Against `558f737ed2fe..79e2f8936635`, range-diff pairs 20, drops
the spawn wrapper (`4b73682ddd6`) and adds npm 12.2.3 with its lock policy. Native code
already clears only the owning broker and passed all four startup tests.
Native reader admission passed both PostgreSQL controls. Native #217567
passed all six cold-storage controls, retiring AOT 0005. Six Linux patches
remain. Retain glob, minimatch and picomatch only in the npm patch.
Stock passed 10 of 29 controls. The previous patch passed 25 and included
a workspace that an ignore rule excluded. Count the remaining path
components from each globstar group. All 29 controls now pass.

Schedule transfer now uses native #233230 to retire old sign-ins. Preserve
the requesting profile and scope limit without recapturing credentials.
Retain native Doctor numeric owner recovery, per-post Mattermost receipt
kinds and auth recovery. Drop fork workflow timings from the watcher change.

Prepack rejected the 12.2.3 bundle on the first cut. The lock generator
now verifies the locked npm archive with exact bundled versions for
minimatch 10.2.5, tar 7.5.22 and ip-address 10.7.5. The root lock and
106 generator tests passed. [The first Linux build](https://github.com/octogee-ai/octogee-cloud/actions/runs/52773429775)
was cancelled when that cut was superseded.

Node 24.24.0 and 26.15.1 (SQLite 3.54.1) reproduced all 11 catalogs on
native and overlay. Clean package build and build-info, 17 isolated reload
tests and 490 focused tests across 34 files passed, including all 14
sleep/wake tests. Production, scripts and root test types, all three config
checks, 114 npm locks, package inventory and 406 source format checks passed.

Aggregate preflight still flags four SQLite `rowid` uses in legacy schedule
import and the 4-second PostgreSQL drain in `bridge.worker.ts`. Both files
match the previous pin. The importer preserves physical row identity.
Worker cleanup has a 5-second outer deadline. Oxlint shards passed. Aggregate
lint flags 155 comments against upstream. None of those lines also failed
the direct comparison against the previous pin. No guard was disabled.

[Linux AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/52776577312)
passed with 88 embedded plugins. The [prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-3b167458d007-20261230-r2)
and storage readbacks matched.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-d2ff9d47.tgz` | `1798649416363674` | `d2ff9d4747aceb2e783031fbf0b4f3331ecf57dcb62c5abc0632c2f819df836d` |
| `openclaw-mattermost-479afd68.tgz` | `1798646069060094` | `479afd68771b5d906b3e32c68ccbdfd6da1a2e3dd9bd63aac5cbad23966c7740` |
| `openclaw-aot-2bb157f7.tgz` | `1798646350821845` | `2bb157f71e82763b8ce1f8010ed00e6fcf5d5bcc01aeaaf9a5869ca5145f8038` |

The December 30 OpenRouter snapshot retains 305 models. Six prices changed.
Qwen3 30B A3B Instruct 2507 now allows 65,536 output tokens, down from
131,072. TypeScript and Go mirrors are in sync. The same 13 direct models
remain deferred pending pricing and availability verification.

The first pin passed installer `1e3e0ae3-5203-4a2c-91da-d9478f506ac3`, PostgreSQL
`0b9d9a30-1bd8-434e-8f34-2d8c472945d0` and images
`821b1b3e-2494-4071-8948-90d37ae1c2eb`. The workspace exclusion fix
supersedes that root.

The corrected root passed installer `a8105921-1a39-408f-b5da-ea1e076f36ff`
and PostgreSQL `e3881011-4864-4002-83c9-59bc24d31b23`. The oldest retained
pin was `e9c9cd30ff6d`. Both qualified routine catalogs changed only
their source commit. See the refresh PR for image qualification against
its final commit.

### December 30 config reload recovery

We kept the same [OpenClaw 2026.12.21](https://github.com/openclaw/openclaw/commit/558f737ed2fe4f50313fdbc2fd2ca3d397c6515d)
base as [December 28](#december-28-refresh), with the same upstream CI results.
Range-diff preserves the 20 overlay commits through `3e5b88ccb172`.
[Fork #17](https://github.com/ceckert/openclaw/pull/17) brings
`gateway-refresh-20261228-qualified` to 21 commits at
`79e2f8936635743abeb78aa25ec32fa9f297e6f2`. The config watcher renews a
one-minute lease. All other lease durations stay unchanged. With
[supervisor recovery](https://github.com/octogee-ai/octogee-cloud/pull/1963),
two TEST moves into a populated gateway cut over 64 and 65 seconds after
PostgreSQL eviction. The supervisor alone took 305 seconds.

The isolated reload suite passed 17 tests and the focused run passed 231.
All 11 SQLite catalogs matched. The [Linux build](https://github.com/octogee-ai/octogee-cloud/actions/runs/52649646832)
retained seven carry patches and verified 8,040 runtime files. Root and
Mattermost build-info matched. SDK declarations and hosted UI inputs
were unchanged. The [prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-79e2f8936635-20261230)
and all three write-once objects matched on readback.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-382989cc.tgz` | `1798594528114275` | `382989cc215f164abb389b23821f4eb31b1ca3b1db3911981706c0f83f042c85` |
| `openclaw-mattermost-5e79ad70.tgz` | `1798594191544822` | `5e79ad70b310332525de90196be8b30929a21542b703471ab1a51873a5745123` |
| `openclaw-aot-e94b90de.tgz` | `1798594493242912` | `e94b90de16f487a12b6167b505418a0bcd2a23ade9fab21ac2ddcf3a5c5f6f53` |

The December 30 OpenRouter snapshot keeps 305 tool-capable models.
Pricing changed for six models and the Tencent HY4 Flash output limit rose from
471,859 to 943,718 tokens. The Go mirrors are in sync and the same 13
direct models remain deferred.

- [Installer e3822228-36ae-42fa-8658-7fcbc4f4d6cb](https://console.cloud.google.com/cloud-build/builds;region=us-central1/e3822228-36ae-42fa-8658-7fcbc4f4d6cb?project=octogee)
  passed all 25 staged and installed checks and the Linux plugin install.
- [PostgreSQL f3b9f1b2-516e-47da-b099-018576f87a54](https://console.cloud.google.com/cloud-build/builds;region=us-central1/f3b9f1b2-516e-47da-b099-018576f87a54?project=octogee)
  passed the retained-state upgrade. Both routine catalogs changed only
  in source SHA. The first local preflight rejected the old pin before
  submission. The PR records image qualification on the final commit.

### December 28 refresh

[OpenClaw 2026.12.21](https://github.com/openclaw/openclaw/commit/558f737ed2fe4f50313fdbc2fd2ca3d397c6515d)
advanced 593 commits from `d6ec52f5cc1a`. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/52441209022)
passed only `security-fast` and skipped 46 jobs, including build, platform
and test lanes. The [last full green run](https://github.com/openclaw/openclaw/actions/runs/52285053290)
at `ce03e7daeabd` passed 162 jobs and skipped 16.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261228-qualified)
at `3e5b88ccb17247d204df5b2ceea0258452250185` went from 40 commits to 20.
Range-diff against `d6ec52f5cc1a..8b43a65cd9d1` paired 19 and split spawn
broker startup out of old patch 7. The 21 unpaired commits are accounted for below.

- Drop 16 and 23 (#226727). We reproduced the [APFS report](https://github.com/openclaw/openclaw/pull/226727#issuecomment-8124668416)
  on Node 24.24.0. After a missing sibling warmed the parent cache, both
  a case variant and a decomposed Unicode path failed nested plugin
  containment. Native and the final fork accepted both. Avoiding two
  realpath calls does not justify rejecting valid plugins.
- Drop 17 (#230560). The [reviewed workload](https://github.com/openclaw/openclaw/pull/230560)
  still makes 14 registry, input and manifest loads each on a live seventh
  workspace addition. Median cold six-workspace resolution grew from 1,017 to
  1,178 ms. Native keeps the cheaper input-only path.
- Fold 11 and 35 into session admission, 18 into native cron reads, 19 into
  drain recovery, 20 into memory retirement, 24 into Mattermost delivery,
  31 into wake replay, 32 into config recovery and 36 into database creation.
  [Fork #16](https://github.com/ceckert/openclaw/pull/16) at `c1f4ef87409b`
  adds the missing stale-witness assertions.
- Fold 13 into state and config fixtures, 33 into the matching feature tests
  and database handler, 34 into PostgreSQL docs, 37 into desktop admission,
  39 into workspace visibility and 40 into scheduler reads.
- Cancel 25 against the already native #207806 code.
  Distribute 26 and 38 between agent authoring and generated files. Native
  #167431 owns channel stop and sibling isolation. Remove the unused startup
  helper, duplicate strict-stop fixture, unused reload ownership and team
  channel helpers, unused OpenShell alias and second, unwired cron.get handler.

Both trees matched 11 SQLite catalogs with Node 24.24.0 and 26.15.1
(SQLite 3.54.1). The worker inventory has 864 files and 3,079 calls.
Config retains the same 18 Mattermost and 12 OpenShell paths over native.

On native OpenClaw, the reviewed #230576 controls failed all 12 active
or retry cases. #230523 left the file watcher and two recovery timers
running. The [contribution
table](#upstream-contributions) records all 16 heads and their reviews.

AOT 0006 now includes the reviewed local time, failed wait and Linux clock
changes. Retire 0008. It only logged schema invalidation callers and had
no fleet consumer. The admission and recovery fixes live in 0007 and 0009.
The other six AOT patches apply without changes.

The initial rebase omitted a native reload type import. Restoring it fixed
declaration generation. We cancelled [AOT 52444290003](https://github.com/octogee-ai/octogee-cloud/actions/runs/52444290003)
after reproducing #226727 and [AOT 52444882023](https://github.com/octogee-ai/octogee-cloud/actions/runs/52444882023)
after core lint flagged the #230576 test. The final test waits for the
single outstanding wake. Both earlier packages stayed unpublished.

The clean pnpm 12.15.0 package build matched HEAD. All 17 isolated
reload tests passed at their native timeout. The 1,118 focused passes
included all 14 sleep/wake tests and 34 selected waiting-writer tests.
Both gateway classes validated with generated agents, the class policy
and supervisor preboot patches. Offline Doctor changed no config values
on disposable PostgreSQL 16. The macOS fixture staged the image's resolver
wrapper under its scratch root.

Production, script and test-root types, lint, format, policy, config
generators, session identity and the worker inventory passed. All 314 lint
warnings were outside the diff. Preflight failed only on four existing
[`rowid` references](https://github.com/ceckert/openclaw/blob/3e5b88ccb17247d204df5b2ceea0258452250185/src/cron/store/migration-legacy.ts#L85-L94).
Doctor fingerprints the physical rows in both retained SQLite cron tables
in order to detect changes after conversion. The importer is unchanged
from the prior pin. No guard was relaxed.

The [Linux x64 AOT archive](https://github.com/octogee-ai/octogee-cloud/actions/runs/52447555728)
matched all seven carry digests, 8,040 runtime files and 88 embedded plugins.
On stock Bun 1.5.0 the unpatched Linux clock failed checkpoint ordering.
The patched clock passed rollback and unavailable-libc probes under x64
emulation. A literal lazy import dropped from one compiler load to zero.
The standalone invocation check improved from three to four of four.
Native controls failed concurrent discovery, planner admission, projection
recovery and wake assertions. The native wake control stalled after three
failures and was stopped.

The patched source passed 119 focused tests, 322 schema checks and 74
PostgreSQL cases, including actual CLI reattachment and both retained-health
config paths skipped in the ordinary run. The SQLite-only outbound case ran
in the ordinary suite. Canonical, Workboard and Logbook schemas matched.

Root and Mattermost build-info matched. Plugin contracts, broker runtime,
channel smoke, package integrity and Go Browser/Tool tests passed.
SDK declarations are identical. Only package metadata and provenance
changed. Stock npm 12.2.1 failed 17 of 25 controls. Both packaged copies
passed all 25.

[Prerelease gateway-3e5b88ccb172-20261228](https://github.com/ceckert/openclaw/releases/tag/gateway-3e5b88ccb172-20261228)
and all three write-once objects matched on readback.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-179a01f6.tgz` | `1798520645617642` | `179a01f6170b2cde7ac9968a482f4dc2f1dd6aaae8e7379b8ef7e70a142cd4a8` |
| `openclaw-mattermost-3897ab50.tgz` | `1798520340971524` | `3897ab509eef5db26b390398b24f8cc096164161b1b2389c36f175b31d41e53e` |
| `openclaw-aot-46d70a58.tgz` | `1798520621179430` | `46d70a5850085b28e7cb559615eaf78337c8c9ea88bb78c21be5766e8dbc2c19` |

The December 29 UTC OpenRouter snapshot has 305 tool-capable models.
TypeScript and broker listings dropped from 307 to 305, losing
`google/gemini-2.5-pro-preview` and `google/gemini-3.1-flash-lite-preview`.
[Agent selection](../../scripts/go/cmd/refresh-model-catalog/render.go#L75-L88)
already excluded Flash Lite Preview, so core and preboot fell from 306 to
305. All four OpenRouter ID sets match after regeneration. The same 13 deferred direct models are unchanged from
the previous pin. No new IDs or direct pricing changes were added.

Installer and PostgreSQL passed on the first attempt.

- [Installer da662ee5-0aad-439c-ae8e-3189f226c43a](https://console.cloud.google.com/cloud-build/builds;region=us-central1/da662ee5-0aad-439c-ae8e-3189f226c43a?project=octogee) passed 25 staged and 25 installed npm controls and built the full plugin installer.
- [PostgreSQL 16 6cb11936-b15c-4c55-aa5b-b1907d66561e](https://console.cloud.google.com/cloud-build/builds;region=us-central1/6cb11936-b15c-4c55-aa5b-b1907d66561e?project=octogee) passed the state roll from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`) and the memory isolation check. Only `sourceSha` changed semantically in the agent catalog (generation `1798521435239687`) and Builder state catalog (generation `1798521435309852`). Agent keys also reordered.

The libraries and Fleet controller rebuilt. Release, image planning and
catalog tests passed. [Image run ce264fa0-1759-4a42-81da-35e705cf97bb](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ce264fa0-1759-4a42-81da-35e705cf97bb?project=octogee)
built both images but failed before VM init. The Cloud Build Docker CLI
rejected `volume-subpath`. The harness now bind-mounts the same paths
from the live fixture volume. [Image run 5cac88a6-38a7-4622-8044-f8131981aba0](https://console.cloud.google.com/cloud-build/builds;region=us-central1/5cac88a6-38a7-4622-8044-f8131981aba0?project=octogee)
passed both runtime and health checks and both desktop fixtures as UID
1000 on `b42a7cc5cf42`. [Image run 6e17f434-b9c5-47ba-a707-d685dcf49148](https://console.cloud.google.com/cloud-build/builds;region=us-central1/6e17f434-b9c5-47ba-a707-d685dcf49148?project=octogee)
passed the same checks on `4d8930842dc8` after restoring worker clock
coverage. The PR records the final run after the reclamation test.

### December 27 refresh

[OpenClaw 2026.12.21](https://github.com/openclaw/openclaw/commit/d6ec52f5cc1a3822c77420b2e01e2de826880898)
advanced 195 commits from `065285818e37`. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/52130499146)
ran only `security-fast` and skipped 46 jobs. The latest [full green run](https://github.com/openclaw/openclaw/actions/runs/52081355462)
on `52ae63dcde1b` passed 154 jobs and skipped 16.

The [fork branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261227-final)
ends at [`8b43a65cd9d1`](https://github.com/ceckert/openclaw/commit/8b43a65cd9d1b2d3ceddcea07841363b6750af5a).
Range-diff paired all 29 commits from `065285818e37..854e13b5e20c` (26 unchanged,
three adapted). All eleven additions from [fork #16](https://github.com/ceckert/openclaw/pull/16)
at `e862a6a0bb12` carried unchanged. The fork requires authenticated Mattermost
recovery and refuses incomplete channel history. Config recovery keeps the
truncation warning without suggesting a rotated, truncated backup. Native `usage.account` and
PostgreSQL keepalive handling coexist with the five lifecycle methods.
The regenerated worker inventory covers 864 files and 3,074 calls. The config
baseline still adds 18 Mattermost paths and 12 OpenShell paths to native.

Native and overlay matched all 11 SQLite catalogs on Node 24.24.0 and
26.15.1 (SQLite 3.54.1). No source file targeted by AOT patches 0003–0010
changed upstream. All eight applied cleanly with the pinned digests.

The reviewed heads in the [December 26 table](#december-26-refresh) are
unchanged. Of 13 open OpenClaw contributions, ten passed ClawSweeper.
#230553 and #226727 remain blocked and #230560 still needs behavior evidence.
Bun #51326 remains open at `7aa482b92c7e`. Neither closed contribution
(#226726 and #230685) has landed in the frozen base.

On the final fork, in-memory access changes use the same session ownership
and `createdVia` checks as adding or removing members. The database worker
and its caller now share the creation-target diagnostic. `cron.get` uses
the same caller-specific view as `cron.list`.

Native lint passed across serial retries. The default 900-second limit
expired on core and extensions during the parallel run, and again on core
when run serially. A dedicated core retry with a 1,800-second limit passed.
Core reported 286 warnings, extensions 25, and neither reported errors.

The clean build with pnpm 12.15.0 matched the full SHA. At the default
timeout the isolated reload suite passed 17/17. The sleep/wake suites
passed 14/14. Collaboration, state and identity checks passed 39 cases,
cron and desktop checks 62, focused regressions 214, and config recovery
and migration checks 153. Production typechecks, channel, schema, docs,
session identity, worker inventory and Go Browser/Tool checks passed.

Patched Mattermost transport and socket tests passed 23/23. The root
and Mattermost packers, three SDK contracts, broker runtime, channel smoke,
tarball integrity and all 25 staged npm controls passed. SDK declarations
were unchanged. Only source and package metadata changed.

The [Linux x64 archive](https://github.com/octogee-ai/octogee-cloud/actions/runs/52148108650)
passed with Bun `1.5.0+9749a871a`, 88 embedded plugins, 8,013 runtime files
and eight pinned carry patches. The earlier builds
[52131896574](https://github.com/octogee-ai/octogee-cloud/actions/runs/52131896574),
[52132885337](https://github.com/octogee-ai/octogee-cloud/actions/runs/52132885337)
and [52138521483](https://github.com/octogee-ai/octogee-cloud/actions/runs/52138521483)
passed before additional fork fixes. Only the final build was selected.

The [fork prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-8b43a65cd9d1-20261227)
targets the full overlay SHA. All three release assets and generation-specific
Cloud Storage readbacks matched the packed SHA-256 digests.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-0572bf53.tgz` | `1798397144033206` | `0572bf53228c8aa42dec50ca35b31e15fcd9836250859fdf50ca3063e6a0a33c` |
| `openclaw-mattermost-038c2fcb.tgz` | `1798396772431545` | `038c2fcb02f48d3dc44b0ce24299d1fb1862dda230b66ab22534afb4d99a9e60` |
| `openclaw-aot-30a0c599.tgz` | `1798397109382164` | `30a0c5991b14016e603762f4a9ffc9529c3b53f289134538249588751f8f8c43` |

The December 27 UTC OpenRouter snapshot contains 307 tool-capable models,
including `meta/muse-glimmer-1.5:tee`. TypeScript and all three Go mirrors
were regenerated. Supervisor and broker catalog tests passed. There are
no new direct model candidates. The same 13 previously deferred models
still need platform support and pricing verification.

- [Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/e37fe421-4d1f-4660-af7f-7fce2c0758ac?project=octogee) passed on its first attempt, including 25 staged and 25 installed npm controls.
- [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/6dd8ae14-b5fe-44c5-842e-48d7ed860d73?project=octogee) passed on its first attempt from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`). Five tests passed and the checkout-only case was skipped. Only `sourceSha` changed in the agent catalog (generation `1798398039735858`) and Builder state catalog (generation `1798398039814304`).
- Cloud library builds and all 49 release, qualification and plugin metadata tests passed. The Cloud PR records the image builds against its final commit, plus the overlay lint results. The aggregate `pnpm check` was not run.

### December 26 refresh

[OpenClaw 2026.12.21](https://github.com/openclaw/openclaw/commit/065285818e37e25bc5020397aaf0a37901402ce0)
is 345 commits past `7fc51d68d26b`. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/52050093936)
was cancelled before any jobs ran. The most recent [full green run](https://github.com/openclaw/openclaw/actions/runs/52044546556)
on `0afc1c84c2a4` passed 154 jobs and skipped 16.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261226-pm)
ends at [`854e13b5e20c`](https://github.com/ceckert/openclaw/commit/854e13b5e20c21fd3cfd8e5719012cd7385c9895).
Range-diff paired all
27 commits from `7fc51d68d26b..a4b9f1e087c` (22 unchanged, five adapted).
This includes the sleep/wake RPCs from [#1782](https://github.com/octogee-ai/octogee-cloud/pull/1782).
The two additional commits regenerate baselines and fix config recovery,
bringing the total to 29. A rotating backup can reveal truncation, but only a
known-good baseline can clear an inherited warning. The regression failed
on `1c500301e143` and all 65 promotion cases passed after the correction.
[Archive run 52053393870](https://github.com/octogee-ai/octogee-cloud/actions/runs/52053393870)
was cancelled when that config test failed.
Native `health.ping` coexists with the five fork-only RPCs. The config
baseline retains 18 Mattermost paths and 12 OpenShell paths above native.
The worker inventory covers 863 files and 3,069 calls. The overlay uses
native glob and minimatch resolution from #233473 and retains CUA 0.38.0.

Both trees matched all 11 catalogs on Node 24.22.2 (SQLite 3.53.4) and
26.12.1 (3.54.0). The first overlay failed declaration emit after #233044
changed the read transaction closer. Native built cleanly. Two stream tests
reproduced stale schema admission after a successful read. The owned reader
now passes success to the native transaction closer, which releases the scope
on both outcomes. PostgreSQL connection and physical facts tests passed
62 cases with one skip. The corrected overlay built from clean HEAD with
pnpm 12.15.0. Build-info matched the full SHA and 17 isolated reload tests
passed at the default timeout. The three sleep/wake suites passed 7/7.

Native launcher tests passed 9/9 (#228198) and standalone support passed
16 with one skip. The pruned-workspace case passed (#228203).
Retired AOT 0001 and 0002. Patches 0003–0009 still cover scanner imports,
child launch, discovery retry, worker clocks, planner admission, invalidation
diagnostics and projection recovery. Updated 0010 in place to clear pending
ping state on suspend as well as abort. Both controls failed without 0010.
The patched transport and status suites passed 23/23, including loopback.

Production typechecks, channel/schema/docs checks, 140 recovery and migration
tests, 184 focused cases and the Go Browser/Tool routes passed. Root and
Mattermost packers, three SDK contracts, broker runtime, channel smoke,
tarball integrity and 25 staged npm checks passed. SDK declaration bytes
are unchanged. Only the version, SHA and package digest changed.

Native lint passed. Overlay lint failed on three lines unchanged from
`a4b9f1e087c` in the previous pin. No aggregate `pnpm check` pass is claimed.

- `src/gateway/server-methods/database.ts:56` redundant boolean conversion.
- `src/gateway/server-plugins.session-facts.test.ts:486` unbound method.
- `extensions/mattermost/src/mattermost/monitor-sleep.test.ts:404` implicit object conversion.

The ClawSweeper reports for the 13 open OpenClaw contributions reference
their reviewed heads. Upstream still needs a maintainer decision on #230553,
performance acceptance on #226727 and production-caller evidence and a
cold-load decision on #230560. Their fork implementations remain unchanged
in this refresh. Fork-only #226726 remains closed, as does AOT 0004 (#230685).
The Bun contribution is tracked separately.

| Contribution | Reviewed or fork head | Contribution | Reviewed or fork head |
| --- | --- | --- | --- |
| [#211130](https://github.com/openclaw/openclaw/pull/211130#issuecomment-7364195383) | `bb11421b8596` | [#230553](https://github.com/openclaw/openclaw/pull/230553#issuecomment-7960563772) | `dd51b9dc1958` |
| [#230576](https://github.com/openclaw/openclaw/pull/230576#issuecomment-7960834829) | `b1a2c99926e5` | [#230523](https://github.com/openclaw/openclaw/pull/230523#issuecomment-7958995573) | `c8013136dfc5` |
| [#230591](https://github.com/openclaw/openclaw/pull/230591#issuecomment-7961491994) | `02e06cfddf11` | [#219359](https://github.com/openclaw/openclaw/pull/219359#issuecomment-7653557866) | `7568b471e0e9` |
| [#211128](https://github.com/openclaw/openclaw/pull/211128#issuecomment-7364200765) | `31a89117840f` | [#211122](https://github.com/openclaw/openclaw/pull/211122#issuecomment-7364277739) | `c92577b9bebb` |
| [#226727](https://github.com/openclaw/openclaw/pull/226727#issuecomment-7831957991) | `8ccbed313264` | [#230560](https://github.com/openclaw/openclaw/pull/230560#issuecomment-7960636492) | `ef20f01c9b0e` |
| [#230582](https://github.com/openclaw/openclaw/pull/230582#issuecomment-7961257437) | `f38ee170aadf` | [#186893](https://github.com/openclaw/openclaw/pull/186893#issuecomment-6475025464) | `a715813f2886` |
| [#228206](https://github.com/openclaw/openclaw/pull/228206#issuecomment-7871682946) | `337b2b4c52c8` | [#226726](https://github.com/openclaw/openclaw/pull/226726#issuecomment-7832448745) | `5b1d27e328a5` |
| [#230685](https://github.com/openclaw/openclaw/pull/230685#issuecomment-7966049275) | `22f745afc7c2` | [Bun #51326](https://github.com/oven-sh/bun/pull/51326) | `7aa482b92c7e` |

[Linux x64 AOT build 52063454195](https://github.com/octogee-ai/octogee-cloud/actions/runs/52063454195)
passed with Bun `1.5.0+9749a871a` and eight patches. The earlier
[build 52054351138](https://github.com/octogee-ai/octogee-cloud/actions/runs/52054351138)
also passed. Regenerating 0010 with its prior 11-character Git index format
preserved all three patched files byte for byte and changed the patch digest,
requiring a new archive. The initial [mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-854e13b5e20c-20261226)
remains intact. The final [prerelease assets](https://github.com/ceckert/openclaw/releases/tag/gateway-854e13b5e20c-20261226-aot)
and generation-specific Cloud Storage readbacks matched the local hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-4aeba5d4.tgz` | `1798347689682339` | `4aeba5d4dd08c32feb84766c01e61f5823aaff8835b76997fa23e36be0fde05a` |
| `openclaw-mattermost-7856ac75.tgz` | `1798347372607620` | `7856ac752f54c84fb69d800c8dcacab8ac93c74bff11ceb03d11a7eb3a63a3ce` |
| `openclaw-aot-6e51972e.tgz` | `1798352799814669` | `6e51972e53e1345125eb69cc447220521c2ea61a8603c8ef36a7bdc3c255adbd` |

The December 27 UTC OpenRouter snapshot contains 306 models. The TypeScript
catalog and all three Go mirrors are synchronized. The core mirror already
matched #1782. The same 13 direct models listed on December 25 remain
deferred. No new direct candidates were found.

- [Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/a0b41184-430b-440a-b0df-5921e5b26386?project=octogee) passed on the first attempt, including 25 staged and 25 installed npm controls.
- [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/101be9a3-e106-4bc1-8cc1-862bccd0b319?project=octogee) passed on the first attempt from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`). Five tests passed and one was skipped. Only `sourceSha` changed in the agent catalog (generation `1798348929795121`) and Builder state catalog (generation `1798348929856797`).
- [Initial image qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/37031c46-9b3b-4a54-b9e5-7fa9cfa35c73?project=octogee) passed on `52564b52b079`. [Rebuilt AOT image qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/80521cec-9119-4f2b-86fd-4d1611381c79?project=octogee) passed on `d515c85603aa`. The Cloud PR records the final head after reorganizing these notes.

### December 26 sleep/wake lifecycle RPCs overlay

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261226)
ends at `a4b9f1e087c7f0556d1ad37c3d70bd767a6db4e0` on top of December 25’s
qualified `da1ebf2d7439ccc65f6f126f16ecf3bffa02a922` (frozen OpenClaw 2026.12.20
`7fc51d68d26b0dc1357faa8d99949e693ed1d574`), adding the fork-only sleep/wake
lifecycle RPCs commit (`feat(gateway): add sleep/wake lifecycle RPCs for
Mattermost, Postgres, and cron`, from `ceckert:feat/gateway-sleep-lifecycle`
`9305d26e690c1f750b04929115a6a340dfb35885`). Carry patch
`0010-confirm-mattermost-socket-after-wake.patch` was refreshed so all ten
[carry patches](aot/patches) apply cleanly alongside the Mattermost suspend
abort path.

- `ci/gateway-refresh.mjs build` passed under Node `v24.22.2` (SQLite `3.53.4`):
  all 11 SQLite catalog files matched byte-for-byte, `pnpm build package`
  matched clean HEAD `a4b9f1e087c7f0556d1ad37c3d70bd767a6db4e0` in
  `dist/build-info.json`, and isolated `server-reload-hot.superseded-tail.test.ts`
  passed 17/17.
- Focused OpenClaw checks passed: `pnpm tsgo:core`, `pnpm tsgo:extensions`,
  `pnpm config:channels:check`, and all three sleep-lifecycle suites
  (`monitor-sleep.test.ts`, `sleep-lifecycle.test.ts`,
  `gateway-postgres-owner.sleep.test.ts`: 7/7). (`pnpm tsgo:ui` reported an
  inherited pre-existing error in untouched `ui/src/components/solid/menu-runtime.ts`.)
- Root and Mattermost packers passed all three SDK contracts, broker runtime
  contract, bundled channel entry smoke, and
  `scripts/check-openclaw-package-tarball.mjs`. Only `sourceSha` and
  `provenance.json` digests changed in `gateway/openclaw-plugin-types/`. Go
  Browser/Tool route tests passed (`0.240s`).
- [Linux x64 Bun 1.5 AOT build 52048277686](https://github.com/octogee-ai/octogee-cloud/actions/runs/52048277686)
  succeeded with `apply_carry_patches=true` and all ten carry patches applied.
- [Release mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-a4b9f1e087c7-20261226-sleep)
  and all three write-once archives passed generation-specific and SHA-256
  readback verification:

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-4acaf0f7.tgz` | `1798346000521415` | `4acaf0f7159d4c8a891812338cf140eace99ca9950bcc7bc984dc0fe143670d8` |
| `openclaw-mattermost-b061795c.tgz` | `1798345650717197` | `b061795c1510b462a1432667785939c9cf90878a8196d09cbc3d54735a7adae6` |
| `openclaw-aot-211bf8cb.tgz` | `1798345962093755` | `211bf8cbb4cc75069c14760086b30e39e7239bd902342bc58a16118d4ae459b6` |

- Model catalog: OpenRouter snapshot `2026-12-27` (`306` models), all four
  TS/Go mirrors synced; untracked direct models deferred (no changes to
  `shared/types/model-catalog-direct.ts`).
- Cloud Build qualification:
  - [Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b73eac1b-591d-471e-9a10-0695cea21bfc?project=octogee): `SUCCESS` (first attempt).
  - [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/a53468e4-ccb9-41b3-a743-eb0311f32dbf?project=octogee): `SUCCESS` (first attempt) from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`), 5 passed / 1 skipped; only `sourceSha` changed in agent catalog generation `1798347467266625` and Builder state catalog generation `1798347467360318`.

### December 26 Mattermost readiness after VM resume

[Linux x64 build 52009924553](https://github.com/octogee-ai/octogee-cloud/actions/runs/52009924553)
used Cloud `c006901a3286`, OpenClaw `da1ebf2d7439`, Bun `1.5.0+9749a871a`
and ten [carry patches](aot/patches). The [release mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-da1ebf2d7439-20261226-wake)
and the generation below verified against the same archive hash. The two
Node fallback packages retain the generations and hashes listed below.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-aot-e34c6790.tgz` | `1798322723283812` | `e34c6790a9c4c8470fbfadb2febe48a4c7a936a1b5ac11ecc620627dda6ec4e1` |

An authenticated VM socket can survive a suspension. Patch 0010 sends
an application ping on that socket and records its send time only after
a matching reply. In an offline Linux test the previous executable sent
only a protocol ping. The replacement ignored the wrong response sequence
and reported the send time when the matching reply arrived 1,721 ms later.
This loopback check uses a synthetic wake time. Live qualification also
requires a real VM resume and a reply to the first message.

Run `bash gateway/openclaw-tarball/aot/test-mattermost-wake.sh <openclaw-checkout-dir>`
from Cloud against a trusted checkout with the carry patches and test
dependencies installed. The runner selects cluster mode for the common
transport tests. The VM cases select GCE mode explicitly. Direct Vitest
runs that inherit `GATEWAY_RUNTIME_KIND=gce-vm` also enable the extra ping
in the common tests and invalidate their single-send expectation.

### Worker clock regression

From a trusted OpenClaw checkout with 0006 applied, run
`bun --no-install "$CLOUD/gateway/openclaw-tarball/aot/test-worker-clock.mjs"`
with both Linux x64 binaries. Set `CLOUD` to the Cloud checkout root.
The stock-only libc tests skip the verified fork. This separate probe
exercises the shared clock on both runtimes without changing the upstream
patch. On December 28 both OpenClaw’s pinned fork `d55c6cad7` and the
release Bun `1.5.0+9749a871a` kept all 64 alternating worker samples
inside their owner intervals across a five-second wall-clock rollback.

With dependencies installed in that checkout, run
`node --import tsx "$CLOUD/gateway/openclaw-tarball/aot/test-reclamation-clock.mjs"`.
This injects a failure on the clock read between posting and waiting.
Native allowed late authorization. With 0006 the worker preserved the
clock error, skipped the wait and withdrew the request.

### December 26 Bun worker clock and transcript recovery

The [Linux x64 archive](https://github.com/octogee-ai/octogee-cloud/actions/runs/51964635551)
uses Cloud `576b8e4578e3`, stock Bun `1.5.0+9749a871a` and all
nine [carry patches](aot/patches). The [prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-da1ebf2d7439-20261226-monotonic)
reuses the December 25 OpenClaw and Mattermost packages at `da1ebf2d7439`.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-b5573d7d.tgz` | `1798252011291362` | `b5573d7dd4830a540e334942c70fc1de7fedbb157d91c8a2961e11461a2e6452` |
| `openclaw-mattermost-591c4733.tgz` | `1798251623032999` | `591c47338b2fc3ebc1b98fd07e48560fc3ede0d826e721bcb429b693d111f4f2` |
| `openclaw-aot-ec9b4265.tgz` | `1798300551547440` | `ec9b426581b93c492b908e977ad6cd33edece1cc9b72b3e3049ce8786b73e374` |

Two failures could interrupt archiving a transcript. If a new agent invalidated
the database registry during discovery, the pass ended before any writes.
Patch 0005 repeats discovery once, rechecking cancellation and custody.
A second invalidation ends the pass. The write loop runs at most once.

Under stock Bun, workers start their elapsed clocks at different times.
The previous wall-clock fallback could also put a worker checkpoint before
the mutation it followed. Patch 0006 uses Linux CLOCK_MONOTONIC across
workers and keeps local waits on thread elapsed time. Workers inherit the
clock choice. A worker missing that choice refuses shared timestamps.
The release images require Linux x64 with glibc.

The [Linux clock test](https://console.cloud.google.com/cloud-build/builds;region=us-central1/48235693-99cf-4bc7-b027-1704ba7c48ae?project=octogee)
interleaved two workers with wall time held fixed. Out-of-order samples fell
from 64 of 64 to zero. After a five-second wall-clock rollback the compiled
probe had 999.974 ms left on a one-second deadline, down from 6000 ms.
It also checked a worker created before clock selection and the fallback
when libc is unavailable. This probe measures the clock in isolation.

The [installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/195aba1f-e66c-4d4d-86ed-7e24aaa7af1f?project=octogee)
and [PostgreSQL 16 upgrade](https://console.cloud.google.com/cloud-build/builds;region=us-central1/f50df3f6-327d-4633-bc7f-89958030103d?project=octogee)
from retained root `openclaw-fork-ff0f8c62.tgz#1794261747834210` passed.
Both generated routine catalogs matched the checked-in files byte for byte.
For rollback select the prior complete release with `openclaw-aot-7a1b911d.tgz`.
Keep its seven patch digests with that archive.

### December 25 refresh

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261225)
ends at `da1ebf2d7439ccc65f6f126f16ecf3bffa02a922` on frozen OpenClaw 2026.12.20
[`7fc51d68d26b0dc1357faa8d99949e693ed1d574`](https://github.com/openclaw/openclaw/commit/7fc51d68d26b0dc1357faa8d99949e693ed1d574),
427 commits past December 24’s `707830512fc2` base.
[Tip CI](https://github.com/openclaw/openclaw/actions/runs/51872062024) passed;
[tip full CI](https://github.com/openclaw/openclaw/actions/runs/51872240450)
passed 152 jobs, skipped 16, and failed 2 (`checks-node-compact-large-11` and
`openclaw/ci-gate`). The latest green main CI run is
[51871608219](https://github.com/openclaw/openclaw/actions/runs/51871608219)
at `83713cc3ecc6`.

`git range-diff` against `707830512fc2..2279b4b67b21` paired all 25 functional
commits plus regenerated baselines in `da1ebf2d7439`. Upstream merged
[#167431](https://github.com/openclaw/openclaw/pull/167431)
(`e61971a517ff8d8e90508139393f9862e53efedd`, scoped channel-account removal
hot-reload), so we adopted upstream’s implementation across
`config-reload-plan`, `server-channels`, `server-channel-account-lifetime`,
`server-reload-channel-restart`, `server-reload-handlers`, and docs while
retaining supersession settlement and strict stop.

- [#226726](https://github.com/openclaw/openclaw/pull/226726) (closed fork-only)
  matches `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb` and remains needed.
- [#226727](https://github.com/openclaw/openclaw/pull/226727) (open) matches
  `8ccbed3132647c6c2b4f6f1de0400505ecdad07d`.

All 11 SQLite catalog files matched byte-for-byte on Node `v24.22.2`
(SQLite `3.53.4`) and Node `v26.12.1` (SQLite `3.54.0`). Under Node `v24.22.2`
(`pnpm@12.15.0`):

- `ci/gateway-refresh.mjs build` passed: `pnpm build package` matched clean
  HEAD `da1ebf2d7439ccc65f6f126f16ecf3bffa02a922` in `dist/build-info.json`,
  and isolated `server-reload-hot.superseded-tail.test.ts` passed 17/17.
- `pnpm tsgo:prod` (`core`, `ui`, `extensions`), `config:channels:check`,
  `config:schema:check`, `config:docs:check`, regenerated
  `worker-access-inventory.md` (`860` files, `3053` call expressions), and
  focused regression tests (`memory-core` 64/64, `config-reload-plan`,
  `server-reload-channel-restart`, `state-migrations.media-persistence-targets`)
  passed across 3 Vitest shards.
- Root and Mattermost packers passed all three SDK contracts, broker runtime
  contract, bundled channel entry smoke, and
  `scripts/check-openclaw-package-tarball.mjs`. Only `version` (`2026.12.20`),
  `sourceSha`, and `package.json` digest in `provenance.json` changed in
  `gateway/openclaw-plugin-types/`. Go Browser/Tool route tests passed (`0.447s`).
- [Linux x64 Bun 1.5 AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/51877422749)
  succeeded in 36m36s with `apply_carry_patches=true`.

All three write-once archives and their
[mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-da1ebf2d7439-20261225)
passed generation-specific and SHA-256 readback verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-b5573d7d.tgz` | `1798252011291362` | `b5573d7dd4830a540e334942c70fc1de7fedbb157d91c8a2961e11461a2e6452` |
| `openclaw-mattermost-591c4733.tgz` | `1798251623032999` | `591c47338b2fc3ebc1b98fd07e48560fc3ede0d826e721bcb429b693d111f4f2` |
| `openclaw-aot-7a1b911d.tgz` | `1798251969423207` | `7a1b911d3ec87989362c8bc2f93e1ab5d299e46c5a31f5a5dc0e02b5d703a836` |

The 2026-12-26 OpenRouter snapshot synchronized 300 models across TypeScript
and all three Go mirrors (`prebootconfig` and `llm-broker` catalog tests
passed). The 13 existing direct model candidates remain deferred
(`claude-opus-5-6`, `claude-fable-5`, `claude-sonnet-5-6`, `claude-mythos-5`,
`gpt-6.2-cyber`, `gpt-5.5`, `gpt-5.5-pro`, `gpt-5.4`, `gpt-5.4-pro`,
`gpt-5.4-nano`, `gpt-4.1`, `gemini-helium`, `gemini-4-argon`).

- [Installer (pre-publish)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/d9566189-7d22-4de4-ae0d-4f63df4d08e7?project=octogee) and [Installer (from-pin)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/0ebfab88-9f02-4228-a3ef-97e3fff9f500?project=octogee): `SUCCESS` (first attempt).
- [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/4cbd8113-563e-44ef-85dd-96c3220c167e?project=octogee): `SUCCESS` (first attempt) from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`), 5 passed / 1 skipped. Both catalogs updated (`definitionsUnchanged=false`, committed and rebuilt): agent catalog generation `1798253532384551` (16 routines / 20 triggers / 339 expressions) and Builder state catalog generation `1798253532459286` (0 routines / 0 triggers / 864 expressions).
- Images qualification run: recorded on the Cloud PR.

### December 24 refresh

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261224)
ends at `2279b4b67b21faed73852d967fd9a129683cae70` on frozen OpenClaw 2026.12.19
[`707830512fc25944f21aaf2fd1041baab89603c7`](https://github.com/openclaw/openclaw/commit/707830512fc25944f21aaf2fd1041baab89603c7),
454 commits past December 23’s `9908832d9726` base.
[Tip push CI](https://github.com/openclaw/openclaw/actions/runs/51613744102)
passed `security-fast` and skipped 46 jobs (47 total);
[tip scheduled CI](https://github.com/openclaw/openclaw/actions/runs/51614574924)
passed 152 jobs, skipped 16, and failed 2 (`checks-node-compact-large-26` and
`openclaw/ci-gate`). The latest green scheduled full run on main is
[51604327536](https://github.com/openclaw/openclaw/actions/runs/51604327536)
at `5c3dedcf892b` (154 passed, 16 skipped, 0 failed).

`git range-diff` against `9908832d9726..4a30ed538942` paired all 25 functional
commits (21 identical, 4 adapted: `agent-create.ts` upstream local workspace
validation preserved alongside creation-claim custody, `server-reload-hot.ts`
realigned to upstream’s `pluginReload` and `waitBeforeCommit`/`waitForChannels`
gate structure while keeping `channelReload.waitForGatewayChannelReload`, plus
regenerated config docs baselines and database worker inventory in `2279b4b67b2`).

- [#226726](https://github.com/openclaw/openclaw/pull/226726) (closed fork-only)
  matches `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb` and remains needed: native
  `src/state/openclaw-agent-execution.ts` still lacks concurrent-creation
  reconciliation.
- [#226727](https://github.com/openclaw/openclaw/pull/226727) (open) matches
  `8ccbed3132647c6c2b4f6f1de0400505ecdad07d` alongside `#230560` (open) and
  `#211122` (open); `#230553`, `#230523`, and `#186893` remain open and absent
  on native.

All 11 SQLite catalog files matched byte-for-byte on both native and overlay
under Node `v24.22.2` (SQLite `3.53.4`) and Node `v26.12.1` (SQLite `3.54.0`).
Under Node `v24.22.2` (`pnpm@12.15.0`):

- `ci/gateway-refresh.mjs build` passed: `pnpm build package` matched clean
  HEAD `2279b4b67b21faed73852d967fd9a129683cae70` in `dist/build-info.json`,
  and isolated `server-reload-hot.superseded-tail.test.ts` passed 17/17.
- `pnpm tsgo:prod` (`tsgo:core`, `tsgo:ui`, `tsgo:extensions`), `oxlint` (`0`
  warnings, `0` errors) and `oxfmt --check` on all 403 overlay code files,
  `config:channels:check`, `config:schema:check`, `config:docs:check`,
  `db:worker-inventory:check`, `OPENCLAW_VITEST_RUNTIME=node pnpm db:postgres:check`
  (282 tests + `canonical`, `workboard`, `logbook` verification), and 407
  focused overlay regression tests across 12 suites passed (full-tree
  `oxlint:core` failed on pre-existing upstream `ui/src` Solid warnings).
- Root and Mattermost packers passed all three plugin SDK contracts, broker
  runtime contract, bundled channel entry smoke, 25 staged `vendor/npm.tgz`
  controls, and `scripts/check-openclaw-package-tarball.mjs`. Only `version`
  (`2026.12.19`), `sourceSha`, and `package.json` digest in `provenance.json`
  changed in `gateway/openclaw-plugin-types/`. Go Browser/Tool route tests
  passed (`0.331s`).
- All seven AOT carry patches (`0001`–`0004`, `0007`–`0009`) applied cleanly
  without adjustment (`0002` already applied upstream).
  [Linux x64 Bun 1.5 AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/51621045166)
  succeeded in 43m50s with all seven carry patch hashes recorded in
  `manifest.json`.

All three write-once archives and their
[mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-2279b4b67b21-20261224)
passed generation-specific and SHA-256 readback verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-ab3a37b2.tgz` | `1798131505478043` | `ab3a37b25cbde37f4bb1d93a79740b252dcd21b2f813ecec62a7b84556779f1d` |
| `openclaw-mattermost-ab387cfc.tgz` | `1798131189115917` | `ab387cfc47e1e2cb0a5ab59b4321ec73c35be1984adc1ca585a78b3f22266b34` |
| `openclaw-aot-ad75f88d.tgz` | `1798131479808389` | `ad75f88d0b0aee0052fa20f7d56608c85f704bd6e9d9419c8156a8645f755001` |

The 2026-12-24 OpenRouter snapshot synchronized 299 models across TypeScript
and all three Go mirrors (`prebootconfig` and `llm-broker` catalog tests
passed). No new bundled direct model IDs appeared; the 13 existing candidates
(`claude-opus-5-6`, `claude-fable-5`, `claude-sonnet-5-6`, `claude-mythos-5`,
`gpt-6.2-cyber`, `gpt-5.5`, `gpt-5.5-pro`, `gpt-5.4`, `gpt-5.4-pro`,
`gpt-5.4-nano`, `gpt-4.1`, `gemini-helium`, `gemini-4-argon`) remain deferred
pending platform support and pricing verification.

- [Installer (pre-publish)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/fbb7eb6b-5eb1-48ea-b85c-1948c0fa6b38?project=octogee) and [Installer (from-pin)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/a4dbfe7b-e61b-48fc-976f-e1c342ca9ef2?project=octogee): `SUCCESS` (first attempt).
- [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/fcf4df0d-fa40-4b92-98f8-0dbfd7b72f07?project=octogee): `SUCCESS` (first attempt) from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`), 5 passed / 1 skipped. Only `sourceSha` changed in agent catalog generation `1798132301974863` (`definitionsUnchanged=true`, 15 routines / 19 triggers / 339 expressions) and Builder state catalog generation `1798132302060168` (`definitionsUnchanged=true`, 850 expressions).
- Images qualification run: recorded on the Cloud PR.

### December 23 refresh

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261223)
ends at `4a30ed538942b84d48513c9b742a5887acab01da` on frozen OpenClaw 2026.12.17
[`9908832d9726ec1b5a1e26b6f0bf6f63a880f59b`](https://github.com/openclaw/openclaw/commit/9908832d9726ec1b5a1e26b6f0bf6f63a880f59b),
991 commits past December 21–22’s `5dbff79fdfa` base. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/51356896953)
was cancelled before running jobs; the latest green push run at `9c1e63196130`
([51355695440](https://github.com/openclaw/openclaw/actions/runs/51355695440))
ran 1 fast job and skipped 46. The last green full main run remains
[49229261334](https://github.com/openclaw/openclaw/actions/runs/49229261334)
(`a72246738ca0`) and scheduled run
[49172538837](https://github.com/openclaw/openclaw/actions/runs/49172538837)
(`8937ecff593c`).

The series carries 26 commits: all 20 commits from Cloud main’s `6384859d890`
plus the 5 upstream PR review fixes from `ceckert/gateway-refresh-20261222-pm`
(`677ef2a11e5`, PR #1649: `#230523` close latch, `#230553` demand recovery,
`#226727` drop of `derivedIndexCache`, `#186893` hydrated upload-file bytes,
and `#207806` superseded `model-runtime-policy` drop) plus `4a30ed53894`
regenerating SQLite catalogs, config doc baselines, database worker inventory,
and `agent-config-application.ts` deferred-acknowledgement forwarding.
`git range-diff` against `5dbff79fdfa..677ef2a11e5` paired all 25 commits
(16 identical, 9 adapted to upstream `.last-good` health baseline, deferred
config write acknowledgement, `startupRequiredAgentId` guard, Bun 1.5
`readProcessClockNs()`, `pluginOwnerId` list filter, and native desktop
`takeControl`/`assertComputerInputAllowed` arbitration).

- [#226726](https://github.com/openclaw/openclaw/pull/226726) (closed fork-only)
  matches `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb` and remains needed: native
  `src/state/openclaw-agent-execution.ts` still lacks concurrent-creation
  reconciliation.
- [#226727](https://github.com/openclaw/openclaw/pull/226727) matches
  `8ccbed3132647c6c2b4f6f1de0400505ecdad07d` (POSIX parent-path cache without
  the regressing `derivedIndexCache`), alongside `#230560` per-workspace
  metadata miss caching; both remain absent on native.

All 11 SQLite catalog files matched byte-for-byte on both native and overlay
under Node `v24.22.2` (SQLite `3.53.4`) and Node `v26.12.1` (SQLite `3.54.0`).
Under Node `v24.22.2` (`pnpm@12.15.0`):

- `pnpm tsgo:prod` (`tsgo:core`, `tsgo:ui`, `tsgo:extensions`), `oxlint`
  (`0` warnings, `0` errors), `oxfmt --check`, `config:channels:check`,
  `config:schema:check`, `config:docs:check`, `db:postgres:check` (282 tests +
  `canonical`, `workboard`, `logbook` verification), and 216 focused overlay
  regression tests passed (including `#226726`, `#226727`, `#230523`, `#230553`,
  desktop arbitration + observer custody, reclamation deadline, WAL admission,
  Mattermost actions, and OpenShell multi-tenant tests).
- `ci/gateway-refresh.mjs build` passed: `pnpm build package` matched clean
  HEAD `4a30ed538942b84d48513c9b742a5887acab01da` in `dist/build-info.json`,
  and isolated `server-reload-hot.superseded-tail.test.ts` passed 17/17.
- Root and Mattermost packers passed all three plugin SDK contracts, broker
  runtime contract, bundled channel entry smoke, 25 staged `vendor/npm.tgz`
  controls, and `scripts/check-openclaw-package-tarball.mjs`. Only `sourceSha`
  (and `package.json` digest in `provenance.json`) changed in
  `gateway/openclaw-plugin-types/`. Go Browser/Tool route tests passed (`0.307s`).
- AOT carry patches `0001` and `0003` were trimmed to remove hunks already
  landed upstream (`src/infra/update-launcher-repair.ts` size bound and
  `src/plugins/native-module-require.ts` `file:` URL query/hash preservation;
  `0002` is already applied via `#228203`). After merging `#1683` (carry
  patches `0007`–`0009` for post-restart transcript index admission/recovery)
  and `#1693` (manifest `carryPatches` / `aotCarryPatches` recording),
  [Linux x64 Bun 1.5 AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/51454355904)
  succeeded in 42m46s with all seven carry patches (`0001`–`0004`, `0007`–`0009`;
  `manifest.json` lists all 7 hashes, `"Schema admission invalidated"` count is
  `15` vs `0` in the superseded archive). It supersedes
  [run 51409785055](https://github.com/octogee-ai/octogee-cloud/actions/runs/51409785055)
  (unpinned `openclaw-aot-f1d600a0.tgz#1798063120187286`, SHA-256
  `f1d600a084b9d1a2af9f51b58e5ba3527abd22a27373184595b73c72f80d9bab`, tag
  `gateway-4a30ed538942-20261223`) and cancelled run `51454152140`.

All three write-once archives and their
[mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-4a30ed538942-20261223-carry)
passed generation-specific and SHA-256 readback verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-8b23f0a5.tgz` | `1798063166826154` | `8b23f0a5c9d4012a55b91348658541c6f8d24ea0f518d6e65eae615c94d66531` |
| `openclaw-mattermost-5c0fa91e.tgz` | `1798062826267752` | `5c0fa91e15de442ab24a3279ad728363c445bcbb42e4dd10f8e862a8ffd148c7` |
| `openclaw-aot-dfd79701.tgz` | `1798070740455191` | `dfd7970105cfebc8e620a84c29620fc8d09cd23273001743f4fa820336e232d0` |

The 2026-12-24 UTC OpenRouter snapshot synchronized 298 models across TypeScript
and all three Go mirrors (`prebootconfig` and `llm-broker` catalog tests passed).
Three new bundled direct model candidates (`claude-opus-5-6`,
`claude-sonnet-5-6`, `gpt-6.2-cyber`) alongside the ten existing candidates
(`claude-fable-5`, `claude-mythos-5`, `gpt-5.5`, `gpt-5.5-pro`, `gpt-5.4`,
`gpt-5.4-pro`, `gpt-5.4-nano`, `gpt-4.1`, `gemini-helium`, `gemini-4-argon`)
remain deferred pending platform support and pricing verification.

- [Installer (pre-publish)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/c092627f-d080-47e3-be1b-d3c034d5a300?project=octogee) and [Installer (from-pin)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/919d0326-1de5-4271-a3c0-4b63cbbcc09d?project=octogee): `SUCCESS` (first attempt).
- [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ef7a3c61-42ac-4ad8-b32a-e7350f7fd346?project=octogee): `SUCCESS` (first attempt) from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`), 5 passed / 1 skipped. Agent catalog generation `1798064524157547` (`definitionsUnchanged=true`, 15 routines / 19 triggers / 339 expressions); Builder state catalog generation `1798064524239987` (`definitionsUnchanged=false`, 850 expressions, committed and rebuilt).
- Superseded [Images (pre-carry-patch rebuild)](https://console.cloud.google.com/cloud-build/builds;region=us-central1/6cd0d1a5-f455-4f0c-9325-9c6eb0b8df6c?project=octogee): `SUCCESS` (5m27s). Final images qualification run with `openclaw-aot-dfd79701.tgz`: recorded on the Cloud PR.

### December 22 refresh (closed-database memory watch/session loop fix)

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261222)
ends at `6384859d890644daa873959feefc4c68ef82fe89`, built directly on
[`ceckert/gateway-refresh-20261221`](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261221)
(`3b7495c98e95ef9f10f8bedf533c84a485f603d1`) over OpenClaw 2026.12.17
[`5dbff79fdfa3cdaa6704a073925ae46c8776e317`](https://github.com/openclaw/openclaw/commit/5dbff79fdfa3cdaa6704a073925ae46c8776e317).
Upstream `openclaw/openclaw` main (`88ffe31278994b5a0d4129219147de2a707c8db1`)
was not rebased for this targeted PROD fix so the patch ships with zero
unrelated upstream churn; `range-diff` against `5dbff79fdfa..3b7495c98e9`
matched all 19 retained commits identically plus 1 new commit (`6384859d890`).

- `6384859d890` (`fix(memory): stop background watch and recovery loops after database close`)
  fixes the post-detach infinite 5-minute loop observed on Shared gateway
  `shared-f18b71cb0d49` after `postgres-closed`
  (`memory sync failed (watch): Error: Memory publication requires its live file owner`
  and repeated `memory session update failed: Memory maintenance source connection is unavailable`).
  Because `MemoryIndexManager` only checked `publishedDatabase.isOpen` during
  `reuse`, closing the underlying database execution left the watch and
  5-minute session recovery timer active forever. `manager-watch-ops.ts`,
  `manager-session-sync-ops.ts`, and `manager.ts` now bail cleanly and retire
  watch/listener resources on a microtask once `!this.publishedDatabase.isOpen`
  without masking real errors on live agents. The same bug exists on upstream
  `openclaw/openclaw` `origin/main`.

Under Node `v24.22.2` (`pnpm@12.15.0`):

- RED → GREEN: both new regression tests failed before the fix (reproducing
  the exact watch error and three consecutive `Memory maintenance source connection is unavailable`
  warnings) and passed after (`4/4` files, `62/62` tests in
  `manager-session-scheduling.test.ts`, `manager-search-orchestration.test.ts`,
  `manager.watcher-config.test.ts`, and `manager.borrowed-connection.test.ts`).
- `oxlint` (`0` warnings, `0` errors), `oxfmt`, and `pnpm tsgo:extensions` passed.
- `check-gateway-catalogs.mjs` passed and `pnpm build package` matched
  `6384859d890644daa873959feefc4c68ef82fe89`.
- Root and Mattermost packers passed all three plugin contracts, broker runtime
  contract, channel entry smoke, and `scripts/check-openclaw-package-tarball.mjs`.
  Only `sourceSha` (and `package.json` digest in `provenance.json`) changed in
  `gateway/openclaw-plugin-types/`.
- Go Browser/Tool route tests (`Test.*(Browser|Tool)`) passed (`0.280s`).
- [Linux x64 Bun 1.5 AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/51079226321)
  succeeded in 33m30s with `apply_carry_patches=true`.

All three write-once archives and their
[mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-6384859d8906-20261222)
passed generation-specific and SHA-256 readback verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-3b19e37c.tgz` | `1797951291178835` | `3b19e37c3fda9aad0fa5bbc5b447e0cb8906b0b5f250e1c0de64ae4e1c4b139d` |
| `openclaw-mattermost-daaf6781.tgz` | `1797950990994585` | `daaf678163b8acbeaa5830718ee3c2ab108cde408d9571934c304a353c79f50e` |
| `openclaw-aot-f0fc84f8.tgz` | `1797951262488978` | `f0fc84f87b5b3c08e16d053d8a2e5b402b05f6b4f0dd0405d03b8ce7a2aa3728` |

The 2026-12-22 OpenRouter snapshot synchronized 301 models across TypeScript
and all three Go mirrors. The ten existing direct model candidates remain
deferred (`claude-fable-5`, `claude-mythos-5`, `gpt-5.5`, `gpt-5.5-pro`,
`gpt-5.4`, `gpt-5.4-pro`, `gpt-5.4-nano`, `gpt-4.1`, `gemini-helium`,
`gemini-4-argon`).

- [Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ac2b0359-a421-44c9-ae73-55de7180d728?project=octogee): `SUCCESS` (first attempt).
- [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/021d97dc-bcb0-46ef-ba49-d3d5f62397ac?project=octogee): `SUCCESS` (first attempt) from `openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`). Only `sourceSha` changed in agent catalog generation `1797952115922906` and Builder state generation `1797952116024659`.
- Images qualification run: recorded on the Cloud PR.

### December 21 refresh

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261221)
ends at `3b7495c98e95ef9f10f8bedf533c84a485f603d1` on OpenClaw 2026.12.17
[`5dbff79fdfa3cdaa6704a073925ae46c8776e317`](https://github.com/openclaw/openclaw/commit/5dbff79fdfa3cdaa6704a073925ae46c8776e317),
595 commits beyond December 20’s base. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/50846117535)
passed security-fast and skipped 46 jobs, including types, lint, packaging and
tests. The last green [full main run](https://github.com/openclaw/openclaw/actions/runs/49229261334)
was at `a72246738ca0`.

Range-diff against `9194f9a749e4..641c4daf0aad` paired all 19 commits. Thirteen
matched and six changed. Native deferred wake-ups after restart now coexist
with the schedule migration hold. Native config revision caching still leaves
per-account cleanup to the overlay. Sandbox factory changes do not persist
per-agent OpenShell placement. Native model catalog supersession does not
skip draining agents. We kept the [existing boundaries and retirement tests](../../docs/openclaw-compatibility.md)
and regenerated the database worker inventory.

- [#226726](https://github.com/openclaw/openclaw/pull/226726) matches `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb`. Both concurrent preparation controls failed on native. The fork admits valid concurrent creation while refusing foreign files and preserving explicit creation witnesses. [ClawSweeper closed the proposal](https://github.com/openclaw/openclaw/pull/226726#issuecomment-7832438758) under upstream’s ownership policy.
- [#226727](https://github.com/openclaw/openclaw/pull/226727) matches both commits through `b98d4289b313739c41ae520894b15ed59ff317fe`. Native loaded the registry six times instead of once and made two extra realpath calls. The overlay preserved captured Doctor reuse, workspace selection and symlink handling. The [ClawSweeper review](https://github.com/openclaw/openclaw/pull/226727#issuecomment-7831957991) still leaves the config patch p95 tradeoff open.

All 11 SQLite catalogs matched native and overlay on Node 24.24.0 (SQLite
3.54.1), 24.22.2 (3.53.4) and 26.12.1 (3.54.0). Node 24.24.0 with pnpm
12.15.0 passed the clean package build, exact commit check, 17 isolated reload
tests, 439 focused tests, production typecheck, three config checks and
canonical PostgreSQL schema verification. The Go Browser and Tool route
tests passed. Aggregate `pnpm check --base` stopped at the SQLite dialect
guard. Its only preflight failure on retry was four unchanged `rowid`
references in [Doctor’s offline cron import](https://github.com/ceckert/openclaw/blob/3b7495c98e95ef9f10f8bedf533c84a485f603d1/src/cron/store/migration-legacy.ts#L85-L94).
They preserve physical identity and ordering when importing old SQLite
tables. The worker guard and all 113 npm lock checks passed.

Separate lint, format and policy checks passed. The root and Mattermost
packers passed the plugin contracts, broker runtime, channel entry smoke and
upstream package integrity check. The plugin declarations are unchanged.
[Linux x64 Bun 1.5 AOT](https://github.com/octogee-ai/octogee-cloud/actions/runs/50869254507)
includes the Node host launcher from [#1605](https://github.com/octogee-ai/octogee-cloud/pull/1605)
on the same overlay. It supersedes the [first build](https://github.com/octogee-ai/octogee-cloud/actions/runs/50848877543).
The unpinned archive remains at `openclaw-aot-a01411b2.tgz#1797874752675489`
(SHA-256 `a01411b2f33729858bd7625dc6dad5f5fdb0a1a4b978da3e8a8793caec7edb92`).

All three packages passed generation-specific and [mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-3b7495c98e95-20261221)
SHA-256 readback.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-d17588e0.tgz` | `1797874794634060` | `d17588e09112a9b2ed9c69408ccf604782c63f1519dc2f17854d6e11c3b7d091` |
| `openclaw-mattermost-360ca279.tgz` | `1797874404032305` | `360ca279c9e0cf8fae827a97a691110a2227cdb8890a9f4f52ddac86c314b3a6` |
| `openclaw-aot-0218982a.tgz` | `1797880429378038` | `0218982adcfa91b99e89cd98ead1d9245c68bb6b6d39626a27293517fc853fc5` |

The 2026-12-21 OpenRouter snapshot synchronized 297 models across TypeScript
and all three Go mirrors. No new direct model IDs appeared in the upstream
manifests. The ten existing candidates remain deferred pending platform
support and pricing verification (`claude-fable-5`, `claude-mythos-5`, `gpt-5.5`, `gpt-5.5-pro`, `gpt-5.4`, `gpt-5.4-pro`, `gpt-5.4-nano`, `gpt-4.1`, `gemini-helium`, `gemini-4-argon`).

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/7754b662-49b3-455c-b665-1aa3b92ce8b8?project=octogee)
and [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/cc3f0162-14e4-4dd6-93f6-909ea623abaf?project=octogee)
passed on their first attempts. The retained pin roll used
`openclaw-fork-ff0f8c62.tgz#1794261747834210` (`e9c9cd30ff6d`).
Five tests passed and the checkout-only case was skipped in two-tarball mode.
Only `sourceSha` changed in the agent (`1797876044708980`) and Builder state
(`1797876044792777`) catalogs. After rebasing onto `ed9f60930`, both
[installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/0b37377b-4750-4046-bba3-fad313777fa5?project=octogee)
and [PostgreSQL](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b313b2bd-b03a-4f09-8411-8ca8e01655f9?project=octogee)
passed again. The new catalog generations (`1797879788994523` and
`1797879789093892`) matched the first pair byte for byte.
The [workspace snapshot](https://github.com/octogee-ai/octogee/pull/6643)
is separate.

The [first image run](https://console.cloud.google.com/cloud-build/builds;region=us-central1/a7d109a9-824e-44c9-9a60-b902bce8691d?project=octogee)
built both images and failed during test discovery. The Node verifier expected
a loose Codex `dist` directory in Bun AOT. The installer had imported all three
Node consumers. The harness now checks the embedded contract and loads
bundled Codex in each AOT image. The [rerun](https://console.cloud.google.com/cloud-build/builds;region=us-central1/cbdf0ca8-0bd9-45ef-9241-8839d32ba9fa?project=octogee)
passed at `2cbfcfcc8` with the first archive. The Cloud PR records the
final image run with the Node host launcher and the Codex trust and path checks.

### December 20 refresh (draining-agent hot-reload fix)

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261220)
ends at `641c4daf0aadf8434279617cb83a6bb75b9b3ccb`, built on
[`ceckert/gateway-refresh-20261219-pm`](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261219-pm)
(`19b1b0318cddf25e5d8dff6a4911d42293b5855e`) over frozen OpenClaw `2026.12.15`
at [`9194f9a749e49a26fb5f39f00759ff9dd99a419a`](https://github.com/openclaw/openclaw/commit/9194f9a749e49a26fb5f39f00759ff9dd99a419a)
(202 commits past the `93936b4ee29` base used by the December 19 PM refresh in
#1552). Upstream tip CI runs for `9194f9a749e` were skipped; Octogee qualified
the overlay independently below.

`gateway-refresh-20261220` carries the 18 commits from
`gateway-refresh-20261219-pm` (16 retained patches, `2832d5db900` workspace
metadata caching, and `19b1b0318cd` import restoration) plus one new fork-only
fix (not pushed to upstream `openclaw/openclaw`):

- `641c4daf0aa` (`fix(agents): skip draining agents during prepared model runtime reload`)
  fixes Shared gateway recovery restarts caused when a concurrent `config.patch`
  hot reload encounters `AgentDeletionPendingError` from `agents.detach` /
  `agents.delete` work-admission closures during `prepareOpenClawAgentDatabaseExecution`
  or auth reads. `hasPendingAgentDeletionWorkAdmission` lets
  `refreshPreparedModelRuntimeSnapshotsNow` skip draining agents (and retry on
  mid-batch races) while converging all live agents, and
  `buildReplyDispatchPublication` omits unpublished deletion-pending owners so
  `commitReplacement` succeeds without triggering `scheduleRecoveryRestart`.
  Non-deletion database errors still fail and trigger recovery restart.
  Retire this patch once upstream prepared model runtime reload skips or defers
  deletion-draining agents cleanly.

Under Node `v24.22.2` (SQLite `3.53.4`, pinned `pnpm@12.15.0`):

- Test-first verification: the two new draining-agent cases
  (`before-refresh` and `during-database-prep`) failed RED with
  `Agent draining deletion is draining active work.` before the fix and passed
  GREEN after (`10/10` in `src/agents/prepared-model-runtime.database-retirement.test.ts`,
  alongside the non-deletion failure control).
- `src/sessions/session-agent-work-admission.test.ts`: `8/8` passed.
- `src/gateway/server-reload-hot.superseded-tail.test.ts` (isolated, `--maxWorkers=1`): `17/17` passed.
- `oxlint` (`0` warnings, `0` errors), `oxfmt`, and `pnpm tsgo:prod`
  (`tsgo:core`, `tsgo:ui`, `tsgo:extensions`) passed.
- `scripts/generate-postgres-schema.mts --target canonical --verify` passed.
- `pnpm build package` passed (`dist/build-info.json` commit matches
  `641c4daf0aadf8434279617cb83a6bb75b9b3ccb`).
- Root and Mattermost packers passed all three plugin contracts, broker runtime
  contract, channel entry smoke, and `scripts/check-openclaw-package-tarball.mjs`.
  Only `sourceSha` (and the `package.json` digest in `provenance.json`) changed
  in `gateway/openclaw-plugin-types/`.

Both write-once objects and their
[prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-641c4daf0aad-20261220)
passed SHA-256 readback verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-723227f2.tgz` | `1797791939200131` | `723227f2f53d8e89240481af6c102192e4fe150789a0990a5048f9492e8c009f` |
| `openclaw-mattermost-2252475e.tgz` | `1797791851408350` | `2252475edb8848ca0a1d044ec7a0b34b528cd4d45e4313a49d35f81e28bbe684` |

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ae8fb8ee-fd49-4280-a3bb-1a07cd960deb?project=octogee)
passed on the first attempt.
[PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/7df2c127-af45-4a03-946f-1caf2920fa85?project=octogee)
passed on the first attempt from the oldest retained pin `e9c9cd30ff6d`
(`openclaw-fork-ff0f8c62.tgz#1794261747834210`). Only `sourceSha` changed in
agent catalog generation `1797792434972778` and Builder state generation
`1797792435090504`.

`publish.mjs` also synchronized the 294-model OpenRouter snapshot across
TypeScript and Go mirrors (`deepseek/deepseek-v4.1-flash-1017`, `z-ai/glm-5.1`,
and `z-ai/glm-5.1:tee` pricing and max-output metadata).

### December 19 refresh

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261219)
ends at `111403c4efc03bab383468d2985fdf1c65ecdc2b`. We froze OpenClaw 2026.12.15 at
[`37c893291438145d891f635a93f18738139e1814`](https://github.com/openclaw/openclaw/commit/37c893291438145d891f635a93f18738139e1814),
530 commits past the December 18 base. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/50503532599)
passed security-fast and skipped 46 jobs, including type, lint, package build
and tests. The latest green [full main run](https://github.com/openclaw/openclaw/actions/runs/49229261334)
was at `a72246738ca0`. The latest green [scheduled run](https://github.com/openclaw/openclaw/actions/runs/49172538837)
was at `8937ecff593c`.

Range-diff against `dfb5b533f0d1..b78209e72e1e` retained all 16 patches.
Nine matched. Seven adapted to strict agent selectors, reorganized PostgreSQL
docs, automation reauthorization, reload fixtures, Mattermost progress
callbacks, dependency metadata and generated inventories. Native retry timing
does not fence delivery during detach. Native automation reauthorization
leaves schedule handoff and rollback to the overlay. Mattermost directory
discovery does not revoke stale channel grants. The new sandbox launch hook
does not persist per-agent placement. The [other native gaps and removal
criteria](../../docs/openclaw-compatibility.md) remain.

- [#226726](https://github.com/openclaw/openclaw/pull/226726) matches `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb`. [ClawSweeper closed it](https://github.com/openclaw/openclaw/pull/226726#issuecomment-7832438758) under upstream’s ownership policy. Both concurrent preparation controls failed on native code. The fork still accepts a valid file after an unclaimed absence and refuses foreign bytes and competing explicit claims.
- [#226727](https://github.com/openclaw/openclaw/pull/226727) matches both commits through `b98d4289b313739c41ae520894b15ed59ff317fe`. Native code loaded the registry six times instead of once and made two extra realpath calls. The overlay preserved captured Doctor reuse, workspace selection and symlink checks. The [review](https://github.com/openclaw/openclaw/pull/226727#issuecomment-7831957991) still requires a maintainer decision on the measured config patch p95 regression.

All 11 SQLite files matched on native and overlay with Node 24.24.0 and
26.15.1 (SQLite 3.54.1), 24.22.2 (3.53.4) and 26.12.1 (3.54.0). Node
26.15.0 (3.55.0) failed before file comparison at historical agent hash
`067f95cffb76` on both trees. Only 54 column types across 29 schemas
differed in memory, from empty to `BLOB`.

The clean Node 24.24.0 and pnpm 12.15.0 build passed all 17 isolated reload
tests. The 276 focused tests passed before the final assertion count reductions.
Typecheck, lint, format, policy, all three config checks and the SQLite worker
check passed. Aggregate `pnpm check --base` failed preflight. The assertion
check passed after shrinking three counts. Ten mock findings reproduced
unchanged on native. The new SQLite dialect check flags four unchanged
`rowid` references in Doctor’s [legacy cron import](https://github.com/ceckert/openclaw/blob/111403c4efc03bab383468d2985fdf1c65ecdc2b/src/cron/store/migration-legacy.ts#L85-L94).
They bind source row identity and ordering during offline conversion to
retained KV. The runtime scheduler uses neither legacy table.

Root inventory, SDK and broker contracts and all 25 npm controls on each
packaged copy passed. SDK declarations were unchanged. The Go Browser
route tests passed after [retirement of the TypeScript projection](https://github.com/octogee-ai/octogee-cloud/commit/abc5b5215).
The [UI update](https://github.com/octogee-ai/octogee/pull/6556) is separate.
Both packages and their [prerelease copies](https://github.com/ceckert/openclaw/releases/tag/gateway-111403c4efc0-20261219)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-d3635512.tgz` | `1797695364000130` | `d36355126b0afaf46cfb1962f962187c51138daa6bbc63f839031ad688c113ac` |
| `openclaw-mattermost-87fd7770.tgz` | `1797695314154126` | `87fd7770840d395846358d194d348193dd89cb17607cacfafe85d68045abd2fd` |

The December 19 OpenRouter snapshot synchronized 294 models across TypeScript
and three Go mirrors. We added `meta/muse-glimmer-1.5`, `moonshotai/kimi-k3:tee`
and both `prime-intellect/intellect-4` variants. The feed removed `z-ai/glm-4.5`,
`z-ai/glm-4.5v` and `z-ai/glm-5-turbo`. Newly bundled `gemini-helium` remains
available through OpenRouter. [Global rates](https://cloud.google.com/model-garden/pricing)
match the manifest, but direct Vertex [chat endpoint support](https://docs.cloud.google.com/gemini/platform/models/start/openai)
is unverified. The nine December 18 direct model deferrals remain unchanged.

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/2cd3a88d-989d-450c-9d54-eb94246793c3?project=octogee)
and [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b4299cc0-4db3-453f-b6e7-5076ab04d8f0?project=octogee)
passed on the first attempt, including the restricted-role roll from
`e9c9cd30` and two Builder memory restores with retry. Five tests passed.
The checkout-only case was skipped in two-tarball mode. Only `sourceSha`
changed in agent catalog generation `1797695786656927` and Builder generation
`1797695786730975`. Library and Fleet builds, 61 package tests, 21 model
tests, 28 routine tests and the supervisor and broker catalog tests passed.

The [first image build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/7dc9040b-a386-44b6-bf5a-7e558d718c6f?project=octogee)
passed Shared and isolated runtime checks. Retained Builder prelaunch failed
because the fixture wrote an incomplete claim to the retired dotfile. It now
writes the Go supervisor’s versioned `builder-claim.json` and polls `status`.
The [second attempt](https://console.cloud.google.com/cloud-build/builds;region=us-central1/1edcdb78-d516-4c31-bdd5-d97e649df847?project=octogee)
reached startup but the mock broker returned an empty boot claim. The fixture
now returns the normal JSON start action and requires the supervisor’s healthy
report before accepting readiness. The cloud PR records the final image run.

### December 18 refresh

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261218)
ends at `b78209e72e1ef68391cc34b40cc3e26d942b100c`. OpenClaw 2026.12.14
[main](https://github.com/openclaw/openclaw/commit/dfb5b533f0d110d1d52773c01f2aea9c38dce905)
was frozen at `dfb5b533f0d110d1d52773c01f2aea9c38dce905`, 334 commits past the night base.
[Tip CI](https://github.com/openclaw/openclaw/actions/runs/50358656416)
passed `security-fast` and skipped 46 jobs, including the full type, lint,
build and test matrix. The latest green [full main validation](https://github.com/openclaw/openclaw/actions/runs/49229261334)
at `a72246738ca0` passed 155 jobs and skipped 11. The last green
[scheduled run](https://github.com/openclaw/openclaw/actions/runs/49172538837)
at `8937ecff593c` passed 152 and skipped 12.

Range-diff against `89f846889852..bc9c8b69000e` retained all 16 patches.
Ten matched. Six adapted to Doctor's custom directory and corruption handling,
descriptor and cron custody after seal removal, the new SDK guide, reload test gates,
Mattermost docs and regenerated config and worker inventory. Native Linux
cgroup reclaim checks do not cover the shared session worker deadline.
The OpenShell guidance change leaves per-agent placement to the overlay.
The [other native gaps and removal criteria](../../docs/openclaw-compatibility.md)
remain unchanged.

- [#226726](https://github.com/openclaw/openclaw/pull/226726) at `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb` remains fork-only. [ClawSweeper closed it](https://github.com/openclaw/openclaw/pull/226726#issuecomment-7832438758) under upstream's ownership policy. Both new creation-witness controls failed on native code. Retrying an unclaimed absence may admit another writer's valid database.
- [#226727](https://github.com/openclaw/openclaw/pull/226727) at `b98d4289b313739c41ae520894b15ed59ff317fe` remains open. Native code loaded the registry six times instead of once and made two redundant realpath calls. The [latest ClawSweeper review](https://github.com/openclaw/openclaw/pull/226727#issuecomment-7831957991) requires a maintainer decision on the previously measured config patch p95 regression. Both contributions match the reviewed heads.

Native and overlay matched all 11 SQLite catalog files on release Node
24.22.2 (SQLite 3.53.4) and Node 26.12.1 (3.54.0). Node 26.15.0
(3.55.0) failed on both before file comparison at historical agent hash
`067f95cffb76`. Native in-memory comparison found 54 column types reported
as `BLOB` instead of empty across 29 schemas. Release catalogs stayed unchanged.

The first declaration build caught a removed `cleanClose` reference in the
cron patch. The corrected runtime check always verifies legacy custody.
Node 24.22.2 and pnpm 12.15.0 built the clean overlay. The 17 isolated reload
tests and 376 focused tests passed, including all four failing native controls,
foreign file refusal, explicit witnesses, symlink handling, workspace selection
and Doctor cache reuse. One Linux-only shared-auth lock test skipped on macOS.
`pnpm check --base`, all three config checks, package inventory, SDK and
broker contracts and 25 staged npm controls passed. SDK declarations and Browser
resource bytes were unchanged. The [workspace dock update](https://github.com/octogee-ai/octogee/pull/6532)
is separate. Both objects and their [prerelease copies](https://github.com/ceckert/openclaw/releases/tag/gateway-b78209e72e1e-20261218)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-584249b9.tgz` | `1797620437597585` | `584249b9658ae2a99f5d6ca8b485bca913e7d9185157cfb212e4b8a77c6279f0` |
| `openclaw-mattermost-07ca03bc.tgz` | `1797620382105773` | `07ca03bc378e1eb9e1b931b19060027556a6bc4ee49fcc4a433d3afe9d16dc8d` |

The December 18 OpenRouter snapshot synchronized 293 models across TypeScript
and three Go mirrors, adding `google/gemini-helium` and `nex-agi/nex-ic`.
We kept `claude-fable-5`, `claude-mythos-5`, `gpt-5.5`, `gpt-5.5-pro`,
`gpt-5.4`, `gpt-5.4-pro`, `gpt-5.4-nano`, `gpt-4.1` and `gemini-4-argon`
deferred pending platform support and pricing verification.

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/fabd768c-b4f7-4682-b37c-4d7686b52825?project=octogee)
and [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/50c6ac22-8268-4971-ae88-f2b450fa9174?project=octogee)
passed on the first attempt, including the restricted-role roll from
`e9c9cd30` and two Builder memory restores with retry. Only `sourceSha`
changed in agent catalog generation `1797620941174035` and Builder generation
`1797620941252769`. Cloud libraries, Fleet controller builds, lint, scripts
gate and package type checks passed. Shared tests passed 787, scripts passed
1,502 with 22 skipped, and all 28 routine tests passed. The Cloud PR records
image qualification against the exact commit containing these notes.

### December 17 third refresh

The [night overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261217-night)
ends at `bc9c8b69000ef5868835740892d68ccb71ca638e`. OpenClaw 2026.12.14
[main](https://github.com/openclaw/openclaw/commit/89f8468898528dee95eb12fe44d8b9d3684aaefa)
was frozen at `89f8468898528dee95eb12fe44d8b9d3684aaefa`, 535 commits
past the second refresh base. [Tip CI](https://github.com/openclaw/openclaw/actions/runs/50238336991)
was cancelled before any jobs ran. The [last green full run](https://github.com/openclaw/openclaw/actions/runs/49172538837)
on `8937ecff593c` had 152 passes and 12 skips.

Range-diff against `64332ee938c5..5fff6050c899` retained all 14 patches,
including OpenShell. Eight matched and six needed adaptation. We kept upstream’s
retired CI files deleted, retained path validation and corruption classification,
regenerated config baselines and exercised reload supersession with a real
workspace change. The previous native comparisons and
[retirement criteria](../../docs/openclaw-compatibility.md) still apply.

- Patch 15 carries [#226726](https://github.com/openclaw/openclaw/pull/226726) from `5b1d27e328a55b0ca891c0b76dce7faa7b4a21cb` as a fork-only change. Both worker races failed on the parent and passed with the fix. All 51 focused tests passed, including refusal of foreign files and preservation of explicit creation witnesses. Running a six-agent Gateway alongside `secrets apply` did not reproduce the startup failure. [ClawSweeper closed it](https://github.com/openclaw/openclaw/pull/226726#issuecomment-7832438758) under the [existing ownership decision](https://github.com/openclaw/openclaw/issues/183449#issuecomment-6525221697). Retrying an unclaimed open can accept another process’s valid database.
- Patch 16 carries [#226727](https://github.com/openclaw/openclaw/pull/226727) through `b98d4289b313739c41ae520894b15ed59ff317fe`, including the captured-config cache correction. All 43 focused tests passed. [ClawSweeper found sufficient evidence for maintainer review](https://github.com/openclaw/openclaw/pull/226727#issuecomment-7831957991). In five paired runs, warm reloads made 1,821 fewer calls each to ordinary and native realpath. Median warm reload rose from 1,941 to 2,018 ms. First and warm config patch p95 rose 31% and 22%, exceeding the 20% threshold. Maintainers still need to weigh the regression.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay. All 11 SQLite files
matched on native and overlay with SQLite 3.53.4 and 3.54.0 using the
[historical schema inputs](https://github.com/octogee-ai/octogee/pull/6513).
The 17 isolated reload and 94 focused tests, `pnpm check --base`, both config
checks, package inventory, plugin contracts and 25 staged npm tests passed.
SDK declarations were unchanged. Browser resources were regenerated. The
[workspace UI update](https://github.com/octogee-ai/octogee/pull/6514) is separate.
Both objects and their [prerelease copies](https://github.com/ceckert/openclaw/releases/tag/gateway-bc9c8b69000e-20261217)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-f2a4969e.tgz` | `1797578792787383` | `f2a4969eddf935c70d0bfc64fd934c0ed33c8544281d4a8f85b4f2177ea09b4e` |
| `openclaw-mattermost-76c45e88.tgz` | `1797578732588862` | `76c45e88c07e0125c317dc8e57ff0867db4b5cf45d5695d80c03799c41c3b1fa` |

The December 18 UTC OpenRouter snapshot synchronized 291 models across
TypeScript and all three Go mirrors. We deferred `claude-fable-5`, `claude-mythos-5`, `gpt-5.5`, `gpt-5.5-pro`, `gpt-5.4`, `gpt-5.4-pro`, `gpt-5.4-nano`, `gpt-4.1`, `gemini-4-argon`
pending platform support and pricing verification. The direct catalog tests
explicitly exclude `openai/gpt-5.5`.

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/7148fec1-19c5-45fc-905a-39b6896233a7?project=octogee)
and [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/a3f1be7c-c0f8-4e0b-9607-3db747f195f9?project=octogee)
passed on the first attempt, including the restricted-role roll from
`e9c9cd30`. Only `sourceSha` changed in agent catalog generation
`1797579329756248` and Builder state generation `1797579329838789`.
Cloud libraries and Fleet controller built. Lint, scripts gate, both
package type checks and 102 focused tests passed.

### December 17 second refresh

The [second overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261217-pm)
ends at `5fff6050c8995bc660ae88bf6d75570cf2f41a1d`. It uses the same
OpenClaw 2026.12.14 base `64332ee938c580544180c35e6e2b71218de32ad7`.
[Upstream CI](https://github.com/openclaw/openclaw/actions/runs/50056177147)
was cancelled before any jobs ran. Range-diff matched all 13 morning
patches unchanged. The same native comparisons and removal criteria apply.

Patch 14 adapts [the OpenShell change](https://github.com/ceckert/openclaw/commit/5ebea4ec7c92e25bc60f133ac803a219c1aa1bd3)
with regenerated config baselines and two lint fixes. Native plugin settings
are global. The patch lets each agent override workspace and image, can require
an isolated workspace, and preserves placement metadata across registry updates.
Retire it when upstream provides equivalent overrides, isolation and persisted
placement. The root package omits the plugin, so the packer vendors the matching
OpenShell package and Gateway installs it from the archive. This leaves the
external CLI and agent configuration to the operator.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay. With the same local
historical mappings as in the morning run, all 11 SQLite files matched under SQLite 3.53.4
and 3.54.0. The 17 isolated reload tests, 60 focused OpenShell and sandbox
tests, `pnpm check`, both config checks, package inventory and 25 staged npm
tests passed. The focused tests used a mock CLI. There was no live sandbox run.
Browser resources and SDK declarations changed only in provenance and source
headers. Both objects and the [prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-5fff6050c899-20261217)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-04b1ed40.tgz` | `1797521567503147` | `04b1ed4049542d4a9217149cc7d8965df077dbc246498dce27e7a3a767d3ba24` |
| `openclaw-mattermost-bd346998.tgz` | `1797521500716449` | `bd346998510014807b742ad7558d7f47ad46b0b23de963c94e59a5e984a6574c` |

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/859abf3e-f03b-4f09-9533-aa5ebdf9ba72?project=octogee)
and [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/17e92486-1cb8-4b01-9544-06eef65210da?project=octogee)
passed on the first attempt, including the restricted-role roll from
`e9c9cd30`. Only `sourceSha` changed in agent catalog generation
`1797522164500835` and Builder state generation `1797522164596609`. Cloud lint, the scripts
gate, both package type checks and 99 focused tests passed.

### December 17 refresh

OpenClaw `2026.12.14` was frozen at `64332ee938c580544180c35e6e2b71218de32ad7`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/50056177147)
was cancelled before any job ran. The last green [scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/49172538837)
at `8937ecff593c412e57c64a740e9a54b8e8cfb629` passed 152 jobs and skipped 12.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261217)
ends at `1261ef333011b5c72f1ad5887b02dc1aa1e7d296`. Range-diff paired all
13 signed-off patches, five unchanged and eight adapted. Native startup
avoids live integrity scans. Both incomplete cron handoffs still refuse
without changing the surviving table. Idle schedulers can release leases.
Unchanged config saves keep the running config, and Mattermost edits update
queued history and reach the system event handler. The retained boundaries
and removal tests below still apply.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay. Supplying the native
generator’s historical mappings locally verified all 11 SQLite files on
both trees with SQLite 3.53.4 and Node 26.12.1 with SQLite 3.54.0.
`pnpm check`, both config checks and 17 isolated reload tests passed.
The 117 focused files and 79 native controls had two expected failures
each. PostgreSQL 16 covered all 12 overlay database skips across 57 tests.
The Doctor migration passed with upstream CI’s 512 locks per transaction
after the local default exhausted the lock table.

The three SDK contracts, broker runtime, archive inventory, import graph
and 25 staged npm controls passed. SDK declaration bytes are unchanged.
Browser resources include updated connection and update messages.
[Workspace UI #6487](https://github.com/octogee-ai/octogee/pull/6487)
covers Browser tabs and the toolbar icon separately.
Both objects and the [prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-1261ef333011-20261217)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-4e12671f.tgz` | `1797515765987086` | `4e12671f3da9864931a3d6512e2ffbbb3d679fcee8df5bf30169357fb804453d` |
| `openclaw-mattermost-0f37827d.tgz` | `1797515709471619` | `0f37827d4f6630aa87faf9cd5199244d40f2088ae3a7ab6984d0356422955274` |

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/e16efbd6-c562-4765-a8a8-19e7c1ba492f?project=octogee)
and [PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/2384546e-4783-4f2b-9be3-ddebbf080521?project=octogee)
passed on the first attempt, including the Linux full-plugin installer,
the restricted-role roll from `e9c9cd30` and Builder memory restore.
Only `sourceSha` changed in agent catalog generation `1797516276541612`
and Builder state generation `1797516276642545`. Cloud lint, the scripts
gate, both package type checks and 99 focused tests passed. Gateway Edge
passed Go race tests and 1,712 Vitest cases with 54 skips.

### December 15 refresh

OpenClaw `2026.12.12` was frozen at `67cb44f9b4b3aaa4340f57d0ae62be76ee84df57`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/49611276991)
passed `security-fast` and skipped 43 jobs, including builds, UI and PostgreSQL.
The latest green [scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/49172538837)
at `8937ecff593c412e57c64a740e9a54b8e8cfb629` passed 152 jobs and skipped 12.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261215)
ends at `140f7f4a6ec5dfa2f51a807a79ce9bb072735a3c`. Range-diff pairs all
13 signed-off commits, ten unchanged and three adapted. Native bootstrap
identity, cron creator admission, archived session enrichment and activity
partitions remain. The overlay retains creation claims for reused homes,
schedule handoff and current channel membership on those partitions.
The retained boundaries and removal conditions below still apply.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay. With OpenClaw’s
historical mappings supplied locally as in its generator, all 11 SQLite files
matched on native and overlay under SQLite 3.53.4 and Node 26.12.1 with
SQLite 3.54.0. `pnpm check`, channel metadata, config docs and 17 isolated
reload tests passed. The native comparison passed 1,863 tests with two
expected failures and two database skips. Restoring native test isolation
fixed cleanup of a locked session. All 31 session-facts tests passed.
All 12 database-dependent skips in the focused overlay suites passed
in the separate 55-test PostgreSQL run.

The three plugin contracts, broker runtime, package inventory, import graph
and 25 staged npm controls passed. SDK declarations are unchanged.
Browser resources gained `loadOn` metadata and updated status messages.
[Workspace UI #6458](https://github.com/octogee-ai/octogee/pull/6458)
covers Browser tab recovery and paste feedback separately.
Both objects and the [prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-140f7f4a6ec5-20261215)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-2c7ddd80.tgz` | `1797361597397198` | `2c7ddd80d862cf385245d6c11d32eedac5a86626d68d1176c7e20e8e80183e1b` |
| `openclaw-mattermost-4f45ea37.tgz` | `1797361529615650` | `4f45ea3740ad95d4e0af9f090bdf13b9a3642d4d2794899b825d302ca2042597` |

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/42883604-ec2d-4525-abf9-c55412ad3359?project=octogee)
passed the installed pair, nested npm controls and Linux full-plugin installer.
[PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/0eb35659-4bd0-4888-97e9-90d90f73e81c?project=octogee)
passed the restricted-role roll from `e9c9cd30` and Builder memory restore
and retry. Both builds passed on the first attempt. Only `sourceSha` changed
in agent catalog generation `1797362245273874` and Builder state generation
`1797362245380017`. Cloud lint, the scripts gate, scripts and Gateway Edge
type checks and 96 focused tests passed.

### December 14 refresh

OpenClaw `2026.12.10` was frozen at `9ccc78f82260f1d1a11063f8c471f1b297eb8ba6`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/49407947979)
passed only `security-fast` and skipped 41 jobs. The last green
[scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/49172538837)
at `8937ecff593c412e57c64a740e9a54b8e8cfb629` passed 152 jobs and skipped 12.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261214)
ends at `ecabfb0438ecd4061572bcb52f64422134ca88d0`. Range-diff pairs all
13 signed-off commits, six unchanged and seven adapted. Native
[#222580](https://github.com/openclaw/openclaw/pull/222580) now owns async
inbound registry loading and lender retention. Native cancellation, reload
cleanup, session activity invalidation and Mattermost fixture cleanup remain.
The overlay still joins strict stops, settles superseded reloads and checks
channel membership on retained session partitions. The retained boundaries
and removal conditions below still apply.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay. The catalog check
used OpenClaw’s historical mappings locally, matching its schema generator.
All 11 files matched byte-for-byte on native and overlay under SQLite 3.53.4
and under Node 26.12.1 with SQLite 3.54.0. Production types, `pnpm check`,
channel metadata, config docs and all 17 isolated reload tests passed.
The native comparison passed 741 tests and the focused overlay run passed
2,541, each with two expected failures. All five PostgreSQL-only skips passed
separately. One local Doctor migration transaction aborted with the default
container settings. All 13 agent database tests passed on a fresh instance
with upstream’s lock and shared memory settings.

The three plugin contracts, broker runtime, root package inventory and import
graph and 25 staged npm tests passed. SDK declarations are unchanged.
Browser resources gained four strings. Both objects and the
[prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-ecabfb0438ec-20261214)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-244ad599.tgz` | `1797289950497302` | `244ad599e18f2c0fcc1d4983c6bca7cb6dbf0d90cd4404f49b4e6a1eb2d8a09f` |
| `openclaw-mattermost-c74d9cb7.tgz` | `1797289879731641` | `c74d9cb7103a2f92fc4d15bc80548140b6f65bbd5f251a96a6c6e1dc2cfc6f70` |

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/424e742b-f2ff-48a8-89d2-ecfe69ddbe7c?project=octogee)
passed the installed pair, nested npm controls and Linux full-plugin installer.
[PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/646145d5-9967-4815-be3a-3b9e709f0a6f?project=octogee)
passed the restricted-role roll from `e9c9cd30` and Builder memory restore
and retry. Both builds passed on the first attempt. Only `sourceSha` changed
in agent catalog generation `1797290412565515` and Builder state generation
`1797290412650290`. Cloud lint, the scripts gate, scripts and Gateway Edge
type checks and 69 focused package, SDK, image and Browser tests passed.

### December 13 refresh

OpenClaw `2026.12.10` was frozen at `b5c4dae632a201c6ab8f52576f2aa7255896a773`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/49154978666)
passed only `security-fast` and skipped 41 jobs. The last green
[scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)
at `442b2db488921f0a9fc4130ab9c07ddf9633fede` passed 151 jobs and skipped 11.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261213)
ends at `68b54a63821a23ca712253be479452b0a2ca0b60`. Range-diff pairs all 11
previous commits, two unchanged and nine with differences. Native
[#217705](https://github.com/openclaw/openclaw/pull/217705) owns the
five-second commit deadline. The overlay still carries the caller’s earlier
deadline through queued work. Native lease settlement, stop cleanup and
personal pin ordering remain. Strict stop still joins startup, and channel
membership changes invalidate the native session projection. The retained
boundaries and removal conditions below still apply.

Commit 12 applies the existing channel membership check to mention recipients.
The directory regression failed before the change and passed after it,
including revocation of pending delivery. Commit 13 corrects SQLite descriptor
and staging fixtures and follows native migration warnings and unversioned
config metadata. All 13 commits are signed off.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay. With upstream’s
catalog history included, all 11 files matched on native and overlay under
SQLite 3.53.4 and Node 26.12.1 with SQLite 3.54.0. Node 26.15.0 with SQLite
3.55.0 failed on both trees at historical agent hash `067f95cffb76`. It
reports two hidden FTS columns in `agent-v14-core` as `BLOB` instead of an
empty type. The release catalogs retain the historical mappings.

The native baseline passed 379 checks. Across runs, all 119 affected test
files passed, including 27 PostgreSQL cases. The final build passed all 17
isolated reload tests. The root inventory and import graph, three plugin
contracts, broker runtime and 25 staged npm checks passed. The SDK
declarations are unchanged. Browser resources and SDK metadata were
regenerated from the same checkout.

Both objects and the [prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-68b54a63821a-20261213)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-a139cae6.tgz` | `1797199968965967` | `a139cae60185183f1b4696231d78f53abf017165b9107fa66b5a0410c1b59461` |
| `openclaw-mattermost-79e30e60.tgz` | `1797199902331808` | `79e30e60f9e2f62b0385d65284fd3bedbb520f46530801d11b015af3b806eee2` |

[Installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ad0a5e73-8eb2-42ab-8516-b1c9c52a65c2)
passed the installed pair, all 25 nested npm checks, the Linux full installer
and three native Codex hooks.
[PostgreSQL 16](https://console.cloud.google.com/cloud-build/builds;region=us-central1/86a1ed8d-2060-4837-a97b-93c8c903b87d)
passed the restricted-role roll from `e9c9cd30` and Builder memory restore
and retry. The 15 routines, 19 triggers and 339 expressions are unchanged.
Only `sourceSha` changed in catalog generation `1797200507388732`. Both
builds passed on the first attempt.

Cloud libraries, lint, the scripts gate, affected package typechecks and
68 focused package, SDK, image and Browser checks passed.

### December 12 refresh

OpenClaw `2026.12.10` was frozen at `306570797641bc6fcd8a16cc69826e9f821b7559`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/48978570072)
was cancelled before any jobs ran. The last green
[scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)
at `442b2db488921f0a9fc4130ab9c07ddf9633fede` passed 151 jobs and skipped 11.

The [overlay](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261212)
ends at `60447d2c5018df0e9949fe59f0544570e6f0bbb3`. Range-diff pairs all
ten previous topics. Six are unchanged and four were adapted. An eleventh signed-off
commit fixes a lint error in the shared error constructor. The retained
boundaries and removal conditions below still apply. Native cron request
authority and session inbox schema changes stay in place. The retained cron
catalogs were regenerated. Scoped reload preserves native inventory on
alias-only changes, including superseded reloads. A shared pending-deletion
error constructor restores interrupted detach cleanup across module copies.
Mattermost and session sync follow the new request frames, channel config
baselines and worker inventory.

Node 24.22.2 and pnpm 12.15.0 built the clean overlay with a frozen lockfile.
Preflight, types, config, docs, formatting and policy passed. Lint passed
across the original extension and script runs and the corrected core rerun.
All 725 focused overlay cases passed across the runs, including 17 reload
cases rerun at their normal timeout after two timeouts under load. The final
constructor change passed all 22 detach and deletion cases.
The native Node baseline passed 436 checks. The pinned Bun runtime failed
27 native SQLite catalog cases. [OpenClaw #219359](https://github.com/openclaw/openclaw/pull/219359)
addresses that difference separately and is outside this pin.
The root archive inventory and import graph, three plugin source contracts,
installed broker checks and 25 staged npm controls passed. The SDK declaration
bytes are unchanged. The SDK manifest, provenance and Browser resources were
regenerated from the overlay.

Both write-once objects and the [prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-60447d2c5018-20261212)
passed SHA-256 verification.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-e731a4d6.tgz` | `1797087732098142` | `e731a4d6d613055a5cfc2aa7d78930d4de247757b890ec1f6c594795f80047cb` |
| `openclaw-mattermost-cd9e985e.tgz` | `1797087668492758` | `cd9e985e9c63751693ab0eba6decbdd2a3b6ffea3d82c06e23fc9a795075b6e7` |

[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/fd2c81fe-887d-498e-b5de-34f35c952631)
verified the installed core, Codex, Parallel and Mattermost versions, 25
nested npm controls, the Linux full installer and three native Codex hooks.
[PostgreSQL 16 qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/f805022a-8fc6-48b2-b4d8-312274540489)
passed the restricted-role roll from `e9c9cd30` and Builder memory restores
and retry. The 15 routines and 19 triggers are unchanged. Thirteen new
trajectory archive expressions bring the total to 339. Cloud libraries
rebuilt with catalog generation `1797088176604544`. Both builds passed on
their first attempt.

Cloud lint, the scripts gate, typechecks and 63 focused release, package,
SDK and Browser checks passed.

[Workspace UI #6311](https://github.com/octogee-ai/octogee/pull/6311) updates
the Customize icons and English catalog separately. The product app built,
396 focused product checks passed and the native UI passed 40 checks.

### December 11 refresh

OpenClaw `2026.12.8` was frozen at `b9ce75874b441e23dba378f919b3aadfbb130a3b`.
The push CI ran `security-fast` successfully and skipped 41 jobs. The last green
scheduled full CI passed 151 jobs at `442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/48785668498) ·
[Full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The ten signed-off topics rebase to `7313cd59aa74a00b23792a991ddabb8ab8ede8a6`.
The range-diff pairs six unchanged and four adapted topics. Native now owns the
lazy startup and state-migration imports, including loading the MCP OAuth writer
before claiming the legacy source. The rebase removes the overlapping hunks and
keeps the remaining config, Doctor and cron custody behavior. The reload tests
retain native accepted-surface timestamp handling, and the Mattermost topic
regenerates the config baselines and worker inventory.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261211) ·
[Native startup changes](https://github.com/openclaw/openclaw/pull/216005)

Five contributions closed without merging. The frozen source still lacks their
SQLite path diagnostics, Doctor backup flag, terminal reply marker, intentional
config reductions and retained-agent handoff, so those behaviors stay in the
existing overlay topics.
[#214048](https://github.com/openclaw/openclaw/pull/214048) ·
[#217702](https://github.com/openclaw/openclaw/pull/217702) ·
[#217700](https://github.com/openclaw/openclaw/pull/217700) ·
[#193636](https://github.com/openclaw/openclaw/pull/193636) ·
[#178755](https://github.com/openclaw/openclaw/pull/178755)

The full package build used Node 24.22.2 and pnpm 12.15.0 with a frozen lockfile.
Both archives use the clean overlay HEAD. Native production typechecks, config
and docs checks, preflight, lint and policy passed. The native baseline passed
96 focused checks. The overlay passed 251 tests and skipped two. The root
archive inventory, three native plugin source contracts, installed broker
runtime contract and 25 staged npm controls passed. The SDK declaration bytes
match the previous package. Its manifest and provenance and gateway-edge’s
Browser resources use today’s source.

Both write-once objects and the GitHub mirror passed full SHA-256 readback.
[Prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-7313cd59aa74-20261211)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-977ecffc.tgz` | `1796995795744682` | `977ecffc69f219fbccce90bd41f3b3b0d7b2a01752e02f09391f89841ec62481` |
| `openclaw-mattermost-18c8c147.tgz` | `1796995724682533` | `18c8c147329f601b4c9b05faeef7694ce274b60b28c06f8e5a1b511f051c02ca` |

Installer qualification verified the source-matched OpenClaw, Codex, Parallel
and Mattermost packages, the installed npm distribution controls and the Linux
AMD64 full plugin installer.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/74b0c849-9047-4569-9171-f0e8c7406410)

PostgreSQL 16 qualified 15 routines, 19 triggers and 326 expressions. The
restricted-role pin roll from `e9c9cd30` and the Builder memory restore and
retry test passed. The definitions match the previous catalog. Cloud libraries
rebuilt with the source-stamped catalog from generation `1796996339984303`.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/17e4f2ea-35c8-4205-be15-ebe22a66a028)

Cloud lint, gateway-edge typecheck and 63 focused release, packaging, SDK and
Browser provenance checks passed.

The workspace UI snapshot updates the Browser screencast and Computer video
and audio transport. The product app built and passed 146 focused product
checks. The frozen native UI passed 89 stream tests.
[Workspace UI PR](https://github.com/octogee-ai/octogee/pull/6286)

### December 10 refresh

OpenClaw `2026.12.7` was frozen at `23778b49040a2d9d0f74208421219903d0bd7ae0`.
CI at that tip was cancelled before jobs ran. The last green scheduled full
run passed 151 jobs at `442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/48566812021) ·
[Full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The overlay at `60f3528381c742338e76c736e2a1e9f239b0db01` rebases the ten signed-off
Wave 3 commits from `3276e4c92629..4ab49374d3c`. The range comparison pairs six
unchanged and four adapted commits. Use `--creation-factor=90` to pair the
detach topic after native moved the generated validators out of Git. Protocol
generation picks up the retained agent and session schemas. The cron topic
preserves the native agent-upgrade diagnostics alongside lazy migration imports.
The channel topic uses native account normalization. The Mattermost topic keeps
live visibility checks for both `invited` and `none` membership and regenerates
the config baselines and worker inventory.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261210) ·
[Wave 3 source](https://github.com/ceckert/openclaw/pull/15)

The previous base already includes the native agent removal, config recovery,
PostgreSQL idle reconnect and schema-40 predecessor fixes. The overlay carries
the separate transcript pre-transaction admission refresh and removes the
obsolete schema-39 documentation hunk. Native config recovery and PostgreSQL
connection controls passed 61 tests. The closed voice consult steering change
is absent. Wave 3 uses the platform schedule and approval owners and drops the
fork requester fields and Dashboard participant-label patch.
[#191463](https://github.com/openclaw/openclaw/pull/191463) ·
[#193596](https://github.com/openclaw/openclaw/pull/193596) ·
[#193875](https://github.com/openclaw/openclaw/pull/193875) ·
[#197425](https://github.com/openclaw/openclaw/pull/197425) ·
[#189418](https://github.com/openclaw/openclaw/pull/189418)

The full package build used Node 24.22.2 and pinned pnpm 12.15.0 with a frozen
lockfile. Both archives identify the final clean overlay HEAD. Config, protocol,
worker inventory, production, script and root test typechecks passed. The focused
overlay test runs passed 336 tests and skipped one platform-specific test.
The root archive integrity check, three plugin source contracts, broker runtime
contract and both sets of 25 npm distribution controls passed.
`@octogee/openclaw-plugin-types` was regenerated from the packer. Its declarations
match the previous package, and its version and provenance identify today's
source. Gateway-edge Browser resources use that same source.

Both write-once package objects and the GitHub mirror were read back and
verified against their full hashes.
[Prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-60f3528381c7-20261210)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-b1a0c998.tgz` | `1796914592068912` | `b1a0c998f262501620a0ae7602a7d5dd770f92d8f87d91d51aa59f137faaede2` |
| `openclaw-mattermost-59c647dc.tgz` | `1796914527561823` | `59c647dcc5008bd9ba756b6e5027faa0b0e2578b49debd01b0e2b27b07218410` |

Installer qualification passed for the source-matched OpenClaw, Codex, Parallel,
and Mattermost packages, the staged and installed npm controls, and the Linux
AMD64 full plugin installer.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/621ab6ba-0b3c-4de6-86de-e110ab784316)

PostgreSQL 16 qualification passed for 15 routines, 19 triggers, and 326
expressions. The definitions match the previous catalog. The restricted-role
pin roll from `e9c9cd30` passed, and the Builder memory test preserved private
recall through two fresh restores and a retry. Cloud libraries rebuilt with
the source-stamped catalog from generation `1796915141586524`.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/206696ad-e489-4ac4-bd02-02718695ff8c)

Cloud lint, gateway-edge typecheck, and 63 focused release, packaging, SDK and
Browser provenance tests passed.

The separately qualified workspace UI snapshot updates Computer reconnect focus
and the shared native client and tool display bundles. Its independent app pin
matches the generated provenance.
[Workspace UI PR](https://github.com/octogee-ai/octogee/pull/6276)

### Wave 3 slim mobility overlay (`octogee/wave3-slim-mobility-overlay`)

Based on frozen OpenClaw `2026.12.6` (`3276e4c9262960703e50580b3e2546457b52667a`),
`octogee/wave3-slim-mobility-overlay` slims the 30-commit `1cafbc5bfaa0` series
by dropping 78 files across platform-migrated fork layers (`ctx.scheduledRequester`,
VM `reviewerGuard` / single approval reviewer / fork requester propagation, and
optional dashboard participant labels) plus all 29 intermediate fixup commits,
while retaining the minimal 1-field `event.isFinalReply` public observer flag on
`message_sent` and organizing the retained platform overlay into 10 clean,
single-purpose DCO-signed topic commits:

1. Retained SQLite non-regular worker path failure diagnostics
2. Retained-home prelaunch config authoring (`config patch --allow-size-drop`, first-write health baseline, `doctor --skip-recovery-backups`, lazy offline Doctor/migration imports)
3. Agent detach/restore batch RPCs (`agents.detach`, `agents.detachMany`, `agents.restoreMany`) and reused-home creation claim custody
4. Detached agent SQLite FD probe guard, deferred model republication, and PG transcript pre-tx admission refresh
5. Outbound delivery detach fence (`delivery-queue` retirement and racing enqueue fence)
6. Cron migration custody (`cron.migration` hold/export/stage/activate/rebind and retained legacy schedule validation)
7. Scoped channel account hot-reload, supersession settlement, strict stop, and async PG web-secret reload
8. Shared lifecycle worker monotonic reclamation deadline
9. Mattermost channel parity (`threadSessionScope: channel`, `none`-policy channel membership sync, inbound parity `#186891`, message actions/multi-file `#186893`, plus regenerated Gateway validators, config baselines, and worker inventory)
10. Gateway voice relay transport (`gatewayRelayTransport`), desktop control bounds, and pinned CUA 0.38.0 / security dependency overrides

The December 10 refresh publishes this series on the next frozen upstream tip.
The original Wave 3 declaration bytes matched the December 9 pin
`1cafbc5bfaa0`.

### December 9 refresh

OpenClaw `2026.12.6` was frozen at `3276e4c9262960703e50580b3e2546457b52667a`.
Its push CI passed `security-fast` and skipped 41 jobs. The last successful
scheduled full CI at selection used `442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/48318852107) ·
[Full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The overlay at `1cafbc5bfaa0135650fb5d6cba3be88593004ee4` carries all 28 prior
commits. The range-diff pairs 25 unchanged and three rebased commits, including
the regenerated Gateway validators, config baselines, and worker inventory.
Two follow-up commits narrow filesystem errors with the native helper and
adapt the reload tests to the current ownership and plugin result contracts.
The native reload diagnostic now provides the error stack and cause.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261209)

The full package build used Node 24.22.2 and pnpm 12.15.0 with a frozen lockfile.
Both archives identify the clean overlay HEAD. The native config and validator
checks, 217 focused overlay tests, root tarball integrity check, all 25 patched
npm controls, and 57 cloud packaging and Browser provenance tests passed.
Gateway-edge Browser resources were generated from the same source. Production,
script, and root test typechecks, lint, and the separate policy lane passed.
The full format check flagged `src/gateway/server-methods/gateway-client-identity.ts`,
which is byte-identical to the December 8 overlay.

The package bucket and GitHub mirror were checked against both full hashes.
[Prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-1cafbc5bfaa0-20261209)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-28bc3fdf.tgz` | `1796827268133414` | `28bc3fdfa908ea2af457ac5626e5205493ec6b12ebdb27fa735ff9fa97003d0d` |
| `openclaw-mattermost-eac0408a.tgz` | `1796827205058687` | `eac0408a91ddc14d811f4fee1f513dbb4b7d17cd351f326bfc6e203d6c1f5731` |

Installer qualification passed. The installed OpenClaw, Codex, Parallel, and
Mattermost packages match the overlay source. The staged and installed npm
controls and the Linux AMD64 full plugin installer passed.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/fcf0db6c-a327-402d-b766-ea0912396ed3)

PostgreSQL 16 qualification passed for 15 routines, 19 triggers, and 326
expressions. The catalog definitions match the previous pin. The retained-state
roll from `e9c9cd30` passed under the restricted Gateway role. Cloud `core/`
was rebuilt with the source-stamped catalog from generation `1796827680059711`.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/d838902a-e794-4be1-b10d-b98d116ee44b)

The separate workspace UI snapshot updates Browser and Computer resize handle
highlighting and passes 163 focused product and island tests.
[Workspace UI PR](https://github.com/octogee-ai/octogee/pull/6223)

### December 8 afternoon refresh

OpenClaw `2026.12.5` was frozen at `19563fbf1a91d52a551698055a602a125b6ff91e`.
Its push CI passed `security-fast` and skipped 41 jobs. The last green
scheduled full CI passed at `442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/48186983552) ·
[Last green full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The overlay `5d36f31eb60a7267b6a773dc8c437f25c53e9d79` retains all 27 morning commits.
The range-diff pairs 24 unchanged and three adapted commits. The adaptations
preserve native membership and bounded outbound queue reads, recheck SQLite
retirement at publication, retain chat participant labels, and regenerate
validators, config baselines, and the worker inventory. The extra type-only
commit reuses the typed publication results in SDK declarations. The first
package build failed at 5,388,584 bytes. The fixed build passed at 5,369,565
bytes under the same 5,385,536-byte limit.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261208-pm)

The full package build used pnpm 12.15.0 and a frozen lockfile. Production
typechecks, config and validator checks, 101 focused tests, both archive
source stamps, the root tarball integrity check, and all 25 patched npm
controls passed. The aggregate native lint run was interrupted to release
the package build lock. Browser resources were generated from the same SHA.

Both archives were created write-once and verified against their bucket
generations and the prerelease mirror.
[Prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-5d36f31eb60a-20261208)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-e7c45a53.tgz` | `1796774865471334` | `e7c45a53035d0d2d4c7b25b7ce002e48ec380d781cbdc91a2a9ebe8a3b41fbc8` |
| `openclaw-mattermost-b7aede33.tgz` | `1796774790767298` | `b7aede331283be2838aae34396601ee0255c3681339420b1a923c2c71dc1b7fc` |

Installer qualification passed with source-matched OpenClaw, Codex, Parallel,
and Mattermost, the staged and installed npm controls, and the Linux AMD64 full
plugin installer target.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/a345f415-ced9-4fb0-a73e-b6686745c1bb)

PostgreSQL 16 qualification passed for 15 routines, 19 triggers, and 326
expressions. Definitions matched the previous catalog. The retained-state roll
from `e9c9cd30` passed under the restricted Gateway role. The source and built
catalog came from generation `1796775208680185`.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ab9dfcd8-be2d-46e7-8b58-6e6340becbdd)

The separately tested workspace UI uses Solid 2.0.5.
[Workspace UI PR](https://github.com/octogee-ai/octogee/pull/6216)

### Retained failure diagnostics

The November 27 refresh carried two diagnostics in
`8a131c06e71e7832006c90e885a396aecd5c5774`. The SQLite worker path diagnostic
remains in the overlay. The December 9 source includes the reload error and
cause diagnostic in native OpenClaw `8da9c4adf3e`.

- **SQLite worker path.** A shared gateway's config reload failed with
  `SQLite worker database path must identify a regular file` and nothing else.
  The check follows symbolic links and treats a missing file as absent, so the
  path existed and resolved to a directory, FIFO, socket or device. The message
  named neither the path nor what it found, and a shared gateway opens many
  agent databases. The message now keeps that sentence and adds the resolved
  path and the entry found, for example `: <path> (found directory)` or
  `(found symbolic link to directory)`. Files: `src/infra/sqlite-worker-identity.ts`
  (all three throws), `src/infra/sqlite-worker-broker-admission.ts` and
  `src/agents/auth-profiles/usage-write.ts`.
- **Config reload failure log.** `config reload failed:` logged
  `String(error)` only, with no stack or cause. It now keeps that first line and
  adds the stack frames and a `Caused by:` line, the shape other gateway failure
  logs use. Files: `src/gateway/config-reload-candidates.ts` and
  `src/gateway/config-reload.ts`. Tests that matched the whole line now match
  its first line through `configReloadFailureLine` in
  `src/gateway/test-helpers.assertions.ts`.

Native OpenClaw still omits the entry path from the SQLite error. The path
can include the state directory and an agent id with a user slug, so the line
belongs in operator logs only.

After a recut, check the source and run the tests:

```bash
git grep -n createNonRegularDatabasePathError -- src/infra src/agents
git grep -n formatConfigReloadFailure -- src/gateway
node scripts/run-vitest.mjs run src/infra/sqlite-worker-identity.test.ts
node scripts/run-vitest.mjs run src/gateway/config-reload-candidates.test.ts
```

The first command must find the three identity throws, the broker admission
throw and the usage write throw. The identity test must expect the path and
`(found directory)`. The reload test must expect stack frames and `Caused by:`
after the first line.

On a gateway, the failure now logs `config reload failed: Error: SQLite worker
database path must identify a regular file: <path> (found <entry>)` followed by
`at` frames. If it recurs, read the path from that line and inspect it before
replacing the pod, without changing anything:

```bash
kubectl -n <namespace> exec <pod> -c gateway -- sh -c \
  'find -L "${OPENCLAW_STATE_DIR:-$HOME/.openclaw}" -name "*.sqlite*" ! -type f -exec ls -ld {} +'
```

Record what the path held, then replace the pod. Remove each diagnostic once
the selected base names the path, or logs the stack and cause of a reload
failure, natively.

### Deferred agent model preparation

A deferred project agent can finish database admission after its early model
publication is withdrawn by a concurrent Gateway refresh. The agent remains
connected while model-auth status and reply dispatch are unavailable. The
native startup owner now checks its prepared model after migration and republishes
only when missing, joining any affecting publication and honoring cancellation.
The existing config, deletion, secret and database admission checks remain in
force. Remove this overlay when the selected OpenClaw source contains an
equivalent fix.

A Gateway regression withdraws the early publication while migration is held.
It fails on the previous source and passes with this change, including native
model-auth status and chat admission. Focused startup tests cover an unrelated
publication and shutdown during the replacement wait.

### Retained-home boot and prelaunch authoring

[OpenClaw #193596](https://github.com/openclaw/openclaw/pull/193596) repairs two
PostgreSQL startup paths: prepared config recovery passes its existing async
backup validator, and the synchronous final lease guard uses the existing
narrow engine-admission scope to read current durable lease ownership. Expired,
revoked or replaced leases still refuse publication. Backup selection, source
identity checks and normal serving recovery remain native-owned.

Normal recovery correctly restores the backup roster, including its coach.
Octogee must therefore author intentional prelaunch reductions through the
native config writer instead of raw file replacement. A narrow offline-only
`config patch --allow-size-drop` option forwards the writer's existing explicit
size-drop intent; omitted agents still require explicit null removals. The
Gateway must be stopped. Octogee keeps the accepted system-config commit and
existing watcher isolation, disables customer channels/cron/bindings, and boots
only `octogee-unmatched-route`. It adds no system coach, repair loop or recovery
owner. Fresh-home proof also exposed a missing first-write health baseline;
retained-home proof exposed recovery preview running before database selection.
The native health owner now establishes a baseline for a first accepted write,
retains inherited-anomaly refusal, and restores true absence on rollback. The
existing early recovery preview uses a scoped configured engine so it reads the
same health state as admission. These fixes and the CLI option are tracked in
[OpenClaw #193636](https://github.com/openclaw/openclaw/pull/193636); final compiled
lifecycle proof covers fresh and retained PostgreSQL-state homes, two cold starts,
byte-exact original backups, live-owner refusal, retained session/history after
coach reattachment, and ordinary corruption recovery. The installed Octogee writer
is additionally exercised in complete-image qualification.

### Retained-agent live import repair

A reused Builder home can boot with a completed detach record and no configured
agent. Replacing its retained PostgreSQL anchor during a live import then made
`agents.create` fail during config preflight: the creation claim had already
closed even though publication still needed the recreated identity. The overlay
keeps that existing claim through preflight and settles its handles at the native
config writer’s precommit hook. Cleanup failures still prevent publication and
roll back staged auth. It adds no Doctor run, deletion-journal bypass, or recovery
owner. Remove this patch when the selected OpenClaw source carries the same fix.

The real PostgreSQL RPC regression is red on the previous source and green on
this source, preserving store identity, full history, live reads and session
creation before restart, and writes after restart. Existing staged-auth commit,
rollback, close-failure and post-publication bookkeeping tests also pass.
Core typecheck, scoped lint and independent review cover the source change.

### PostgreSQL idle recovery after suspension

Native [#193875](https://github.com/openclaw/openclaw/pull/193875) now validates
idle retained PostgreSQL connections before their next query. The transport
reconnects before dispatch when needed and preserves the transaction and
uncertain-outcome rules. The overlay drops its duplicate transport change.
The regression covers the first operation after losing a retained socket while
the Gateway was suspended.

### PostgreSQL state created before bootstrap deferral

State from the oldest retained pin, `e9c9cd30`, can predate the nullable bigint
`workspace_setup_state.bootstrap_deferred` column. Native
[#197425](https://github.com/openclaw/openclaw/pull/197425) recognizes the
supported predecessors and finishes the column during writable admission.
Inspection preserves the existing schema and unrelated drift still fails.
The overlay drops its generic additive-column path and uses the native
migration and regression fixtures.

### Native adoption and retained product boundaries

Native and overlay both declare state schema 43 and agent schema 50.
Upstream owns the session-list, retained PostgreSQL creation and Doctor
auth-alias fixes, as well as worker-backed Talk steering. The Talk
overlay supplies gateway voice relay transport.

The native project-icon route stays intact. Existing workspace icons use
the prepared session-sharing owner to honor Octogee channel-member access and
revalidate membership before publishing bytes. List selection consults the same
membership policy when deciding whether a visibility decision can be reused.

Mattermost retains channel-scoped sessions, reply roots and the opt-in
action gates for writes, downloads, pins, search and member information.
The current multi-file contribution is #186893. The older #186891 bundle
was dropped.

Native #167431 owns account removal, channel stop and sibling isolation.
The overlay tracks outstanding config writes and hands unfinished model
and service work to a successor. The December 10 refresh retired the
fork-only requester fields, reviewer guard and Dashboard labels.

Operator cron restore accepts validated `scheduledToolPolicy` and
`toolsAllowProvenance` fields. It checks the account and owner, and
restricts those fields to operators. Remove the extension when native
restore preserves the same authority or Octogee stops recreating jobs
through operator `cron.add`.

The Octogee-only `doctor --skip-recovery-backups` option remains limited to
existing externally protected private-import/upgrade paths. It does not replace
the ordinary source Doctor required before a native SQLite-to-PG port. Native
maintenance admission, migrations, leases and commit authority remain intact.

### PostgreSQL-only Octogee policy and checkpoint retirement

Both Gateway classes now author `database.engine: postgres` for every configurable
portable family: state, agent, Workboard, Logbook and Team Reports. There is no
older-Builder or older-account SQLite runtime mode. Native-required local
credentials, PG anchors and safety/recovery journals remain native SQLite files;
they are not user data engine fallbacks.

The old periodic/preStop SQLite-state checkpoint and download/restore consumer
is removed. It already skipped PG GLOBAL anchors. Its fork-only `backup local`
CLI and paired mixed-engine snapshot owner are therefore removed too, restoring
native backup/restore and credential handling exactly. Native's all-PG
`backup create --local-companion` remains available; it is not claimed to be the
same API. Upstream #178973 was closed unmerged at the user's request because
Octogee no longer uses that proposal. PG GLOBAL recovery retains verified
recorded anchors and never falls back to an old SQLite checkpoint. Detach,
delivery-queue retirement and no-replace physical publication are preserved.

Retained SQLite data or explicit non-PG family selection refuses before the
writer changes config. GLOBAL absence alone cannot prove other stores are
fresh. With the Gateway and embedded writers stopped under their existing
service/hold authority, preserve source config/stores, run ordinary native
`doctor --fix --non-interactive`, and use native `database port --family <family>
--to postgres --dry-run` followed by the actual port for each SQLite family.
Native owns capture, verification, recovery manifests and config publication.
An empty-family port currently reports a verified no-op without rewriting its
selector: after inventory proves every populated store is PG and remaining
families are empty, use native's config writer to select PG for those empty
families. Never flip engine keys over retained SQLite files. Interrupted ports
must resume or roll back through the native manifest owner.

No deployed old-format/store inventory or live migration is claimed by this
isolated refresh. Build main publishes images; it does not deploy or migrate a
running Gateway. Any operational cutover still needs its stopped-source port and
post-port data/Memory/Skills verification.

### Migrating retained Builder stores

The Builder supervisor exposes an operator-only local-socket migration for all
five database families: state, agent, Workboard, Logbook, and Team Reports. On the
retained source allocation that has served traffic, with no active handoff, run:

```bash
/octogee/scripts/node_modules/.bin/tsx /octogee/scripts/ops/migrate-builder-stores.ts \
  --expected-pod-uid=<retained-source-pod-uid> --apply
```

The supervisor refuses standby boots, verifies the source pod UID and released
readiness marker, stops OpenClaw, and serializes migration against start/resume. It runs native
`openclaw doctor --fix --non-interactive` with recovery backups, inventories every
SQLite family, and invokes `openclaw database port --family <family> --to postgres`
for each populated family. Native ports own schema upgrades, data verification,
local credential companions, and recovery manifests. Only a native inventory
proving zero stores permits an expected-value config write for an absent family;
file size is never evidence of absence. Unsupported/custom store paths fail
before any port because Octogee cannot durably restore their anchors.

Before startup is unblocked, the command verifies each PostgreSQL store identity,
records and reads back state, agent, and auxiliary anchors through the fleet
broker, applies pre-boot config patches, and checkpoints system_config to Gitea.
The matching API must be deployed first: a broker that drops auxiliary anchors
fails read-back verification. A durable-record or config-checkpoint failure leaves
a local pending marker and the source held; rerunning retries the unfinished
work without re-porting completed PostgreSQL families. An active native recovery
manifest requires explicit native `database port --resume <manifest>` or
`--rollback <manifest>` while still held, followed by rerunning this command.
Success leaves the Builder held. Add `--resume` to explicitly permit startup only
after all steps succeed.

The provisioner also records newly created auxiliary anchors. Replacement pods
in the same Builder allocation restore those identities at native paths, verify
the PostgreSQL family/store ID, and refuse conflicting local stores or missing
namespaces. Records are bound to the Builder owner, gateway, and allocation
generation; Shared gateways cannot report or attach these global stores. This
does not move auxiliary stores between Builder and Shared placements. Logbook
frame images and other non-database files remain outside the anchor protocol.

Builder boot can preserve SQLite state/config and defer migration to the held
supervisor, but ordinary startup still requires PostgreSQL for every family.
No Doctor or port runs automatically at boot. Retain the source pod and its native
recovery artifacts until verification and durable checkpointing succeed; deleting
it mid-migration can lose the unpublished anchors and local recovery material.
An empty replacement pod cannot establish whether its predecessor had data. This
command requires an image containing the supervisor action and cannot retrofit
older running images. It does not change desired/live releases or reconcile a
failed rollout.

### Retained boundaries and removal conditions

Retention decisions distinguish reproduced bugs from approved optional product
behavior. An open contribution or an existing fork-only consumer is not itself
proof of necessity. A merged upstream PR removes an overlay only when equivalent
behavior is present in the selected base and the affected consumer controls pass.

| Family | Native gap or approved behavior; why the owner is here | Remove when |
| --- | --- | --- |
| Channel membership sync and disclosure | Native now owns invitation-only and linked-session membership filtering. Octogee retains its approved `none`-policy channel-member access, authoritative empty-set sync, explicit-grant precedence and publication invalidation; invitation-only visibility does not replace that mutation contract. Native prepared membership facts replace the overlay target lookup callbacks. | Native authoritative membership methods and read/projection owners provide equivalent revocation and incarnation checks. |
| Mattermost channel session scope | Approved `threadSessionScope: channel` keeps one session per channel while preserving reply roots in both directions. Current writers deliberately select this product behavior. | Native supports that option, or the product explicitly adopts thread sessions and adapts membership/consumers. |
| Overlapping reloads | Track pending write receipts per request so waiting callers can finish while unrelated work drains. A successor inherits unfinished model and service work. | Native passes late-join, retry, superseded-tail and post-commit settlement tests. |
| Lifecycle lease and reclamation deadline | One monotonic worker-visible budget prevents late commits. Native's five-second cap is preserved; the overlay carries one worker-visible monotonic deadline and refuses late authorization. | Native carries the same worker-visible absolute deadline and refuses cancelled, expired and late authorization, or the relevant lifecycle consumer is retired. |
| Detach, reattach and retained PostgreSQL | Approved configured-agent transfer retains original logical/physical identity under native creation/deletion custody; missing PG anchors must refuse rather than create. Native #188350 owns unconfigured retained-store creation admission; its duplicate overlay is removed. | Native public transfer preserves namespace/history and rollback/recovery custody, or a supported migration owner replaces it. |
| Outbound delivery custody | Retirement refuses unfinished authoritative delivery state and fences racing enqueue across all affected agent identities; empty caches are insufficient. | Native detach/deletion fences the same queue and retains idempotent receipts. |
| Cron migration custody | Held/exported/staged/activated ownership, retired fences, hash-bound chunks and drain are beyond ordinary native CRUD. Projection identity includes effective agent plus declaration. | Native migration provides equivalent activation, rollback, drain and two-engine round trip. |
| Retained legacy cron/state inputs | Fingerprints/order/schema checks admit only recognized retained formats and refuse unknown partial schemas; native canonical schemas remain authoritative. | The supported retained restore/move inputs are retired, or native adopts their exact migration. Historical fixtures alone do not prove a deployed inventory; no deployed old-format inventory was inspected in this recut. |
| Voice relay and computer authority | Approved public broker transport retains native session/media ownership; desktop control release, observation/token lifetime and node execution remain bounded. | Native public contracts preserve transport validation, cancellation, fresh observation and late-dispatch refusal. |
| Final-reply notification | Activity tools require terminal final-content classification, not agent-completion inference. Only the public observer flag is retained; delivery custody is native. | Native supplies equivalent classification or the observer is removed. |
| Suspend and wake isolated Builder gateways | [Fork #16](https://github.com/ceckert/openclaw/pull/16) at `c1f4ef87409b` retains five operator-scoped methods (`channels.mattermost.suspend`, `channels.mattermost.resume`, `database.suspend`, `database.resume`, `cron.reconcileAfterSleep`). They pause Mattermost, release PostgreSQL resources and reconcile cron after wake. Mattermost recovery requires socket authentication and complete channel history. The regression suites are `extensions/mattermost/src/mattermost/monitor-sleep.test.ts`, `src/gateway/server-methods/sleep-lifecycle.test.ts` and `src/infra/gateway-postgres-owner.sleep.test.ts`. | Retire when native OpenClaw offers equivalent channel, database and cron lifecycle methods and passes the three regression suites. |
| Dependency and npm packaging | The exact npm 12.2.3 pin and disposable npm distribution patch need installed-byte verification; version equality does not qualify nested dependencies. Native already owns the fast-uri pin, with no fork-only version change. | Native installed closures contain the fixes and the dependency gate passes. |
| Generated schemas, inventories and test support | Describe retained APIs and canonical native owners, not independent features. | Regeneration after the owning feature's removal eliminates them. |


### Retained rollout handoff behavior

The November 1 rollout handoff identified Octogee migration/rollout issues, not
another native cron schema owner. The already-merged #4968 carries coach monitor
declarations with their original key and idempotent restore, while plugin-owned
declarations remain native. A failed source schedule snapshot (including an old
provisioner's 404), or failed durable snapshot publication, now stops the move
before cutover/removal; rollback attempts to restore known fenced jobs on the source before ingress
resumes; failed restoration remains a recovery limitation. Existing retained schedule snapshots remain available to recovery.
Builder recovery now classifies malformed retained local state as fatal, keeping
transient broker failures retryable; real CLI controls prove both classifications
without modifying retained bytes. The operational PostgreSQL runbook matches
this cut's five-family policy and checkpoint retirement.
Old builds that cannot export authenticated creator provenance still need an
explicit rescue/recreation through their rightful owner; this cut never invents
creator identity or runs the live rescue scripts.

A held computer VM can no longer give a release roll priority over its pending
source recovery. An already-running roll of that exact unadmitted VM target ends
its own claim after current recovery/claim checks, leaving cleanup with the
source recovery owner. Cluster/Helm rollback behavior stays with its existing
owner. Live workspace wire tests refresh canonical fixture placement before each
request while reusing the authenticated token. This removes suite-long stale
routing; it does not eliminate a move between a lookup and its HTTP request.
Native Proactive check jobs with empty scratch are preserved as requested.

### Default config writers

Fresh shared and isolated gateway templates record the native migration decisions for
model policy, utility models, Skill Library and webhook listeners. The isolated
Doctor comparison uses native update-repair mode, which preserves optional skill
choices when a test environment lacks their prerequisites.
The isolated gateway writers remove the channel-level Mattermost endpoint and
fill missing account endpoints with the platform URL. Explicit account endpoints
are preserved. A root bot token keeps the platform URL and empty account maps
stay empty.

### Retained PostgreSQL transcript readers

A running transcript worker can retain a reader while the agent store writer
publishes a newer admission revision. Opening its repeatable-read transaction
first left the stale facts unusable and raised `Agent database has no PostgreSQL
schema admission` before the turn reached the model. The native PostgreSQL
snapshot helpers refresh admission while the connection is idle, then open the
same read-only transaction and enforce the existing revision and identity checks.
A two-thread PostgreSQL regression failed with the exact error before the fix and
passed afterward, alongside the agent store, history snapshot, and read-facts tests.
Native `fc864d6cc4c` passed both PostgreSQL controls on the December 30
base, including the retained reader across threads. Remove the fork reader
helper and regression fixture. Keep the independent retained-store identity
checks for agent moves.

### Detached agent admission descriptors

Detach keeps the agent's database registered, and session registry maintenance
still reads registered stores. After detach fenced the database and retired its
admission descriptor, the maintenance turn's admission probe opened a new
process-lifetime identity descriptor on it. The departed agent's deleted
database then stayed open until the Gateway restarted, and a user's move back
to that shared gateway failed with "agent database files are still held open".
The overlay's probe no longer opens an identity descriptor for a path the
reader registry has fenced as deleted. Worker operation admission still does:
re-creating a returning PostgreSQL agent admits its engine anchor before the
roster revives the fence, and refusing that admission fails the return. A
gateway regression detaches an agent, runs session maintenance, lists the
process's open descriptors, then re-creates the agent and reads its history. It
found one descriptor on the detached database before the fix and none after.
Open issue [#195523](https://github.com/openclaw/openclaw/issues/195523)
reports the config-reload variant. Open PR
[#196215](https://github.com/openclaw/openclaw/pull/196215) refuses every
retention of a fenced path, which would also refuse that re-creation. Remove
the overlay when the selected base keeps no descriptor for a detached agent,
still re-admits a returning PostgreSQL agent, and the regression passes without
the overlay.

### Detach and activation-abort integration

Read-only deletion authority checks avoid write transactions while preserving live
lease admission, journal/template ownership, the final host journal fence and all
mutation transactions. Earlier integration qualification exercised authority,
cleanup and outbound custody, including the installed PostgreSQL detach CLI in
an activation-abort replay.

At this pin, Skill Workshop is a bundled plugin. Native ignores unmarked
`plugins.entries.skill-workshop` policy as stale built-in-era configuration and
refuses offline-detach writes against it. Both templates and final config writers
now declare `meta.migrations.skillWorkshopPlugin: true`. Shared retains autonomous
mode off; Builder choices survive. The retired `skills.workshop` key remains absent.
The image gate rejects the ignored-policy warning even when Native reports
`valid: true`.

The class policy and config writer tests in `scripts/go/gateway` and
`gateway-supervisor/go/internal/sysconfig` hold that marker and policy for both
classes, and the image gate validates each template with the installed CLI.

### Upstream contributions

#189036, #191463, #193596, #193875, #197425, #207806, #216005, #217705 and
#228203 are in upstream main (with #207806, #216005, #217705 and #228203
superseding earlier fork/carry hunks, plus upstream launcher size bounds in
`update-launcher-repair.ts` and `file:` URL query/hash preservation in
`native-module-require.ts`).

[Account-scoped removal](https://github.com/openclaw/openclaw/pull/167431)
and the [launcher size bound](https://github.com/openclaw/openclaw/pull/228198)
are also native. The [local elapsed-time fix](https://github.com/openclaw/openclaw/pull/233507)
landed at `8af1c31e0f21` and is in the January 1 base. Remove that part of 0006.

On January 1 all 16 open OpenClaw heads matched their fork refs.
Eleven have a passing ClawSweeper review on that commit, three need
owner decisions and two reviews are stale. Only #233508 has a green
`openclaw/ci-gate`. Fourteen gates require successful CI and #230553 needs
maintainer approval. Checkout failed before actionlint on #211130 and
#230582 and before the changed-path scan on #230576. The schema reader
floor on #219359 requires manual review of the classifier change.
Git found conflicts against the frozen base for #186893, #211130,
#230523, #230553, #230576, #230591, #233508 and #233516. Resolve only the parts
needed by the fleet in the overlay and AOT series.

| OpenClaw PR | Head | Review | Fleet decision |
| --- | --- | --- | --- |
| [#186893](https://github.com/openclaw/openclaw/pull/186893) | `a715813f2886` | [Pass](https://github.com/openclaw/openclaw/pull/186893#issuecomment-6475025464) | Keep actions and multi-file receipts. Preserve native media, card and text receipt kinds per post when combining attachments. |
| [#211122](https://github.com/openclaw/openclaw/pull/211122) | `c92577b9bebb` | [Pass](https://github.com/openclaw/openclaw/pull/211122#issuecomment-7364277739) | Track separately. No workspace fingerprint exception in the overlay. |
| [#211128](https://github.com/openclaw/openclaw/pull/211128) | `31a89117840f` | [Pass](https://github.com/openclaw/openclaw/pull/211128#issuecomment-7364200765) | Track separately. No persistent backup reader in the PostgreSQL fleet. |
| [#211130](https://github.com/openclaw/openclaw/pull/211130) | `bb11421b8596` | [Pass](https://github.com/openclaw/openclaw/pull/211130#issuecomment-7364195383) | Track separately. Removal alone does not justify bypassing native model invalidation. |
| [#219359](https://github.com/openclaw/openclaw/pull/219359) | `7568b471e0e9` | [Pass](https://github.com/openclaw/openclaw/pull/219359#issuecomment-7653557866) | Track separately. Both release engines agree. The schema-reader-floor check requires manual landing for classifier edits. |
| [#226727](https://github.com/openclaw/openclaw/pull/226727) | `8ccbed313264` | [Owner decision](https://github.com/openclaw/openclaw/pull/226727#issuecomment-7831957991) | Drop the shortcut. Path identity fails on APFS. CPU p95 also awaits owner review. |
| [#228206](https://github.com/openclaw/openclaw/pull/228206) | `337b2b4c52c8` | [Pass](https://github.com/openclaw/openclaw/pull/228206#issuecomment-7871682946) | AOT 0003 also handles literal lazy imports in compiled bundles. |
| [#230523](https://github.com/openclaw/openclaw/pull/230523) | `c8013136dfc5` | [Pass](https://github.com/openclaw/openclaw/pull/230523#issuecomment-7958995573) | Keep close notification and retirement alongside native voice and fallback sync. |
| [#230553](https://github.com/openclaw/openclaw/pull/230553) | `dd51b9dc1958` | [Owner decision](https://github.com/openclaw/openclaw/pull/230553#issuecomment-7960563772) | Keep draining-owner recovery. Preserve native auth recovery. Publication awaits maintainer approval. |
| [#230560](https://github.com/openclaw/openclaw/pull/230560) | `ef20f01c9b0e` | [Owner decision](https://github.com/openclaw/openclaw/pull/230560#issuecomment-7960636492) | Retire eager metadata construction. Shipped caller evidence still needed. |
| [#230576](https://github.com/openclaw/openclaw/pull/230576) | `b1a2c99926e5` | [Pass](https://github.com/openclaw/openclaw/pull/230576#issuecomment-7960834829) | Use reviewed receipt tracking. Preserve native SSH verification on the same claim. |
| [#230582](https://github.com/openclaw/openclaw/pull/230582) | `f38ee170aadf` | [Pass](https://github.com/openclaw/openclaw/pull/230582#issuecomment-7961257437) | Keep the final-reply bit on message hooks. |
| [#230591](https://github.com/openclaw/openclaw/pull/230591) | `02e06cfddf11` | [Pass](https://github.com/openclaw/openclaw/pull/230591#issuecomment-7961491994) | Keep state-engine selection and the first-write baseline. Preserve native shape checks and inherited warnings. |
| [#233508](https://github.com/openclaw/openclaw/pull/233508) | `9e3a1fea2b5f` | [Stale](https://github.com/openclaw/openclaw/pull/233508#issuecomment-8097801226) | Keep failed-wait withdrawal and error propagation in 0006. The change since review only removes three comments. |
| [#233516](https://github.com/openclaw/openclaw/pull/233516) | `63aa94900cc3` | [Pass](https://github.com/openclaw/openclaw/pull/233516#issuecomment-8098229836) | AOT 0006 selects the Linux clock before worker creation. |
| [#236491](https://github.com/openclaw/openclaw/pull/236491) | `6c386e6bd74f` | [Stale](https://github.com/openclaw/openclaw/pull/236491#issuecomment-8230464463) | Track separately. The follow-up restores Browser after a disconnect during resize. The review covers the earlier head. |

[Bun #51326](https://github.com/oven-sh/bun/pull/51326) remains open at
`7aa482b92c7e` with [Buildkite](https://buildkite.com/bun/bun/builds/150846) pending. OpenClaw already preserves file URL queries.

Closed without merge: #186891 (dropped XL Mattermost bundle), #189418, #193636
(replaced by zero-flag #230591), #197010, #217700 (replaced by #230582),
#217709 (replaced by #230576), #226726 (fork-only exception), and #230685
(standalone Bun node-host launcher, AOT carry `0004`). The December 11
assessment records earlier closed contributions.

## Native CUA desktop discovery

The official [CUA 0.38.0 release](https://github.com/trycua/cua/releases/tag/cua-driver-rs-v0.38.0)
at `85e2b1318bd77ccf3cfa88ccdf875a4bb7eaed19` includes
[the desktop-discovery contribution](https://github.com/trycua/cua/pull/5368).
Its native owner dispatches Wayland/X11 discovery, excludes off-screen windows
and known dead owners, remembers observed Wayland origins, and emits canonical
window records. Unknown-owner visible windows remain discoverable without
inventing process identity. The upstream regression covers these same boundaries.

Octogee therefore removes its Rust builder, discovery patch, SDK replacement,
and artifact-manifest rewriting. OpenClaw installs the official matched JavaScript
and native packages and owns their exact artifact hashes. The base image still
runs `openclaw doctor --lint --only cua-computer/driver-artifacts` before either
Gateway class is assembled. A version match alone does not qualify the library.
The JavaScript SDK and declarations are byte-identical to 0.37.0; its package
manifest advances the SDK and all six platform companions together.

Source adoption and installer fixtures do not prove a working desktop session.
This cut verifies dynamic loading from the actual installed 0.38.0 package on
the pinned Debian/Node runtime as recorded above. Real desktop acceptance remains
a deployment check; prior patched 0.37.0 results do not qualify the new library.

## Vendored computer-use skills

`gateway/cua-skills/` holds the `cua-driver` skill adapted from CUA's
0.38.0 skill pack
([`85e2b131`](https://github.com/trycua/cua/tree/85e2b1318bd77ccf3cfa88ccdf875a4bb7eaed19/libs/cua-driver/rust/Skills/cua-driver))
and the `cua-omarchy` companion from Omarchy
[PR #11342](https://github.com/omacom/omarchy/pull/11342) at `94e97055`.
`provenance.json` records each repository, commit, and the SHA-256 of every
upstream file used for the adaptation. The runtime image installs them to
`/opt/octogee/skills/computer` with `install-cua-skills.mjs`, which requires
matching installed JavaScript, native-package and OpenClaw plugin versions,
the official release's source identity, pinned skill sources and listed files.
Native artifact verification remains with OpenClaw; there is no locally invented
patch receipt. No skill source is fetched at build or run time.

The adaptation keeps the loop, targeting, delivery, verification, and refusal
guidance and maps it onto the `computer` tool. It omits standalone CLI/MCP
transport, installation, self-update, permission profiles, approval-bypass flags,
cursor overlay, recording, embedding, macOS, Windows, and Omarchy package/plugin
management. CUA's browser guide is replaced by the `browser` tool. The 0.38.0
upstream skill differs from 0.37.0 only in its version; `LINUX.md` is unchanged.
The Hobby X11 skill carries the same driver version.

When the driver version changes, diff its official skills against the recorded
digests, carry forward the applicable guidance, and update the release/source
mapping and `provenance.json` together.
