# OpenClaw current build

Octogee uses a released OpenClaw tag or an explicitly selected main snapshot,
plus the smallest overlay justified by demonstrated product gaps. `current.json` selects
two write-once package archives. Build main downloads them from the pinned
release and produces an immutable, digest-addressed image family. Building
never deploys TEST or PROD.

## Maintaining the pin

The patch inventory, what each retained patch does for the platform and what
removes it, is in [OpenClaw compatibility](../../docs/openclaw-compatibility.md).
This README is the procedure and the evidence for each refresh.

**Who updates it.** A maintainer opens one Octogee pull request that changes
`current.json` and records the refresh in [Current Gateway overlay](#current-gateway-overlay).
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
  `scripts/__tests__/openclaw-release.spec.ts` covers those refusals.
- The gateway base image build (`gateway/Dockerfile.base`) installs the staged
  archives and fails unless the bundled Codex and Parallel plugins install from
  the staged OpenClaw package and carry its version.
- The `core` check qualifies `core/src/agent-store-routines.json` against
  `sourceSha` (`scripts/ci/core-postgres.mjs`) and fails on drift, and
  `scripts/__tests__/openclaw-browser-resources-provenance.spec.ts` fails when
  gateway-edge's Browser resources name a different source.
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
npm ci --prefix tests
npm ci --prefix scripts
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
  12.2.1 and applies [its distribution patch](npm-12.2.1.patch) to that temporary
  copy before packing. The root keeps its exact npm 12.2.1 dependency and bundles
  that patched closure in a disposable package stage; a relative tarball
  dependency cannot be resolved before global install extracts the root. The
  normal npm package inventory supplies stage files and modes, with escaping
  paths refused. Installed source dependencies remain unchanged. Selected main pins npm 12.2.1; no fork-only npm version change remains. Octogee owns the nested Undici 6.29.1 and
  ip-address 10.7.4 fixes because pnpm 12.15 loses these bundled-file patches on
  a cached import. The glob 13.0.6 cancellation backport follows upstream commit
  `4682e8c9babee1b385202ede36389634e12076d7`; minimatch 10.2.5 preprocessing limits
  follow `77a0f5c4b80bdc641c3c930a1d9edf5ad2db57f8`. The picomatch 4.0.5
  backport in npm's tinyglobby dependency follows upstream commit
  `c63a5bf4e61dbdb81bc41e97dc2616c30acce337` for CVE-2026-112366.
  Versions remain unchanged
  for these backports, so version-only advisory scans still report them.
  Both glob public `index.min.js` bundles are regenerated from the patched closure
  with esbuild 0.27.3 using upstream `scripts/build.sh` options (`--minify
  --platform=node --bundle`, each format's `index.js`, matching `--format=cjs`
  or `--format=esm`), omitting source maps absent from npm's distribution.
  Run `node npm-distribution.test.mjs <npm-root>` against the staged and installed
  copies. The 24 raw/public CJS/ESM controls and the tinyglobby matcher control
  must pass. Reassess this patch against
  each selected npm release; retire each backport when the stock installed closure
  supplies the equivalent fix.
  Platform Dockerfiles stage npm 12.2.1 with this same distribution patch and
  run the same 25 controls before copying only the patched npm tree into runtimes;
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
version differs from the root's. It names each object after the first eight
characters of its full SHA-256, creates a missing object with
`--if-generation-match=0`, reuses an existing object only after reading back
its complete hash at its exact generation, and refuses a name collision instead
of overwriting. It then creates the GitHub prerelease mirror at the exact
overlay commit, or keeps an existing release only when it is a prerelease
targeting that commit,
downloads every mirror asset through the same URLs `fetch-release.mjs` uses and
checks the hashes, writes `current.json`, and prints the object, generation and
hash table for the PR and this README. Never use retired `*-main.tgz` names.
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
  Parallel and Mattermost report one package version, runs the 25 npm
  distribution controls on the staged and on the nested installed npm (a
  missing nested npm fails the build), then builds the real Linux
  `openclaw-full-plugin-installer` target of `gateway/Dockerfile.base`.
- **postgres** starts PostgreSQL 16 with pgvector 0.8.7 and the restricted
  `gateway_user` role, qualifies `core/src/agent-store-routines.json` from the
  native DDL that `core/qualify-agent-store-routines.mjs --emit-ddl` extracts
  from the checkout, which must be clean at `--source-sha`, and then runs the
  state pin roll. The oldest retained
  pin is the root object of the oldest pin that created any state store still
  retained in the fleet (for the November 28 roll to `5850b4f4`, that was
  `e9c9cd30`, `openclaw-fork-ff0f8c62.tgz#1794261747834210`). The build uploads
  the qualified catalog as an artifact under
  `gs://octogee-ci-source/openclaw-refresh/<sha12>/postgres-artifacts/`.
  Commit the qualified catalog and rebuild `core/` to sync the generated
  catalog, including when only `sourceSha` changes.

The pin roll installs the old and new builds in their own npm prefixes and runs
`tests/specs/openclaw-state-pin-roll.spec.ts` against the disposable database,
reached the way gateways connect: a non-superuser role holding only `CONNECT,
CREATE`, like the roles `core/src/agent-store-credentials.ts` provisions. The
spec creates state with the older pin, then writes an isolated agent entry with
the new build twice. It checks that the setup rows survive, that
`workspace_setup_state.bootstrap_deferred` is a nullable `bigint` with no
default, and that the seal changes when the column was missing or the schema
version advanced and stays stable on the second write. Its `pin_roll_*` schemas
are dropped afterwards. PR CI cannot run any of this, because it needs the
fork objects and PR jobs have no cloud credentials.

gateway-edge's Browser resource projection ships from the same source.
Regenerate it from the same clean checkout before publishing, so `sourceSha`
pins the gateway objects and the committed bundle together:

```bash
node gateway-edge/openclaw-browser-resources/build.mjs /path/to/openclaw "$(git -C /path/to/openclaw rev-parse HEAD)"
```

Its `provenance.json` records that source and a digest of the generator and
adapter files in `gateway-edge/openclaw-browser-resources/`.
`scripts/__tests__/openclaw-browser-resources-provenance.spec.ts` fails when the
bundle names a source other than `sourceSha`, or when those files changed
without a rebuild.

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
workers, and a Gateway `/healthz` answer. Nothing is pushed: neither Build main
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

### Retained failure diagnostics

Two overlay commits make two failures name their own cause. They follow the
Mattermost session title commit. The [November 27 refresh](#november-27-main-refresh)
carries and packs them as the last two commits of `8a131c06e71e7832006c90e885a396aecd5c5774`.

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

There is no native path: upstream raises both errors without the path or the
stack, and no configuration or plugin API changes what core logs. A path can
include the state directory and an agent id, which can carry a user's slug, so
the line belongs in operator logs only.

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

### December 8 main refresh

OpenClaw main was frozen at `ec4827bfd18c05268f1a6e411f1f54a3d529f711`
(version `2026.12.4`). The exact-tip push ran `security-fast` successfully
and skipped 41 jobs. The last successful scheduled full CI run passed 151
jobs at `442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/48092862502) ·
[Last green full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The range-diff accounts for all 25 December 7 commits. It pairs 23 unchanged
commits, adapts `src/cron/store/scheduler-actor.worker.ts` to combine the
overlay's migration-hold guard with native `startupCatchupWakeAtMs`, adds the
startup import reduction patch `69aacf48e35` (skipping offline Doctor and
migration-writer imports on converged Gateway boot and starting the schema
reader earlier in preflight, tracked upstream in
[#216005](https://github.com/openclaw/openclaw/pull/216005)), and regenerates
Gateway validators, config baselines and the worker access inventory. All five
retained `createNonRegularDatabasePathError` call sites remain verified.

The preceding cloud head (`dca441b638a4049e848eb377475a3bcc905dfe54`) passed
Checks, CodeQL, OpenSSF Scorecard, Build main, and both Shared and Isolated
Kind smoke.
[Preceding Kind smoke](https://github.com/octogee-ai/octogee-cloud/actions/runs/48094100926)

The final overlay is `f88d029ee6e88c6e9b7929a35841a524005a1017`. The overlay
full package build passed with the frozen lockfile and pnpm 12.15.0; its
`dist/build-info.json` matches the clean checkout HEAD. Production typechecks
(`tsgo:prod`), channel configuration checks (`config:channels:check`), and
nine focused overlay and startup test files (117 passed, 1 Linux-only skipped)
passed.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261208)

All four plugin contract checks, both source stamps, the root tarball
integrity check and all 25 staged patched npm controls passed. The Browser
resources were regenerated from the same overlay commit. The bucket created
both objects write-once and verified their hashes at the generations below.
The mirror assets match those hashes and the prerelease tag points to the
overlay commit.
[Prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-f88d029ee6e8-20261208)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-f52afe8b.tgz` | `1796745523878137` | `f52afe8b689d771203eb11666a51743b1f957524f6c9f3fac597b5460e0a85a8` |
| `openclaw-mattermost-06350c4a.tgz` | `1796745537166769` | `06350c4a5f004f8d9d8afb56768ba956a1bed9a38c79db1bf1a3404f70783858` |

PostgreSQL 16 qualification passed the installed state upgrade from
`e9c9cd30` under the restricted Gateway role. It verified 15 routines,
19 triggers and 326 expressions. The definitions matched December 7, and
both the source and compiled catalog now name the candidate from generation
`1796746156325588`.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/4ba7b700-af52-4a2e-b154-5d9e3566d6ce)

Installer qualification passed. It verified source-matched OpenClaw, Codex,
Parallel and Mattermost, the installed npm controls, and the Linux AMD64
full plugin installer target.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/243ab8fe-6093-4798-af34-ecd95154d633)

### December 7 main refresh

OpenClaw main was frozen at `ab3f6967397c13a9dff802d5a5963f0cac5e0c5a`
(version `2026.12.4`). The exact-tip push ran `security-fast` successfully
and skipped 41 jobs. The last successful scheduled full CI run passed 151
jobs at `442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/47981241564) ·
[Last green full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The range-diff accounts for all 24 December 6 commits. It pairs 18 unchanged
and five adapted commits, drops the reload diagnostics patch now provided by
native `8da9c4adf3e`, and adds two fixture corrections for the retained async
registry loader and native publication and lifecycle call signatures. Native `c948c0b9ded` owns Mattermost session-title selection,
and native `a43b781772e` owns PostgreSQL reload planning. The overlay keeps
its corresponding event-plan and detach integration tests. Native
`8c6f04ffbf0` and its follow-ups supply deferred agent republishing. The rebase
keeps the overlay's startup deletion guard, session membership invalidation
and approval cancellation alongside the current native owners. Gateway
validators, config baselines and the worker inventory were regenerated.

The preceding cloud head passed Checks and Build main. Its Shared Kind smoke
passed and its Isolated Kind smoke failed during `final-sync-state` with
`unsupported relation kind`. Both native agent-store schemas still create
`openclaw_search_case_map` as a view. Cloud's schema transfer currently rejects
views. The installer, retained-state rolling upgrade and image tests do not
qualify the Shared-to-Isolated ownership transfer.
[Prior Isolated Kind smoke](https://github.com/octogee-ai/octogee-cloud/actions/runs/47746046446/job/146388018219)

The separately tested workspace UI snapshot changes Browser resource handling.
The app typecheck, 106 focused app tests and 40 snapshot contract tests passed.
[Workspace UI draft](https://github.com/octogee-ai/octogee/pull/6203)
The final overlay is `b715e39c61695f74b6bb46459a48162945d65e97`.
The native and overlay full package builds passed with the frozen lockfile,
Node 24.22.2 and pnpm 12.15.0. Both build-info files match their clean
checkout. Production and test typechecks, 270 focused tests, channel
configuration, generated protocol validators, lint and policy checks passed.
Full-tree formatting flagged only `src/gateway/server-methods/gateway-client-identity.ts`,
whose bytes match the December 6 overlay.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261207)

The newer overlay commits change only test fixtures. Regenerating the UI
candidate from the final source changed its provenance and license source
headers. GitHub Required checks passed on the draft's existing head.

Both source stamps and the root tarball integrity check passed. All 25 staged
npm distribution controls passed. The bucket created both objects write-once
and verified their hashes at the generations below. The mirror assets match
those hashes and the prerelease tag points to the overlay commit.
[Prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-b715e39c6169-20261207)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-796d5bca.tgz` | `1796704224772435` | `796d5bca5349d91759c0efee42e113ec7917e17048d588c2cd25295397944474` |
| `openclaw-mattermost-c1bfbaaf.tgz` | `1796704235863666` | `c1bfbaaf0bd0cff5b26f9ca5abf6ca811e324e24f3115f7e124797e95294b3e9` |

PostgreSQL 16 qualification passed the installed state upgrade from
`e9c9cd30` under the restricted Gateway role. It verified 15 routines,
19 triggers and 325 expressions. The definitions matched December 6, and
both the source and compiled catalog now name the candidate from generation
`1796704668490625`.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/8fcc118b-685f-41a0-a9cb-846ddf2e508c)

Installer qualification passed. It verified source-matched OpenClaw, Codex,
Parallel and Mattermost, the installed npm controls, and the Linux AMD64
full plugin installer target.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/73139b68-d477-4bf1-8a57-e83025c07835)

### December 6 main refresh

