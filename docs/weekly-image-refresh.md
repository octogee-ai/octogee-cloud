# Weekly image refresh

The Shared and Builder gateway images, and the services built beside them, pin
their operating system packages, base images, toolchains and standalone tools.
Dependabot keeps the workspace packages, the ClawHub CLI pin, the Actions and
one Dockerfile current. Everything else here moves once a week with one script,
because most of these pins are repeated in several files that must agree.

```bash
node scripts/ci/weekly-image-refresh.mjs check
node scripts/ci/weekly-image-refresh.mjs apply
```

`check` prints each pin, the version it would move to and anything that needs
a person. It changes nothing. `apply` rewrites every file that repeats a pin,
recomputes the checksums that go with it and regenerates the isolated
toolchain lockfile. Both need network access and the GitHub CLI signed in (or
`GH_TOKEN`).

## What moves

| Pin | Where it is repeated |
| --- | --- |
| Debian package refresh date | Every Dockerfile with `ARG OS_PACKAGE_REFRESH` |
| Base image digests | Every `FROM image:tag@sha256:…`; the tag stays, the digest follows it |
| Go | Builder stages, every `go.mod`, the workflows |
| Claude Code, Codex, Chromium, Firebase, pnpm, tsx, TypeScript, npm-check-updates | `gateway/isolated-toolchain/package.json`, its lockfile and `groups.json`, `gateway/Dockerfile.base`, the hydrator's install-script allowlist and the specs that pin them |
| PyYAML, Beautiful Soup, pandas, Matplotlib | `groups.json` |
| gcloud, gh, Helm, Terraform, yq | `groups.json`; Helm also in the fleet controller image and the workflows, with checksums |
| kubectl | The fleet controller image, with checksums; it stays on its current minor release |

The script reports these and leaves them to a person, with the reason printed
next to each: Node, the patched npm, OpenShell, fd, gitleaks, noVNC,
websockify and the Omarchy release under the Builder VM image.

## Rules it applies

- **Seven days of cooldown.** A release is eligible once it has been public
  for seven days, the same wait Dependabot and the pnpm workspace use. Pass
  `--cooldown-days=0` to take a security fix sooner.
- **No major versions.** A pin stays on its current major release (its minor
  release for Go and kubectl). A newer line is printed as a note and is a
  separate, deliberate change.
- **Nothing moves alone.** A pin that has two values in the repository is
  reported as out of step and brought to one value. `apply` fails when a file
  that should repeat a pin no longer matches, so a renamed file cannot be
  skipped quietly.
- **Install scripts stay explicit.** After the toolchain lockfile is
  regenerated, an allowed install script follows its package to the new
  version. A new one, or one that has gone, is printed for a decision and
  nothing is allowed on its behalf.

## After `apply`

Read the diff, then run what covers it:

```bash
node --test scripts/ci/weekly-image-refresh.test.mjs
go -C scripts/go test -count=1 -run BuilderToolchain ./gateway
pnpm --filter @octogee/scripts exec vitest run __tests__/octogee-node-base-dockerfiles.spec.ts __tests__/ci-image-build.spec.ts
(cd gateway-supervisor/go && go test ./internal/toolchainhydrator/)
```

Pull request checks do not build images. Build both gateway images from the
committed head before asking for a merge:

```bash
node gateway/openclaw-tarball/qualify.mjs images
node gateway/openclaw-tarball/qualify.mjs wait
```

The two Debian security backports in `gateway/debian-backports/` are rebuilt
whenever the refresh date moves. When Debian ships a fix, the patch stops
applying and the image build says so: remove the patch and its line in
`build.sh` in the same change.

## Dependabot

Dependabot opens security updates for the isolated toolchain and no version
updates. A version bump there has to move the manifest, `groups.json`, the base
image and the hydrator allowlist together, which is what `apply` does.
