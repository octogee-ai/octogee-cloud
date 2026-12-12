#!/usr/bin/env node
// The gateway sees only workspace/. Git's database and the operator's credentials stay on the host.
import { execFile } from "node:child_process";
import { randomBytes } from "node:crypto";
import { lstat, mkdir, mkdtemp, readFile, readdir, rename, rm, writeFile } from "node:fs/promises";
import { dirname, join, resolve, sep } from "node:path";
import { promisify } from "node:util";

const exec = promisify(execFile);
const manifest = "octogee.json";
const stat = path => lstat(path).catch(error => {
  if (error.code !== "ENOENT") throw error;
  return undefined;
});

function project(env, workspace) {
  const repository = env.GITHUB_REPO;
  if (typeof repository !== "string" || !/^[a-z\d][a-z\d-]{0,38}\/[a-z\d_.-]{1,100}$/i.test(repository)
      || /-\/|\/\.+$|\.git$/i.test(repository)) {
    throw new Error("Set GITHUB_REPO to owner/repo on github.com.");
  }
  const root = resolve(workspace);
  const db = join(dirname(root), "github.git");
  if (root === db || root === dirname(root)) throw new Error("Invalid workspace path.");
  return { repository, root, db, origin: "https://github.com/" + repository + ".git" };
}

function token(env) {
  if (typeof env.GITHUB_TOKEN !== "string" || !env.GITHUB_TOKEN || /\s/.test(env.GITHUB_TOKEN)) throw new Error("Set GITHUB_TOKEN on the operator host.");
  return env.GITHUB_TOKEN;
}

export function validateRepository(env) {
  const { repository } = project(env, "workspace");
  token(env);
  return repository;
}

async function api(env, repo, suffix = "", body) {
  const response = await fetch("https://api.github.com/repos/" + repo + suffix, {
    method: body ? "POST" : "GET", redirect: "error", signal: AbortSignal.timeout(30_000),
    headers: { Authorization: "Bearer " + token(env), "Content-Type": "application/json" },
    body: body && JSON.stringify(body),
  });
  if (!response.ok) throw new Error("GitHub request failed (HTTP " + response.status + "). Check repository permissions.");
  return response.json();
}

// Never run network Git in the editable tree. Only credentialed fetch/push get an
// ephemeral URL-scoped header. No inherited Git config, credential helpers or hooks.
async function git(p, args, networkEnv) {
  const env = {
    PATH: process.env.PATH, HOME: p.db, GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null",
    GIT_TERMINAL_PROMPT: "0", GIT_ATTR_NOSYSTEM: "1", GIT_ALLOW_PROTOCOL: "https",
  };
  if (p.index) env.GIT_INDEX_FILE = p.index;
  if (networkEnv) {
    const basic = Buffer.from("x-access-token:" + token(networkEnv)).toString("base64");
    Object.assign(env, {
      GIT_CONFIG_COUNT: "1", GIT_CONFIG_KEY_0: "http.https://github.com/.extraHeader",
      GIT_CONFIG_VALUE_0: "Authorization: Basic " + basic,
    });
  }
  const options = ["-c", "core.hooksPath=/dev/null", "-c", "http.followRedirects=false",
    "-c", "credential.helper=", "-c", "fetch.fsckObjects=true", "--git-dir=" + p.db];
  if (!networkEnv && args[0] !== "init") options.push("--work-tree=" + p.root);
  try {
    const result = await exec("git", [...options, ...args], {
      cwd: p.db, env, timeout: 180_000, maxBuffer: 32 * 1024 * 1024,
    });
    return result.stdout;
  } catch (error) {
    // In particular, don't echo remote output or child-process environment.
    if (networkEnv) throw new Error("Git " + args[0] + " failed. Check access and branch divergence.");
    throw new Error("Git " + args[0] + " failed. " + (error.stderr || error.code));
  }
}

async function upstream(p, env) {
  const repo = await api(env, p.repository);
  if (!Number.isSafeInteger(repo.id) || repo.full_name?.toLowerCase() !== p.repository.toLowerCase()
      || typeof repo.default_branch !== "string" || !repo.default_branch) {
    throw new Error("Cannot verify GitHub repository or default branch.");
  }
  await git(p, ["check-ref-format", "refs/heads/" + repo.default_branch]);
  await git(p, ["fetch", "--no-tags", "--no-recurse-submodules", "--", p.origin, "refs/heads/" + repo.default_branch], env);
  const base = (await git(p, ["rev-parse", "--verify", "FETCH_HEAD^{commit}"])).trim();
  return { id: repo.id, defaultBranch: repo.default_branch, base };
}

async function reviewBranch(p) {
  const ref = await git(p, ["symbolic-ref", "HEAD"]);
  const match = /^refs\/heads\/octogee\/review-([a-f0-9]{24})\n$/.exec(ref);
  if (!match) throw new Error("Expected a generated review branch.");
  return "octogee/review-" + match[1];
}

async function current(p) {
  if (!(await stat(p.db))?.isDirectory() || !(await stat(p.root))?.isDirectory()) {
    throw new Error("Missing or unsafe checkout. Preserve existing files and restore the matching host metadata.");
  }
  if (await stat(join(p.root, ".git"))) throw new Error("Unexpected .git in workspace. Refusing to proceed.");
  const saved = JSON.parse(await readFile(join(p.db, manifest), "utf8"));
  if (saved.repository !== p.repository || typeof saved.base !== "string" || !/^[a-f0-9]{40}$/.test(saved.base)
      || saved.branch !== await reviewBranch(p)) {
    throw new Error("Repository or review branch changed. Use a fresh workspace.");
  }
  const head = (await git(p, ["rev-parse", "--verify", "HEAD^{commit}"])).trim();
  await git(p, ["merge-base", "--is-ancestor", saved.base, head]);
  return { ...saved, head };
}

