// Disposable Kind only. Replace the supervisor in the two locally mirrored
// gateway images without touching the published manifest or release tags.
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import { appendFileSync, readFileSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { pathToFileURL } from "node:url";

const GATEWAYS = { shared: "octogee-gateway", isolated: "octogee-gateway-builder" };
const DIGEST = /^sha256:[0-9a-f]{64}$/;
const STATE_FILE = "native-provisioner.json";
const RECEIPTS = "native-mounts.jsonl";
const readJson = file => JSON.parse(readFileSync(file, "utf8"));

function buildOverlay(args, input) {
  // eslint-disable-next-line sonarjs/no-os-command-from-path -- Docker is provided by the disposable Actions runner.
  execFileSync("docker", args, { input, stdio: ["pipe", "inherit", "inherit"] });
}

export function overlayGateways(state, binaryDir, sha, build = buildOverlay) {
  const file = join(state, "digests.json");
  const { platform, images, sha: recorded } = readJson(file);
  const names = Object.values(GATEWAYS);
  if (platform !== "linux/amd64" || !/^[0-9a-f]{40}$/.test(sha) || recorded !== sha ||
      names.some(name => !DIGEST.test(images[name]))) {
    throw new Error("Native Kind requires both amd64 gateway images from the selected commit");
  }
  const supervisor = createHash("sha256").update(readFileSync(join(binaryDir, "octogee-supervisor"))).digest("hex");
  const replacements = {};
  for (const name of names) {
    const repository = `octogee-kind-registry:5000/octogee/${name}`;
    const metadata = join(state, `native-${name}.json`);
    build(["buildx", "build", "--builder=octogee-cloud-kind", "--platform=linux/amd64",
      "--provenance=false", "--push", `--tag=${repository}:native-${sha.slice(0, 7)}`,
      `--metadata-file=${metadata}`, "--file=-", binaryDir],
    `FROM ${repository}@${images[name]}\nCOPY --chmod=755 octogee-supervisor /usr/local/bin/octogee-supervisor\n`);
    const digest = readJson(metadata)["containerimage.digest"];
    if (!DIGEST.test(digest) || digest === images[name]) throw new Error(`No replacement digest for ${name}`);
    replacements[name] = digest;
  }
  writeFileSync(join(state, STATE_FILE), JSON.stringify({ supervisor, replacements }));
  writeFileSync(file, JSON.stringify({ platform, sha, images: { ...images, ...replacements } }));
}

// This runs inside the gateway container. A --supports response alone does
// not prove which process is serving a mounted user.
export const PROBE = String.raw`
set -eu
for proc in /proc/[0-9]*; do
  [ "$(readlink "$proc/exe" || true)" = /usr/local/bin/octogee-supervisor ] || continue
  [ "$(tr '\000' '\n' < "$proc/cmdline" | sed -n '2p')" = provisioner ] || continue
  sha256sum "$proc/exe" | cut -d ' ' -f 1
done`;

export function proveNativeMount(state, gatewayId, sharedId, kubectl) {
  const { supervisor, replacements } = readJson(join(state, STATE_FILE));
  const kind = gatewayId === sharedId ? "shared" : "isolated";
  const image = GATEWAYS[kind];
  const digest = replacements[image];
  if (!DIGEST.test(digest) || !/^[a-f0-9]{64}$/.test(supervisor)) throw new Error("Missing native image evidence");
  const { items } = JSON.parse(kubectl(["get", "pods", "-l", `gateway-instance=${gatewayId}`, "-o", "json"]));
  const pods = items.filter(p => !p.metadata.deletionTimestamp &&
    p.spec.containers.some(c => c.name === "gateway" && c.image.startsWith(`localhost:5001/octogee/${image}:`)
      && c.image.endsWith(`@${digest}`)));
  if (pods.length !== 1 || !pods[0].metadata.uid) throw new Error(`Expected one ready native ${kind} gateway on ${gatewayId}`);
  if (!pods[0].status?.containerStatuses?.some(c => c.name === "gateway" && c.ready)) return false;
  const { name, uid } = pods[0].metadata;
  const actual = kubectl(["exec", name, "-c", "gateway", "--", "/bin/sh", "-ec", PROBE]).trim();
  if (actual !== supervisor) throw new Error(`Missing or mismatched native provisioner on ${name}`);
  const receipt = { kind, gatewayId, uid, digest, supervisor };
  appendFileSync(join(state, RECEIPTS), JSON.stringify(receipt) + "\n");
  console.log(`Verified native ${kind} provisioner on ${name} (${uid}), image ${digest}, binary ${supervisor}`);
  return true;
}

export function requireNativeMounts(state) {
  const receipts = readFileSync(join(state, RECEIPTS), "utf8").trim().split("\n").map(line => JSON.parse(line));
  const first = receipts.find(r => r.kind === "isolated");
  if (!first || !receipts.some(r => r.kind === "shared")) throw new Error("Incomplete native gateway coverage");
  if (!receipts.some(r => r.gatewayId === first.gatewayId && r.uid !== first.uid)) {
    throw new Error("Missing native executable proof after park and resume");
  }
}

if (import.meta.url === pathToFileURL(process.argv[1] ?? "").href) {
  const [, , action, state, value, sha] = process.argv;
  if (action === "overlay") overlayGateways(state, value, sha);
  else if (action === "verify" && ["isolated", "upgrade"].includes(value)) requireNativeMounts(state);
  else throw new Error("Expected overlay or verify for a native Kind check");
}
