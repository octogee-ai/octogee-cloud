# Contributing

Help improve Octogee Cloud through documentation, bug reports, tests, or code.
You can start with one package; running the platform is a separate step.

## Find a first contribution

- Clarify a confusing instruction or explain a term where it first appears.
- Try an installation guide and report the command, expected result, and what
  happened, with credentials and personal details removed.
- Fix a bug with a test that reproduces it.

Use [issues](https://github.com/octogee-ai/octogee-cloud/issues) for reproducible
bugs and proposed changes, and
[discussions](https://github.com/octogee-ai/octogee-cloud/discussions) for
questions. Report vulnerabilities through the [security policy](SECURITY.md).
Follow the [code of conduct](CODE_OF_CONDUCT.md) in all project spaces.

## Set up a checkout

Install Node.js 24, `pnpm` 12.23.0 (for example via `corepack enable`), and Git.
Fork the repository on GitHub, clone your fork, and create a branch for your change:

```bash
git clone https://github.com/YOUR-USERNAME/octogee-cloud.git
cd octogee-cloud
git switch -c docs/clarify-getting-started
pnpm install --frozen-lockfile
```

Read [AGENTS.md](AGENTS.md) for the package map and engineering conventions.
[AGENTS.md](AGENTS.md) summarizes repository boundaries and engineering principles.

## Run the relevant checks

The repository uses a single `pnpm@12.23.0` workspace with root `pnpm-lock.yaml`
and TypeScript Project References. Build the shared workspace libraries first,
then run the workspace or package checks without cloud credentials or a model
provider key:

```bash
pnpm run build:libs
pnpm --filter @octogee/shared test
pnpm --filter @octogee/shared run typecheck
pnpm run lint
```

From the repository root, `pnpm run typecheck` and `pnpm test` build the
workspace libraries and run checks across packages. CI selects affected package
checks via [Checks](.github/workflows/checks.yml) and
[`.github/check-packages.json`](.github/check-packages.json).

For documentation changes, check links, command accuracy, and the diff. Add
behavioral tests when changing code behavior. Do not commit generated `dist/`
directories or `package-lock.json` files.

## Open a pull request

Keep each pull request focused on one purpose. Describe the problem, the
resulting change, and how you checked it. For a bug fix, start with a failing
test that reproduces the bug and show that it passes with the fix.

Sign off every commit with `git commit -s`. This adds a `Signed-off-by` line
with the name and email configured in Git and certifies the
[Developer Certificate of Origin](https://developercertificate.org).
Check that these are the details you intend to publish before committing.
The `dco` check requires a sign-off on every commit.

Maintainers review and merge pull requests after the required checks pass.
Use example identities such as `user@example.com` in docs and fixtures, and
remove tokens, account identifiers, and personal data from logs and screenshots.
Keep working source links and required attribution intact.
