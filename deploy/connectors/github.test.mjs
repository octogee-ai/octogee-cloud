import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtemp, mkdir, readFile, rename, rm, symlink, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import test from "node:test";
import { checkout, commit, inspect, publish, validateRepository } from "./github.mjs";

const env = { GITHUB_REPO: "demo/private", GITHUB_TOKEN: "synthetic-fixture" };
const origin = "https://github.com/demo/private.git";

async function fixture(t) {
  const dir = await mkdtemp(join(tmpdir(), "github-test-"));
  const workspace = join(dir, "workspace");
  const db = join(dir, "github.git");
  const path = process.env.PATH;
  t.after(async () => {
    process.env.PATH = path;
    await rm(dir, { recursive: true, force: true });
  });
  const remote = join(dir, "remote");
  const git = (...args) => execFileSync("/usr/bin/git", ["-C", remote, "-c", "user.name=Fixture",
    "-c", "user.email=fixture@localhost.invalid", ...args], {
    env: { PATH: path, HOME: dir, GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null" },
    stdio: ["ignore", "pipe", "pipe"],
  }).toString().trim();
  await mkdir(remote);
  git("init", "--quiet", "--initial-branch=trunk", "--template=");
  await writeFile(join(remote, "README"), "seed\n");
  git("add", ".");
  git("commit", "-qm", "seed");

  // This test shim only permits local file transport. No HTTP Git traffic.
  await writeFile(join(dir, "git"), [
    "#!/bin/sh", "set -eu", "export GIT_ALLOW_PROTOCOL=file",
    'test -z "${GITHUB_TOKEN:-}"',
    'case "$*" in',
    '  *https://github.com/demo/private.git*) test "${GIT_CONFIG_KEY_0:-}" = http.https://github.com/.extraHeader ;;',
    '  *) test -z "${GIT_CONFIG_VALUE_0:-}" ;;',
    'esac',
    'exec /usr/bin/git -c "url.file://$(dirname "$0")/remote.insteadOf=' + origin + '" "$@"',
  ].join("\n"), { mode: 0o700 });
  process.env.PATH = dir + ":" + path;
  const api = { id: 42, full_name: "demo/private", default_branch: "trunk" };
  const pulls = [];
  t.mock.method(globalThis, "fetch", async (url, options) => {
    assert.equal(options.redirect, "error");
    assert.equal(options.headers.Authorization, "Bearer " + env.GITHUB_TOKEN);
    const parsed = new URL(url);
    assert.equal(parsed.origin, "https://api.github.com");
    if (parsed.pathname === "/repos/demo/private") return Response.json(api);
    assert.equal(parsed.pathname, "/repos/demo/private/pulls");
    if (options.method === "GET") {
      assert.match(parsed.searchParams.get("head"), /^demo:octogee\/review-[a-f0-9]{24}$/);
      return Response.json(pulls);
    }
    const { head, base, draft } = JSON.parse(options.body);
    assert.equal(base, "trunk");
    assert.equal(draft, true);
    assert.match(head, /^octogee\/review-[a-f0-9]{24}$/);
    const pr = { number: 12, state: "open", head: { ref: head, repo: api }, base: { ref: base } };
    pulls.push(pr);
    return Response.json(pr);
  });
  return { dir, workspace, db, git, api, pulls };
}

test("check-only validates configuration without contacting GitHub", () => {
  assert.equal(validateRepository(env), env.GITHUB_REPO);
  assert.throws(() => validateRepository({ GITHUB_REPO: env.GITHUB_REPO }), /GITHUB_TOKEN/);
  assert.throws(() => validateRepository({ ...env, GITHUB_REPO: "a/b/c" }), /GITHUB_REPO/);
});

test("seed, preserve edits, commit, and publish only a review branch with a draft PR", async t => {
  const { workspace, db, git, pulls } = await fixture(t);
  await mkdir(workspace);
  const first = await checkout(env, workspace);
  assert.equal(first.head, git("rev-parse", "trunk"));
  assert.equal(await readFile(join(workspace, "README"), "utf8"), "seed\n");
  await assert.rejects(readFile(join(workspace, ".git")), { code: "ENOENT" });
  assert.doesNotMatch(await readFile(join(db, "config"), "utf8"), /credential|http|remote|synthetic-fixture/i);
  assert.equal(await inspect(env, workspace), "");
  await writeFile(join(workspace, "README"), "changed\n");
  await writeFile(join(workspace, "new"), "addition\n");
  assert.deepEqual(await checkout({ GITHUB_REPO: env.GITHUB_REPO }, workspace), first);
  assert.match(await inspect(env, workspace), /A\tnew/);
  assert.match(await inspect(env, workspace, "diff"), /\+changed/);
  await assert.rejects(publish(env, workspace), /pending changes/);
  const sha = await commit(env, workspace, "Review this change");
  await assert.rejects(commit(env, workspace, "empty"), /Nothing to commit/);
  assert.equal(git("branch", "--list", first.branch), "");
  const pr = await publish(env, workspace);
  assert.equal(pr.url, "https://github.com/demo/private/pull/12");
  assert.equal(git("rev-parse", first.branch), sha);
  assert.equal(git("rev-parse", "trunk"), first.base);
  assert.deepEqual(await publish(env, workspace), pr);
  assert.equal(pulls.length, 1);
  pulls[0].state = "closed";
  await assert.rejects(publish(env, workspace), /closed/);
});

test("refuses unsafe input, untracked host data and forged worktree metadata", async t => {
  const { dir, workspace, db } = await fixture(t);
  for (const repo of ["", "https://github.com/x/y", "x/..", "a/b.git", "x/y/z", "x/b?c"]) {
    await assert.rejects(checkout({ ...env, GITHUB_REPO: repo }, workspace), /GITHUB_REPO/);
  }
  await symlink(dir, workspace);
  await assert.rejects(checkout(env, workspace), /unsafe/);
  await rename(workspace, join(dir, "symlink"));
  await mkdir(workspace);
  await writeFile(join(workspace, "existing"), "keep this");
  await assert.rejects(checkout(env, workspace), /nonempty/);
  await rename(workspace, join(dir, "existing-data"));
  await checkout(env, workspace);
  await assert.rejects(checkout({ ...env, GITHUB_REPO: "other/repo" }, workspace), /changed/);
  await symlink(db, join(workspace, ".git"));
  await assert.rejects(commit(env, workspace, "test"), /Unexpected .git/);
  await assert.rejects(publish(env, workspace), /Unexpected .git/);
});

test("repository replacement and base drift stop publication before any push", async t => {
  const { workspace, git, api } = await fixture(t);
  const first = await checkout(env, workspace);
  await writeFile(join(workspace, "README"), "changed\n");
  await commit(env, workspace, "test");
  api.id++;
  await assert.rejects(publish(env, workspace), /Upstream changed/);
  api.id--;
  git("commit", "--allow-empty", "-qm", "other upstream work");
  await assert.rejects(publish(env, workspace), /Upstream changed/);
  assert.equal(git("branch", "--list", first.branch), "");
});

test("a diverged review branch is never force-pushed", async t => {
  const { workspace, git } = await fixture(t);
  const first = await checkout(env, workspace);
  await writeFile(join(workspace, "README"), "changed\n");
  await commit(env, workspace, "test");
  git("switch", "-q", "-c", first.branch);
  git("commit", "--allow-empty", "-qm", "someone else's change");
  const other = git("rev-parse", "HEAD");
  git("switch", "-q", "trunk");
  await assert.rejects(publish(env, workspace), /divergence/);
  assert.equal(git("rev-parse", first.branch), other);
});

test("local metadata cannot select GitHub pull request refs", async t => {
  const { workspace, git, db, pulls } = await fixture(t);
  const first = await checkout(env, workspace);
  await writeFile(join(workspace, "README"), "change\n");
  await commit(env, workspace, "test");
  const path = join(db, "octogee.json");
  const saved = JSON.parse(await readFile(path, "utf8"));
  await writeFile(path, JSON.stringify({ ...saved, defaultBranch: "other-base" }));
  await assert.rejects(publish(env, workspace), /Upstream changed/);
  await writeFile(path, JSON.stringify({ ...saved, branch: "octogee/review-" + "f".repeat(24) }));
  await assert.rejects(publish(env, workspace), /review branch changed/);
  await writeFile(path, JSON.stringify({ ...saved, branch: "custom" }));
  await writeFile(join(db, "HEAD"), "ref: refs/heads/custom\n");
  await assert.rejects(publish(env, workspace), /generated review branch/);
  assert.equal(git("branch", "--list", first.branch), "");
  assert.equal(pulls.length, 0);
});
