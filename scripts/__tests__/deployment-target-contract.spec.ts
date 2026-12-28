import { execFileSync, spawnSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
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

  it("passes --dns-endpoint on every cluster get-credentials call across cluster and monitoring scripts", () => {
    for (const script of [
      "scripts/setup-monitoring.sh",
      "scripts/setup-monitoring-iap.sh",
      "scripts/verify-monitoring.sh",
      "scripts/setup-mattermost.sh",
      "scripts/setup-gitea.sh",
      "scripts/ops/reconcile-gitea-org.sh",
      "scripts/provision-namespace.sh",
      "scripts/verify-env.sh",
      "scripts/teardown-env.sh",
    ]) {
      const contents = source(script);
      const invocations = contents.match(/gcloud container clusters get-credentials[\s\S]*?(?:\n(?![ \t]*--)|\s*>|\s*2>|\s*\|\||$)/g) ?? [];
      expect(invocations.length, `${script} get-credentials count`).toBeGreaterThan(0);
      for (const call of invocations) {
        expect(call, `${script}: ${call}`).toContain("--dns-endpoint");
      }
    }

    for (const sourcedScript of [
      "scripts/setup-monitoring-secrets.sh",
      "scripts/setup-secrets.sh",
      "scripts/rotate-secret.sh",
    ]) {
      expect(source(sourcedScript), sourcedScript).toContain("lib/deployment-target.sh");
    }

    const binDir = mkdtempSync(`${tmpdir()}/octogee-dns-endpoint-`);
    try {
      const fakeGcloud = `${binDir}/gcloud`;
      writeFileSync(fakeGcloud, '#!/usr/bin/env bash\nprintf "%s\\n" "$*"\n');
      chmodSync(fakeGcloud, 0o755);
      const helperPath = resolve(repoRoot, "scripts/lib/deployment-target.sh");
      const out = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud container clusters get-credentials octogee-prod --region us-central1 --project octogee`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(out).toBe("container clusters get-credentials octogee-prod --region us-central1 --project octogee --dns-endpoint");

      const alreadySet = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud container clusters get-credentials octogee-prod --region us-central1 --project octogee --dns-endpoint`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(alreadySet).toBe("container clusters get-credentials octogee-prod --region us-central1 --project octogee --dns-endpoint");

      const withSeparateProjectFlag = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud --project octogee container clusters get-credentials octogee-prod --region us-central1`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(withSeparateProjectFlag).toBe("--project octogee container clusters get-credentials octogee-prod --region us-central1 --dns-endpoint");

      const withEqualsAndQuietFlags = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud --project=octogee --quiet --log-http container clusters get-credentials octogee-prod --region us-central1`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(withEqualsAndQuietFlags).toBe("--project=octogee --quiet --log-http container clusters get-credentials octogee-prod --region us-central1 --dns-endpoint");

      const nonGetCredentials = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud --project octogee container clusters list`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(nonGetCredentials).toBe("--project octogee container clusters list");

      const withAccessTokenFile = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud --access-token-file /tmp/token container clusters get-credentials octogee-prod --region us-central1`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(withAccessTokenFile).toBe("--access-token-file /tmp/token container clusters get-credentials octogee-prod --region us-central1 --dns-endpoint");

      const withInterleavedFlags = execFileSync(
        "bash",
        ["-c", `source "${helperPath}" && gcloud container --project octogee clusters --quiet get-credentials octogee-prod --region us-central1`],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      ).trim();
      expect(withInterleavedFlags).toBe("container --project octogee clusters --quiet get-credentials octogee-prod --region us-central1 --dns-endpoint");

      const callerFunctionPreserved = execFileSync(
        "bash",
        [
          "-c",
          [
            'gcloud() { command gcloud --impersonate-service-account=caller@example.iam.gserviceaccount.com "$@"; }',
            `source "${helperPath}"`,
            `source "${helperPath}"`,
            "gcloud container clusters get-credentials octogee-prod --region us-central1",
            "gcloud secrets versions access latest --secret=example",
          ].join(" && "),
        ],
        { env: { ...process.env, PATH: `${binDir}:${process.env.PATH}` }, encoding: "utf8" },
      )
        .trim()
        .split("\n");
      expect(callerFunctionPreserved).toEqual([
        "--impersonate-service-account=caller@example.iam.gserviceaccount.com container clusters get-credentials octogee-prod --region us-central1 --dns-endpoint",
        "--impersonate-service-account=caller@example.iam.gserviceaccount.com secrets versions access latest --secret=example",
      ]);
    } finally {
      rmSync(binDir, { recursive: true, force: true });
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

  it("enforces the Cloud SQL recovery policy declared by the selected target", () => {
    const setup = source("scripts/setup-cloud-sql.sh");
    expect(setup).toContain('DESIRED_PITR="$TARGET_CLOUD_SQL_PITR_ENABLED"');
    expect(setup).toContain("WEST Terraform prerequisites are not converged");
    expect(setup).not.toContain("gcloud sql instances patch");
    expect(setup).not.toContain("gcloud sql databases create");
    expect(setup).not.toContain("gcloud secrets create");
    expect(setup).not.toContain("gcloud secrets add-iam-policy-binding");
    expect(setup).not.toContain('2>/dev/null || echo ""');
    expect(setup).not.toContain('DESIRED_PITR="false"');
  });

  it("forces rebuild credential rotation so a rerun repairs a half-written SQL pair", () => {
    const setup = source("scripts/setup-cloud-sql.sh");

    expect(setup).toContain("--rotate) FORCE_ROTATE=true");
    expect(setup).toContain('if ! $FORCE_ROTATE && $user_exists && $secret_exists; then');
    expect(setup).toContain('rollback_candidate_secret_version "$secret" "$candidate_version"');
  });

  it("scopes internal bootstrap credentials to the exact target", () => {
    const setupSecrets = source("scripts/setup-secrets.sh");
    const setupGitea = source("scripts/setup-gitea.sh");

    expect(setupSecrets).toContain('INTERNAL_SECRET_SUFFIX="$TARGET_SECRET_NAME_SUFFIX"');
    expect(setupSecrets).toContain('GITEA_API_TOKEN_SM_KEY="gitea-api-token-${INTERNAL_SECRET_SUFFIX}"');
    expect(setupSecrets).toContain('GITEA_ADMIN_PASSWORD_SM_KEY="gitea-admin-password-${INTERNAL_SECRET_SUFFIX}"');
    expect(setupSecrets).not.toContain('gitea-api-token-${ENV}');
    expect(setupGitea).toContain('GITEA_API_TOKEN_SM_KEY="gitea-api-token-${TARGET_SECRET_NAME_SUFFIX}"');
    expect(setupGitea).toContain('GITEA_ADMIN_PASSWORD_SM_KEY="gitea-admin-password-${TARGET_SECRET_NAME_SUFFIX}"');
    expect(setupGitea).not.toContain('gitea-api-token-${ENV}');
  });

  it("preserves exact targets through the canonical bootstrap handoff", () => {
    for (const script of [
      "scripts/setup-secrets.sh",
      "scripts/setup-mattermost.sh",
      "scripts/setup-gitea.sh",
    ]) {
      expect(source(script), script).toContain('TARGET_ARG=" --deployment-target=$TARGET_ID"');
    }

    const teardown = source("scripts/teardown-env.sh");
    expect(teardown).toContain("--deployment-target=*)");
    expect(teardown).toContain('octogee_load_deployment_target "--target=$DEPLOYMENT_TARGET"');
    expect(teardown).toContain('./scripts/setup-cloud-sql.sh --target=$TARGET_ID');
    expect(teardown).toContain('TARGET_ARG=" --deployment-target=$TARGET_ID"');
  });

  it("lets custom namespace provisioning select and retain its exact test target", () => {
    const provision = source("scripts/provision-namespace.sh");

    expect(provision).toContain("--deployment-target=*)");
    expect(provision).toContain('octogee_load_deployment_target "--target=$DEPLOYMENT_TARGET"');
    expect(provision).toContain("does not belong to environment 'test'");
    expect(provision.match(/--env=custom --namespace="\$NAMESPACE" --yes --deployment-target="\$TARGET_ID"/g)).toHaveLength(4);

    for (const script of [
      "scripts/setup-secrets.sh",
      "scripts/setup-mattermost.sh",
      "scripts/setup-gitea.sh",
    ]) {
      const contents = source(script);
      expect(contents, script).not.toContain('"--deployment-target cannot be used with --env=custom"');
      expect(contents, script).toContain('[[ "$TARGET_ENVIRONMENT" != "$TARGET_ENV" ]]');
      expect(contents, script).toContain('if [[ "$ENV" != "custom" ]]; then');
    }
  });

  it("selects candidate data and cluster targets in canonical finalizers", () => {
    for (const script of ["scripts/verify-env.sh"]) {
      const contents = source(script);
      expect(contents, script).toContain("--deployment-target=*)");
      expect(contents, script).toContain(
        'octogee_load_deployment_target "--target=$DEPLOYMENT_TARGET"',
      );
      expect(contents, script).toContain("does not belong to environment");
    }
  });

  it("keeps regional bootstrap state isolated after target activation", () => {
    for (const script of [
      "scripts/setup-secrets.sh",
      "scripts/setup-mattermost.sh",
      "scripts/setup-gitea.sh",
      "scripts/teardown-env.sh",
    ]) {
      const contents = source(script);
      expect(contents, script).toContain(
        "prod-central|test-central) ;;",
      );
      expect(contents, script).toContain(
        '*) ENV_FILE="$REPO_DIR/.env.$TARGET_ID" ;;',
      );
      expect(contents, script).not.toContain(
        '[[ "$TARGET_LIFECYCLE" == "candidate" ]] && ENV_FILE=',
      );
    }
  });

  it("preserves the candidate target in verification repairs", () => {
    const verify = source("scripts/verify-env.sh");
    expect(verify).toContain("--env=$ENV$TARGET_ARG");
  });

  it("runs fleet-control keypair verification for central and west targets", () => {
    const verify = source("scripts/verify-env.sh");

    expect(verify).toContain('if [[ "$ENV" == "custom" ]]');
    expect(verify).not.toContain('if [[ "$NAMESPACE" != "octogee"');
    expect(verify).not.toContain("Unknown namespace '$NAMESPACE' — skipping fleet-control secret checks");
  });

  it("prints a full-rebuild recipe that resolves one immutable manifest for every platform and gateway image", () => {
    const teardown = source("scripts/teardown-env.sh");

    expect(teardown).toContain(
      "PLATFORM_SOURCE_SHA=<full 40-character source SHA from the tested Central release manifest>",
    );
    expect(teardown).toContain(
      "scripts/distribution/render-release-helm-values.sh",
    );
    expect(teardown).toContain(
      "\\\"\\$PLATFORM_SOURCE_SHA\\\" > \\\"\\$RELEASE_VALUES_FILE\\\" || exit 1",
    );
    expect(teardown).toContain(
      "-f \\\"\\$RELEASE_VALUES_FILE\\\"",
    );
    expect(teardown).not.toContain("BOOTSTRAP_GATEWAY_TAG=");
    expect(teardown).not.toContain(
      "The fleet controller auto-installs octogee-gw-default after step 2",
    );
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

  it("prints upgrade commands that stop before Helm when the target values cannot be rendered", () => {
    const recipes = ["setup-mattermost", "setup-secrets", "teardown-env", "verify-env"].flatMap((name) => {
      const lines = source(`scripts/${name}.sh`).split("\n");
      return lines.flatMap((line, helm) => {
        if (!line.includes("echo") || !/helm upgrade .*octogee .*UMBRELLA_CHART/u.test(line)) return [];
        const start = lines.findLastIndex((text, index) => index <= helm && text.includes("UMBRELLA_CHART_DIR="));
        const end = lines.findIndex((text, index) => index >= helm && text.includes("--kube-context"));
        return [{ name, echoes: lines.slice(start, end + 1).join("\n") }];
      });
    });
    expect(recipes.map(({ name }) => name)).toEqual(["setup-mattermost", "setup-secrets", "teardown-env", "teardown-env", "verify-env"]);

    for (const { name, echoes } of recipes) {
      const printed = spawnSync("bash", ["-c", echoes], {
        encoding: "utf8",
        env: { ...process.env, ENV: "test", TARGET_ID: "test-central", VALUES_FILE: "values.yaml", HELM_VALUES_FILE: "values.yaml", K8S_NAMESPACE: "octogee", NAMESPACE: "octogee", K8S_CONTEXT: "fixture", YELLOW: "", NC: "" },
      });
      const recipe = printed.stdout.replace(/^\s*FIX: /u, "");
      for (const rendered of [false, true]) {
        const directory = mkdtempSync(resolve(tmpdir(), "octogee-upgrade-recipe-"));
        const executable = (file: string, body: string) => {
          mkdirSync(resolve(directory, file, ".."), { recursive: true });
          writeFileSync(resolve(directory, file), `#!/usr/bin/env bash\n${body}\n`, { mode: 0o755 });
        };
        executable("scripts/distribution/deployment-target.sh", rendered ? "echo 'rendered: values'" : "exit 126");
        executable("scripts/distribution/render-release-helm-values.sh", "true");
        executable("scripts/package-umbrella-chart.sh", "echo chart.tgz");
        executable("bin/helm", 'while [ $# -gt 0 ]; do [ "$1" != -f ] || cat "$2" 2>/dev/null; shift; done; echo upgraded');
        const run = spawnSync("bash", ["-c", recipe], { cwd: directory, encoding: "utf8", env: { ...process.env, PATH: `${directory}/bin:${process.env.PATH}` } });
        expect(run.stdout, `${name}: ${run.stderr}`).toBe(rendered ? "rendered: values\nupgraded\n" : "");
        expect(run.status === 0, name).toBe(rendered);
        rmSync(directory, { recursive: true });
      }
    }
  });
});
