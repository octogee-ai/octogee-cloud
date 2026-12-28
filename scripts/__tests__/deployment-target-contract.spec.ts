import { spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { resolve } from "node:path";
import { describe, expect, it } from "vitest";
import { GO_BINARY } from "./fixtures/scripts-tree.js";
import { parse } from "yaml";

const repoRoot = resolve(import.meta.dirname, "../..");
const STOCK_REPOSITORIES: Record<string, string> = { mattermost: "mattermost/mattermost-team-edition" };

function source(path: string): string {
  return readFileSync(resolve(repoRoot, path), "utf8");
}

function deploymentSettings(path: string): string {
  type RuntimeImage = { repository?: string; digest?: string };
  const values = parse(source(path)) as {
    mattermost?: { image?: RuntimeImage };
    global?: { computer?: { bridge?: { image?: RuntimeImage } } };
  };
  const images = [
    { name: "mattermost", image: values.mattermost?.image },
    { name: "vm-bridge", image: values.global?.computer?.bridge?.image },
  ];
  for (const { name, image } of images) {
    if (!image?.repository) continue;
    if ([`ghcr.io/octogee-ai/octogee-cloud/${name}`, STOCK_REPOSITORIES[name]].includes(image.repository)) {
      delete image.repository;
      continue;
    }
    const targets = JSON.parse(source("core/src/fixtures/deployment-targets.json")) as {
      targets: Record<string, { artifactRegistry: { location: string; projectId: string; repository: string } }>;
    };
    const registry = targets.targets["test-central"].artifactRegistry;
    expect(image.repository).toBe(`${registry.location}-docker.pkg.dev/${registry.projectId}/${registry.repository}/${name}`);
    expect(image.digest).toMatch(/^sha256:[a-f0-9]{64}$/);
    delete image.repository;
  }
  return JSON.stringify(values);
}

describe("deployment target consumers", () => {
  it("loads setup and verification topology from the shell target contract", () => {
    for (const script of [
      "scripts/setup-secrets.sh",
      "scripts/setup-mattermost.sh",
      "scripts/setup-gitea.sh",
      "scripts/verify-env.sh",
      "scripts/verify-secrets.sh",
      "scripts/provision-namespace.sh",
      "scripts/rotate-secret.sh",
      "scripts/teardown-env.sh",
      "scripts/setup-cloud-sql.sh",
      "scripts/shell-gateway.sh",
      "scripts/shell-gateway-ui.sh",
      "scripts/setup-monitoring.sh",
      "scripts/setup-monitoring-iap.sh",
      "scripts/ops/reconcile-gitea-org.sh",
    ]) {
      const contents = source(script);
      expect(contents, script).toContain("lib/deployment-target.sh");
      expect(contents, script).not.toContain("us-central1");
      expect(contents, script).not.toContain("gke_octogee_");
      expect(contents, script).not.toContain("-docker.pkg.dev/octogee/octogee");
    }
  });

  it("does not shadow a missing gcloud binary when sourcing deployment-target.sh or running monitoring preflights", () => {
    const binDir = mkdtempSync(`${tmpdir()}/octogee-no-gcloud-`);
    try {
      symlinkSync(process.execPath, `${binDir}/node`);
      symlinkSync(GO_BINARY, `${binDir}/go`);
      for (const tool of [
        "bash",
        "basename",
        "cat",
        "date",
        "dirname",
        "env",
        "grep",
        "head",
        "id",
        "mktemp",
        "printf",
        "rm",
        "rmdir",
        "sed",
        "sh",
        "tr",
        "uname",
      ]) {
        const candidate = ["/bin", "/usr/bin"].map((dir) => `${dir}/${tool}`).find((p) => existsSync(p));
        if (candidate) {
          symlinkSync(candidate, `${binDir}/${tool}`);
        }
      }
      for (const tool of ["kubectl", "helm", "openssl", "curl"]) {
        const stub = `${binDir}/${tool}`;
        writeFileSync(stub, "#!/usr/bin/env bash\nexit 0\n");
        chmodSync(stub, 0o755);
      }
      const noGcloudPath = binDir;
      const cleanEnv: NodeJS.ProcessEnv = Object.fromEntries(
        Object.entries(process.env).filter(([key]) => !key.startsWith("BASH_FUNC_")),
      );
      const helperPath = resolve(repoRoot, "scripts/lib/deployment-target.sh");

      const checkWrapper = spawnSync(
        "bash",
        ["-c", `source "${helperPath}" && ! type -P gcloud >/dev/null 2>&1 && ! type -t gcloud >/dev/null 2>&1`],
        { env: { ...cleanEnv, PATH: noGcloudPath }, encoding: "utf8" },
      );
      expect(checkWrapper.status, checkWrapper.stderr).toBe(0);

      for (const script of [
        "scripts/setup-monitoring.sh",
        "scripts/setup-monitoring-iap.sh",
        "scripts/verify-monitoring.sh",
        "scripts/setup-monitoring-secrets.sh",
      ]) {
        const result = spawnSync(
          "bash",
          [resolve(repoRoot, script), "--env=test"],
          {
            env: {
              ...cleanEnv,
              PATH: noGcloudPath,
            },
            encoding: "utf8",
          },
        );
        expect(result.status, `${script} stdout=${result.stdout} stderr=${result.stderr}`).toBe(1);
        expect(result.stderr, script).toContain("gcloud is required");
        expect(result.stderr, script).not.toContain("command not found");
      }

      // Even if a shell function named gcloud is already defined in the caller's environment,
      // the monitoring preflight must reject it via type -P.
      const shadowed = spawnSync(
        "bash",
        ["-c", `gcloud() { return 0; }; export -f gcloud; bash "${resolve(repoRoot, "scripts/setup-monitoring.sh")}" --env=test`],
        { env: { ...cleanEnv, PATH: noGcloudPath }, encoding: "utf8" },
      );
      expect(shadowed.status, shadowed.stderr).toBe(1);
      expect(shadowed.stderr).toContain("gcloud is required");
    } finally {
      rmSync(binDir, { recursive: true, force: true });
    }
  });

  it("keeps generated custom values and dependency inventory target-driven", () => {
    const customValues = source("charts/octogee/values.custom.yaml.tpl");
    const inventory = source("scripts/lib/dependency-inventory.ts");

    expect(customValues).toContain("__TARGET_ID__");
    expect(customValues).toContain("__AR_REPOSITORY__");
    expect(deploymentSettings("charts/octogee/values.custom.yaml.tpl")).not.toContain("us-central1");
    expect(inventory).toContain("@octogee/core/deployment-environment");
    expect(inventory).not.toContain("us-central1-docker.pkg.dev/octogee/octogee/");
  });

  it("keeps shared Helm defaults free of a legacy regional target", () => {
    for (const valuesFile of [
      "charts/octogee/values.yaml",
      "charts/octogee/charts/cloud-sql-proxy/values.yaml",
      "charts/octogee/charts/gateway-edge/values.yaml",
      "charts/octogee/charts/glm-controller/values.yaml",
      "charts/octogee/charts/octogee-api/values.yaml",
      "charts/octogee-gateway/values.yaml",
    ]) {
      const values = deploymentSettings(valuesFile);
      expect(values, valuesFile).not.toContain("us-central1");
      expect(values, valuesFile).not.toContain("-docker.pkg.dev/octogee/octogee");
    }
  });

  it("requires Terraform callers to provide every regional location", () => {
    for (const moduleFile of [
      "terraform/modules/cloud-sql/variables.tf",
      "terraform/modules/networking/variables.tf",
      "terraform/modules/kms/variables.tf",
      "terraform/modules/secrets/main.tf",
    ]) {
      expect(source(moduleFile), moduleFile).not.toContain("us-central1");
    }
    expect(source("terraform/modules/secrets/main.tf")).toContain("location = var.region");
  });
});
