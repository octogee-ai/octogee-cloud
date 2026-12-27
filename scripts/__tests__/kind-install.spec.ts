import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { afterEach, beforeEach, describe, expect, it } from "vitest";
import { parse } from "yaml";
import { parsePlatformModelConfig, resolveHouseModel } from "@octogee/shared/types/platform-config";
import { createStubHost, REPO_ROOT, type StubHost } from "./deploy/stub-host";

const SCRIPT = join(REPO_ROOT, "scripts/ops/kind-install.sh");
const REGISTRY = "ghcr.io/octogee-ai/octogee-cloud";
const IMAGES = ["glm-controller", "octogee-api", "llm-broker", "gateway-edge", "gateway-router", "mattermost-callback-router", "octogee-gateway", "provisioning-service"];
const AMD64_IMAGES = [...IMAGES, "octogee-gateway-builder"];
const PUBLISHED = "b".repeat(40);
const CHECKOUT = "c".repeat(40);
const AMD64 = `sha256:${"1".repeat(64)}`;
const INDEX = JSON.stringify({
  schemaVersion: 2,
  mediaType: "application/vnd.oci.image.index.v1+json",
  manifests: [
    { mediaType: "application/vnd.oci.image.manifest.v1+json", digest: AMD64, size: 1, platform: { os: "linux", architecture: "amd64" } },
  ],
});

const DOCKER = `case " $* " in
  *" imagetools inspect "*) printf '%s' "$INDEX" ;;
  *" imagetools create "*) exit 0 ;;
  *" bake "*) exit 1 ;;
  *"{{.State.Running}}"*) echo true ;;
  *"Networks.kind"*) echo '{}' ;;
  *" exec -i "*) cat >/dev/null ;;
esac`;

const KUBECTL = `case " $* " in
  *"%{http_code}"*) echo 200 ;;
  *"jsonpath={.data."*) printf 'c3R1Yg==' ;;
  *" team search "*) echo '"name": "octogee"' ;;
  *" -f - "* | *" exec -i "*) cat >/dev/null ;;
  *"-o yaml"*) echo "kind: stub" ;;
esac`;

const KIND = `case "$1 $2" in
  "get clusters") printf '%s\\n' "\${CLUSTERS:-}" ;;
  "get nodes") echo octogee-control-plane ;;
  "create cluster") cat > "$HOME/cluster.yaml" ;;
esac`;

const SSH_KEYGEN = `while [ $# -gt 0 ]; do [ "$1" = -f ] && file="$2"; shift; done
echo key > "$file"; echo key > "$file.pub"`;