async function rejectGitlinks(p) {
  if (/(^|\0)160000 /.test(await git(p, ["ls-files", "--stage", "-z"]))) {
    throw new Error("Submodules and nested repositories are unsupported.");
  }
}

export async function checkout(env, workspace) {
  const p = project(env, workspace);
  if (await stat(p.db)) return current(p); // Restart preserves clean and dirty checkouts.
  await mkdir(dirname(p.root), { recursive: true, mode: 0o700 });
  const prior = await stat(p.root);
  if (prior && (!prior.isDirectory() || (await readdir(p.root)).length)) {
    throw new Error("Refusing to replace a nonempty or unsafe workspace.");
  }
  const tmp = await mkdtemp(join(dirname(p.root), ".github-seed-"));
  try {
    const seed = { ...p, db: join(tmp, "github.git"), root: join(tmp, "workspace") };
    await mkdir(seed.db);
    await mkdir(seed.root);
    const branch = "octogee/review-" + randomBytes(12).toString("hex");
    await git(seed, ["init", "--bare", "--template=", "--initial-branch=" + branch]);
    const source = await upstream(seed, env);
    await git(seed, ["update-ref", "HEAD", source.base]);
    await git(seed, ["read-tree", "HEAD"]);
    await rejectGitlinks(seed);
    await git(seed, ["checkout-index", "--all", "--prefix=" + seed.root + sep]);
    await writeFile(join(seed.db, manifest), JSON.stringify({ ...source, repository: p.repository, branch }));
    await rename(seed.root, p.root);
    await rename(seed.db, p.db);
    return current(p);
  } finally {
    await rm(tmp, { recursive: true, force: true });
  }
}

// A throwaway index isolates concurrent invocations. Preview records intent-to-add
// so the contents of an untracked file aren't stored before the operator commits.
async function withIndex(p, head, preview, run) {
  const temp = await mkdtemp(join(p.db, "review-"));
  const local = { ...p, index: join(temp, "index") };
  try {
    await git(local, ["read-tree", head]);
    await git(local, ["add", "--all", ...(preview ? ["--intent-to-add"] : []), "--", "."]);
    await rejectGitlinks(local);
    return await run(local);
  } finally {
    await rm(temp, { recursive: true, force: true });
  }
}

export async function inspect(env, workspace, mode = "status") {
  const p = project(env, workspace);
  const { head } = await current(p);
  return withIndex(p, head, true, local =>
    git(local, ["diff", "--no-ext-diff", "--no-textconv",
      ...(mode === "diff" ? [] : ["--name-status"]), head, "--"]));
}

export async function commit(env, workspace, message) {
  if (!message?.trim()) throw new Error("Supply a commit message after the workspace path.");
  const p = project(env, workspace);
  const { head } = await current(p);
  const tree = (await withIndex(p, head, false, local => git(local, ["write-tree"]))).trim();
  if (tree === (await git(p, ["rev-parse", head + "^{tree}"])).trim()) throw new Error("Nothing to commit.");
  const sha = (await git(p, ["-c", "user.name=Octogee reviewer", "-c", "user.email=review@localhost.invalid",
    "commit-tree", tree, "-p", head, "-m", message])).trim();
  await git(p, ["update-ref", "HEAD", sha, head]);
  return sha;
}

export async function publish(env, workspace) {
  const p = project(env, workspace);
  const saved = await current(p);
  const { head, base } = saved;
  if (await inspect(env, workspace)) throw new Error("Commit or remove pending changes before publishing.");
  if (head === base) throw new Error("No commits to publish.");
  // The manifest only guards against drift. Derive outbound refs from Git and GitHub.
  const remote = await upstream(p, env);
  const { defaultBranch } = remote;
  const branch = await reviewBranch(p);
  if (remote.id !== saved.id || defaultBranch !== saved.defaultBranch || remote.base !== base
      || branch !== saved.branch || branch === defaultBranch) {
    throw new Error("Upstream changed. Reconcile in a fresh workspace before publishing.");
  }
  const owner = p.repository.split("/")[0];
  const query = new URLSearchParams({ head: owner + ":" + branch, state: "all" });
  const pulls = await api(env, p.repository, "/pulls?" + query);
  if (!Array.isArray(pulls) || pulls.length > 1 || pulls.some(pr =>
    pr.state !== "open" || pr.base.ref !== defaultBranch || pr.head.ref !== branch || pr.head.repo?.id !== saved.id)) {
    throw new Error("Review branch has a closed or conflicting pull request.");
  }
  await git(p, ["push", "--no-follow-tags", "--no-recurse-submodules", "--", p.origin, head + ":refs/heads/" + branch], env);
  const pr = pulls[0] ?? await api(env, p.repository, "/pulls", {
    title: "Review changes to " + p.repository, head: branch, base: defaultBranch, draft: true,
  });
  if (!Number.isSafeInteger(pr.number)) throw new Error("GitHub did not confirm the pull request.");
  return { branch, commit: head, url: "https://github.com/" + p.repository + "/pull/" + pr.number };
}

async function main([action, workspace, message, ...extra]) {
  if (!workspace || extra.length || (message && action !== "commit")
      || !["checkout", "status", "diff", "commit", "publish"].includes(action)) {
    throw new Error("Usage: github.mjs checkout|status|diff|commit|publish WORKSPACE [MESSAGE]");
  }
  if (action === "status" || action === "diff") {
    process.stdout.write(await inspect(process.env, workspace, action));
    return;
  }
  const run = { checkout, commit, publish }[action];
  console.log(JSON.stringify(await run(process.env, workspace, message)));
}

if (import.meta.main) main(process.argv.slice(2)).catch(error => {
  console.error(error.message);
  process.exitCode = 1;
});
