import { spawnSync } from "node:child_process";
import { chmodSync, copyFileSync, mkdirSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { afterEach, describe, expect, it } from "vitest";

const repoRoot = resolve(import.meta.dirname, "../..");
const roots: string[] = [];

function executable(path: string, contents: string): void {
  writeFileSync(path, contents);
  chmodSync(path, 0o755);
}

interface Rule {
  alert: string;
  expr: string;
  for?: string;
}

interface Provisioning {
  readonly deployed: boolean;
  readonly podApp?: string;
  readonly monitorApp?: string;
  readonly up?: readonly string[];
}

const BASE_RULES: Rule[] = [
  { alert: "GatewayDown", expr: 'up{namespace=~"__ENVIRONMENT_NAMESPACES__"} < 1', for: "5m" },
  { alert: "GitKeyHeldElsewhere", expr: 'keys{namespace=~"__ENVIRONMENT_NAMESPACES__"} > 0', for: "1h" },
];
const EXTRA_RULES: Rule[] = [{ alert: "ExtraDown", expr: "absent(up)" }];

function rules(name: string, alerts: Rule[]): string {
  const body = alerts.map((rule) => [
    `        - alert: ${rule.alert}`,
    `          expr: '${rule.expr}'`,
    ...(rule.for === undefined ? [] : [`          for: ${rule.for}`]),
  ].join("\n")).join("\n");
  return `apiVersion: monitoring.googleapis.com/v1\nkind: ClusterRules\nmetadata:\n  name: ${name}\nspec:\n  groups:\n    - name: ${name}\n      rules:\n${body}\n`;
}

function deployed(name: string, alerts: Rule[]) {
  return {
    apiVersion: "monitoring.googleapis.com/v1",
    kind: "ClusterRules",
    metadata: { name },
    spec: {
      groups: [{
        name,
        rules: alerts.map((rule) => ({ ...rule, expr: rule.expr.replaceAll("__ENVIRONMENT_NAMESPACES__", "octogee-ns|octogee-ns") })),
      }],
    },
  };
}

const MATCHING = [deployed("base-alerts", BASE_RULES), deployed("extra-alerts", EXTRA_RULES), deployed("someone-elses", [])];

function verifyMonitoring(unowned = "", provisioning: Provisioning = { deployed: false }, missing = "", rulesOnCluster: object[] = MATCHING, namedChart = false, controlPlaneVariables = "") {
  const root = mkdtempSync(join(tmpdir(), "octogee-verify-monitoring-"));
  roots.push(root);
  const scripts = join(root, "scripts");
  const bin = join(root, "bin");
  const monitoring = namedChart ? join(root, "product", "monitoring") : join(root, "charts", "monitoring");
  mkdirSync(join(scripts, "lib"), { recursive: true });
  mkdirSync(join(monitoring, "dashboards"), { recursive: true });
  mkdirSync(join(monitoring, "files"));
  mkdirSync(join(monitoring, "extra"));
  mkdirSync(bin);
  copyFileSync(join(repoRoot, "scripts/verify-monitoring.sh"), join(scripts, "verify-monitoring.sh"));
  copyFileSync(join(repoRoot, "scripts/lib/monitoring-collection-filter.mjs"), join(scripts, "lib/monitoring-collection-filter.mjs"));
  copyFileSync(join(repoRoot, "scripts/lib/monitoring-rules.mjs"), join(scripts, "lib/monitoring-rules.mjs"));
  copyFileSync(join(repoRoot, "scripts/lib/control-plane-config.mjs"), join(scripts, "lib/control-plane-config.mjs"));
  symlinkSync(join(repoRoot, "scripts/node_modules"), join(scripts, "node_modules"));
  writeFileSync(join(monitoring, "dashboards", "smoke.json"), "{}\n");
  writeFileSync(join(monitoring, "files", "gmp-rules.yaml"), rules("base-alerts", BASE_RULES));
  writeFileSync(join(monitoring, "extra", "gmp-rules.yaml"), rules("extra-alerts", EXTRA_RULES));
  writeFileSync(join(monitoring, "gmp-collection-filter.json"), '{"collection":{"filter":{"matchOneOf":["up"]}}}\n');
  writeFileSync(join(scripts, "lib/deployment-target.sh"), `octogee_load_deployment_target() {
  TARGET_LIFECYCLE=active TARGET_ID=test-west TARGET_CLUSTER_NAME=gw TARGET_REGION=r
  TARGET_CLUSTER_PROJECT=p TARGET_KUBE_CONTEXT=ctx TARGET_NAMESPACE=octogee-ns
}
octogee_deployment_target_field() { printf 'octogee-ns'; }
`);
  writeFileSync(join(scripts, "lib/iap-endpoint-health.sh"), `iap_backend_from_ingress_annotation() { printf 'grafana-backend'; }
is_iap_enabled_backend_json() { :; }
iap_policy_grants_principal() { printf 'principal %s\\n' "$2" >>"$KUBECTL_LOG"; }
is_iap_protected_admin_host() { :; }
is_expected_iap_redirect() { :; }
`);
  writeFileSync(join(scripts, "lib/grafana-health.sh"), "octogee_verify_grafana_health() { :; }\n");
  for (const command of ["gcloud", "helm", "curl"]) executable(join(bin, command), "#!/usr/bin/env bash\nexit 0\n");
  executable(join(bin, "kubectl"), `#!/usr/bin/env node
const { appendFileSync, readFileSync } = require("node:fs");
const args = process.argv.slice(2);
appendFileSync(process.env.KUBECTL_LOG, args.join(" ") + "\\n");
if (args[0] === "config") { if (args[1] === "current-context") process.stdout.write("ctx"); process.exit(0); }
if (args[0] !== "get") process.exit(0);
const provisioning = JSON.parse(process.env.PROVISIONING);
if (args[1].startsWith("--raw=")) {
  const up = provisioning.up ?? [];
  process.stdout.write(JSON.stringify({ status: "success", data: { result: up.map((value, index) => ({ metric: { pod: "provisioning-service-" + index }, value: [0, value] })) } }));
  process.exit(0);
}
if (args[1] === "deployment" && args[2] === "provisioning-service") {
  if (args.includes("--ignore-not-found")) { if (provisioning.deployed) process.stdout.write("deployment.apps/provisioning-service"); process.exit(0); }
  process.stdout.write(provisioning.podApp ?? "provisioning-service");
  process.exit(0);
}
if (args[1] === "clusterpodmonitoring" && args[2] === "provisioning-service" && args.some((arg) => arg.includes("matchLabels"))) {
  process.stdout.write(provisioning.monitorApp ?? "provisioning-service");
  process.exit(0);
}
if (process.env.MISSING === args[2]) { process.stderr.write("NotFound\\n"); process.exit(1); }
if (args[1] === "configmap" && args[2].startsWith("--")) { process.stdout.write("grafana-dash-smoke\\n"); process.exit(0); }
if (args[1] === "clusterrules" && args.includes("json")) { process.stdout.write(process.env.RULES_ON_CLUSTER); process.exit(0); }
if (args[1] === "operatorconfig") { process.stdout.write(readFileSync(process.env.FILTER, "utf8")); process.exit(0); }
if (process.env.UNOWNED === args[2]) process.exit(0);
const query = args.find((arg) => arg.startsWith("jsonpath="));
if (query.includes("managed-certificates")) { process.stdout.write("grafana-cert"); process.exit(0); }
process.stdout.write(query.includes("release-namespace") ? "monitoring" : query.includes("release-name") ? "grafana" : "Helm");
`);
  const log = join(root, "kubectl.log");
  writeFileSync(log, "");
  const result = spawnSync("bash", [join(scripts, "verify-monitoring.sh"), "--env=test", ...(controlPlaneVariables ? ["--iap"] : [])], {
    encoding: "utf8",
    env: {
      ...process.env,
      PATH: `${bin}:${process.env.PATH}`,
      KUBECTL_LOG: log,
      ...(namedChart ? { OCTOGEE_MONITORING_CHART: monitoring } : {}),
      ...(controlPlaneVariables ? { OCTOGEE_CONTROL_PLANE_VARIABLES: controlPlaneVariables } : {}),
      FILTER: join(monitoring, "gmp-collection-filter.json"),
      UNOWNED: unowned,
      MISSING: missing,
      PROVISIONING: JSON.stringify(provisioning),
      RULES_ON_CLUSTER: JSON.stringify({ apiVersion: "v1", kind: "List", items: rulesOnCluster }),
    },
  });
  return { status: result.status, output: result.stdout + result.stderr, calls: readFileSync(log, "utf8") };
}

afterEach(() => {
  for (const root of roots.splice(0)) rmSync(root, { recursive: true, force: true });
});

describe("verify-monitoring", () => {
  it("checks Helm ownership of every ClusterRules object the chart's rule files declare", () => {
    const { status, output, calls } = verifyMonitoring();

    expect(status, output).toBe(0);
    expect(calls).toContain("get clusterrules base-alerts");
    expect(calls).toContain("get clusterrules extra-alerts");
  });

  it("verifies the chart named by OCTOGEE_MONITORING_CHART", () => {
    const { status, output, calls } = verifyMonitoring("", { deployed: false }, "", MATCHING, true);

    expect(status, output).toBe(0);
    expect(calls).toContain("get clusterrules extra-alerts");
  });

  it("checks the IAP grant for the operator principal declared in the named control-plane variables", () => {
    const product = mkdtempSync(join(tmpdir(), "octogee-verify-monitoring-product-"));
    roots.push(product);
    const variables = join(product, "variables.tf");
    writeFileSync(variables, `variable "monitoring_iap_operator_principal" {\n  type    = string\n  default = "group:operators@example.test"\n}\n`);

    const { status, output, calls } = verifyMonitoring("", { deployed: false }, "", MATCHING, false, variables);

    expect(status, output).toBe(0);
    expect(calls).toContain("principal group:operators@example.test\n");
  });

  it("fails IAP verification when the named control-plane variables are absent", () => {
    const absent = join(tmpdir(), `octogee-absent-${Date.now()}`, "variables.tf");

    const { status, output, calls } = verifyMonitoring("", { deployed: false }, "", MATCHING, false, absent);

    expect(status).toBe(1);
    expect(output).toContain("set OCTOGEE_CONTROL_PLANE_VARIABLES");
    expect(output).toContain("Could not resolve the declared monitoring IAP principal");
    expect(calls).not.toContain("principal ");
  });

  it("fails when a ClusterRules object from an added rule file is not owned by the release", () => {
    const { status, output } = verifyMonitoring("extra-alerts");

    expect(status).toBe(1);
    expect(output).toContain("Unowned first-party monitoring resource: clusterrules/extra-alerts");
  });

  it("skips the provisioning-service scrape check when the service is not deployed", () => {
    const { status, output, calls } = verifyMonitoring();

    expect(status, output).toBe(0);
    expect(calls).toContain("get clusterpodmonitoring provisioning-service");
    expect(output).toContain("provisioning-service is not deployed in octogee-ns; skipping its scrape check");
    expect(calls).not.toContain("--raw=");
  });

  it("fails when the provisioning-service monitor is missing", () => {
    const { status, output } = verifyMonitoring("", { deployed: false }, "provisioning-service");

    expect(status).toBe(1);
    expect(output).toContain("NotFound");
  });

  it("passes when every deployed provisioning-service pod is scraped", () => {
    const { status, output, calls } = verifyMonitoring("", { deployed: true, up: ["1", "1"] });

    expect(status, output).toBe(0);
    expect(calls).toContain(`gmp-frontend:9090/proxy/api/v1/query?query=${encodeURIComponent('up{job="provisioning-service",namespace="octogee-ns"}')}`);
  });

  it("fails when a deployed provisioning-service pod is not scraped", () => {
    const { status, output } = verifyMonitoring("", { deployed: true, up: ["1", "0"] });

    expect(status).toBe(1);
    expect(output).toContain("provisioning-service scrape is failing for provisioning-service-1");
  });

  it("fails when a deployed provisioning-service has no scraped targets", () => {
    const { status, output } = verifyMonitoring("", { deployed: true, up: [] });

    expect(status).toBe(1);
    expect(output).toContain("provisioning-service has no scraped targets");
  });

  it("fails when the monitor does not select the deployment's pods", () => {
    const { status, output } = verifyMonitoring("", { deployed: true, podApp: "provisioning", up: ["1"] });

    expect(status).toBe(1);
    expect(output).toContain("selects app=provisioning-service but the deployment's pods are app=provisioning");
  });

  it("fails and names setup-monitoring.sh when a deployed ClusterRules object lacks a checked-in alert", () => {
    const { status, output } = verifyMonitoring("", { deployed: false }, "", [deployed("base-alerts", BASE_RULES.slice(0, 1)), deployed("extra-alerts", EXTRA_RULES)]);

    expect(status).toBe(1);
    expect(output).toContain("clusterrules/base-alerts: GitKeyHeldElsewhere is not deployed");
    expect(output).toContain("scripts/setup-monitoring.sh");
    expect(output).not.toContain("GatewayDown");
  });

  it("fails when a deployed alert's expression or duration differs from the checkout", () => {
    const changed = [{ ...BASE_RULES[0], for: "10m" }, { ...BASE_RULES[1], expr: "keys > 1" }];
    const { status, output } = verifyMonitoring("", { deployed: false }, "", [deployed("base-alerts", changed), deployed("extra-alerts", EXTRA_RULES)]);

    expect(status).toBe(1);
    expect(output).toContain("clusterrules/base-alerts: GatewayDown differs from the checkout");
    expect(output).toContain("clusterrules/base-alerts: GitKeyHeldElsewhere differs from the checkout");
  });

  it("fails when a deployed alert was removed from the checkout", () => {
    const { status, output } = verifyMonitoring("", { deployed: false }, "", [
      deployed("base-alerts", BASE_RULES),
      deployed("extra-alerts", [...EXTRA_RULES, { alert: "RetiredAlert", expr: "vector(1)" }]),
    ]);

    expect(status).toBe(1);
    expect(output).toContain("clusterrules/extra-alerts: RetiredAlert is deployed but not in the checkout");
  });

  it("passes when deployed rules match the checkout, ignoring ClusterRules the chart does not declare", () => {
    const { status, output } = verifyMonitoring();

    expect(status, output).toBe(0);
    expect(output).not.toContain("someone-elses");
  });
});
