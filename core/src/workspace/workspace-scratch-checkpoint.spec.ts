import { execFileSync } from "node:child_process";
import { promises as fs } from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";

const transport = vi.hoisted(() => ({ remote: "", remoteUrl: "" }));
vi.mock("node:child_process", async (importOriginal) => {
  const actual = await importOriginal<typeof import("node:child_process")>();
  return {
    ...actual,
    spawn: ((command: string, args: string[], options: Parameters<typeof actual.spawn>[2]) => {
      if (command !== "/usr/bin/git" || !transport.remote || !transport.remoteUrl) {
        return actual.spawn(command, args, options);
      }
      const mapped = [
        "-c", `url.${transport.remote}.insteadOf=${transport.remoteUrl}`,
        ...args.map((arg) => arg === "protocol.file.allow=never" ? "protocol.file.allow=always" : arg),
      ];
      return actual.spawn(command, mapped, options);
    }) as typeof actual.spawn,
  };
});
import { commitAndPushWorkspace } from "./workspace-git.js";

function git(cwd: string, args: string[]): string {
  return execFileSync("/usr/bin/git", args, {
    cwd, encoding: "utf8", env: { ...process.env, GIT_CONFIG_GLOBAL: "/dev/null" },
  }).trim();
}

const CHECKOUTS = {
  project: { parts: ["alice", "projects", "orbit"], metadata: ["alice", "projects", "orbit.git"], repo: "orbit", projectSlug: "orbit" },
  workspace: { parts: ["alice"], metadata: ["alice", "workspace.git"], repo: "workspace", projectSlug: null },
} as const;
type CheckoutKind = keyof typeof CHECKOUTS;

let root: string;
let gitfile: string;
afterEach(async () => {
  vi.unstubAllEnvs();
  if (root) {
    await fs.chmod(gitfile, 0o644).catch(() => undefined);
    await fs.rm(root, { recursive: true, force: true });
  }
});

async function checkout(kind: CheckoutKind) {
  const layout = CHECKOUTS[kind];
  root = await fs.mkdtemp(path.join(os.tmpdir(), "scratch-checkpoint-"));
  const remote = path.join(root, "remote.git");
  const repo = path.join(root, "customers", ...layout.parts);
  const metadata = path.join(root, "git-metadata", ...layout.metadata);
  git(root, ["init", "--bare", "--initial-branch=main", remote]);
  await fs.mkdir(path.dirname(repo), { recursive: true });
  git(root, ["clone", remote, repo]);
  await fs.writeFile(path.join(repo, ".gitignore"), "node_modules/\ndist/\n");
  git(repo, ["add", "."]);
  git(repo, ["-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "base"]);
  git(repo, ["push", "-u", "origin", "main"]);
  const giteaOrigin = "http://gitea-http.octogee.svc.cluster.local:3000";
  const giteaUrl = `${giteaOrigin}/alice/${layout.repo}.git`;
  git(repo, ["remote", "set-url", "origin", giteaUrl]);
  await fs.mkdir(path.dirname(metadata), { recursive: true });
  await fs.rename(path.join(repo, ".git"), metadata);
  await fs.rm(path.join(metadata, "info"), { recursive: true, force: true });
  await fs.writeFile(`${metadata}.octogee-trusted-v3`, `octogee-customer-git-v3\ngitea:${layout.repo}\n`);
  gitfile = path.join(repo, ".git");
  await fs.writeFile(gitfile, `gitdir: ${metadata}\n`);
  await fs.chmod(gitfile, 0o444);
  transport.remote = remote;
  transport.remoteUrl = giteaUrl;
  vi.stubEnv("GITEA_URL", giteaOrigin);
  vi.stubEnv("CUSTOMERS_DIR", path.join(root, "customers"));
  return { repo, remote, metadata };
}

describe("OpenClaw workspace scratch", () => {
  it("stops tracking scratch a checkout committed earlier while keeping the files", async () => {
    const { repo, remote } = await checkout("project");
    const scratch = path.join(repo, ".openclaw", "tmp", "build.log");
    await fs.mkdir(path.dirname(scratch), { recursive: true });
    await fs.writeFile(scratch, "old\n");
    git(repo, ["add", "."]);
    git(repo, ["-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "scratch"]);
    await fs.writeFile(scratch, "new\n");

    const saved = await commitAndPushWorkspace(repo, { repository: { kind: "unrecorded-project" },
      message: "autosave", author: { name: "Octogee", email: "autosave@example.com" },
    });

    expect(saved).toMatchObject({ ok: true, result: { committed: true, pushed: true } });
    expect(git(remote, ["ls-tree", "-r", "--name-only", "main"])).toBe(".gitignore");
    expect(await fs.readFile(scratch, "utf8")).toBe("new\n");
  });
});