describe("kind-install.sh", () => {
  let host: StubHost;
  let state: string;

  beforeEach(() => {
    host = createStubHost();
    state = mkdtempSync(join(tmpdir(), "kind-install-state-"));
    symlinkSync(process.execPath, join(host.bin, "node"));
    symlinkSync(["/bin/chmod", "/usr/bin/chmod"].find(path => existsSync(path))!, join(host.bin, "chmod"));
    host.stub("docker", DOCKER);
    host.stub("kubectl", KUBECTL);
    host.stub("kind", KIND);
    host.stub("helm", "");
    host.stub("git", `echo ${CHECKOUT}`);
    host.stub("openssl", "echo 0123456789abcdef");
    host.stub("ssh-keygen", SSH_KEYGEN);
  });

  afterEach(() => {
    host.remove();
    rmSync(state, { recursive: true, force: true });
  });

  const run = (args: string[], machine = "x86_64") => {
    host.stub("uname", `echo ${machine}`);
    return host.run(SCRIPT, args, { env: { OCTOGEE_KIND_STATE: state, INDEX, OPENROUTER_API_KEY: "sk-or-kind-test" } });
  };
  const copies = () => host.calls().filter(call => call.includes(" imagetools create "));
  const inspected = () => host.calls().filter(call => call.includes(" imagetools inspect "));
  const json = (file: string) => JSON.parse(readFileSync(join(state, "octogee", file), "utf8"));

  it("runs as an executable", () => {
    const result = spawnSync(SCRIPT, ["help"], { encoding: "utf8", env: { ...process.env, PATH: `${host.bin}:${process.env.PATH}` } });
    expect(result.error).toBeUndefined();
    expect(result.status).toBe(2);
    expect(result.stderr).toContain("--pull");
  });

  it("only frees runner space below the disk budget, with the same guard for both Builder jobs", () => {
    const workflow = parse(readFileSync(join(REPO_ROOT, ".github/workflows/kind-smoke.yml"), "utf8"));
    const script = workflow.jobs["kind-isolated-smoke"].steps[0].run;
    expect(workflow.jobs["kind-upgrade-smoke"].steps[0].run).toEqual(script);
    host.stub("sudo", "exit 0");
    host.stub("df", 'printf "header\\nroot 0 0 %s 0 /\\n" "$FREE"');
    symlinkSync("/usr/bin/awk", join(host.bin, "awk"));
    const check = (free: number) => host.run("-", [], { input: script, env: { FREE: String(free) } });
    const budget = 64 * 1024 * 1024;
    expect(check(budget).status).toBe(0);
    expect(host.calls().some(call => call.startsWith("sudo ") || call.includes("image prune"))).toBe(false);
    expect(check(budget - 1).status).toBe(0);
    expect(host.calls().some(call => call.startsWith("sudo "))).toBe(true);
    expect(host.calls().some(call => call.includes("image prune"))).toBe(true);
  });

  it("installs the images published for a commit, copying their amd64 manifests instead of building", () => {
    const result = run(["up", "--pull", `--sha=${PUBLISHED}`]);
    expect(result.stderr).not.toContain("kind-install:");
    expect(result.status).toBe(0);
    expect(parse(readFileSync(join(host.home, "cluster.yaml"), "utf8"))).not.toHaveProperty("kubeadmConfigPatches");
    expect(inspected()).toEqual(AMD64_IMAGES.map(name => `docker KUBECONFIG=unset buildx imagetools inspect ${REGISTRY}/${name}:${PUBLISHED} --raw`));
    expect(copies().sort()).toEqual(AMD64_IMAGES.map(name =>
      `docker KUBECONFIG=unset buildx imagetools create --prefer-index=false --tag=localhost:5001/octogee/${name}:bbbbbbb ${REGISTRY}/${name}@${AMD64}`).sort());
    expect(host.calls().filter(call => call.includes(" bake "))).toEqual([]);
    expect(json("digests.json")).toEqual({ platform: "linux/amd64", sha: PUBLISHED, images: Object.fromEntries(AMD64_IMAGES.map(name => [name, AMD64])) });
    const values = json("images.yaml");
    expect(values["glm-controller"].image).toEqual({ repository: "localhost:5001/octogee/glm-controller", tag: "bbbbbbb", digest: AMD64 });
    expect(values["glm-controller"].platformRelease).toMatchObject({ sourceSha: PUBLISHED, gatewayImageTag: `bbbbbbb@${AMD64}` });
    expect(values["octogee-api"].replicas).toBeUndefined();
    expect(values).not.toHaveProperty("mattermost");
    expect(values).not.toHaveProperty("npmCacheProxy");
  });

  const manifest = (sha = CHECKOUT, images = IMAGES) => {
    const file = join(state, "image-manifest.json");
    writeFileSync(file, JSON.stringify({
      registry: REGISTRY,
      sha,
      images: Object.fromEntries(images.map((name, index) => [name, {
        platforms: { "linux/amd64": `sha256:${(index + 3).toString(16).repeat(64)}` },
      }])),
    }));
    return file;
  };

  const smoke = (scenario: string) => {
    host.stub("uname", "echo x86_64");
    host.stub("timeout", 'shift; exec "$@"');
    return host.run(SCRIPT, ["up", "--pull", `--manifest=${manifest(CHECKOUT, AMD64_IMAGES)}`], {
      env: { OCTOGEE_KIND_STATE: state, OPENROUTER_API_KEY: "test", OCTOGEE_KIND_FRESH_SMOKE: scenario },
    });
  };

  it("overlaps registry copies with infrastructure, then uses the copied digests for node pulls only on a fresh install", () => {
    // Make a serial installer fail deterministically rather than timing the run.
    host.stub("docker", `if [[ "$*" == *"imagetools create"* ]]; then
      for ((i=0; i<100; i++)); do
        [[ -f "$HOME/database" ]] && break
        /bin/sleep 0.05
      done
      [[ -f "$HOME/database" ]] || exit 1
    fi
    ${DOCKER}`);
    host.stub("kubectl", `if [[ "$*" == *"rollout status statefulset/postgres"* ]]; then : > "$HOME/database"; fi
    ${KUBECTL}`);
    const result = smoke("upgrade");
    expect(result.status, result.stderr).toBe(0);
    const config = parse(readFileSync(join(host.home, "cluster.yaml"), "utf8"));
    expect(parse(config.kubeadmConfigPatches[0])).toMatchObject({
      kind: "KubeletConfiguration", serializeImagePulls: false, maxParallelImagePulls: 3,
    });
    const calls = host.calls();
    const broker = calls.findIndex(call => call.endsWith("rollout restart deployment/llm-broker"));
    expect(broker).toBeGreaterThan(-1);
    expect(broker).toBeLessThan(calls.findIndex(call => call.includes("rollout status deployment/provisioning-service")));
    expect(calls.some(call => call.includes("rollout status deployment/llm-broker"))).toBe(true);
    expect(calls.findIndex(call => call.startsWith("helm "))).toBeGreaterThan(calls.findLastIndex(call => call.includes("imagetools create")));
    const pulls = () => host.calls().filter(call => call.startsWith("docker ") && call.includes(" crictl pull "));
    expect(pulls()).toEqual([
      `docker KUBECONFIG=unset exec octogee-control-plane crictl pull localhost:5001/octogee/octogee-gateway@sha256:${"9".repeat(64)}`,
      `docker KUBECONFIG=unset exec octogee-control-plane crictl pull localhost:5001/octogee/octogee-gateway-builder@sha256:${"b".repeat(64)}`,
    ]);
    expect(smoke("upgrade").status).toBe(0);
    expect(pulls()).toHaveLength(2);
  });

  it("attaches the registry to the cluster network before any copy can be in flight", () => {
    host.stub("docker", `case " $* " in
      *" network inspect kind "*) [[ -f "$HOME/network" ]]; exit ;;
      *" network create kind "*) : > "$HOME/network"; exit ;;
      *" network connect kind "*) [[ -f "$HOME/network" ]] && : > "$HOME/attached"; exit ;;
      *"Networks.kind"*) if [[ -f "$HOME/attached" ]]; then echo '{}'; else echo null; fi; exit ;;
      *" imagetools create "*) : > "$HOME/copying"; [[ -f "$HOME/attached" ]]; exit ;;
    esac
    ${DOCKER}`);
    host.stub("kind", `if [[ "$1 $2" == "create cluster" ]]; then
      for ((i=0; i<100; i++)); do [[ -f "$HOME/copying" ]] && break; /bin/sleep 0.05; done
      : > "$HOME/network"
    fi
    ${KIND}`);
    const result = smoke("isolated");
    expect(result.status, result.stderr).toBe(0);
    const calls = host.calls();
    const attached = calls.findIndex(call => call.includes(" network connect kind octogee-kind-registry"));
    expect(attached).toBeGreaterThan(-1);
    expect(attached).toBeLessThan(calls.findIndex(call => call.includes(" imagetools create ")));
    expect(calls.filter(call => call.includes(" network connect "))).toHaveLength(1);
  });

  it("stops before Helm when a background copy fails", () => {
    host.stub("docker", `if [[ "$*" == *"imagetools create"* ]]; then exit 1; fi
    ${DOCKER}`);
    expect(smoke("isolated").status).not.toBe(0);
    expect(copies().length).toBeGreaterThan(0);
    expect(host.calls().some(call => call.startsWith("helm "))).toBe(false);
  });

  it("leaves a failed node prefetch to kubelet and only warms the shared image for the Shared job", () => {
    host.stub("docker", `if [[ "$*" == *"crictl pull"* ]]; then exit 1; fi
    ${DOCKER}`);
    const result = smoke("shared");
    expect(result.status, result.stderr).toBe(0);
    expect(result.stderr).toContain("Leaving octogee-gateway to kubelet");
    expect(host.calls().filter(call => call.startsWith("docker ") && call.includes(" crictl pull "))).toHaveLength(1);
  });

  it("installs the exact host digests from Build main without resolving image tags", () => {
    const result = run(["up", "--pull", `--manifest=${manifest(CHECKOUT, AMD64_IMAGES)}`], "x86_64");
    expect(result.status, result.stderr).toBe(0);
    expect(result.stdout).not.toContain("Skipping");
    expect(inspected()).toEqual([]);
    expect(copies().sort()).toEqual(AMD64_IMAGES.map((name, index) =>
      `docker KUBECONFIG=unset buildx imagetools create --prefer-index=false --tag=localhost:5001/octogee/${name}:ccccccc ${REGISTRY}/${name}@sha256:${(index + 3).toString(16).repeat(64)}`).sort());
    expect(json("digests.json").images["glm-controller"]).toBe(`sha256:${"3".repeat(64)}`);
    const values = json("images.yaml");
    expect(values["glm-controller"].image.digest).toBe(`sha256:${"3".repeat(64)}`);
    expect(values["glm-controller"].platformRelease.builderImageTag).toBe(`ccccccc@sha256:${"b".repeat(64)}`);
    expect(values["gateway-edge"].router.image).toEqual({ repository: "localhost:5001/octogee/gateway-router", tag: "ccccccc", digest: `sha256:${"7".repeat(64)}` });
    expect(values.mattermostCallbackRouter.image).toEqual({ repository: "localhost:5001/octogee/mattermost-callback-router", tag: "ccccccc", digest: `sha256:${"8".repeat(64)}` });
    expect(values.global).toBeUndefined();
  });

  it("copies the VM bridge image only when asked, and points the VM bridge at it", () => {
    const extra = [...IMAGES, "vm-bridge"];
    const result = run(["up", "--pull", `--manifest=${manifest(CHECKOUT, extra)}`, `--images=${extra.join(",")}`], "x86_64");
    expect(result.status, result.stderr).toBe(0);
    expect(copies().sort()).toEqual(extra.map((name, index) =>
      `docker KUBECONFIG=unset buildx imagetools create --prefer-index=false --tag=localhost:5001/octogee/${name}:ccccccc ${REGISTRY}/${name}@sha256:${(index + 3).toString(16).repeat(64)}`).sort());
    expect(json("images.yaml").global.computer.bridge.image).toEqual({ repository: "localhost:5001/octogee/vm-bridge", tag: "ccccccc", digest: `sha256:${"b".repeat(64)}` });
  });

  it("copies the npm cache proxy image only when asked, and points the proxy at it", () => {
    const extra = [...IMAGES, "npm-cache-proxy"];
    const result = run(["up", "--pull", `--manifest=${manifest(CHECKOUT, extra)}`, `--images=${extra.join(",")}`], "x86_64");
    expect(result.status, result.stderr).toBe(0);
    expect(copies()).toContain(
      `docker KUBECONFIG=unset buildx imagetools create --prefer-index=false --tag=localhost:5001/octogee/npm-cache-proxy:ccccccc ${REGISTRY}/npm-cache-proxy@sha256:${"b".repeat(64)}`);
    expect(json("images.yaml").npmCacheProxy).toEqual({ image: { repository: "localhost:5001/octogee/npm-cache-proxy", tag: "ccccccc", digest: `sha256:${"b".repeat(64)}` } });
  });

  it("refuses to copy published images on an arm64 host, where only a build from the checkout can install", () => {
    const result = run(["up", "--pull", `--sha=${PUBLISHED}`], "arm64");
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("Images are published for linux/amd64 only; on this linux/arm64 host, run up without --pull to build them from the checkout");
    expect(host.calls().filter(call => call.startsWith("docker ") || call.startsWith("kind "))).toEqual([]);
  });

  it("refuses a manifest from another build instead of pulling from tags", () => {
    const result = run(["up", "--pull", `--manifest=${manifest(PUBLISHED)}`]);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(`does not match ${REGISTRY} at ${CHECKOUT}`);
    expect(inspected()).toEqual([]);
    expect(copies()).toEqual([]);
  });

  it("refuses a manifest missing a selected digest before copying any image", () => {
    const result = run(["up", "--pull", `--manifest=${manifest(CHECKOUT, IMAGES.slice(0, -1))}`]);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("provisioning-service has no valid linux/amd64 digest");
    expect(inspected()).toEqual([]);
    expect(copies()).toEqual([]);
  });

  it("reinstalls the copied images under their own commit when rerun with --skip-build", () => {
    expect(run(["up", "--pull", `--sha=${PUBLISHED}`]).status).toBe(0);
    const copied = copies().length;
    const result = run(["up", "--skip-build"]);
    expect(result.status).toBe(0);
    expect(copies()).toHaveLength(copied);
    expect(json("images.yaml")["glm-controller"].platformRelease.sourceSha).toBe(PUBLISHED);
  });

  it("copies the amd64 images of the checkout's commit on an x86_64 host", () => {
    const result = run(["up", "--pull"], "x86_64");
    expect(result.status).toBe(0);
    expect(inspected()[0]).toBe(`docker KUBECONFIG=unset buildx imagetools inspect ${REGISTRY}/glm-controller:${CHECKOUT} --raw`);
    expect(copies()).toContain(
      `docker KUBECONFIG=unset buildx imagetools create --prefer-index=false --tag=localhost:5001/octogee/glm-controller:ccccccc ${REGISTRY}/glm-controller@${AMD64}`);
    expect(json("digests.json").platform).toBe("linux/amd64");
  });

  it("runs the LLM broker from its own image", () => {
    expect(run(["up", "--pull", `--sha=${PUBLISHED}`]).status).toBe(0);
    expect(json("images.yaml").llmBroker).toEqual({
      image: { repository: "localhost:5001/octogee/llm-broker", tag: "bbbbbbb", digest: AMD64 },
    });
  });

  it("runs the provisioning service from its own image, with its own database and Secrets", () => {
    expect(run(["up", "--pull", `--sha=${PUBLISHED}`]).status).toBe(0);
    const values = json("images.yaml");
    expect(values.provisioningService).toEqual({
      enabled: true,
      replicas: 1,
      image: { repository: "localhost:5001/octogee/provisioning-service", tag: "bbbbbbb", digest: AMD64 },
    });
    const callers = { url: "http://provisioning-service.octogee-local.svc.cluster.local:8080" };
    expect(values["glm-controller"].provisioningService).toEqual(callers);
    expect(values["octogee-api"].provisioningService).toEqual(callers);
    const calls = host.calls();
    const database = calls.find(call => call.includes(" create secret generic provisioning-service-postgres "));
    for (const literal of ["host=postgres", "database=octogee_provisioning", "user=provisioning_service", "sslmode=disable"]) {
      expect(database).toContain(`--from-literal=${literal} `);
    }
    expect(calls.some(call => call.includes(" create secret generic provisioning-service-credential-key --from-literal=key="))).toBe(true);
    const created = calls.findIndex(call => call.includes("exec -i statefulset/postgres -- psql -U postgres -d postgres "));
    const installed = calls.findIndex(call => call.startsWith("helm ") && call.includes(" upgrade --install octogee "));
    expect(created).toBeGreaterThan(-1);
    expect(created).toBeLessThan(installed);
    expect(calls.some(call => call.endsWith("rollout status deployment/provisioning-service --timeout=10m"))).toBe(true);
  });

  it("refuses to install without the provisioning service image", () => {
    const without = IMAGES.filter(name => name !== "provisioning-service");
    const result = run(["up", "--pull", `--sha=${PUBLISHED}`, `--images=${without.join(",")}`]);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("No image was built or copied for provisioning-service");
    expect(host.calls().filter(call => call.startsWith("helm "))).toEqual([]);
  });

  it("stores the operator's provider keys in Secrets without putting them on a command line", () => {
    const stored = mkdtempSync(join(tmpdir(), "kind-install-keys-"));
    host.stub("kubectl", `if [[ " $* " == *" create secret generic octogee-"* ]]; then
  for arg in "$@"; do
    case "$arg" in --from-file=api_key=*) cat "\${arg#--from-file=api_key=}" > "$STORED/$name" ;; esac
    [[ "$previous" == generic ]] && name="$arg"
    previous="$arg"
  done
  echo "kind: stub"
  exit 0
fi
${KUBECTL}`);
    const result = host.run(SCRIPT, ["up", "--pull", `--sha=${PUBLISHED}`], {
      env: { OCTOGEE_KIND_STATE: state, INDEX, STORED: stored, OPENROUTER_API_KEY: "sk-or-kind-test", ANTHROPIC_API_KEY: "sk-ant-kind-test" },
    });

    expect(result.status).toBe(0);
    expect(host.calls().join("\n")).not.toMatch(/sk-(or|ant)-kind-test/);
    expect(result.stdout + result.stderr).not.toMatch(/sk-(or|ant)-kind-test/);
    expect(result.stdout).toContain("Stored ANTHROPIC_API_KEY in Secret octogee-anthropic");
    expect(result.stdout).toContain("Stored OPENROUTER_API_KEY in Secret octogee-openrouter");
    expect(result.stdout).not.toContain("OPENAI_API_KEY");
    expect(readFileSync(join(stored, "octogee-openrouter"), "utf8")).toBe("sk-or-kind-test");
    expect(readFileSync(join(stored, "octogee-anthropic"), "utf8")).toBe("sk-ant-kind-test");
    expect(existsSync(join(stored, "octogee-openai"))).toBe(false);
    expect(host.calls().some(call => call.endsWith("rollout restart deployment/llm-broker"))).toBe(true);
    rmSync(stored, { recursive: true, force: true });
  });

  const upWithoutExportedKey = (env: Record<string, string> = {}) => {
    host.stub("uname", "echo x86_64");
    return host.run(SCRIPT, ["up", "--pull", `--sha=${PUBLISHED}`], { env: { OCTOGEE_KIND_STATE: state, INDEX, ...env } });
  };
  const startedInstalling = () => host.calls().filter(call =>
    call.startsWith("docker ") || call.startsWith("kubectl ") || call.startsWith("helm ") || / (create|export) /.test(call));

  it("refuses to install without a model provider key, before it starts the registry, creates the cluster or copies images", () => {
    const result = upWithoutExportedKey();

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("https://openrouter.ai/keys");
    for (const variable of ["OPENROUTER_API_KEY", "OPENAI_API_KEY", "ANTHROPIC_API_KEY"]) expect(result.stderr).toContain(variable);
    expect(startedInstalling()).toEqual([]);
  });

  it("refuses a rerun when the existing cluster stores no provider key", () => {
    host.stub("kubectl", `if [[ " $* " == *" get secret octogee-"* ]]; then exit 1; fi
${KUBECTL}`);
    const result = upWithoutExportedKey({ CLUSTERS: "octogee" });

    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain("OPENROUTER_API_KEY");
    expect(startedInstalling().filter(call => !call.includes(" get secret octogee-"))).toEqual([]);
  });

  it("accepts a provider key the existing cluster already stores, so a rerun need not export it", () => {
    host.stub("kubectl", `if [[ " $* " == *" get secret octogee-"* ]]; then [[ " $* " == *" get secret octogee-anthropic "* ]]; exit; fi
${KUBECTL}`);
    const result = upWithoutExportedKey({ CLUSTERS: "octogee" });

    expect(result.status, result.stderr).toBe(0);
    expect(result.stderr).not.toContain("kind-install:");
  });

  describe("agent models", () => {
    let sqlDir: string;

    beforeEach(() => {
      sqlDir = mkdtempSync(join(tmpdir(), "kind-install-sql-"));
    });

    afterEach(() => {
      rmSync(sqlDir, { recursive: true, force: true });
    });

    const withStoredKeys = (stored: string[]) => host.stub("kubectl", `if [[ " $* " == *" get secret octogee-"* ]]; then
  for provider in ${stored.join(" ")}; do [[ " $* " == *" get secret octogee-$provider "* ]] && exit 0; done
  exit 1
fi
if [[ " $* " == *" exec -i statefulset/postgres -- psql "* ]]; then
  count=$(cat "$SQL_DIR/count" 2>/dev/null || echo 0); count=$((count + 1)); echo "$count" > "$SQL_DIR/count"
  cat > "$SQL_DIR/$count.sql"
  previous=""
  for arg in "$@"; do
    [[ "$previous" == -v && "$arg" == value=* ]] && printf '%s' "\${arg#value=}" > "$SQL_DIR/$count.value"
    previous="$arg"
  done
  [[ "$(cat "$SQL_DIR/$count.sql")" == *"SELECT updated_by"* ]] && printf '%s\\n' "$OWNER"
  exit 0
fi
${KUBECTL}`);
    const up = (env: Record<string, string> = {}, owner = "") => {
      host.stub("uname", "echo x86_64");
      return host.run(SCRIPT, ["up", "--pull", `--sha=${PUBLISHED}`], { env: { OCTOGEE_KIND_STATE: state, INDEX, CLUSTERS: "octogee", SQL_DIR: sqlDir, OWNER: owner, ...env } });
    };
    const statements = () => {
      const count = existsSync(join(sqlDir, "count")) ? Number(readFileSync(join(sqlDir, "count"), "utf8")) : 0;
      return Array.from({ length: count }, (_, index) => ({
        sql: readFileSync(join(sqlDir, `${index + 1}.sql`), "utf8"),
        value: existsSync(join(sqlDir, `${index + 1}.value`)) ? JSON.parse(readFileSync(join(sqlDir, `${index + 1}.value`), "utf8")) : null,
      }));
    };
    const written = () => statements().filter(statement => statement.sql.includes("INSERT INTO platform.platform_config"));

    it.each([
      [["openrouter"], "openrouter"],
      [["anthropic"], "anthropic"],
      [["openai"], "openai"],
      [["anthropic", "openai"], "anthropic"],
      [["anthropic", "openai", "openrouter"], "openrouter"],
    ])("points agents and the house model at catalog models of a provider with a stored key (%j -> %s)", (stored, provider) => {
      withStoredKeys(stored);
      const result = up();

      expect(result.status, result.stderr).toBe(0);
      const [models] = written();
      expect(models.sql).toContain("'models'");
      expect(models.sql).toContain("'kind-install'");
      expect(parsePlatformModelConfig(models.value)).not.toBeNull();
      const refs = [models.value.builderAgentModelRef, models.value.builderAgentFallbackModelRef, models.value.freeTierModelRef];
      expect(refs.map(ref => resolveHouseModel(ref)?.provider)).toEqual([provider, provider, provider]);
      expect(models.value.builderAgentFallbackModelRef).not.toBe(models.value.builderAgentModelRef);
      expect(result.stdout).toContain(`Agents use ${models.value.builderAgentModelRef}`);
    });

    it("uses a key exported for this run before the cluster has its Secret", () => {
      withStoredKeys([]);
      const result = up({ OPENROUTER_API_KEY: "sk-or-kind-test" });

      expect(result.status, result.stderr).toBe(0);
      expect(resolveHouseModel(written()[0].value.builderAgentModelRef)?.provider).toBe("openrouter");
    });

    it("never defaults agents to OpenRouter's z-ai/glm-5.2", () => {
      withStoredKeys(["openrouter"]);
      expect(up().status).toBe(0);
      expect(Object.values(written()[0].value)).not.toContain("platform-openrouter/z-ai/glm-5.2");
    });

    it("sets no agent models when the install has no provider key", () => {
      withStoredKeys([]);
      const result = up();

      expect(result.status).not.toBe(0);
      expect(statements()).toEqual([]);
    });

    it("keeps agent models that someone else set", () => {
      withStoredKeys(["openrouter"]);
      const result = up({}, "kind-agent-round-trip");

      expect(result.status, result.stderr).toBe(0);
      expect(written()).toEqual([]);
      expect(result.stdout).toContain("Keeping the agent models that kind-agent-round-trip set");
    });

    it("replaces the agent models it set itself when the stored keys change", () => {
      withStoredKeys(["openai"]);
      const result = up({}, "kind-install");

      expect(result.status, result.stderr).toBe(0);
      expect(resolveHouseModel(written()[0].value.builderAgentModelRef)?.provider).toBe("openai");
    });
  });

  it.each([
    [["--pull", "--skip-build"], "Choose either --pull or --skip-build"],
    [["--manifest=manifest.json"], "--manifest needs --pull"],
    [[`--sha=${PUBLISHED}`], "--sha needs --pull"],
    [["--pull", "--sha=bbbbbbb"], "--sha needs a full commit SHA"],
  ])("refuses up %j before touching anything", (args, message) => {
    const result = run(["up", ...args]);
    expect(result.status).not.toBe(0);
    expect(result.stderr).toContain(message);
    expect(host.calls()).toEqual([]);
  });

  const downBeside = (node: string, pullsFromRegistry: boolean) => {
    host.stub("kind", `[[ "$1 $2 $3" == "get nodes --all-clusters" ]] && echo ${node}; exit 0`);
    host.stub("docker", `[[ "$1 $2" == "exec ${node}" ]] && exit ${pullsFromRegistry ? 0 : 1}; exit 0`);
    return run(["down"]);
  };
  const registryRemoved = () => host.calls().includes("docker KUBECONFIG=unset rm -f octogee-kind-registry");

  it("keeps the shared registry while another cluster from this script still pulls from it", () => {
    const result = downBeside("llmbroker-control-plane", true);
    expect(result.status, result.stderr).toBe(0);
    expect(registryRemoved()).toBe(false);
    expect(host.calls()).toContain(`kind KUBECONFIG=unset delete cluster --name octogee --kubeconfig ${state}/octogee/kubeconfig`);
    expect(result.stdout).toContain("Keeping registry octogee-kind-registry");
  });

  it("deletes the shared registry once no remaining kind cluster pulls from it", () => {
    const result = downBeside("unrelated-control-plane", false);
    expect(result.status, result.stderr).toBe(0);
    expect(registryRemoved()).toBe(true);
  });
});
