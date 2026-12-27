import {
  chmodSync,
  copyFileSync,
  mkdirSync,
  mkdtempSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { spawnSync } from "node:child_process";
import { join, resolve } from "node:path";
import { tmpdir } from "node:os";
import { afterEach, describe, expect, it } from "vitest";

const repoRoot = resolve(import.meta.dirname, "../..");
const temporaryDirectories: string[] = [];

function executable(path: string, contents: string): void {
  writeFileSync(path, contents);
  chmodSync(path, 0o755);
}

interface HarnessOptions {
  productFilters?: string[];
  operatorConfig?: string;
}

function operatorConfig(path: string, matchOneOf: string[], resourceVersion = "1"): string {
  writeFileSync(path, JSON.stringify({ metadata: { resourceVersion }, collection: { filter: { matchOneOf } } }));
  return path;
}

function createHarness({ productFilters = ["{job=\"hosted-controller\"}", "{job=\"platform\"}"], operatorConfig: config }: HarnessOptions = {}): {
  root: string;
  script: string;
  iapScript: string;
  log: string;
  operatorConfig: string;
} {
  const root = mkdtempSync(join(tmpdir(), "octogee-monitoring-"));
  temporaryDirectories.push(root);
  const scripts = join(root, "scripts");
  const bin = join(root, "bin");
  const log = join(root, "calls.log");
  mkdirSync(join(scripts, "lib"), { recursive: true });
  const monitoring = join(root, "charts", "monitoring");
  const dashboards = join(monitoring, "dashboards");
  mkdirSync(dashboards, { recursive: true });
  writeFileSync(join(monitoring, "Chart.yaml"), "name: monitoring\n");
  writeFileSync(join(dashboards, "smoke.json"), "{}\n");
  writeFileSync(join(monitoring, "gmp-collection-filter.json"), JSON.stringify({
    collection: { filter: { matchOneOf: ["{job=\"platform\"}"] } },
  }));
  const filters = join(monitoring, "gmp-collection-filters");
  mkdirSync(filters);
  writeFileSync(join(filters, "hosted.json"), JSON.stringify(productFilters));
  copyFileSync(
    join(repoRoot, "scripts/lib/monitoring-collection-filter.mjs"),
    join(scripts, "lib/monitoring-collection-filter.mjs"),
  );
  mkdirSync(bin);
  copyFileSync(
    join(repoRoot, "scripts/setup-monitoring.sh"),
    join(scripts, "setup-monitoring.sh"),
  );
  copyFileSync(
    join(repoRoot, "scripts/setup-monitoring-iap.sh"),
    join(scripts, "setup-monitoring-iap.sh"),
  );
  executable(
    join(scripts, "lib/deployment-target.sh"),
    `octogee_load_deployment_target() {
  TARGET_LIFECYCLE=active
  TARGET_ID=test-west
  TARGET_CLUSTER_NAME=octogee-gateway
  TARGET_REGION=us-west1
  TARGET_CLUSTER_PROJECT=octogee
  TARGET_KUBE_CONTEXT=gke_us-west1_octogee
  TARGET_NAMESPACE=octogee-west
}
octogee_deployment_target_field() {
  case "$1 $2" in
    "--environment=prod namespace") printf '%s\\n' prod-ns ;;
    "--environment=test namespace") printf '%s\\n' test-ns ;;
    *) return 1 ;;
  esac
}
`,
  );
  copyFileSync(
    join(repoRoot, "scripts/lib/control-plane-config.mjs"),
    join(scripts, "lib/control-plane-config.mjs"),
  );
  const controlPlane = join(root, "terraform/environments/control-plane");
  mkdirSync(controlPlane, { recursive: true });
  writeFileSync(
    join(controlPlane, "variables.tf"),
    `variable "project_id" {
  default = "acme-central"
}

variable "monitoring_iap_domain" {
  default = "grafana.example.test"
}
`,
  );
  executable(
    join(scripts, "setup-monitoring-secrets.sh"),
    `#!/usr/bin/env bash
printf 'secrets:%s\n' "$*" >>"$OCTOGEE_MONITORING_TEST_LOG"
`,
  );
  executable(
    join(scripts, "verify-monitoring.sh"),
    `#!/usr/bin/env bash
printf 'verify:%s\n' "$*" >>"$OCTOGEE_MONITORING_TEST_LOG"
`,
  );
  executable(
    join(bin, "gcloud"),
    `#!/usr/bin/env bash
if [[ "$*" == *"container clusters get-credentials"* ]]; then
  printf 'gcloud:%s\n' "$*" >>"$OCTOGEE_MONITORING_TEST_LOG"
elif [[ "$*" == *"compute addresses describe"* ]]; then
  printf 'static-ip:%s\n' "$*" >>"$OCTOGEE_MONITORING_TEST_LOG"
fi
exit 0
`,
  );
  executable(
    join(bin, "kubectl"),
    `#!/usr/bin/env node
const { appendFileSync, readFileSync, writeFileSync } = require("node:fs");
const args = process.argv.slice(2);
const joined = args.join(" ");
const state = process.env.OCTOGEE_OPERATOR_CONFIG;
if (joined === "config current-context") process.stdout.write("gke_us-west1_octogee\\n");
else if (joined.startsWith("get operatorconfig config ")) process.stdout.write(readFileSync(state, "utf8"));
else if (joined.startsWith("patch operatorconfig config ")) {
  const patch = JSON.parse(args.at(-1));
  appendFileSync(process.env.OCTOGEE_MONITORING_TEST_LOG, "filter:" + args.at(-1) + "\\n");
  const live = JSON.parse(readFileSync(state, "utf8"));
  if (patch.metadata.resourceVersion !== live.metadata.resourceVersion) {
    process.stderr.write("Operation cannot be fulfilled: the object has been modified\\n");
    process.exit(1);
  }
  live.collection.filter.matchOneOf = patch.collection.filter.matchOneOf;
  live.metadata.resourceVersion = String(Number(live.metadata.resourceVersion) + 1);
  writeFileSync(state, JSON.stringify(live));
}
`,
  );
  executable(
    join(bin, "helm"),
    `#!/usr/bin/env bash
printf 'helm:%s\n' "$*" >>"$OCTOGEE_MONITORING_TEST_LOG"
`,
  );
  return {
    root,
    operatorConfig: config ?? operatorConfig(join(root, "operatorconfig.json"), []),
    script: join(scripts, "setup-monitoring.sh"),
    iapScript: join(scripts, "setup-monitoring-iap.sh"),
    log,
  };
}

function runHarness(
  args: string[] = [],
  entrypoint: "setup" | "iap" = "setup",
  options: HarnessOptions = {},
): { status: number | null; calls: string[]; stderr: string } {
  const harness = createHarness(options);
  const result = spawnSync(
    "bash",
    [
      entrypoint === "iap" ? harness.iapScript : harness.script,
      "--target=test-west",
      ...args,
    ],
    {
      env: {
        ...process.env,
        OCTOGEE_MONITORING_TEST_LOG: harness.log,
        OCTOGEE_OPERATOR_CONFIG: harness.operatorConfig,
        PATH: `${join(harness.root, "bin")}:${process.env.PATH ?? "/usr/bin:/bin"}`,
      },
      encoding: "utf8",
    },
  );
  let calls: string[] = [];
  try {
    calls = readFileSync(harness.log, "utf8").trim().split("\n");
  } catch {
    calls = [];
  }
  return { status: result.status, calls, stderr: result.stderr };
}

afterEach(() => {
  while (temporaryDirectories.length > 0) {
    rmSync(temporaryDirectories.pop()!, { recursive: true, force: true });
  }
});

describe("monitoring setup", () => {
  it("applies product collection filters alongside the base filters", () => {
    const result = runHarness();
    expect(result.status, result.stderr).toBe(0);
    const applied = result.calls.find(call => call.startsWith("filter:"));
    expect(JSON.parse(applied!.slice("filter:".length))).toEqual({
      metadata: { resourceVersion: "1" },
      collection: { filter: { matchOneOf: ["{job=\"platform\"}", "{job=\"hosted-controller\"}"] } },
    });
  });

  it("keeps another target's collection selectors when two targets reconcile one cluster", () => {
    const cluster = operatorConfig(join(mkdtempSync(join(tmpdir(), "octogee-cluster-")), "operatorconfig.json"), []);
    temporaryDirectories.push(resolve(cluster, ".."));
    const prod = { productFilters: ["{job=\"prod-only\"}"], operatorConfig: cluster };
    const test = { productFilters: ["{job=\"test-only\"}"], operatorConfig: cluster };

    for (const target of [prod, test, prod]) {
      const result = runHarness([], "setup", target);
      expect(result.status, result.stderr).toBe(0);
    }

    expect(JSON.parse(readFileSync(cluster, "utf8"))).toEqual({
      metadata: { resourceVersion: "4" },
      collection: { filter: { matchOneOf: ["{job=\"platform\"}", "{job=\"prod-only\"}", "{job=\"test-only\"}"] } },
    });
  });

  it("fails instead of overwriting a collection filter another writer changed since it was read", () => {
    const harness = createHarness();
    const kubectl = join(harness.root, "bin", "kubectl");
    const stub = readFileSync(kubectl, "utf8").replace(
      'process.stdout.write(readFileSync(state, "utf8"));',
      '{ process.stdout.write(readFileSync(state, "utf8")); operatorConfigBump(); }',
    ) + `function operatorConfigBump() {
  const live = JSON.parse(readFileSync(state, "utf8"));
  live.collection.filter.matchOneOf.push("{job=\\"racing\\"}");
  live.metadata.resourceVersion = "2";
  writeFileSync(state, JSON.stringify(live));
}
`;
    executable(kubectl, stub);
    const result = spawnSync("bash", [harness.script, "--target=test-west"], {
      env: { ...process.env, OCTOGEE_MONITORING_TEST_LOG: harness.log, OCTOGEE_OPERATOR_CONFIG: harness.operatorConfig,
        PATH: `${join(harness.root, "bin")}:${process.env.PATH ?? "/usr/bin:/bin"}` },
      encoding: "utf8",
    });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("the object has been modified");
    expect(JSON.parse(readFileSync(harness.operatorConfig, "utf8")).collection.filter.matchOneOf).toEqual(["{job=\"racing\"}"]);
    expect(readFileSync(harness.log, "utf8")).not.toContain("verify:");
  });

  it("runs secrets then Helm with no compute-class preflight", () => {
    const result = runHarness();

    expect(result.status).toBe(0);
    expect(result.calls[0]).toContain("gcloud:container clusters get-credentials");
    expect(result.calls[0]).toContain("--dns-endpoint");
    expect(result.calls[1]).toBe("secrets:--target=test-west");
    expect(result.calls[2]).toContain("helm:upgrade --install grafana");
    expect(result.calls.every((call) => !call.startsWith("computeclass:"))).toBe(true);
    expect(result.calls.at(-1)).toBe("verify:--target=test-west");
  });

  it("opens gateway-edge scraping in the selected target's namespace", () => {
    const result = runHarness();
    const helmCall = result.calls.find((call) => call.startsWith("helm:"));

    expect(helmCall).toContain("--set monitoredNamespaces={octogee-west}");
  });

  it("selects every environment's namespace in alert rules and dashboards", () => {
    const helmCall = runHarness().calls.find((call) => call.startsWith("helm:upgrade")) ?? "";

    expect(helmCall).toContain("--set environmentNamespaces={prod-ns,test-ns}");
  });

  it("binds Grafana to the monitoring service account in the control-plane project", () => {
    const helmCall = runHarness().calls.find((call) => call.startsWith("helm:upgrade")) ?? "";

    expect(helmCall).toContain(
      "--set-string grafana.serviceAccount.annotations.iam\\.gke\\.io/gcp-service-account=monitoring-grafana@acme-central.iam.gserviceaccount.com",
    );
    expect(helmCall).not.toContain("iap.domain");
  });

  it("rolls back a failed upgrade with the Helm 4 flag", () => {
    const helmCall = runHarness().calls.find((call) => call.startsWith("helm:upgrade")) ?? "";

    expect(helmCall).toContain("--rollback-on-failure");
    expect(helmCall).not.toContain("--atomic");
  });

  it("installs the chart and control-plane settings a product names outside the platform tree", () => {
    const harness = createHarness();
    rmSync(join(harness.root, "terraform"), { recursive: true });
    const product = mkdtempSync(join(tmpdir(), "octogee-monitoring-product-"));
    temporaryDirectories.push(product);
    const chart = join(product, "monitoring");
    mkdirSync(join(chart, "dashboards"), { recursive: true });
    mkdirSync(join(chart, "gmp-collection-filters"));
    writeFileSync(join(chart, "Chart.yaml"), "name: monitoring\n");
    writeFileSync(join(chart, "dashboards/product.json"), "{}\n");
    writeFileSync(join(chart, "gmp-collection-filter.json"), JSON.stringify({
      collection: { filter: { matchOneOf: ["{job=\"platform\"}"] } },
    }));
    writeFileSync(join(chart, "gmp-collection-filters/product.json"), JSON.stringify(["{job=\"product\"}"]));
    const variables = join(product, "variables.tf");
    writeFileSync(variables, `variable "project_id" {\n  default = "product-central"\n}\n`);

    const result = spawnSync("bash", [harness.script, "--target=test-west"], {
      env: {
        ...process.env,
        OCTOGEE_MONITORING_CHART: chart,
        OCTOGEE_CONTROL_PLANE_VARIABLES: variables,
        OCTOGEE_MONITORING_TEST_LOG: harness.log,
        OCTOGEE_OPERATOR_CONFIG: harness.operatorConfig,
        PATH: `${join(harness.root, "bin")}:${process.env.PATH ?? "/usr/bin:/bin"}`,
      },
      encoding: "utf8",
    });
    const calls = readFileSync(harness.log, "utf8").trim().split("\n");
    const helmCall = calls.find((call) => call.startsWith("helm:upgrade")) ?? "";
    const applied = calls.find((call) => call.startsWith("filter:")) ?? "filter:{}";

    expect(result.status, result.stderr).toBe(0);
    expect(helmCall).toContain(`helm:upgrade --install grafana ${chart} `);
    expect(helmCall).toContain("monitoring-grafana@product-central.iam.gserviceaccount.com");
    expect(JSON.parse(applied.slice("filter:".length)).collection.filter.matchOneOf)
      .toEqual(["{job=\"platform\"}", "{job=\"product\"}"]);
  });

  it("refuses a named monitoring chart that is not a chart before touching secrets or Helm", () => {
    const harness = createHarness();
    const missing = join(harness.root, "absent-chart");
    const result = spawnSync("bash", [harness.script, "--target=test-west"], {
      env: {
        ...process.env,
        OCTOGEE_MONITORING_CHART: missing,
        OCTOGEE_MONITORING_TEST_LOG: harness.log,
        OCTOGEE_OPERATOR_CONFIG: harness.operatorConfig,
        PATH: `${join(harness.root, "bin")}:${process.env.PATH ?? "/usr/bin:/bin"}`,
      },
      encoding: "utf8",
    });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`No monitoring chart at ${missing} (set OCTOGEE_MONITORING_CHART`);
    const postCredCalls = readFileSync(harness.log, { encoding: "utf8", flag: "a+" })
      .trim()
      .split("\n")
      .filter((line) => line.length > 0 && !line.startsWith("gcloud:"));
    expect(postCredCalls).toEqual([]);
  });

  it("passes no compute class to the monitoring Helm release", () => {
    const result = runHarness();
    const helmCall = result.calls.find((call) => call.startsWith("helm:upgrade")) ?? "";

    expect(helmCall).not.toContain("platformComputeClass");
    expect(helmCall).not.toContain("compute-class");
  });

  it("keeps uninstall available", () => {
    const result = runHarness(["--uninstall"]);

    expect(result.status).toBe(0);
    expect(result.calls[0]).toContain("gcloud:container clusters get-credentials");
    expect(result.calls[0]).toContain("--dns-endpoint");
    expect(result.calls[1]).toBe(
      "helm:uninstall grafana --namespace monitoring --kube-context gke_us-west1_octogee --ignore-not-found",
    );
    expect(result.calls).toHaveLength(2);
  });

  it("runs the IAP path through secrets, static IP, then Helm", () => {
    const result = runHarness([], "iap");

    expect(result.status).toBe(0);
    expect(result.calls[0]).toContain("gcloud:container clusters get-credentials");
    expect(result.calls[0]).toContain("--dns-endpoint");
    expect(result.calls[1]).toBe("secrets:--target=test-west --iap");
    expect(result.calls[2]).toContain("static-ip:compute addresses describe grafana-ip");
    expect(result.calls.findIndex((call) => call.startsWith("helm:"))).toBeGreaterThan(2);
    expect(result.calls.every((call) => !call.startsWith("computeclass:"))).toBe(true);
    const helmCall = result.calls.find((call) => call.startsWith("helm:upgrade")) ?? "";
    expect(helmCall).toContain("--set iap.enabled=true --set iap.domain=grafana.example.test --set iap.ingress.sslPolicy=octogee-edge-tls");
  });
});
