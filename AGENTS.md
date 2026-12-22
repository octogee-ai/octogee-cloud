# octogee-cloud

Multi-tenant OpenClaw gateway platform.

- Node 24 + `pnpm@12.23.0` (`pnpm install --frozen-lockfile`, `pnpm run build:libs`, `pnpm run typecheck`, `pnpm test`). Never commit `dist/` or `package-lock.json`.
- Root `package.json` owns ESLint (`pnpm run lint`). Sign off commits (`git commit -s`).
- Entrypoints: `platform-api/go/cmd/octogee-api/main.go`, `llm-broker/go/main.go`, `fleet-controller/go/main.go`, `provisioning-service/go/main.go`, `gateway-supervisor/go/main.go`, `gateway-edge/go/cmd/gateway-edge/main.go`.
- Extensions under `gateway/extensions/platform/*` typecheck strictly against `@octogee/openclaw-plugin-types`. Product script extensions load via `OCTOGEE_SCRIPTS_EXTENSION_MODULE` (`scripts/src/main.ts`).
- Run targeted checks locally; CI runs full suites.
- Test-first, behavior-only, realistic scale, zero copy/paste — [CONTRIBUTING.md](CONTRIBUTING.md), [test-audit](.agents/skills/test-audit/SKILL.md).

## CuttleCouncil PR reviews

- Never post `@codex review` or trigger another paid hosted review, even if a receipt is missing or delayed.
- After each push, get the current PR head and author with `gh pr view NUMBER --json headRefOid,author`. Check submitted reviews with `gh api --paginate 'repos/{owner}/{repo}/pulls/NUMBER/reviews'`. Replace `NUMBER` with the PR number.
- Count only a `COMMENTED` review by the PR author whose `commit_id` matches the current full head SHA and whose body contains `<!-- pr-supervisor:v1:SHA -->` with that same SHA. Ignore earlier commits. Both “No actionable findings” and inline findings mean review finished. Address findings and check CI and approvals separately.
- If the receipt is missing, run `cuttlecouncil result octogee-cloud NUMBER` on the supervisor host and verify `head` still matches. `pending-post` means delivery is pending. Wait for the next poll or report the status if blocked. Never request a duplicate review.
