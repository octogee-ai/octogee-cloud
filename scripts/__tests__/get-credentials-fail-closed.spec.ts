import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { describe, expect, it } from "vitest";

const repoRoot = path.resolve(import.meta.dirname, "../..");

function resolveTestTarget(): { clusterName: string; clusterProject: string; kubeContext: string } {
  const result = spawnSync(
    process.execPath,
    [path.join(repoRoot, "core/dist/resolve-deployment-target.js"), "--environment=test"],
    { encoding: "utf8" },
  );
  if (result.status !== 0) {
    throw new Error(`resolve-deployment-target failed: ${result.stderr}`);
  }
  const fields = Object.fromEntries(
    result.stdout
      .trim()
      .split("\n")
      .map((line) => {
        const idx = line.indexOf("=");
        return [line.slice(0, idx), line.slice(idx + 1)];
      }),
  );
  return {
    clusterName: fields.cluster_name,
    clusterProject: fields.cluster_project_id,
    kubeContext: fields.kube_context,
  };
}

interface Case {
  script: string;
  args: string[];
}

const CASES: Case[] = [
  { script: "scripts/provision-namespace.sh", args: ["--destroy", "feat-alice", "--yes"] },
  { script: "scripts/setup-gitea.sh", args: ["--env=test", "--yes"] },
  { script: "scripts/ops/reconcile-gitea-org.sh", args: ["--env=test", "--slug=tester90", "--yes"] },
  { script: "scripts/verify-env.sh", args: ["--env=test"] },
  { script: "scripts/rotate-secret.sh", args: ["--env=test", "--yes", "model-key-issuer"] },
];

function runWithCachedContext(
  script: string,
  args: string[],
  mode: "get-credentials-fail" | "use-context-fail",
) {
  const target = resolveTestTarget();
  const temp = mkdtempSync(path.join(tmpdir(), "octogee-cred-fail-"));
  const bin = path.join(temp, "bin");
  const log = path.join(temp, "calls.log");
  const kubeconfig = path.join(temp, "kubeconfig");
  const writeExec = (name: string, body: string) => {
    const file = path.join(bin, name);
    writeFileSync(file, `#!/usr/bin/env bash\nset -euo pipefail\n${body}\n`);
    chmodSync(file, 0o755);
  };

  try {
    mkdirSync(bin, { recursive: true });
    symlinkSync(process.execPath, path.join(bin, "node"));
    writeFileSync(
      kubeconfig,
      [
        "apiVersion: v1",
        "kind: Config",
        `current-context: ${target.kubeContext}`,
        "clusters:",
        `- name: ${target.kubeContext}`,
        "  cluster:",
        "    server: https://127.0.0.1:6443",
        "contexts:",
        `- name: ${target.kubeContext}`,
        "  context:",
        `    cluster: ${target.kubeContext}`,
        "    user: cached-user",
        "users:",
        "- name: cached-user",
        "  user: {}",
        "",
      ].join("\n"),
    );

    writeExec(
      "gcloud",
      [
        'printf "gcloud %s\\n" "$*" >> "$FAKE_CALL_LOG"',
        'if [[ "$1 $2 $3" == "container clusters get-credentials" && "$FAKE_MODE" == "get-credentials-fail" ]]; then',
        '  printf "ERROR: (gcloud.container.clusters.get-credentials) unrecognized arguments: --dns-endpoint\\n" >&2',
        "  exit 2",
        "fi",
      ].join("\n"),
    );
    writeExec(
      "kubectl",
      [
        'printf "kubectl %s\\n" "$*" >> "$FAKE_CALL_LOG"',
        'if [[ "$1 $2" == "config use-context" && "$FAKE_MODE" == "use-context-fail" ]]; then',
        '  printf "error: no context exists with the name: %s\\n" "$3" >&2',
        "  exit 1",
        "fi",
        'if [[ "$1 $2" == "config current-context" ]]; then',
        `  printf "%s\\n" "${target.kubeContext}"`,
        "fi",
      ].join("\n"),
    );
    for (const tool of ["helm", "terraform", "psql", "cloud-sql-proxy"]) {
      writeExec(tool, `printf "${tool} %s\\n" "$*" >> "$FAKE_CALL_LOG"`);
    }

    const result = spawnSync("bash", [path.join(repoRoot, script), ...args], {
      cwd: repoRoot,
      encoding: "utf8",
      env: {
        ...process.env,
        PATH: `${bin}:/usr/bin:/bin`,
        KUBECONFIG: kubeconfig,
        FAKE_CALL_LOG: log,
        FAKE_MODE: mode,
      },
    });
    const calls = existsSync(log)
      ? readFileSync(log, "utf8").trim().split("\n").filter(Boolean)
      : [];
    return { ...result, calls, target };
  } finally {
    rmSync(temp, { recursive: true, force: true });
  }
}

describe("fail-closed cluster credential refresh", () => {
  it.each(CASES)(
    "$script aborts before any kubectl command when get-credentials fails despite a matching cached context",
    ({ script, args }) => {
      const result = runWithCachedContext(script, args, "get-credentials-fail");

      expect(result.status, `stdout=${result.stdout}\nstderr=${result.stderr}`).toBe(1);
      expect(result.stderr).toContain("unrecognized arguments: --dns-endpoint");
      expect(result.stderr).toContain(
        `Could not refresh kubectl credentials for ${result.target.clusterName} in ${result.target.clusterProject}`,
      );
      expect(result.calls).toHaveLength(1);
      expect(result.calls[0]).toContain("gcloud container clusters get-credentials");
      expect(result.calls[0]).toContain("--dns-endpoint");
      expect(result.calls.some((call) => call.startsWith("kubectl"))).toBe(false);
    },
  );

  it.each(CASES)(
    "$script aborts before any cluster probe when kubectl config use-context fails",
    ({ script, args }) => {
      const result = runWithCachedContext(script, args, "use-context-fail");

      expect(result.status, `stdout=${result.stdout}\nstderr=${result.stderr}`).toBe(1);
      expect(result.stderr).toContain("no context exists with the name");
      expect(result.stderr).toContain(
        `Could not switch kubectl context to ${result.target.kubeContext}`,
      );
      expect(result.calls.filter((call) => call.startsWith("kubectl"))).toEqual([
        `kubectl config use-context ${result.target.kubeContext}`,
      ]);
    },
  );

  it("allows rotate-secret.sh non-cluster targets without refreshing GKE credentials", () => {
    const listResult = runWithCachedContext(
      "scripts/rotate-secret.sh",
      ["--env=test", "list"],
      "get-credentials-fail",
    );
    expect(listResult.status, listResult.stderr).toBe(0);
    expect(listResult.stdout).toContain("Rotatable via this script");
    expect(listResult.calls).toEqual([]);

    const webhookResult = runWithCachedContext(
      "scripts/rotate-secret.sh",
      ["--env=test", "--yes", "discord-ops-webhook"],
      "get-credentials-fail",
    );
    expect(webhookResult.status).toBe(1);
    expect(`${webhookResult.stdout}\n${webhookResult.stderr}`).toContain("No value provided");
    expect(webhookResult.calls).toEqual([]);
  });
});