OpenClaw main was frozen at `1fdf95213ca4f8444954d51611eddcad191c2622`
(version `2026.12.3`). The exact-tip push CI was canceled before any jobs ran.
The latest successful scheduled full run passed 151 jobs at
`442b2db488921f0a9fc4130ab9c07ddf9633fede`.
[Exact-tip CI](https://github.com/openclaw/openclaw/actions/runs/47735201327) ·
[Latest green full CI](https://github.com/openclaw/openclaw/actions/runs/47672942747)

The overlay at `2b09324344f32aea45399c957d6d3447c7933c03` retains all 24
patches from the December 5 PostgreSQL reload correction. The range-diff pairs
all 24. It shows 22 identical patches, the first patch adapted to current native
paths, and regenerated validators and inventories. The rebase carries the
native human-ingress check into collaborative steering, keeps native reply
thread and queued group history, and preserves the platform's membership
checks in linked session rows. The native reload planner still reads plugin
metadata synchronously. The overlay carries the worker-backed reload fix.
[Overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261206)

The frozen native checkout and the overlay passed `pnpm build package` with
Node 24.22.2, pnpm 12.15.0 and the frozen lockfile. Both build-info files match
their clean checkout's HEAD. Preflight, production, script and root test
typechecks, lint, channel configuration, generated configuration and validator
checks passed on the overlay. Full-tree formatting reports only
`src/gateway/server-methods/gateway-client-identity.ts`, byte-identical to the
December 5 overlay. The policy stage passed separately.

All 57 focused Gateway, Mattermost, steering, membership and diagnostics tests
passed. The first local detach run lacked PostgreSQL search extensions. All
six detach cases passed after the test database enabled vector, pg_trgm and
unaccent to match Cloud Build. The archive integrity and both source stamps
passed. The 25 patched npm controls passed on the staged and independently
installed copies. The Browser resources were regenerated from the same source.

The package bucket created both objects write-once and verified their hashes
at the generations below. The prerelease mirror serves the same verified
archives and its tag points to the exact overlay commit.
[Prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-2b09324344f3-20261206)

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-0df2e31f.tgz` | `1796611913096263` | `0df2e31fe9884cd6ddb3f05a613ca32d5df3f487017aecb861bae82e4198fd65` |
| `openclaw-mattermost-75b7cc93.tgz` | `1796611925827561` | `75b7cc93370e2cc893a4840c4317af4388f254591f8d28c129cfc032c355b31c` |

The separate workspace UI candidate includes the native change to Desktop host
setup and passed the product app typecheck and 146 focused product tests.
[Workspace UI PR](https://github.com/octogee-ai/octogee/pull/6161)

The installer qualification verified source-matched OpenClaw, Codex, Parallel
and Mattermost, checked the installed patched npm distribution, and built
the Linux AMD64 full plugin installer target.
[Installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ae766a7d-a43e-4414-aa90-71c59cfa587e)

The PostgreSQL 16 qualification passed the installed retained-state upgrade
from `e9c9cd30` under the restricted Gateway role. It qualified 15 routines,
19 triggers and 325 expressions with `definitionsUnchanged=false`. The
source catalog comes from generation `1796612502826580`, and the compiled
catalog was rebuilt from it.
[PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/3d59759c-9d75-4bca-b81c-efdff07810ce)

The first Shared and Builder image qualification stopped during Shared image
assembly. Native validation rejected `agents.defaults.compaction.mode`.
Both Gateway templates now use native compaction defaults. OpenClaw removed
the mode selector as part of its compaction update.
[First image attempt](https://console.cloud.google.com/cloud-build/builds;region=us-central1/38f20d26-23eb-431f-8e47-a6df563f15dc) ·
[OpenClaw compaction update](https://github.com/openclaw/openclaw/pull/213437)

### December 5 PostgreSQL reload correction

The OpenClaw upstream base remains `73e195a4cf820e4b9d05bb3af7ee6f8693bfc338`
(version `2026.12.3`). The correction at
`a7495aa4fd7932a35dad15299cfc1c89df589e83` preserves the original 23 overlay
commits and adds one commit. The comparison maps all 23 original patches
without changes. [Corrected overlay branch](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261205-pm)

Both isolated Kind attempts on the earlier package failed during
`final-sync-state` after a saved configuration change failed to apply. A
local live detach with PostgreSQL for shared and agent stores reproduced the
same receipt and captured a synchronous plugin metadata read attempting to
open PostgreSQL on the Gateway main thread. The fix prepares that metadata
through the existing database worker and rechecks the reload transaction
before applying it. [First attempt](https://github.com/octogee-ai/octogee-cloud/actions/runs/47557869654/attempts/1) ·
[Second attempt](https://github.com/octogee-ai/octogee-cloud/actions/runs/47557869654/attempts/2) ·
[Source reload stack captured by Kind](https://github.com/octogee-ai/octogee-cloud/actions/runs/47570829569)

The exact source passed the six detach integration cases, 161 reload tests,
the provider-switch end-to-end test, the core typecheck, and formatting for the
affected files. Broader test typechecks flagged errors in untouched fixtures.
Both archives identify this overlay SHA and version, and passed the package
integrity checks. The Browser projection was regenerated from the same source.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-c056a1f1.tgz` | `1796505799589600` | `c056a1f120ff0ff350b59a8cdc76736cf4fef7d0d0dd4c9523891ab8bfd6d023` |
| `openclaw-mattermost-175d2984.tgz` | `1796505809885569` | `175d298408f475c0ae6cee67568374a726cc83d32df8f80d94beb8f50824da9d` |

The package generations and prerelease mirror assets were verified against
the recorded hashes. [Corrected prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-a7495aa4fd79-20261205)

The [installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ed47459f-824e-4f62-a278-ecc3a0cc4013) passed
the exact installed package pair and built the Linux AMD64 full installer.
The [PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b86df87a-d449-45a4-a5d7-3fd8603203f2) passed the retained-state
upgrade from `e9c9cd30` with 11 routines, 15 triggers, and 321 expressions.
Definitions matched the previous catalog. Both catalog copies come from the
qualified artifact at generation `1796506264681853`.

### December 5 main refresh

OpenClaw main was frozen at `73e195a4cf820e4b9d05bb3af7ee6f8693bfc338`
(package version `2026.12.3`), 1,000 commits past the December 3 base.
The [exact-tip push CI](https://github.com/openclaw/openclaw/actions/runs/47525788329)
passed `security-fast` and skipped 41 jobs. The
[scheduled full run on the preceding commit](https://github.com/openclaw/openclaw/actions/runs/47524953397)
failed. The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
was November 12 UTC at `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`.

The overlay at `89fb6215237249a17981a10327e2cf5b5de2da19` is published on
[`ceckert/openclaw:gateway-refresh-20261205`](https://github.com/ceckert/openclaw/tree/gateway-refresh-20261205).
The range-diff maps all 20 previous patches. Twelve have identical diffs.
Three follow-up commits adapt native imports, update the Mattermost routing
fixture, and preserve creation custody through native SQLite worker admission.
The rebase carries native deletion lease and retry handling into the retained
detach path, keeps merged-profile lookup alongside channel membership, and
preserves native SQLite descriptor retention. Mattermost channel sessions use
the native host ingress API and still preserve each post's reply root.
The removed shadowed update handler's fixture followed its native removal.
Hosted requester facts, reviewer selection, scoped reload, detach and restore
custody, and cron authority remain in the overlay.

The clean upstream and overlay passed `pnpm build package` on Node 24.22.2 with
pinned pnpm 12.15.0 and a frozen lockfile. Production, script and root test
typechecks, 113 npm package lock checks, configuration generators, and the
policy checks passed. Repository-wide lint passed on the final retry. The full formatter still
flags only `src/gateway/server-methods/gateway-client-identity.ts`, unchanged
from the December 3 overlay. Changed-file formatting passed.

The first staging attempt was interrupted after six Mattermost tests reported
a stale fixture calling the removed context helper. The corrected fixture runs
through the native ingress API, and all 16 Mattermost routing and reaction
tests pass. The first attempt's package objects and mirror were absent when
checked. The cron restore tests passed on rerun with local process inspection
available. Focused controls also passed for SQLite custody, requester facts,
and channel membership. The final SQLite repair passed both recreation
integration cases, all three local detach cases, and 17 custody and admission
controls. Two PostgreSQL-specific detach cases require a local DSN and skipped.

Both archives report the exact overlay commit and package version. Artifact
integrity, Activity, Broker and Voice SDK contracts, broker runtime checks and
25 staged npm distribution checks passed. The Gateway edge Browser projection
was regenerated from the same source. All 53 local package, base-image,
Browser provenance, publication and qualification harness tests passed.

Publication created both objects with generation-zero writes and verified
their full hashes at the recorded generations. The
[prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-89fb62152372-20261205)
targets the exact overlay and serves the same verified archives.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-adb8fedf.tgz` | `1796484037102184` | `adb8fedfb549567c466da598fe75b2d8850138a24a89cf0d9c05b64ce9ac7071` |
| `openclaw-mattermost-fc395575.tgz` | `1796484048631729` | `fc3955752246ea9088eb469a965880cbff1092df5e0a84ed038430909c5e330c` |

The [installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/d2dc4700-9ed2-4163-9ea5-cc336d0b9e81)
passed the installed package pair and built the Linux AMD64
`openclaw-full-plugin-installer` target.

The [PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/c3d704ea-4a9d-48c2-80f2-c3843efddb3e)
passed the installed retained-state upgrade from `e9c9cd30` using the
restricted Gateway role. It qualified 11 routines, 15 triggers and 321
expressions with `definitionsUnchanged=true` relative to the earlier candidate.
Compared with Cloud main, the catalog adds a
`session_transcript_fts_search_sync` fingerprint. The source and compiled
catalogs were rebuilt from artifact generation `1796484467169968`.

The earlier [prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-032bf41c12ee-20261205)
passed [installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/eff37acf-99db-41b5-a0d3-186c3d2dbe92),
[PostgreSQL](https://console.cloud.google.com/cloud-build/builds;region=us-central1/c6b10865-097f-4c79-ae36-c68bf4fbb06b),
and [Shared and Builder image qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b39771d2-eeb2-4de9-8745-9b9da9483968).
Two additional local recreation integrations failed on that pin. Its immutable
artifacts remain available, and the final release supersedes it.

The workspace UI candidate changes mobile Browser dropdown handling and other
shipped JavaScript. It passed the app typecheck and 104 focused surface and
snapshot tests against the product consumer tree.

### December 3 main refresh

OpenClaw main was frozen at `fdf666d03d196f843f0d559a20bf560badf8882b`
(package version `2026.12.1`), 269 commits past the December 2 evening
base. The [exact-tip push CI](https://github.com/openclaw/openclaw/actions/runs/47103978252)
passed `security-fast` and skipped 41 jobs. The
[December 3 scheduled full run](https://github.com/openclaw/openclaw/actions/runs/47087179039)
on `93f0d7106d12fe2ebad22d4a9f8a32c3c2eb0f3f` passed 145 jobs,
skipped 11 and failed seven. The
[latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
was November 12 UTC at `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`.

The overlay is `95d25f69d9dedfc2c5b7a1189486e5bdf6a0dd08` on
`ceckert/openclaw:gateway-refresh-20261203`. The range-diff maps all 20
commits from the December 2 evening overlay. Eighteen carry identical diffs.
The squashed patch preserves upstream's Doctor recovery reporting, empty
approvals reload test and Talk capability declarations alongside the retained
Doctor backup control and source-equivalent reload tests. The generation
commit refreshes the Gateway validators, config baselines and worker access
inventory. [OpenClaw #210294](https://github.com/openclaw/openclaw/pull/210294)
removed the upstream file-length policy, so the overlay's old ratchet entries
and allocations were retired with it.

Native queued-work recovery, revocation across paired workers and Codex
approval consumption now cover more of the upstream paths. The overlay
continues to supply hosted channel membership sync, requester facts and
reviewer selection, with the same detach, restore, scoped reload and
Mattermost contracts. All seven tracked upstream contributions remain open.

`pnpm build package` passed on Node 24.22.2 with pinned pnpm 12.15.0 and a
frozen lockfile. The clean build and both sequentially packed archives report
the overlay's exact commit and package version. The root tarball integrity
check, Activity, Broker and Voice SDK contracts, broker runtime check and all
25 staged npm distribution checks passed. The Gateway edge Browser projection
was regenerated from the same source.

Focused OpenClaw checks passed 529 tests across 25 files, covering the
SQLite diagnostics and worker owners, managed config reload and retirement,
hosted requester and reviewer authority, channel membership, detach and restore
custody, cron migration, Doctor policy, Mattermost and Dashboard participant
labels. Production and script typechecks and the native channel metadata,
Gateway validators and config baseline checks passed. The Cloud release,
qualification harness, base image and Browser provenance suites passed 45 tests.

The native aggregate check passed preflight, typechecking and lint. Its
format check flagged `src/gateway/server-methods/gateway-client-identity.ts`,
so the final policy stage was skipped.

Publication created both objects with generation-zero writes and checked the
full hashes at the returned generations. The
[prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-95d25f69d9de-20261203)
targets the overlay commit and serves the same verified archives.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-730f3fdb.tgz` | `1796302433277350` | `730f3fdbf640460aa92a9a2b4305ca74c8175d198bd007eaaddfdca517dacaa8` |
| `openclaw-mattermost-65de1365.tgz` | `1796302444057649` | `65de1365169caf2bf54963f711c529b6dbba108f368806b5651e7cee766d9a2a` |

The workspace UI snapshot changes mobile Browser dropdown behavior and was
qualified independently in [octogee #6134](https://github.com/octogee-ai/octogee/pull/6134).

The [PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/cd52dd0a-88a7-49db-aa97-268297ba401a)
passed the installed retained-state upgrade from `e9c9cd30` using the
restricted Gateway role. It qualified 11 routines, 15 triggers and 321
expressions with `definitionsUnchanged=true`. The catalog changes only
`sourceSha`.

The [installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/8dd0f55c-8e98-4518-a07d-37ca33828b54)
passed installed-pair verification. The actual Linux AMD64
`openclaw-full-plugin-installer` image passed Codex source matching and then
failed the native-hook import gate. The installed `ajv` dependency could not
resolve `fast-deep-equal` (`MODULE_NOT_FOUND`). The refresh stopped at this
build failure before image qualification and the Cloud PR.

#### Installer packaging repair

The original root archive included patched Ciao but omitted its dependency
closure. npm installed Ajv without `fast-deep-equal`, which both Ciao and Ajv
declare. The failure reproduced on Linux AMD64 immediately after installing
the root archive with npm 12.2.1.

The repaired root packer materializes source-owned bundles from the frozen
pnpm installation, then stages the patched npm distribution separately. It
keeps the exact overlay commit and reuses the verified Mattermost archive.
The original install failed to compile an Ajv schema. The replacement passed
tarball integrity, Ajv schema compilation and all three Codex native-hook
imports on the same Linux AMD64 image.

The [repaired installer build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/e2e04064-6a60-4bc1-889b-bf7a0477ccf5)
passed the installed-pair checks and built the Linux AMD64
`openclaw-full-plugin-installer`, including native registry refresh, Codex and
Parallel source matching, and all three Codex native-hook imports.

The [replacement prerelease](https://github.com/ceckert/openclaw/releases/tag/gateway-95d25f69d9de-20261203-pm)
mirrors the corrected root object and the verified Mattermost object. Both
objects were read back and verified at these exact generations.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-d3041948.tgz` | `1796310773653315` | `d3041948e6399e5f13f12423d7a9f70a9aab5a1bb2e875ac0cce474d57cbb0aa` |
| `openclaw-mattermost-65de1365.tgz` | `1796302444057649` | `65de1365169caf2bf54963f711c529b6dbba108f368806b5651e7cee766d9a2a` |

The [corrected-package PostgreSQL build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/8ed1663c-7276-4f6b-8f64-d20b7dc75c9b)
passed the retained-state upgrade. Its catalog matched the earlier qualified
catalog byte for byte, with the same 11 routines, 15 triggers and 321 expressions.
Core CI flagged the stale generated catalog. Rebuilding `core/` updated the
`sourceSha` in `core/dist/agent-store-routines.json`.

### December 2 evening main refresh

The frozen OpenClaw main commit is
`ac47c73240cef03fe062b039c9e6d33eda0ca78c` (package version `2026.12.1`),
202 commits past the morning selection (`3a1fe9f5c41d061252b422d4237584837554b515`).
The [exact-tip push CI run](https://github.com/openclaw/openclaw/actions/runs/46976705288)
was cancelled by later pushes before any jobs were recorded. The nearest
completed [push CI run](https://github.com/openclaw/openclaw/actions/runs/46975052223),
on `66b93fcdb25013cf51282032ef4d0e641caef829` three commits earlier, passed
`security-fast` (1 job) and skipped the other 41. The
[scheduled full run](https://github.com/openclaw/openclaw/actions/runs/46975252886)
on that same commit failed across 163 jobs (139 passed, 11 skipped, 13 failed:
`checks-ui-e2e-real-gateway (2/2)`, `macos-swift (packages)`,
`checks-ui-e2e (2/10)`, `checks-ui-e2e (7/10)`, `ios-build (tests)`,
`check-dependencies`, `checks-node-compact-large-21`,
`checks-node-compact-large-38`, `checks-node-compact-large-40`,
`checks-node-compact-small-7`, `macos-swift (tests)`,
`published-driver-update / Published driver update` and `openclaw/ci-gate`).
The three completed scheduled full runs before it
([46964327928](https://github.com/openclaw/openclaw/actions/runs/46964327928),
[46952785729](https://github.com/openclaw/openclaw/actions/runs/46952785729),
[46942508884](https://github.com/openclaw/openclaw/actions/runs/46942508884))
also failed. The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
remains the November 12 UTC run on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`.
Octogee qualified the frozen commit independently.

The signed overlay is `9fb1a494ec92e9fffac0d6ca83d52be0ce0b5f94` on
`ceckert/openclaw:gateway-refresh-20261202-pm`, the same 20 commits as the
morning's `fff7f8dbc02`. Comparing with `3a1fe9f5c41..fff7f8dbc02` via
`git range-diff` leaves 18 commits identical. The squashed overlay changes only
an unchanged context import in `gateway-client-identity.test.ts`, where native
[#198092](https://github.com/openclaw/openclaw/pull/198092) renamed
`buildInboundUserContextPrefix`. The regeneration commit conflicted only on
generated files and was regenerated from `ac47c73240c`: Gateway validators
(`packages/gateway-protocol/src/compiled/protocol.generated/predicates.js`),
config baselines (`docs/.generated/config-baseline.{counts.json,sha256}`) and
the worker access inventory
(`docs/reference/database-schemas/worker-access-inventory.md`). No patch is
dropped or added. None of the 202 upstream commits adopts a retained family:
the commits touching overlay files (approval reviewer notification #206131,
cron account return #210871, steering-target stop #210632, PostgreSQL restart
deadlines #209609 and others) leave the retained boundaries in place, and the
focused consumer suites below pass. All seven tracked upstream contributions (#167431,
#178755, #186891, #186893, #189418, #193636 and #196215) remain open.

Focused checks passed 933 tests across 41 files, one Vitest invocation per file:
both retained diagnostics, native shared-worker lease retirement, approval
reviewer guards and hosted routing, requester authority and queued follow-up
execution, session facts and channel membership, workspace icons, strict stop
and reload settlement, detach descriptors and outbound custody, retired-agent
custody, cron migration and restore authority, Mattermost actions, run control,
session routes and display-name titles, Doctor repair planning and Dashboard
participant labels. `pnpm tsgo:prod`, `pnpm tsgo:scripts`,
`pnpm config:channels:check`, `pnpm gateway:validators:check`,
`pnpm config:docs:check`, `node scripts/database-worker-inventory.mjs --check`
and `check-line-cap-ratchet.mjs` passed. Full `pnpm check` passed all 26
preflight guards and all 3 typecheck lanes, then stopped at full-tree lint on
23 inherited `max-lines` errors. The unmodified native `ac47c73240c` reports the
same 23 paths and messages, and none is an overlay-modified file.

`pnpm build package` completed with Node 24.22.2 and pinned pnpm 12.15.0 using
`--frozen-lockfile` on a clean tree, with `dist/build-info.json.commit` equal to
`9fb1a494ec92e9fffac0d6ca83d52be0ce0b5f94` and version `2026.12.1`. Both
archives were packed sequentially from that build (`OPENCLAW_SKIP_BUILD=1`),
passing `scripts/check-openclaw-package-tarball.mjs`, the Activity, Broker and
Voice SDK contracts, the broker runtime check and all 25 npm distribution
controls on staged `vendor/npm.tgz`. The Mattermost archive carries the same
`build-info.json`. The Browser projection was regenerated from the same source.

The [Linux AMD64 isolated-pair and full-plugin-installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/261d257b-fada-45cd-927c-a5bf520ff5d3)
installed the root and Mattermost pair in one prefix with build-info commit
`9fb1a494ec92` and version `2026.12.1` for core, Codex, Parallel and Mattermost,
passed the 25 npm distribution controls on the staged and nested installed npm,
and built `openclaw-full-plugin-installer`: native registry refresh, bundled
trust, Parallel and Codex source matching and the three native Codex hook
imports passed.

The [PostgreSQL 16 + pgvector 0.8.7 qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/bb1ac8b4-0878-4dee-86ea-c2805482c033)
qualified all 11 routines, 15 triggers and 321 expressions from the native DDL
of `9fb1a494ec92` with unchanged definitions (`definitionsUnchanged=true`), so
only the catalog's `sourceSha` changes, and passed the installed state pin-roll
from `e9c9cd30` (`openclaw-fork-ff0f8c62.tgz#1794261747834210`) under the
restricted Gateway role. Two earlier submissions failed in the harness, not
the build: `68518484-9466-47fd-bb4f-db7211d726ab` found no spec under its vitest
root and `e536136e-2c32-4bd6-8541-97c8ae38157a` could not load the tests' setup
files; both qualified the catalog unchanged first.

The [Shared and Builder image qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/3b8900b0-c987-41a2-bd50-92159e3ac4a1)
baked `octogee-gateway` and `octogee-gateway-builder` for `linux/amd64` from
`ec1a9251889fe543bd1ff0679176713c61fa67da`, whose image inputs match this
commit, with the gateway bases built in the same run, and checked each
image against its real pre-boot config writer and class policy, native
`config validate`, the strict isolated Doctor comparison, the plugin registry,
the three native Codex hook imports, the Skills and Memory workers and a
Gateway `/healthz` answer. Image pre-publication is retired: neither
Build main here nor the product's Build gateway consumes a pre-published
`octogee-gateway-base` or `octogee-gateway-builder-base`, so the build used no
base tags and pushed nothing.

`publish.mjs` created both objects with generation-zero creation, read back the
complete SHA-256 at each generation and verified the
[GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-9fb1a494ec92-20261202-pm)
at the exact overlay commit.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-837e1a65.tgz` | `1796254962221589` | `837e1a65222c9588619a83931d1594da9a714fc30c72283111450d432f368380` |
| `openclaw-mattermost-7d81db82.tgz` | `1796254991454136` | `7d81db8248e60f2a26f5cf00cbfb99027731b0d1aa07352b6e2c62f3a59be1c7` |

### December 2 main refresh

The frozen OpenClaw main commit is
`3a1fe9f5c41d061252b422d4237584837554b515`, 273 commits past the previous
selection (`9a9a6be302d7c45155de00c5ea77edbb22e0a51d`, including the `2026.11.13`
release version closeout `94c51f8191c`). The
[exact-tip push CI run](https://github.com/openclaw/openclaw/actions/runs/46890212379)
passed `security-fast` (1 job) and skipped the other 41 jobs (artifact build,
core type and lint lanes, Control UI unit and E2E, Docker seed E2E, PostgreSQL
conformance, platform-native lanes, and `openclaw/ci-gate`). The
[most recent completed scheduled full run at selection](https://github.com/openclaw/openclaw/actions/runs/46872135724)
on `8b21cbe4f3fe9246215a433e3af45dcba682bff6` failed across 163 jobs (139 passed,
11 skipped, 13 failed: `security-fast`, `checks-ui (3/3)`, `ios-build (tests)`,
`check-dependencies`, `checks-node-compact-large-28`,
`checks-node-compact-large-3`, `checks-node-compact-large-4`,
`checks-node-compact-large-27`, `checks-node-compact-small-23`,
`checks-node-compact-small-1`, `macos-swift (tests)`,
`published-driver-update / Published driver update`, and `openclaw/ci-gate`).
The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
remains the November 12 UTC run on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`
(151 passed, 11 skipped). Octogee qualified the frozen commit independently.

The signed overlay is `fff7f8dbc02a961199db3fbe814a5b002a01d674` on
`ceckert/openclaw:gateway-refresh-20261202`. Comparing with
`9a9a6be302d..eff454dd541` via `git range-diff` preserves every retained
boundary — including Mattermost display-name session titles, both
[retained diagnostics](#retained-failure-diagnostics), Doctor planning,
retired-store custody and reader revival, retained cron verification, roster
publication, strict channel stop, and channel-member `none`-policy access —
while shrinking the overlay by adopting upstream's shared-worker lease fix:

- **Dropped overlay patch (`#202277`):** Native
  [shared-state worker lease retirement](https://github.com/openclaw/openclaw/pull/202277)
  (`fe225d72e46`) now defers worker retirement on failed concurrent admission
  until active leases release and notifies retained leases on canonical close.
  The overlay drops its changes to `src/state/openclaw-state-worker-owner.ts`,
  `src/state/openclaw-state-worker-lease.test.ts`, and
  `config/test-lines-allocations/shared-worker-lease-retirement.txt`; both
  `openclaw-state-worker-lease.test.ts` and
  `sqlite-worker-shared-state-idle.test.ts` pass on the native owner.
- Native [authenticated approval reviewer attribution](https://github.com/openclaw/openclaw/pull/210400)
  (`8e489a5e216`) is carried alongside Octogee's `assertReviewerCurrent` guard
  in `approval-shared.ts`, `approval.ts`, and `exec-approval.ts`.
  `prepareApprovalResolutionGuards` is extracted into
  `src/gateway/server-methods/approval-resolution-guard.ts` so
  `approval-shared.ts` remains within the native 700-line cap.
- Native [session-facts fixture initialization](https://github.com/openclaw/openclaw/pull/207325)
  (`dce6c8ed614`), [projected plugin startup repair admission](https://github.com/openclaw/openclaw/pull/210543)
  (`9c2472fe533`), and [async SQLite schema-cookie read](https://github.com/openclaw/openclaw/pull/210308)
  (`f8cae8c5f3a`) are preserved alongside the retained overlay boundaries.
- Gateway validators (`packages/gateway-protocol/src/compiled/protocol.generated/predicates.js`),
  config baselines (`docs/.generated/config-baseline.{counts.json,sha256}`),
  and the worker access inventory (`docs/reference/database-schemas/worker-access-inventory.md`)
  are regenerated from `3a1fe9f5c41`.
- All seven tracked upstream contributions (#167431, #178755, #186891,
  #186893, #189418, #193636, and #196215) remain open and unmerged.

Focused checks passed 352 tests across 37 files (9 Vitest shards: both retained
diagnostics, native shared-worker lease retirement, approval reviewer guards and
hosted routing, command sender propagation, queued follow-up execution, session
facts and channel membership, workspace icons, strict stop and reload
settlement, retired-agent custody and reader revival, cron migration and restore
authority, Mattermost actions and run control, and Dashboard participant
labels). `pnpm tsgo:prod`, `pnpm tsgo:scripts`, `pnpm config:channels:check`,
`pnpm gateway:validators:check`, `pnpm config:docs:check`,
`node scripts/database-worker-inventory.mjs --check`, `check-line-cap-ratchet.mjs`,
and `pnpm check --stage policy` passed. Full `pnpm check` passed all 26
preflight guards and all 3 typecheck lanes (`prod`, `scripts`, `test root`),
then stopped at full-tree lint on the same 5 inherited `max-lines` errors in
unmodified upstream files (`src/agents/code-mode-execution.ts`,
`extensions/copilot/src/attempt-execution.ts`,
`extensions/crabbox/src/crabbox-worker-node-enrollment.test.ts`,
`extensions/crabbox/src/crabbox-worker-provider.ts`, and
`extensions/workboard/browser/pages/workboard/workboard-page-sessions.test.ts`),
with zero lint errors in overlay-modified files.

`pnpm build package` completed with Node 24.22.2 and pinned pnpm 12.15.0 using
`--frozen-lockfile`, matching `dist/build-info.json.commit`
(`fff7f8dbc02a961199db3fbe814a5b002a01d674`) and `dist/build-info.json.version`
(`2026.11.13`) on a clean source tree. Root and Mattermost archives were packed sequentially from
that build (`OPENCLAW_SKIP_BUILD=1`), passing
`scripts/check-openclaw-package-tarball.mjs`, Activity/Broker/Voice SDK and
broker runtime contracts, and all 25 patched npm distribution controls on staged
`vendor/npm.tgz`. The Browser projection was regenerated from the same source.

The [Linux AMD64 isolated-pair and full-plugin-installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/726a9045-41d8-44e3-a0df-69f0ae89d9ea)
verified installed `build-info.json` and versions (`2026.11.13`), staged and
installed npm distribution controls, CUA driver-artifacts lint, native registry
refresh, bundled trust, Parallel and Codex source matching, and the three native
Codex hook imports.

The [PostgreSQL 16 + pgvector 0.8.7 qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/99c93331-0dec-428c-a1a6-68a17e24d2b1)
qualified all 11 routines, 15 triggers, and 321 expressions with unchanged
definitions (`definitionsUnchanged=true`) and passed the installed state
pin-roll from `e9c9cd30` (`openclaw-fork-ff0f8c62.tgz#1794261747834210`) under
the restricted Gateway role.

Publication used generation-zero creation for both archives and verified
complete SHA-256 readback at their exact GCS generations. The
[GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-fff7f8dbc02a-20261202)
carries the same object names, target commit, and full SHA-256 digests.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-cce4b586.tgz` | `1796223044059629` | `cce4b5861aed3408dce3a4b7a1485f328861a3d597e21c12343820121e867a5d` |
| `openclaw-mattermost-8c3f1f8f.tgz` | `1796223049706053` | `8c3f1f8f5c0e8e68dadfe622a8f14d882cc3e3b1e19edd43a3c3f2ffb3776e31` |

### December 1 main refresh

The frozen OpenClaw main commit is
`9a9a6be302d7c45155de00c5ea77edbb22e0a51d`, 639 commits past the previous
selection. The [exact-tip push CI run](https://github.com/openclaw/openclaw/actions/runs/46770015708)
was cancelled before any jobs were recorded. The [exact-tip scheduled full CI run](https://github.com/openclaw/openclaw/actions/runs/46770107645)
completed with `failure` across 160 jobs: 138 passed, 10 skipped, 11 failed
(`macos-swift (mlx)`, `macos-swift (packages)`, `checks-ui-e2e (8/10)`,
`ios-build (tests)`, `check-dependencies`, `checks-node-compact-large-30`,
`checks-node-compact-large-5`, `checks-node-compact-large-32`,
`checks-node-compact-small-6`, `checks-node-compact-large-4`, and
`openclaw/ci-gate`), and 1 cancelled (`macos-swift (tests)`). The
[latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
remains the November 12 UTC run on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`
(151 passed, 11 skipped). Octogee qualified the frozen commit independently.

The signed overlay is `eff454dd54106200ae12d9f8962cd5b730c94da1` on
`ceckert/openclaw:gateway-refresh-20261201`. Comparing with
`b5d0afccf14..6229a974f0f` via `git range-diff` preserves every retained
boundary, including the Mattermost display-name session title change, both
[retained diagnostics](#retained-failure-diagnostics), Doctor planning,
retired-store custody and reader revival, retained cron verification, and
roster publication, while shrinking the overlay by dropping the prior
declaration-budget override:

- Native [declaration shrinking](https://github.com/openclaw/openclaw/pull/209436)
  (`2dd031641f5`) shrinks public plugin SDK declarations and wraps
  `MESSAGE_ONLY_ERRORS` with `messageOnlyErrors`. The overlay adopts that
  helper for `AgentDeletionPendingError` and drops its
  `scripts/lib/plugin-sdk-declaration-budget.mts` ratchet override; the full
  package build emitted 5,288,065 of 5,385,536 bytes (under the native
  5,320,000-byte ratchet) across all 166 public subpaths.
- Native [session prompt owner routing](https://github.com/openclaw/openclaw/pull/208879)
  (`977c6f82133`), [direct-abort cancellation causes](https://github.com/openclaw/openclaw/pull/209944)
  (`7182d5b264a`), [independent Talk config reload projection](https://github.com/openclaw/openclaw/pull/209994)
  (`20c363dbd03`), [read-all guest invitation ceilings](https://github.com/openclaw/openclaw/pull/210195)
  (`074c90554bc`), and [deferred cron-owned restart handling](https://github.com/openclaw/openclaw/pull/209477)
  (`a329df461c5`) are adopted alongside the retained Octogee requester,
  channel-member `none`-policy access, timeout diagnostics, and dependency-free
  `AgentDeletionPendingError` boundaries. Queued turns still retain
  `NativeChannelId: queued.originatingChatId` for Mattermost follow-ups.
- `isChannelSessionMember` is extracted to
  `src/gateway/session-sharing-channel-member.ts` and re-exported from
  `src/gateway/session-sharing-policy.ts` to keep `session-sharing-policy.ts`
  within the native 700-line cap without changing exports or behavior.
- Gateway validators (`packages/gateway-protocol/src/compiled/protocol.generated/predicates.js`),
  config baselines (`docs/.generated/config-baseline.{counts.json,sha256}`),
  and the worker access inventory (`docs/reference/database-schemas/worker-access-inventory.md`)
  are regenerated from `9a9a6be302d`.
- All seven tracked upstream contributions (#167431, #178755, #186891,
  #186893, #189418, #193636, and #196215) remain open and unmerged.

Focused checks passed 709 tests across 25 files (including both retained
diagnostics, command sender propagation, queued follow-up execution and
steering receipts, session sharing and channel membership, strict stop and
reload settlement, retired-agent custody and reader revival, cron migration
and restore authority, Mattermost actions and run control, and Dashboard
participant labels). `pnpm tsgo:prod`, `pnpm tsgo:scripts`,
`pnpm config:channels:check`, `pnpm gateway:validators:check`,
`pnpm config:docs:check`, and `pnpm check --stage policy` passed. Full
`pnpm check` passed all 26 preflight guards and all 3 typecheck lanes
(`prod`, `scripts`, `test root`), then stopped at full-tree lint on inherited
`max-lines` errors in unmodified upstream files
(`src/agents/code-mode-execution.ts`,
`extensions/copilot/src/attempt-execution.ts`,
`extensions/crabbox/src/crabbox-worker-node-enrollment.test.ts`,
`extensions/crabbox/src/crabbox-worker-provider.ts`, and
`extensions/workboard/browser/pages/workboard/workboard-page-sessions.test.ts`).

`pnpm build package` completed with Node 24.22.2 and pinned pnpm 12.15.0 using
`--frozen-lockfile`, matching `dist/build-info.json.commit` and a clean source
tree. Root and Mattermost archives were packed sequentially from that build
(`OPENCLAW_SKIP_BUILD=1`), passing `scripts/check-openclaw-package-tarball.mjs`,
SDK and broker runtime contracts, and all 25 patched npm distribution controls
on staged `vendor/npm.tgz` and bundled `node_modules/npm`. The Browser
projection was regenerated from the same source.

The [Linux AMD64 isolated-pair and full-plugin-installer qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/85626d30-e616-4a8f-bb1e-67ddcff616a2)
verified installed `build-info.json`, staged/global/nested npm controls,
CUA driver-artifacts lint, native registry refresh, bundled trust, Parallel
and Codex source matching, and the three native Codex hook imports.

The [PostgreSQL 16 + pgvector 0.8.7 qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/e8e79fcc-f2ab-468a-9722-af8483e9f49e)
qualified all 11 routines, 15 triggers, and 321 expressions with unchanged
definitions and passed the installed state pin-roll from `e9c9cd30`
(`openclaw-fork-ff0f8c62.tgz#1794261747834210`) under the restricted Gateway
role.

Publication used generation-zero creation for the new root archive and verified
complete SHA-256 readback for both objects (reusing the byte-identical
Mattermost archive at its existing generation). The
[GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-eff454dd5410-20261201)
carries the same object names and hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-74b5a6ad.tgz` | `1796173476196943` | `74b5a6ad19a59afaf6be53bc3fdb1d14ee5dde9fadf90e5c20edcdef8e59fdaf` |
| `openclaw-mattermost-4a5ff4bb.tgz` | `1796053397100740` | `4a5ff4bbbb773dabdfdb3adf378f67804e15251206ef9f3014f9e1f1bc5dfceb` |

### November 30 main refresh

The frozen OpenClaw main commit is
`b5d0afccf1455beec405d46946254e5ca90a6cea`, 787 commits past the previous
selection. The [exact-tip CI push run](https://github.com/openclaw/openclaw/actions/runs/46436944521)
was cancelled before any jobs were recorded. The exact-tip push run has no
results for security-fast, preflight, lint, typechecks, PostgreSQL, UI, or
platform lanes. The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
was on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5` on November 12 UTC and
passed 151 jobs with 11 skips. The [most recent completed scheduled run at selection](https://github.com/openclaw/openclaw/actions/runs/46419537292)
failed on `f097c4e57f0354dd4925f16ceb7839c452237241`. Octogee qualified the
frozen commit independently.

The signed overlay is `6229a974f0f616835e5dbf08c15ffdabb1363efe` on
`ceckert/openclaw:codex/gateway-refresh-20261130`. The range-diff against
`153168fd09e..a5df6d26a79` pairs the Mattermost session-title change, both
failure diagnostics, Doctor planning, retired store custody and reader
revival, retained cron verification, and roster publication. The original
generated-output commit is replaced with regenerated Gateway validators,
config baselines, and worker access inventory from the frozen source.
The full overlay touches 492 files, up from 489 after the retained code and
its regression coverage were moved to the new upstream owners.

- Native [agent-list ownership](https://github.com/openclaw/openclaw/commit/a20fd1cbce3)
  replaces the duplicate dispatch in the prior source layout. Retained
  PostgreSQL roster restore and detach stay with the agent mutation owner.
- Native [reset reply threading](https://github.com/openclaw/openclaw/commit/0851e475659)
  supplies the bare-reset reply guard. The overlay keeps the channel-specific
  scope and hosted requester and membership contracts. The native anonymous
  label remains in place until matching room history supplies a name.
- Native [scheduled reconnect scope](https://github.com/openclaw/openclaw/commit/e9aa48a9232)
  remains active. The overlay still joins startup and teardown work under its
  strict stop policy, retains timed-out cleanup ownership, stops a removed
  account without restarting its siblings, and widens on failed resolution.
- Native [declaration sharing](https://github.com/openclaw/openclaw/commit/67801b79bb1)
  removes duplication in the Telegram schema. The
  [Linux build at the native budget](https://console.cloud.google.com/cloud-build/builds;region=us-central1/7e9a9dc6-2c0f-4452-81b8-f7fbcf6acc30)
  emitted 5,392,707 declaration bytes and exceeded the native 5,385,536-byte
  ceiling. The refresh retains the previous 5,330,000-byte ratchet and the
  native Rolldown output variance. Remove the patch when the native budget
  admits this overlay's unified declarations.
- The retained cron read schema, scoped reader, and session-facts fixture were
  extracted to satisfy the native line cap without changing their behavior.
  The restore fixture preserves the real module exports.
- The seven tracked upstream contributions (#167431, #178755, #186891,
  #186893, #189418, #193636, and #196215) were still open and none is in the
  frozen tip.

The focused checks covered native agent listing, channel membership and
visibility, strict account stop and reconnect, reload settlement, retired-store
custody, cron authority, Mattermost, and Dashboard participant labels. The
revocation tests require a fresh read scope and preserve the visible data for an
unaffected session. Disposable PostgreSQL 16.16 with pgvector 0.8.7 passed 24
OpenClaw conformance tests. The regenerated platform routine catalog retains
the same definitions and records the new source.

The native and overlay production and channel metadata checks passed.
The native check graph passed preflight and typechecking on both trees, then
stopped at full-tree lint with the same 15 errors and 299 warnings. The
overlay policy stage passed in an independent run.

The [Linux package and installer build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/9f7933a9-e3a7-4f7f-8189-b17c2ed72a10)
built the clean overlay with Node 24.22.2 and pnpm 12.15.0 using the frozen
lockfile. The build-info commit matches the overlay. The packages were packed
sequentially from that build. Root package integrity, the installed Mattermost
pair, staged and installed npm distribution controls, and the Linux AMD64 full
plugin installer passed. The installer checked bundled trust, exact payload
matching, and the three native Codex hook imports.

The [installed retained-state pin-roll](https://console.cloud.google.com/cloud-build/builds;region=us-central1/4329d877-0b58-409e-9c07-0834c625077a)
passed from the oldest retained source, `e9c9cd30`, on disposable PostgreSQL
16.16 with pgvector 0.8.7 and the restricted Gateway role.

Publication uses generation-zero creation. The full hashes were verified by
reading back the exact generations. The
[GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-6229a974f0f-20261130)
contains the same object names and full SHA-256 hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-a815593a.tgz` | `1796053351689951` | `a815593a839b77b4ca503f8d2d0a0b7aef1e1c2f40e248ec18dcb6a4678f4b66` |
| `openclaw-mattermost-4a5ff4bb.tgz` | `1796053397100740` | `4a5ff4bbbb773dabdfdb3adf378f67804e15251206ef9f3014f9e1f1bc5dfceb` |

### November 29 main refresh

The operator selected OpenClaw main
`153168fd09e4d74b508a71cf966aecf1e5d6753b` (256 commits ahead of November 28
afternoon selection `c384d2919a1`) for independent qualification. The
[exact-tip push run](https://github.com/openclaw/openclaw/actions/runs/46267461594)
passed `security-fast` and skipped the other 40 jobs, including preflight, core
and extension lint and typechecks, PostgreSQL conformance, and the UI and
platform lanes. The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
remains the November 12 UTC run on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`
(151 passed, 11 skipped). The nearest completed scheduled run
([46267421168](https://github.com/openclaw/openclaw/actions/runs/46267421168)
on `8802e8885de144e87474db36dec1116355d82344`) had 143 passes, 10 skips, and
15 failures (`checks-ui-e2e-real-gateway (2/2)`, `checks-windows-node-test-1`,
`checks-ui-e2e (1,2,4,5,6,7,8,9/10)`, `ios-build (tests)`, `check-dependencies`,
`checks-node-compact-large-9`, `published-driver-update / Published driver update`,
and `openclaw/ci-gate`). Octogee qualifies the frozen tip independently.

The signed overlay is `a5df6d26a79f21bb2f12e56ddcd1c7dcd18a5006` on
`ceckert/openclaw:codex/gateway-refresh-20261129`. Comparing with
`c384d2919a1..gateway-9b8821279d95-20261128` via `git range-diff` preserves
every retained commit including the Mattermost display-name session title
commit and both [retained diagnostics](#retained-failure-diagnostics), with
generated outputs (`packages/gateway-protocol/src/compiled/protocol.generated/predicates.js`,
`docs/.generated/config-baseline.{counts.json,sha256}`, and
`docs/reference/database-schemas/worker-access-inventory.md`) regenerated via
their native generators, plus two targeted additions:

- **Returning detached agent reader revival & tombstone ordering (`4f6f1238af9`):**
  Returning a detached multi-agent user (`agents.restoreMany` or `agents.create`)
  to a shared gateway that had previously detached their agents failed
  `config:reload` with `SQLite worker database path must identify a regular file:
  .../openclaw-agent.sqlite (found regular file)`. `publishRetainedAgentRoster`
  and `createAgent` notified `config-reload` before clearing retired-reader
  fences (`readers.deleted`), and cleared `agent_deletion_journal` tombstones
  before calling `reviveAgentDatabasesAfterConfigCommit`, letting reload's
  `loadAdmittedAuthStores` see `isDeleted() === false` while `readers.deleted`
  still fenced the agent's database. Post-commit bookkeeping now attaches via a
  private `WeakMap` (`attachConfigWriteAfterCommit` in
  `src/config/runtime-write-application.ts`, zero public SDK surface expansion)
  so both `agents.restoreMany` and `agents.create` revive retired readers first,
  then settle tombstones, and only then notify reload listeners (and exact
  replay preserves the same revive-before-settle order). `prepareSqliteWorkerDatabaseAdmission`
  also reports a clear retired-agent fence error before falling through to
  `createNonRegularDatabasePathError`. Remove once upstream fixes this ordering
  and error boundary natively.
- **Plugin SDK declaration ratchet (`a5df6d26a79`):** Upstream `153168fd09e`
  added 372 lines of `src/plugin-sdk/embedding-native-{bedrock,google,runtime}.ts`,
  growing `dist/plugin-sdk/*.d.ts` from `5,380,222` bytes (Nov 28 pm) to
  `5,385,881` bytes (+345 bytes over the `5,385,536`-byte ceiling enforced
  outside GitHub Actions). Raised `MAX_PUBLIC_PLUGIN_SDK_DECLARATION_BYTES` from
  `5_320_000` to `5_330_000` (`scripts/lib/plugin-sdk-declaration-budget.mts`).
  Remove once upstream updates the ratchet.

All necessary authorization, membership, strict-stop, retired-agent cleanup
custody, Doctor planning, cron migration/rebind, and recovery boundaries remain
intact. None of the seven open upstream PRs
([#167431](https://github.com/openclaw/openclaw/pull/167431),
[#178755](https://github.com/openclaw/openclaw/pull/178755),
[#186891](https://github.com/openclaw/openclaw/pull/186891),
[#186893](https://github.com/openclaw/openclaw/pull/186893),
[#189418](https://github.com/openclaw/openclaw/pull/189418),
[#193636](https://github.com/openclaw/openclaw/pull/193636),
[#196215](https://github.com/openclaw/openclaw/pull/196215)) merged into this
base.

#### Checks and qualification

- **Focused local checks:** `pnpm install --frozen-lockfile` (pinned pnpm
  `12.15.0` on Node `24.22.2`), `pnpm tsgo:prod`, `pnpm tsgo:scripts`,
  `pnpm config:channels:check`, `pnpm gateway:validators:check`,
  `pnpm config:docs:check`, `pnpm db:worker-inventory:check`, and
  `pnpm check --stage policy` passed. New regression tests in
  `src/gateway/server.agents.config-readiness.test.ts` (7/7),
  `src/gateway/server-methods/agents-restore-many.test.ts` (5/5), and
  `src/infra/sqlite-database-admission.retired-custody.test.ts` (2/2) failed red
  before the fix and passed green after, alongside focused suites covering
  `sqlite-worker-identity`, `config-reload-candidates`,
  `server-reload-agent-databases`, `runtime-snapshot`, `mutate`, `agent-create`,
  `plugin-sdk-declaration-budget`, Mattermost, and `chat-pane-participants`.
- **Lint:** Direct `oxlint` on all 14 files touched by the returning-agent fix
  and ratchet bump reported 0 warnings and 0 errors, with zero new
  `check-line-cap-ratchet` growth (`agent-create.ts` and `mutate.ts` remain
  within baseline). Across all 450 overlay-modified files, `oxlint` reported 0
  warnings and inherited `max-lines` errors (`run-attempt-dispatch.ts`,
  `packages/gateway-protocol/src/schema/cron.ts`, `server-methods/cron.ts`, and
  `server-plugins.session-facts.test.ts`).
- **Linux package and installer builds:**
  [94714e8a-cc82-46b3-a231-f3819fcd2d80](https://console.cloud.google.com/cloud-build/builds;region=us-central1/94714e8a-cc82-46b3-a231-f3819fcd2d80)
  passed `build-and-pack`, `checkpoint-verified-archive-outputs`, and
  `verify-installed-pair` (production and script typechecks, generated-output
  checks, policy stage, focused retired-custody/roster/readiness tests including
  the new returning-agent regression test, `pnpm build package`, clean-source
  checks, matching `dist/build-info.json`, sequential root + Mattermost packing,
  `scripts/check-openclaw-package-tarball.mjs`, all 25 patched npm distribution
  controls, installed pair matching, and Browser resource projection); its
  Docker step omitted `DOCKER_BUILDKIT=1`, so
  [e7dbf680-63a5-43ff-8fa5-962ecd8fa556](https://console.cloud.google.com/cloud-build/builds;region=us-central1/e7dbf680-63a5-43ff-8fa5-962ecd8fa556)
  verified `linux-full-plugin-installer` on `gateway/Dockerfile.base` with
  BuildKit against the exact SHA-256-verified checkpointed archives (bundled
  trust, Codex/Parallel source matches, and three Codex native hooks passed).
- **PostgreSQL 16 + pgvector 0.8.7 qualification (parallelized):**
  [ab314762-eeca-4969-8402-6fc13cb28968](https://console.cloud.google.com/cloud-build/builds;region=us-central1/ab314762-eeca-4969-8402-6fc13cb28968)
  ran in parallel with packaging and passed routine-catalog regeneration, 24/24
  native conformance tests, and the installed pin-roll from `e9c9cd30` using the
  restricted gateway role.

The [GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-a5df6d26a79f-20261129)
uses the published write-once object names. Readback verified each complete
SHA-256 at its exact GCS generation, and the mirror assets match the exact same
hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-de5dcc92.tgz` | `1795973189010535` | `de5dcc922442ae8cabd9d43803b5b8d2b41b0eadd5e06fbcbd745dbbf435d7fe` |
| `openclaw-mattermost-6839a292.tgz` | `1795973191637379` | `6839a292a9cbcb0764ac65d75787343350ff8c64e67feb72420275e6693d0dff` |

### November 28 afternoon main refresh

The operator selected OpenClaw main
`c384d2919a1db156735e97303f6350ad36b1d65d` (137 commits ahead of morning
selection `d0cd34f366`) for independent qualification. The
[exact-tip push run](https://github.com/openclaw/openclaw/actions/runs/46202389066)
passed `security-fast` and skipped the other 40 jobs, including preflight, core
and extension lint and typechecks, PostgreSQL conformance, and the UI and
platform lanes. The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
remains the November 12 UTC run on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`
(151 passed, 11 skipped). The nearest completed scheduled run
([46196621308](https://github.com/openclaw/openclaw/actions/runs/46196621308)
on `1bf58762d92ee7ad54bd7f90e3b98108bb54fefa`) had 151 passes, 10 skips,
1 cancelled job, and 6 failures (`checks-ui-e2e-real-gateway (1/2)`,
`checks-ui-e2e (6/10)`, `ios-build (tests)`, `check-dependencies`,
`checks-node-compact-large-39`, and `openclaw/ci-gate`). Octogee qualifies the
frozen tip independently.

The signed overlay is `9b8821279d95245dbe957dbef3ecd4bb66696b0c` on
`ceckert/openclaw:codex/gateway-refresh-20261128-pm`. Comparing with
`d0cd34f366..5850b4f4b5` via `git range-diff` preserves every retained commit
including the Mattermost display-name session title commit and both
[retained diagnostics](#retained-failure-diagnostics), with only generated
files (`packages/gateway-protocol/src/compiled/protocol.generated/predicates.js`
and `docs/reference/database-schemas/worker-access-inventory.md`) regenerated
with their native generators. Upstream `#191920` (`presenceUserLabel`) uses
`"Person"` as the unnamed participant fallback rather than exposing raw opaque
IDs, so `ui/src/pages/chat/chat-pane-participants.test.ts` now asserts `"Person"`
before history hydration while still asserting `"Ada"` after hydration. All
necessary authorization, membership, strict-stop, retired-agent cleanup custody,
Doctor planning, cron migration/rebind, and recovery boundaries remain intact.
None of the open upstream PRs
([#167431](https://github.com/openclaw/openclaw/pull/167431),
[#178755](https://github.com/openclaw/openclaw/pull/178755),
[#186891](https://github.com/openclaw/openclaw/pull/186891),
[#186893](https://github.com/openclaw/openclaw/pull/186893),
[#189418](https://github.com/openclaw/openclaw/pull/189418),
[#193636](https://github.com/openclaw/openclaw/pull/193636),
[#196215](https://github.com/openclaw/openclaw/pull/196215)) merged into this
base.

#### Checks and qualification

- **Focused local checks:** `pnpm install --frozen-lockfile` (pinned pnpm
  `12.15.0` on Node `24.22.2`), `pnpm tsgo:prod`, `pnpm tsgo:scripts`,
  `pnpm config:channels:check`, `pnpm gateway:validators:check`,
  `pnpm config:docs:check`, `pnpm db:worker-inventory:check`, and
  `pnpm check --stage policy` passed. Across 22 focused test suites covering
  SQLite worker identity and config reload diagnostics, retired-agent custody,
  roster restore, config readiness, Doctor planning, cron migration and
  inference binding, session sharing, Mattermost, and participant label
  hydration, 304/304 tests passed (`reports unavailable publication and
  saved-only mutations` failed once under concurrent full-tree lint CPU load
  and passed in isolation in 5.36s).
- **Lint:** `pnpm check --stage lint` passed `oxlint:scripts` and
  `oxlint:scripts:resource-safety` and failed in `oxlint:extensions` on
  inherited upstream Solid diagnostics. Direct `oxlint` on all 446
  overlay-modified files reported 0 warnings and only 1 inherited `max-lines`
  error on `run-attempt-dispatch.ts` (708 lines vs 709 on unmodified upstream).
- **Linux package and installer build:** The
  [full Linux package build and installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/5819bfd1-a6ab-4cc3-82db-6c5e4925a6cb)
  passed (`build-and-pack`, `checkpoint-verified-archive-outputs`,
  `verify-installed-pair`, and `linux-full-plugin-installer` on
  `gateway/Dockerfile.base`). Production and script typechecks, generated-output
  checks, policy stage, focused retired-custody/roster/delete tests,
  `pnpm build package`, clean-source checks, matching `dist/build-info.json`,
  sequential root + Mattermost packing, `scripts/check-openclaw-package-tarball.mjs`,
  all 25 patched npm distribution controls, installed pair matching, bundled
  trust, Codex/Parallel source matches, three Codex native hooks, and Browser
  resource projection all passed.
- **PostgreSQL 16 + pgvector 0.8.7 qualification (parallelized):** The
  [PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/54636daf-e6e6-404c-babe-2290802dffb2)
  ran in parallel with packaging and passed routine-catalog regeneration (only
  `sourceSha` changed across all 11 routines), 24 native conformance tests, and
  the installed pin-roll from `e9c9cd30` using the restricted gateway role.
- **Hosted UI islands:** Regenerated locally from `9b8821279d95245dbe957dbef3ecd4bb66696b0c`
  in 2.56s via `octogee/app/openclaw-islands/build.mjs` (passing `app`
  `tsc --noEmit`, 11/11 contract/coexistence/workbench specs, and 24/24
  runtime/license specs).

The [GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-9b8821279d95-20261128)
uses the published write-once object names. Readback verified each complete
SHA-256 at its exact GCS generation, and the mirror assets match the exact same
hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-24c25d19.tgz` | `1795913691856303` | `24c25d19de45e9e036b80f6009c9b64034b735efe16ddbc2d279d57988b3947b` |
| `openclaw-mattermost-f81f4c75.tgz` | `1795803393276976` | `f81f4c75faff59db3ae1ed2dd76bdfa19d768af1248e6ffa2cd089edecc045fc` |

### November 28 main refresh

The operator selected OpenClaw main
`d0cd34f366effa2a570676db326d668c11a1085c` for independent qualification.
The [exact-tip push run](https://github.com/openclaw/openclaw/actions/runs/46155195670)
passed `security-fast` and skipped the other 40 jobs, including preflight, core
and extension lint and typechecks, PostgreSQL conformance, and the UI and
platform lanes.
The [latest successful scheduled full run](https://github.com/openclaw/openclaw/actions/runs/43129347832)
used `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5` on November 12 UTC.
It passed 151 jobs and skipped 11, including Control UI localization, the
plan-only job, shared SDK declarations, mobile release E2E and screenshot jobs,
Node 24 compatibility, PR failure reporting, and release evidence sealing.

OpenClaw `v2026.11.11` is an annotated tag at
`5a26c34824d26fd1c42a3133c3112da543218f13`, peeled to
`a257c0f4d6bcc313d116427963d884add5aad17f`. It uses the same Node and pnpm
requirements, with agent schema 42 and state schema 40. The current Gateway pin
and the selected main commit both use agent schema 45 and state schema 42.

The replay adopts upstream's retired-agent deletion and its recorded path
selection. Detach still preserves the registration and store. A completed
keep-files deletion settles without another config write, and a later explicit
delete uses the recorded paths under the native deletion journal and shared-path
ownership checks. The CLI keeps its refusal for a pending detach. Retired stores
stay fenced against ordinary descriptor lookups. An explicit delete can hold the matching
physical descriptor only through its live cleanup owner, the same boundary that
checks the target and journal before committing. Both the writer reservation and
the native worker broker use that scoped authority.

The overlay adopts upstream's shared-state migration error formatting and
healthy-store Doctor planning. The live plan detects retained cron tables and
sends those stores to the existing offline repair owner for digest verification
and conversion. The bounded-state repairs and backup boundaries remain in
force.

Retained roster restore now uses the native agent config mutation owner. The
same config snapshot comparison, physical anchor check, and creation claim
still guard publication. All four roster restore tests passed and the native
policy lane passed.

The signed overlay source is `5850b4f4b51bcb3be63a3ce1ba2f55dbe71d4c88`
on `codex/gateway-refresh-20261128`. The range-diff pairs the November 27
Mattermost title and both diagnostic commits exactly. The base overlay was
reconciled with the new native owners, and the final commits carry generated
output, Doctor planning, and cleanup admission integration.

The [unpatched Linux build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/28ff64f3-ee50-45f2-92dc-cdc562a72212)
passed production typechecks, channel and protocol generation checks, the full
package build, clean-source verification and build-info identity. Its
aggregate run included a SQLite worker check failure because the worker lacked
`rg`. A separate native run exercised the Doctor planner, Gateway config
readiness, membership and suspension, with 42 tests passing.

The [native aggregate rerun](https://console.cloud.google.com/cloud-build/builds;region=us-central1/cb4f94c3-4ab3-4385-979e-193dd65b9ddf)
passed preflight and typechecks and stopped at full-tree lint. Comparable native
and overlay lint runs reported errors in the same 25 files. The overlay reduced
the counted length of `run-attempt-dispatch.ts` from 709 to 708 lines.

The signed overlay passed 93 focused membership, reload, and Mattermost
tests. The [Linux package run](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b37a99ad-d7ad-46dd-8a4e-160c7d7c27cd)
passed both end-to-end retired-agent cleanup cases. The broker regression
also covers ordinary access refusal and an expired cleanup lease.

The Linux run used Node 24.22.2 and pnpm 12.15.0 with the frozen lockfile.
Production and script typechecks, generated-output checks and the native
policy lane passed. The full package build matched build-info to the clean
source. Root and Mattermost packed sequentially. Root integrity, the installed
pair, patched npm distribution controls, bundled trust, Codex and Parallel
source matches, and all three Codex native hooks passed in the Linux build and
full-plugin-installer target. The Browser projection uses the same source.

The [PostgreSQL run](https://console.cloud.google.com/cloud-build/builds;region=us-central1/fe5780cc-7cb4-4487-8248-26a8c7d9429e)
passed 24 conformance tests. Installed state rolled forward from the oldest
retained pin `e9c9cd30` on disposable PostgreSQL 16 with pgvector 0.8.7 under
the restricted role. The regenerated routine catalog changed its source SHA.

The [hosted island build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/550690b8-7a78-4376-9df0-ce57f45f5acb)
passed 43 tests. The archive at generation `1795881488805408` read back with
SHA-256 `de6b44191764243789e2a2b053bde520bae49dc2fabeca9778cc117b553c8de9`.

The package objects were read back at their exact generations and verified with
full SHA-256 hashes. The root was created with a generation-zero precondition.
The identical Mattermost archive uses its existing generation.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-8f6dbc1c.tgz` | `1795883605414427` | `8f6dbc1c7e2ca49e09547686b4346aee7602a8467b6bc608f2e21db7d298948c` |
| `openclaw-mattermost-f81f4c75.tgz` | `1795803393276976` | `f81f4c75faff59db3ae1ed2dd76bdfa19d768af1248e6ffa2cd089edecc045fc` |

[PR #575](https://github.com/octogee-ai/octogee-cloud/pull/575) merged as
`b48c70474382c0da309d061f95c0f92d75fc97ad` after final-head CI and
[Shared and Builder qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/438de9cb-bb81-45ee-abc5-0cd56726642c)
passed on `edf86196a529a59ada86574335dfd2e239b680a7`. The checks used the
real writers and generated agents, strict isolated Doctor comparisons,
installed plugins, native hooks, and Memory and Skills workers.

| Published qualification image | Verified Artifact Registry digest |
| --- | --- |
| Shared | `sha256:4402e038e3c8b2c3d4284ff8d9553c0c504cd12274512c3330f5bb42595143aa` |
| Builder | `sha256:d8989f1bb2d8e9b6d344a9c21bf9792b87bf00b530ec947e44fe2fcb61a59547` |

[Build main for the merge commit](https://github.com/octogee-ai/octogee-cloud/actions/runs/46167619734)
tracks the post-merge images separately.

### November 27 main refresh

The operator selected OpenClaw main `f7eb46290c31aa629464e75bdb8c2e447d94ff9d`
for independent qualification. This is the step 1 exception: no full CI run
has succeeded since November 12. The [exact-tip push CI](https://github.com/openclaw/openclaw/actions/runs/46017562721)
passed `security-fast` and skipped the other 40 jobs. The [latest successful scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/43129347832)
is still the November 12 run on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`.
Every scheduled full run on November 27 before the selection failed. Octogee
qualifies the frozen tip on its own.

The overlay is `8a131c06e71e7832006c90e885a396aecd5c5774` on branch
`codex/gateway-refresh-20261127`. Four signed commits sit on the tip:
the squashed overlay, the Mattermost session title commit and the two
[retained diagnostics](#retained-failure-diagnostics). The range-diff against
`58437942..22920c16` matches the last three commits exactly and changes only
the squashed overlay.

#### Talk consult steering adopts upstream

Upstream `966d28749ccb40d87265a17a447d7bc5b9f2bd59` rewrote
`src/gateway/talk/client-agent-consult.ts`. Upstream is changing voice
actively, so Chris decided on 2026-11-27 to take upstream's file and drop the
retained [#189418](https://github.com/openclaw/openclaw/pull/189418) change
rather than express it again. If voice breaks, we open an upstream PR. The
change's test additions in `src/gateway/talk/handlers/client-native-actions.test.ts`
are dropped for the same reason. The upstream PR is still open.

- **What the patch protected.** An owner or admin could steer an active voice
  consult. Without the patch, steering failed with "could not confirm that
  input": the consult was admitted as a direct attempt without tracing, but
  steering projected the caller as a reply. The patch used the attempt
  source and checked the live owner and backend through steering insertion.
- **What upstream does now.** A consult runs as a turn of the same chat
  through `agentCommandFromGatewayIngress`, on the chat's own model and
  runtime. Steering uses the reply source and needs the Talk chat caller. The
  session controller projects the current caller again at the backend write,
  and steering requires a current operation with no result.
  - A current caller steers the active consult.
  - A permission change before steering is refused.
  - A permission change during final admission is refused.

  The three #189418 cases pass on the unmodified tip.
- **What is no longer enforced.** The direct-attempt authority source is
  gone. A Talk session without a chat caller cannot steer. A consult that sets
  its own provider or model is refused, because it uses the chat's selection.
- **What the Octogee voice path sees.** gateway-edge creates relay sessions
  whose steering goes through upstream's rewritten `steer`. Consults now run on
  the chat session's runtime and model.
- **How to notice it on a gateway.** Spoken refusals saying "This agent runtime
  cannot safely accept scoped voice steering", or gateway errors "Talk chat
  caller authority is unavailable" or "The active Talk consult backend is no
  longer current" while the consult is still running.

The overlay's authenticated requester identity now follows upstream's new
consult path. The Talk runtime keeps the command sender identity on the agent
command's run context, and command attempts carry it to their tools. Without
this, consult runs had no requester identity, so steering fingerprints did not
match and five native steering tests failed with `tool_authority_mismatch`.
`src/agents/command/attempt-tool-context.test.ts` covers it.

#### Other adoptions

- Native `isSyntheticGatewayConnection` replaces the overlay's equivalent check.
- Upstream moved Doctor repair into `openclaw-state-db-doctor-repair.ts`. The
  overlay drops its own equivalent extraction. Its cron predicate, cron custody
  migration and bounded-schema repairs stay.
- The overlay's inbound registry loader uses upstream's configured harness
  runtimes callback.
- The overlay's PostgreSQL pre-bootstrap test sits beside upstream's legacy-key test.

#### Checks

- **Focused tests.** 1,153 tests passed and 22 were skipped across 95 focused
  files. Upstream's Talk consult, runtime and gateway-control suites
  passed 88 tests, with 3 skipped, across 8 files.
- **Mattermost.** 528 of 529 tests passed. The slash pre-authentication pool
  case fails the same way on the unmodified tip on macOS.
- **Typechecks and generated output.** `pnpm tsgo:prod`,
  `config:channels:check`, `gateway:validators:check` and `config:docs:check`
  passed. The Gateway predicates, channel config, config docs, PostgreSQL
  catalogs and worker inventory were regenerated with their own generators.
- **Aggregate check.** `pnpm check` ran to completion. Every lane passed except
  lint. Its 22 `max-lines` errors are in the same files on the unmodified tip.
- **Local build.** `pnpm build package` passed on macOS. `dist/build-info.json`
  names the overlay commit, and the tree stayed clean.

The [full Linux package build and installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/71e10602-92cc-4869-9614-36b24b23a7f0)
passed. Production typechecks and generated-output checks passed, build-info
matched, and the source tree stayed clean. Both packers used that build in
sequence, and the root archive passed the upstream integrity check. The
installed pair, patched npm controls, bundled trust, Parallel and Codex source
matches, and the three Codex native hooks passed. The Browser projection was
regenerated from the same source.

The [PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/b23219a9-892e-4aac-adf1-db0bf533a836)
passed 24 native conformance tests. The installed pin roll began at `e9c9cd30`
and passed on PostgreSQL 16 with pgvector 0.8.7, using the restricted gateway
role. The routine catalog changed only its source SHA.

The [GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-8a131c06e71e-20261127)
uses the published object names. Readback verified each complete hash at its
GCS generation, and the mirror assets match the same hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-7175fcaa.tgz` | `1795803334733004` | `7175fcaa37629aa9e96d381cec9536ccff58c3ebe873e02b49f0adada8346fad` |
| `openclaw-mattermost-f81f4c75.tgz` | `1795803393276976` | `f81f4c75faff59db3ae1ed2dd76bdfa19d768af1248e6ffa2cd089edecc045fc` |

Upstream contributions [#167431](https://github.com/openclaw/openclaw/pull/167431),
[#178755](https://github.com/openclaw/openclaw/pull/178755),
[#186891](https://github.com/openclaw/openclaw/pull/186891),
[#186893](https://github.com/openclaw/openclaw/pull/186893),
[#193636](https://github.com/openclaw/openclaw/pull/193636) and
[#196215](https://github.com/openclaw/openclaw/pull/196215) remain open.

The [Shared and Builder image qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/4739a1fd-491c-4639-bb64-6e744c6dc831)
passed on head `f08b7e9b6fc86222d65567c664de61070509f1da`. Both Linux AMD64
images passed their real config writers, including a generated agent, and the
strict Doctor comparison. They also passed the installed source SHA, the Codex
native hooks, and the Skills and Memory workers. 74 focused platform specs passed.

The [hosted island build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/d8d5720d-2519-410b-8e3d-22945e50f0f0)
passed 43 tests. Archive generation `1795805087045775` read back with SHA-256
`632dc3a8a2225fd365014fd7b09001fe0464de26620600b3662db3feeab76b7e`.

### November 25 Mattermost channel session titles

The signed overlay at `9fb9c7dcb7d60b5163b91f81df9b0e7653876e0d` adds one
Mattermost commit to `c175f2cb700c095176c3fb73cfa0a5719327b9ea`. A channel or
group post no longer sends `GroupChannel`, so the channel display name in
`GroupSubject` titles the session, as slash commands, buttons and model picker
selections already do. Native Mattermost group policy keys on the channel id,
and core falls back from `GroupChannel` to `GroupSubject` for the remaining
consumers. The team id still flows as `GroupSpace` and no longer prefixes the
title. An empty display name falls back to the channel name. Existing sessions
adopt the display name on their next post. Remove this patch once native
Mattermost posts title sessions by display name.

The Mattermost suite passed 601 of 602 tests; the slash pre-authentication
pool case fails identically on the unpatched overlay on macOS. The extension
and extension test typechecks passed. The full package build matched
build-info with a clean tree, both packers ran in sequence, and the root
archive passed the upstream integrity check. The Browser projection and routine
catalog changed only their source SHA.

The [full Linux package build and installer](https://console.cloud.google.com/cloud-build/builds;region=us-central1/de36b776-7d72-4b0b-a7ff-d142b21a63fa)
passed with matching build-info and a clean source tree. Both packers used that
build in sequence. The installed pair, bundled trust, and three Codex native
hooks passed. The regenerated Browser projection matches the committed one.

The [PostgreSQL qualification](https://console.cloud.google.com/cloud-build/builds;region=us-central1/99524fc1-c279-41c9-98c9-0a23388fa3ae)
passed 24 native conformance tests. The installed pin roll began at `e9c9cd30`
and passed on PostgreSQL 16 with pgvector. The regenerated routine catalog
matches the committed one.

The [GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-9fb9c7dcb7d6-20261125)
uses the published object names. Readback verified each complete hash at its
GCS generation.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-dd35d95f.tgz` | `1795660976801717` | `dd35d95f454f8c164d9353c8d491708c98a4bb5cba732a8b703ec4a0dfc6a6bc` |
| `openclaw-mattermost-d67bb4ed.tgz` | `1795661022960317` | `d67bb4eda578d09e471d7ead90600e0243f8f51e76e4603641348f4c364f91ea` |

### November 25 main refresh

The selected OpenClaw main is `58437942943ed9107067e875dff89a5d9d155b62`.
The [exact-tip push CI](https://github.com/openclaw/openclaw/actions/runs/45621864351)
passed `security-fast` and skipped 40 jobs, including build artifacts, core
lint and test types, Control UI unit and real-Gateway E2E, Docker seed E2E,
PostgreSQL conformance, Skills Python, native platform jobs, and the final CI
gate. The [latest successful scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/43129347832)
passed 151 jobs and conditionally skipped 11 on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`.
A [nearer scheduled run](https://github.com/openclaw/openclaw/actions/runs/45604380188)
on `ea3c645685019aa628d43cca5a1945dcbf7a3ad0` passed 142 jobs, failed 15, and
skipped 11. Octogee independently qualifies the frozen tip.

The [unmodified Linux tip](https://console.cloud.google.com/cloud-build/builds;region=us-central1/2d7536fc-c142-4bdb-aec2-d9f4fb722f06)
passed the production core, UI, and extension typechecks and the channel
configuration check. Its Gateway validator check reported stale generated
`predicates.js`. The independent [aggregate check](https://console.cloud.google.com/cloud-builds;region=us-central1/d76bc191-0745-4ca7-ba87-56bf37df9cd3)
stopped at preflight on an inherited bot credit in `CHANGELOG/2026.11.10.md`.
Aggregate lint and policy completion were therefore unverified by that run.
The native full build completed separately with a clean tree and matching
build-info. The Control UI reported four CSS size or chat boot budget violations.

Native [#204909](https://github.com/openclaw/openclaw/pull/204909) refreshes
PostgreSQL admission before the read-only transaction opens. The refresh drops
the equivalent transaction overlay and keeps the retained-reader regression.
Native owns participation ceilings and the explicit invitation access field.
Octogee still admits synchronized channel members according to the channel
session rule and preserves explicit grants across roster reconciliation.
Workspace icons consult the same membership policy before opening resources and
again before returning bytes. Strict channel stop, single-reviewer approval,
retained-store and outbound custody, admitted Doctor recovery, and the
read-only scheduler checkpoint retain their Octogee boundaries. Roster sync
checks the caller again after queued lifecycle work, and approval resolution
keeps native creator admission alongside the live reviewer's guard.

The signed overlay is `c175f2cb700c095176c3fb73cfa0a5719327b9ea`. The focused
suites passed 306 tests, with one PostgreSQL-dependent case skipped locally.
Production typechecks and generated-output checks passed. The native aggregate
preflight reported the same inherited changelog attribution failure. The
mock-export ratchet passed after the retained fixtures adopted partial mocks.

The [hosted island build](https://console.cloud.google.com/cloud-build/builds;region=us-central1/455642bd-8f0c-4e6f-9b09-76db427a03b9)
passed 43 tests. All five island manifests name the same signed source. Archive
generation `1795615824702856` read back with SHA-256
`f2a3eb426f2e8fe163ddfb3bfddb682b33e28bfa97ee40a5afa9b3d70fe5e0f6`.

The [full Linux package build and installer](https://console.cloud.google.com/cloud-builds;region=us-central1/bd9b0821-34b9-457e-97fd-927290639e52)
passed with matching build-info and a clean source tree. Both packers used that
build in sequence. The installed companions, patched npm controls,
native registry, bundled trust, and three Codex native hooks passed. The Browser
projection was regenerated from the same source.

The [PostgreSQL qualification](https://console.cloud.google.com/cloud-builds;region=us-central1/1de4b236-e5ea-4f48-8e11-cb8ea2918a47)
passed 24 native conformance tests, including the retained transcript reader
regression. The installed pin roll began at `e9c9cd30` and passed on PostgreSQL 16
with pgvector 0.8.7 using the restricted gateway role. The generated routine
catalog retains all 11 routine definitions and qualifies the new session-member
access constraint.

The [GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-c175f2cb700c-20261125)
uses the published object names. Readback verified each complete hash at its
GCS generation.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-f8fd5fc1.tgz` | `1795616812420668` | `f8fd5fc1faa6e40ce2def4f4f5d7ea34524cc5f742e50ca34d3b762e60afcd09` |
| `openclaw-mattermost-53c167fc.tgz` | `1795616855276979` | `53c167fce3fd3492259f9d2fe3932700c976649351acecb8a9df6cd1bebb70e7` |

Upstream contributions [#167431](https://github.com/openclaw/openclaw/pull/167431),
[#178755](https://github.com/openclaw/openclaw/pull/178755),
[#186891](https://github.com/openclaw/openclaw/pull/186891),
[#186893](https://github.com/openclaw/openclaw/pull/186893),
[#189418](https://github.com/openclaw/openclaw/pull/189418),
[#193636](https://github.com/openclaw/openclaw/pull/193636), and
[#196215](https://github.com/openclaw/openclaw/pull/196215) remain open.

### November 23 scheduler checkpoint

The signed overlay at `5098a64c8dc5eacd11555eeb7fe0febbbec9753d` extends the
existing operator-only scheduler migration RPC with a read-only checkpoint.
The Gateway snapshots portable jobs and scheduler scratch in one database
read transaction. The caller can persist the result during normal service
and restore it after an isolated writer is excluded. Remove this overlay
once the native scheduler exposes the same scoped snapshot and scratch
without shifting scheduler custody.

The exact [package and Linux installer qualification](https://console.cloud.google.com/cloud-build/builds/d72d3d5b-9501-4702-ad34-f0dcbedf2c83)
passed the focused scheduler and gateway RPC tests, core typecheck, installed
package and bundled source checks. The [installed pin roll](https://console.cloud.google.com/cloud-build/builds/e607c249-b5ff-4754-8812-f423f90eabcf)
passed on PostgreSQL 16 with pgvector 0.8.7 and retained the same routine
catalog. The Mattermost package bytes are unchanged.

### November 23 main refresh

The selected upstream is `6c8c6dd946b79646c917bf0c1dece9bc710b78f5`.
Its [push CI](https://github.com/openclaw/openclaw/actions/runs/45178284632)
passed `security-fast` and skipped 42 jobs. The skips include artifact builds,
core type and lint, Control UI unit and real-Gateway E2E, Docker seed E2E,
PostgreSQL conformance, Skills Python, native platform jobs, and the final CI gate.
The latest successful [scheduled full CI](https://github.com/openclaw/openclaw/actions/runs/43129347832)
was on `cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5` with 151 passes and 11
conditional skips. The nearer [scheduled run](https://github.com/openclaw/openclaw/actions/runs/45165162201)
on `d838008bf20243cb319dbbd4f70e63c63dbb4047` had 123 passes, 12 skips, and
33 failures. Octogee qualifies the frozen tip independently.

Native owns hook types after [#203017](https://github.com/openclaw/openclaw/pull/203017)
and the Worker Environment projection after the upstream SDK declaration fix
at `a48440bbdf3`. The overlay keeps only the final-reply classification at the
new hook type owner. The workspace icon follows native HTTP request admission
from [#203590](https://github.com/openclaw/openclaw/pull/203590) and preserves
session membership checks before opening resources and before returning icon
bytes. Cron restore uses native requester admission from
[#202513](https://github.com/openclaw/openclaw/pull/202513). It still requires the
same requester and narrows the receiving grant before admitting the staged job.
Approval resolution, outbound and retained-store custody, strict channel stop,
and admitted Doctor recovery retain their Octogee boundaries.

The unpatched tip completed the full package build with matching build-info
and a clean tree. Its Control UI reporting flagged six bundle-size or request
budget violations. The overlay passed the production core, Control UI, and
extension typechecks. Its focused suites passed 204 tests across Cron migration,
Gateway channel stop, membership, approval resolution, Doctor recovery, and
Mattermost. Separate Cloud Build runs provide the [package and Linux installer
qualification](https://console.cloud.google.com/cloud-build/builds/250dc04e-d88c-4bbe-aa90-e0b199aa5b77)
and the [native checks](https://console.cloud.google.com/cloud-build/builds/4366c7c0-826a-4ca7-9c7c-fdc92ed26f9f).
The native check graph passed preflight and production, script, and root test
typechecks, then failed lint. Core and extension diagnostics include Solid
reactivity, expression-style, max-lines, and Promise callback rules. The
aggregate command stopped before policy.

Upstream [#190129](https://github.com/openclaw/openclaw/pull/190129) is included
in this base. It sizes transcript read pools and lanes. The overlay still
refreshes PostgreSQL admission before a retained reader opens its transaction.
[#167431](https://github.com/openclaw/openclaw/pull/167431),
[#178755](https://github.com/openclaw/openclaw/pull/178755),
[#186891](https://github.com/openclaw/openclaw/pull/186891),
[#186893](https://github.com/openclaw/openclaw/pull/186893),
[#189418](https://github.com/openclaw/openclaw/pull/189418),
[#193636](https://github.com/openclaw/openclaw/pull/193636), and
[#196215](https://github.com/openclaw/openclaw/pull/196215) remain open.


Both packages came from the clean signed overlay at
`a0b8aefc5c1682df82b155f694f68007b9349a63` and were packed sequentially.
The Linux AMD64 installer passed CUA artifact lint, native registry refresh,
bundled source matching and the three Codex native-hook imports. The installed
npm controls passed, and the Browser projection and hosted Control UI were
built from the same source.

The [installed state pin roll](https://console.cloud.google.com/cloud-build/builds/4f898a60-2ea8-4433-aa4f-c278c26085c8)
passed from `e9c9cd30` on PostgreSQL 16 with pgvector 0.8.7 and a non-superuser
role. Regenerating the catalog from this source preserved all 11 routine
definitions.

The [GitHub prerelease mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-a0b8aefc5c16-20261123)
uses the same archive names and SHA-256 hashes as the generation-zero GCS
objects. Readback verified both generations and complete hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-0d82f796.tgz` | `1795443224700289` | `0d82f7969e011dc3d1717bf97ba91ea03148d09000f5979d42c496c13ae3bde2` |
| `openclaw-mattermost-76d8d1d3.tgz` | `1795443240155453` | `76d8d1d3c787e5f913aef84efb60b75cf00ca56e3621d0aed579beb02ecdb00c` |

### November 22 and earlier

The November 22 release at `167165fcccaead35772d0d56938ec0f5b0debb6b`
closes the retained PostgreSQL anchor writer when explicit detach finds the
agent already absent. It preserves the anchor and roster, and reports pending
work classes in detach timeout diagnostics. The exact installed archives passed
the PostgreSQL state pin roll and the retained-roster and anchor-writer checks.
[Native source and release evidence](https://github.com/ceckert/openclaw/pull/14)

The November 21 release at `1543016b7f4252be4b78f53bcda08338a2e2d2b7` adds
`agents.detachMany` for final export from a running shared gateway. The
Gateway validates each PostgreSQL store, applies one roster revision, and
returns each detached agent’s receipt. The receiving Gateway can restore the
same retained roster after an earlier completed deletion. An exact replay
after restart preserves the stores and sessions without another roster write.
This overlay can be retired when upstream supports these batch operations and
their retained-store and replay guarantees.

The November 21 overlay at `7f0f50982ccc4c2d984370b94749ade6c57f8cb7` adds
`agents.restoreMany` to the previous fork pin. Restoring a Builder or a shared-to-shared move through
`agents.create` published and applied a separate config revision for each
retained agent. The native batch validates every PostgreSQL store, publishes
the roster once, and acknowledges when the Gateway has applied it. An exact
retry can finish a committed restore without publishing a second revision.
The supervisor then enables routing after restoring identities and credentials.
Remove this overlay when upstream supports applied, store-preserving roster
restoration for a whole group of agents.

The November 20 overlay at `102845f2f6537a7d31b948b4d07db80a91ed724d` on
`ceckert/openclaw:codex/retain-requester-bound-schedules` adds the scheduler
handoff fix to `0e76ab99c8f23245c126b8ab1713396d088a8ad1`. A Builder return
could fail when Shared could not rebind a job to its original authenticated
requester. Partial export retains that job and its scratch data on the
Builder. The source Gateway holds the scheduler before applying the target
requester filter to the export. The staging Gateway verifies the requester
and narrows the rebound grant. Remove the overlay patch when the selected
upstream supports equivalent requester-aware retention.

The Mattermost connector verifies the sender through the Gateway before applying
the requested follow-up or steer mode. The reply runner checks the selected run
and keeps native steering authority. Remove this overlay when the channel SDK
supports authorized per-message queue selection and exact-run steering.

A Builder return moves scheduled jobs with `cron.migration`. A job created from
a browser or device session stores a Gateway operator source bound to the
exporting Gateway's device. Restored on the target, that source failed device
revalidation, the error was classified permanent, and the scheduler disabled the
job after its first run. New users saw their default automation fail after the
move. Staging now rebinds each Gateway-sourced job to the staging caller's live
operator authority. The caller must hold `operator.cron` and be the same
requester profile. The fresh source is narrowed to the stored grant's scopes and
admin flags, and the caller's authority guards the staged commit. Projected
declarations with a Gateway source, and any Gateway-sourced job the caller
cannot rebind, refuse the stage. The rebinding is never accepted from the wire.
Session-kind sources that record a device, conversation locality and inference
bindings are not rebound; they remain an open risk for moved jobs. A stage retry
from a caller that cannot capture authority fails even after an earlier attempt
succeeded. Remove this overlay when native migration restores operator sources
on the receiving Gateway.

OpenClaw main was frozen at `238160cf99b254aebd96a8ed34b9148b3e56903b`. Its
[push CI](https://github.com/openclaw/openclaw/actions/runs/44742014136) ran
`security-fast` successfully and skipped 42 jobs, including artifact build, core
type and lint lanes, Control UI unit and real-Gateway E2E, Docker seed E2E,
PostgreSQL conformance, Skills Python, platform-native lanes and the final
`openclaw/ci-gate` job.

The most recent successful scheduled full
[CI run](https://github.com/openclaw/openclaw/actions/runs/43129347832) was on
`cda0b61ac4d23fb0a5fa5530e37f9e74ce3face5`. It passed 151 jobs, including the
artifact build and all three PostgreSQL shards. Its 11 skips covered conditional
additional-extension declarations, Node 24 compatibility, plan, i18n, mobile
screenshots and release E2E, PR failure reporting, and the release evidence seal.
The nearer [scheduled run](https://github.com/openclaw/openclaw/actions/runs/44736390881)
at `35d714e7f099ee0bf044eb7e4647497b03bf9d15` passed its artifact build and all four
PostgreSQL shards. It had 147 passes, 12 skips and nine failures across
Control UI E2E (6/10), Docker seed E2E, Android access, five Node shards and the
final gate. The refresh qualifies the frozen tip independently.

The unchanged upstream checkout passed production core, Control UI and extension
typechecks, 130 focused tests, six PostgreSQL conformance tests and the
SQLite/PostgreSQL catalog comparison. The focused scope included device retirement
and restored authority, sharing, config planning, delivered Skills worker bundles
and Mattermost sends.

This cut drops the test-only timing weight for PostgreSQL bootstrap-deferral.
The native test remains in conformance through suffix discovery. Native
[#202318](https://github.com/openclaw/openclaw/pull/202318) checks revoked devices
when restoring a retained run. The receiving Gateway still has to rebind migrated
cron authority. Native [#202442](https://github.com/openclaw/openclaw/pull/202442)
retires in-run watchers. The overlay keeps live approval and resource-owner
checks at effect admission. Native
[#202453](https://github.com/openclaw/openclaw/pull/202453) owns loading delivered
Skills worker bundles, and [#201973](https://github.com/openclaw/openclaw/pull/201973)
owns Mattermost callback deduplication. Mattermost's channel-scoped sessions,
verified queue and steer requests, and action gates still serve Octogee callers.

The worker's typed detach refusal now comes from a dependency-free module.
The registry, runtime callers and performance probe share that constructor.
This preserves rollback of an uncommitted detach journal and prevents a refused
enqueue from falling through to a best-effort send. The Doctor capture hook
receives the existing repair options and still requires maintenance admission
to restore private file modes before honoring an explicit backup skip.

Native [#201812](https://github.com/openclaw/openclaw/pull/201812) and
[#201998](https://github.com/openclaw/openclaw/pull/201998) check approval run
authority once at request start and delete `forceDenyIfRuntimeAuthorityClosed`.
The overlay's shared closure scheduler is removed; its reviewer guard on
resolution is retained. Native [#201887](https://github.com/openclaw/openclaw/pull/201887)
drops the per-dispatch run authority check from node invocation; the overlay
keeps only its live computer-control assertion there. Native
[#201063](https://github.com/openclaw/openclaw/pull/201063) passes plugin install
records into web secret resolution, replacing the overlay's asynchronous read.
Doctor keeps the overlay's maintenance-admitted recovery-backup skip ahead of the
native shared-image retention from [#201914](https://github.com/openclaw/openclaw/pull/201914).
New automations keep their restored fields alongside native prompt naming from
[#201184](https://github.com/openclaw/openclaw/pull/201184). The sections below
describe boundaries retained from earlier cuts.

The frozen tip includes native [#193596](https://github.com/openclaw/openclaw/pull/193596),
which prepares the backup and acquires its PostgreSQL lease through the config
recovery owner, and [#191463](https://github.com/openclaw/openclaw/pull/191463),
which validates delayed deletion-authority replies. Drop the corresponding
overlay code. Octogee retains outbound delivery drain and the detach-specific
journal phase through retirement.

Native [#184515](https://github.com/openclaw/openclaw/pull/184515) now carries
membership through mention lookup, recording and commit validation. The
overlay removes its parallel mention facts and retains recorded channel
provenance and directory invalidation for Octogee's restricted-channel policy.
Native [#193487](https://github.com/openclaw/openclaw/pull/193487) performs
VncAuth during readiness probing. External credential rotation still needs a
fresh password on reconnect to an already acquired desktop. The overlay uses
the native password reader and retains the stopped-session and revoked-observer
checks before issuing a token. Remove this adaptation when native reconnects
refresh the credential and preserve the same authority.

Native #197510 owns database admission descriptors. The overlay places its
detached-store probe guard at that owner. A queued asynchronous probe could
recreate a descriptor after an accepted detach. The matching live creation
claim can admit the preserved store for reattachment. Native #200066 defers
PostgreSQL schema initialization. Native #197425 owns the pre-deferral upgrade.
Native #199591 owns the tool-repeat guard. The overlay retains the live
execution check across its approval handoff. Native #198428 owns Mattermost
media admission. The overlay keeps grouped sends using that boundary.
Cron migration already rejects jobs that carry runtime or host authority.
The overlay removes the redundant authority reconciliation from portable-job
restore and relies on native cascading cleanup when replacing a declaration.
The overlay keeps Gateway broker startup lazy on constrained hosts through
its own startup module. The frozen tip's mixed static and dynamic import of
the shared broker host failed the package build in the previous refresh.
The frozen tip still imports that host statically for retained native workers.

Native [#197510](https://github.com/openclaw/openclaw/pull/197510) no longer
creates plugin migration readiness receipts during reads. A cold workspace
registry could fall through to a synchronous PostgreSQL read on the Gateway
main thread and abort startup. The overlay awaits the existing worker-backed
loader in prepared workspace and cron callers. It retains migration holds,
registry ownership and cancellation. Remove the overlay once the native
caller acquires the cold workspace registry through the same worker path.

Native [#198180](https://github.com/openclaw/openclaw/pull/198180) owns held-store
path selection and offline schema migration. The duplicate path selector is
removed. Configured reattachment retains its original workspace, agent
directory and database set, verifies each logical store, and admits existing
stores before settling the deletion tombstone. The creation claim still
covers config preflight and releases native handles before publication.
Native hot reload uses the canonical published runtime config. The overlay
keeps strict channel teardown, supersession and waiting-root custody.
Native [#198547](https://github.com/openclaw/openclaw/pull/198547) closes retired
agent readers independently of unrelated worker tasks. Deletion-authority
checks retain their read-only path. Native PostgreSQL conformance discovers
suffix suites, so the overlay registers only its additional non-suffix tests.

The refresh keeps native agent config publication authority from
[`73f9a890441`](https://github.com/openclaw/openclaw/commit/73f9a89044119763b0576004d8009b1428b58d28)
through the overlay’s retained-store creation claim. Native
[#197856](https://github.com/openclaw/openclaw/pull/197856) supplies steering
refusal reasons, replacing the overlay’s Boolean probe. Channel membership
continues to check the session’s recorded channel provenance through the
native sharing authority. Native
[#198206](https://github.com/openclaw/openclaw/pull/198206) owns Mattermost
preview placement. The following sections describe retained boundaries and evidence from earlier cuts.

Native [#197230](https://github.com/openclaw/openclaw/pull/197230) retires the
Memory shadow database’s admission descriptor before deleting the completed
reindex files. The duplicate overlay code is removed. The regression also
checks that cleanup leaves the canonical database descriptor and data intact.
The native worker-owned database close and published model-catalog paths are
preserved. The first-config baseline repair in #193636 and the delegated
Mattermost download scope repair in #186893 are carried in this overlay.

Mattermost uses the native fence-aware Markdown chunker from
[#196331](https://github.com/openclaw/openclaw/pull/196331). The grouped-media
adapter still keeps multiple attachments in one post. Native Doctor repairs
remount-broadened private store modes under maintenance authority before
capture. The explicit backup-skip option preserves that repair and still
requires the same authority. Native config reload owns saved-but-deferred
plugin application. The overlay retains strict channel teardown, supersession
and waiting-root custody for accepted writes.

Native #194791 skips membership reads outside the invited policy. Octogee
grants synchronized channel members access under its restricted policy, so
channel reads and list projections still query membership under `none` and
invalidate visibility on grants and revocations. Incognito and draft sessions
remain excluded. Remove the adaptation when the native policy provides those
semantics or the Octogee policy changes. The sections below describe retained
behaviors and their removal conditions. Historical proofs apply to their own
source and image.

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

The source is rebased onto that exact tip. Previously adopted session-list,
retained-PG creation, Talk initialization/consult and Doctor auth-alias fixes
remain native. Native schemas remain canonical (GLOBAL 40 and AGENT 43).
Native #193682 owns the AGENT 40 to 41 upgrade and its active transcript facts.
Native #200533 owns the AGENT 43 queued-input ending migration.
Native inbound-context composition,
bot-loop protection, worker ownership and backup source-artifact preservation
remain.

Native [#189036](https://github.com/openclaw/openclaw/pull/189036) owns the
worker-backed Talk steering read. The overlay retains
[#189418](https://github.com/openclaw/openclaw/pull/189418)'s direct-attempt
authority source and live owner/backend checks through steering insertion.
The native project-icon route stays intact. Existing workspace icons use
the prepared session-sharing owner to honor Octogee channel-member access and
revalidate membership before publishing bytes. List selection consults the same
membership policy when deciding whether a visibility decision can be reused.

Mattermost inbound parity (#186891) and message actions/multi-file sends
(#186893) remain approved channel behavior. Current action gates must retain
opt-in writes/downloads/pins/search/member information and final live-authority
checks; channel-scoped sessions retain reply roots. Their upstream contribution
readiness is tracked separately from installed artifact proof.

The scoped reload-account repair remains: only resolved new/removal-only account
targets skip unrelated global drain; affected existing accounts and widening
fallbacks retain it. Requester propagation, one approval reviewer, authoritative
membership revocation, strict stop joining physical startup/cleanup, worker
reclamation deadlines, retained-store detach/reattach and outbound delivery
custody remain under their existing owners.

Scheduled plugin tools receive a separate verified `scheduledRequester` only
for account-policy jobs delivered through their creator's channel account. It
never becomes ordinary invoking requester authority. Operator cron restore
retains closed `scheduledToolPolicy`/`toolsAllowProvenance` schemas, account/owner
matching and operator-only reads; native human-owner transfer changes a different
contract. Remove these extensions when native supplies the equivalent creator
fact or Octogee stops recreating jobs through operator `cron.add`.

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
| Requester identity and single approval reviewer | Public requester facts must survive queued/follow-up execution; one reviewer and live client authority must remain valid through the final native/Codex continuation. Scheduled runs expose the verified job creator as a separate `scheduledRequester` only when delivery uses the creator's own channel account. An adapter cannot own core effect admission or reconstruct the job creator. | Native public propagation, single capture and revocation semantics pass delayed/held continuation controls, and native exposes an equivalent verified scheduled-creator fact. |
| Channel membership sync and disclosure | Native now owns invitation-only and linked-session membership filtering. Octogee retains its approved `none`-policy channel-member access, authoritative empty-set sync, explicit-grant precedence and publication invalidation; invitation-only visibility does not replace that mutation contract. Native prepared membership facts replace the overlay target lookup callbacks. | Native authoritative membership methods and read/projection owners provide equivalent revocation and incarnation checks. |
| Mattermost channel session scope | Approved `threadSessionScope: channel` keeps one session per channel while preserving reply roots in both directions. Current writers deliberately select this product behavior. | Native supports that option, or the product explicitly adopts thread sessions and adapts membership/consumers. |
| Channel startup and strict stop | Channel startup must not borrow invoking identity; strict stop joins startup and running work, retains physical cleanup ownership, and retires only removed accounts. | Native proves hung-startup joins, late-stop retry and active-sibling preservation. |
| Reload admission, supersession and settlement | Scoped reference-counted waiting roots, supersession wakeups and model/service debt prevent dropped work or a falsely settled baseline. New/removal-only account changes avoid unrelated global drain after successful resolution; affected existing accounts and widening fallbacks retain it. Native subscription exclusions, synchronous and post-wait checkpoints remain. The separate session-list provider-reload fix is entirely native. | Native owns equivalent scoped-account, held-root, late-join, superseded-tail and post-commit settlement behavior. |
| Lifecycle lease and reclamation deadline | One monotonic worker-visible budget prevents late commits. Native's five-second cap is preserved; the overlay carries one worker-visible monotonic deadline and refuses late authorization. | Native carries the same worker-visible absolute deadline and refuses cancelled, expired and late authorization, or the relevant lifecycle consumer is retired. |
| Detach, reattach and retained PostgreSQL | Approved configured-agent transfer retains original logical/physical identity under native creation/deletion custody; missing PG anchors must refuse rather than create. Native #188350 owns unconfigured retained-store creation admission; its duplicate overlay is removed. | Native public transfer preserves namespace/history and rollback/recovery custody, or a supported migration owner replaces it. |
| Outbound delivery custody | Retirement refuses unfinished authoritative delivery state and fences racing enqueue across all affected agent identities; empty caches are insufficient. | Native detach/deletion fences the same queue and retains idempotent receipts. |
| Cron migration custody | Held/exported/staged/activated ownership, retired fences, hash-bound chunks and drain are beyond ordinary native CRUD. Projection identity includes effective agent plus declaration. | Native migration provides equivalent activation, rollback, drain and two-engine round trip. |
| Retained legacy cron/state inputs | Fingerprints/order/schema checks admit only recognized retained formats and refuse unknown partial schemas; native canonical schemas remain authoritative. | The supported retained restore/move inputs are retired, or native adopts their exact migration. Historical fixtures alone do not prove a deployed inventory; no deployed old-format inventory was inspected in this recut. |
| Voice relay and computer authority | Approved public broker transport retains native session/media ownership; desktop control release, observation/token lifetime and node execution remain bounded. | Native public contracts preserve transport validation, cancellation, fresh observation and late-dispatch refusal. |
| Final-reply notification | Activity tools require terminal final-content classification, not agent-completion inference. Only the public observer flag is retained; delivery custody is native. | Native supplies equivalent classification or the observer is removed. |
| Dashboard participant labels | Current same-session history supplies a human label missing from native observation projection. This optional presentation is used by the embedded full native Dashboard, with no access/identity mutation; the current browser/computer/workbench islands do not own its header. | Native projects equivalent labels or the embedded native chat consumer is removed. |
| Dependency and npm packaging | The exact npm 12.2.1 pin and disposable npm distribution patch need installed-byte verification; version equality does not qualify nested dependencies. Native already owns the fast-uri pin, with no fork-only version change. | Native installed closures contain the fixes and the dependency gate passes. |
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
Remove the overlay when native has equivalent pre-transaction admission and the
retained-worker regression passes. Open PRs
[#190129](https://github.com/openclaw/openclaw/pull/190129),
[#193875](https://github.com/openclaw/openclaw/pull/193875),
[#197425](https://github.com/openclaw/openclaw/pull/197425), and
[#197010](https://github.com/openclaw/openclaw/pull/197010) address pool sizing,
idle connections, and separate migration behavior.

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

The native regression `tests/specs/openclaw-workshop-native.spec.ts` checks the
pinned CLI version, validates both classes through their actual writers, reproduces
the unmarked write refusal and verifies Workshop survives Doctor plus reconciliation.
It uses `OCTOGEE_TEST_OPENCLAW_BIN`, `OCTOGEE_TEST_OPENCLAW_NPM`,
`OCTOGEE_TEST_OPENCLAW_EXTENSIONS` and a disposable `OCTOGEE_TEST_POSTGRES_DSN`.
The installed-runtime comparison and active-chat abort replay use
`gateway-supervisor/ops/prove-agent-detach.ts` and `gateway-supervisor/ops/prove-activation-abort.ts`.
These tools exercise detach and abort behavior against a disposable PostgreSQL
store and Mattermost installation. Use their output to compare runtimes and
verify preserved agent identity, history, and source write refusal.

### Qualification and publication

The clean full package build used Node 24.22.2 and pinned pnpm 12.15.0 with the
frozen lockfile. Its build-info commit matches the overlay. The build emitted
163 SDK export declarations and passed its unchanged byte budget
(5,342,779 of 5,385,536 bytes) after the worker projection reused the existing
public record types. The unchanged native checkout also passed the full build.

Overlay tests covered rebase conflicts, Gateway and Mattermost authority,
channel membership, scoped reload and strict stop, cron transfer, and Doctor
capture. The outbound custody regression reproduced a worker decoding failure
before the fix and passed afterward. Twelve PostgreSQL tests covered cold
web-secret reload and reattachment of an unchanged store through the actual CLI.
The same source produced the hosted UI islands and the platform Browser bundle.
The PostgreSQL 16.16 and pgvector 0.8.7 routine catalog was regenerated from
that source with unchanged definitions.

The frozen native tip passed the check graph's preflight, production, script
and root test typechecks. Its full-tree lint reported 24 inherited
`max-lines` diagnostics in files the overlay leaves untouched. The exact
overlay passed preflight and the production, script and root test typechecks,
as well as the native channel config and generated validator checks.
The full-tree lint then reproduced the same 24 diagnostics, with the same paths
and messages. All 418 changed source files passed scoped lint. The default
check graph stops after that lint failure. Formatting and policy passed in
separate native runs.

The retained-state pin-roll passed from `e9c9cd30` on disposable PostgreSQL
using the installed old and new CLIs and a non-superuser role. The platform
artifact, image and provenance specifications passed.

Both archives were packed sequentially from the clean build. The root integrity
check, source-matched installed Mattermost, Codex and Parallel payloads, and all
25 patched npm distribution controls on staged, independent global and nested
installed npm passed. The Linux AMD64
[full plugin installer](https://console.cloud.google.com/cloud-build/builds/e3a0267c-2e55-4593-bd4c-54fed9e24390)
passed CUA artifact validation, native registry refresh, bundled trust and
source matching, and the three native hook imports.

Both GCS objects use generation-zero creation. Readback verified each exact
generation and full SHA-256. The
[GitHub release mirror](https://github.com/ceckert/openclaw/releases/tag/gateway-0e76ab9-20261120)
uses the same names and verified hashes.

| Object | Generation | SHA-256 |
| --- | --- | --- |
| `openclaw-fork-1a6e9fb7.tgz` | `1795185515169334` | `1a6e9fb7183c9648c97cd54652f2d067a6f2206d75c4dfcdceca541681330fcb` |
| `openclaw-mattermost-0345afcf.tgz` | `1795185528492879` | `0345afcf3b952cffb22c5f8c370cb191ea5972c9bfe81eb9bb68187a60d56894` |

### Upstream contributions

#189036, #191463, #193596, #193875 and #197425 are merged into the frozen
upstream tip. Remaining contributions include #189418 for native direct-attempt
steering, #186891 and #186893 for Mattermost parity, #193636 for the first
accepted config baseline, #167431 for reload custody and #178755 for retained
agent reattachment. #197010 was closed without merge.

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

## What the packers do

`pack-fork-tarball.sh` produces an installable root package. It runs upstream's
prepared-artifact lifecycle before vendoring, including install inventories,
the pending-install marker, and manifest sanitation. It restores temporary
manifest, changelog, and docs-map changes after packing, including pack failures.
It vendors root
`workspace:*` dependencies and always compiles Codex/Parallel companions from
the same checkout, independently of npm publication status.
OpenClaw's bundle materializer stages the runtime dependencies of each
source-owned bundle from the frozen pnpm installation. This includes the
patched Ciao package and its dependencies. The packer then stages the separately
patched npm distribution. Installer qualification loads Ciao and compiles an
MCP schema from the installed package to check dependency resolution.

Image assembly installs Parallel into the host's bundled plugin tree and sets
its native `openclaw.build.bundledDist` declaration to `true`. Source-match
verification permits only that distribution-ownership metadata change; all
other package fields, runtime files and the plugin manifest must match the
packed companion. OpenClaw's Doctor then owns retiring an obsolete exact-package
npm install record and certifying any retained upgrade obligation. Discovery
as `origin=bundled` alone does not transfer that repair ownership.

`pack-mattermost-tarball.sh` runs OpenClaw's plugin packer, verifies compiled
runtime output and stamps the checkout's `dist/build-info.json` into the
package so `publish.mjs` can prove both archives came from one commit.
Mattermost stays separate so its exact native channel runtime
is content-addressed independently from the root package.

Use `pnpm build`, not `pnpm run build:docker`: the full build creates every
compiled file needed by `npm pack`.
