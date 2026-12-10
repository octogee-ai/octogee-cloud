## What changed

## Checklist

- [ ] Every commit is signed off with `git commit -s`; the `dco` check requires it.
- [ ] Documentation changes: links, commands, and the diff have been checked.
- [ ] Code changes: `pnpm run lint`, `pnpm run build:libs`, and the affected package `typecheck` and `test` scripts pass locally (`pnpm --filter <pkg> run typecheck && pnpm --filter <pkg> test`; for `@octogee/scripts`, also `pnpm --filter @octogee/scripts run gate`). No `dist/` or `package-lock.json` files are committed.
