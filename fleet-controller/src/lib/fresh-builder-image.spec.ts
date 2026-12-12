import { afterEach, describe, expect, it, vi } from "vitest";
import { createDocumentFixtureStore } from "@octogee/core-testing/journal-store";
import { releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { createVmLifecycle, VmCreationPendingError } from "../vm-lifecycle.js";
import { createGatewayVmClient, type ComputeRequest } from "./compute-vm.js";

const env = "OCTOGEE_FRESH_BUILDER_IMAGE";
const pin = {
  project: "octogee-test", name: "computer-baked-a", id: "12345678901234567890",
  gatewayDigest: "sha256:" + "a".repeat(64), edgeDigest: "sha256:" + "b".repeat(64),
};
const ready = { name: pin.name, id: pin.id, status: "READY" };
const fallback = { name: "computer-family", id: "1122", labels: { "home-admission": "retained-v1", "home-restore": "gated-v1" } };
const builder = { imageRepository: "registry.example/octogee-gateway-builder", imageTag: "abc1234@" + pin.gatewayDigest };
const payload = {
  imageRepository: "registry.example/octogee-gateway", imageTag: "abc1234@sha256:" + "c".repeat(64),
  gatewayEdgeImage: { imageRepository: "registry.example/gateway-edge", imageTag: "abc1234@" + pin.edgeDigest },
  profileImages: { isolated: builder },
};
const gatewayId = "b-ada";
const ownerUid = "uid-ada";
const gatewayImage = `${builder.imageRepository}:${builder.imageTag}`;
const root = { gatewayId, gatewayClass: "isolated", ownerUid, desiredStatus: "running", desiredRelease: 2, latestRelease: 3 };
const release = { gatewayId, release: 2, payload, payloadHash: releasePayloadHash(payload) };

type Fixture = {
  project?: string;
  gateway?: Record<string, unknown>;
  desired?: Record<string, unknown>;
  runtime?: Record<string, unknown>;
  provisioning?: Record<string, unknown>;
  prewarm?: boolean;
  namedImage?: (read: number) => { status: number; data?: unknown };
};

function harness(options: Fixture = {}) {
  const store = createDocumentFixtureStore({
    "gateways/b-ada": { ...root, ...options.gateway },
    "gateways/b-ada/releases/2": { ...release, ...options.desired },
    "glmGateways/b-ada": { gatewayId, docKind: "runtime", release: 2, lifecycle: "provisioning", runtime: "gce-vm", ...options.runtime },
    "users/uid-ada": { provisioning: options.provisioning ?? {} },
    ...(options.prewarm ? { "glmOperations/prewarm-ada": {
      kind: "prewarm-gateway", status: "running", gatewayId, inputUid: ownerUid, output: { prewarmState: "handoff" },
      input: { gatewayId, uid: ownerUid, generation: 1, sourceSha: "a".repeat(40), bootImageId: fallback.id, payload },
    } } : {}),
  });
  const log = vi.fn();
  const reads: string[] = [];
  const inserted: string[] = [];
  const request: ComputeRequest = async ({ url, method, body }) => {
    if (url.includes("/images/")) {
      reads.push(url);
      if (url.endsWith("/images/family/computer")) return { status: 200, data: fallback };
      if (url.endsWith("/images/" + fallback.name)) return { status: 200, data: fallback };
      if (url.endsWith("/images/" + pin.name)) return options.namedImage?.(reads.length) ?? { status: 200, data: ready };
    }
    if (method === "POST" && url.endsWith("/instances")) {
      const data = body as { disks: Array<{ initializeParams: { sourceImage: string } }> };
      inserted.push(data.disks[0].initializeParams.sourceImage);
      return { status: 200, data: { name: "inserted", status: "DONE" } };
    }
    if (method === "GET" && url.includes("/instances/")) return { status: 200, data: { id: "444", status: "RUNNING" } };
    throw new Error("Unexpected Compute request " + url);
  };
  const now = () => 1000;
  const wait = async () => {};
  const vm = createGatewayVmClient({ request, log, now, wait, projectId: pin.project });
  vm.findByLabels = vi.fn(async () => null);
  vm.describe = vi.fn(async () => null);
  vm.claimWarmStandby = vi.fn(async () => null);
  vm.verifyDetachedHome = vi.fn(async () => {});
  const create = vi.spyOn(vm, "create");
  let done: () => void;
  const settled = new Promise<void>(resolve => { done = resolve; });
  const runtime = createVmLifecycle({
    store, vm, computeProjectId: pin.project, environment: "test", wait, now, log,
    vmSpec: {
      zones: ["us-west1-b"], imageFamily: "computer", imageProject: options.project,
      machineType: "e2-medium", diskSizeGb: 80, homeDiskSizeGb: 20, bootDiskType: "pd-ssd",
      desktop: "x11", provisioningModel: "STANDARD", serviceAccountEmail: "vm@example.com", subnetwork: "local",
    },
    readDesiredStatus: async () => "running", resolveBridge: async () => "10.1.2.3",
    reconcileRoutes: async () => {}, journalBootUpgrade: vi.fn(), onVmRuntimeSettled: () => done(),
  });
  const boot = async (image = gatewayImage) => {
    await expect(runtime.ensureVm(gatewayId, image, ownerUid, "10.1.2.3")).rejects.toBeInstanceOf(VmCreationPendingError);
    await settled;
    return create.mock.calls[0][0];
  };
  return { vm, runtime, log, create, reads, inserted, boot };
}

describe("fresh Builder image selection", () => {
  afterEach(() => vi.unstubAllEnvs());

  it.each([undefined, "octogee-images"])("uses the exact desired Builder and edge pair in the allowed project %s", async project => {
    const target = project ?? pin.project;
    vi.stubEnv(env, JSON.stringify({ ...pin, project: target }));
    const h = harness({ project });
    const input = await h.boot();
    expect(input.image).toEqual({ name: pin.name, id: pin.id });
    expect(input.imageFamily).toBe("computer");
    expect(input.metadata["gateway-image"]).toBe(gatewayImage);
    expect(h.vm.claimWarmStandby).toHaveBeenCalledWith(expect.objectContaining({ image: input.image, imageProject: target }));
    expect(h.reads).toEqual(Array(2).fill(`https://compute.googleapis.com/compute/v1/projects/${target}/global/images/${pin.name}`));
    expect(h.inserted).toEqual([`projects/${target}/global/images/${pin.name}`]);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("fresh Builder selected"));
  });

  it.each([undefined, "{", ...[
    { id: 12 }, { id: "18446744073709551616" }, { name: "../family/other" }, { project: "other-images" },
    { gatewayDigest: pin.edgeDigest }, { edgeDigest: pin.gatewayDigest }, { gatewayDigest: "abc" }, { family: "foreign" },
  ].map(change => JSON.stringify({ ...pin, ...change }))])("uses only the configured family on a miss (%#)", async raw => {
    vi.stubEnv(env, raw);
    const h = harness();
    expect((await h.boot()).image).toBeUndefined();
    expect(h.reads).toEqual([expect.stringMatching(/\/images\/family\/computer$/u)]);
    expect(h.inserted).toEqual(["projects/octogee-test/global/images/computer-family"]);
  });

  it.each<Fixture>([
    { gateway: { desiredRelease: 3 } }, { gateway: { ownerUid: "other" } }, { gateway: { gatewayClass: "shared" } },
    { desired: { payloadHash: "stale" } }, { desired: { gatewayId: "other" } },
    { project: "octogee-images" }, { prewarm: true }, { runtime: { vm: { instanceName: "previous", instanceId: "444", zone: "us-west1-b" } } },
  ])("will not substitute the current deployment for a different or invalid desired release (%#)", async fixture => {
    vi.stubEnv(env, JSON.stringify(pin));
    const h = harness(fixture);
    expect((await h.boot()).image).toBeUndefined();
    expect(h.reads).toHaveLength(1);
  });

  it("requires the actual boot image as well as the desired release", async () => {
    vi.stubEnv(env, JSON.stringify(pin));
    const h = harness();
    expect((await h.boot(gatewayImage.replace(pin.gatewayDigest, pin.edgeDigest))).image).toBeUndefined();
    expect(h.reads).toHaveLength(1);
  });

  it.each([
    () => ({ status: 404 }),
    () => { throw Object.assign(new Error("gone"), { response: { status: 404 } }); },
    () => ({ status: 200, data: { ...ready, name: "different" } }),
    () => ({ status: 200, data: { ...ready, id: "999" } }),
    () => ({ status: 200, data: { ...ready, status: "PENDING" } }),
    () => ({ status: 200, data: { ...ready, deprecated: { state: "DEPRECATED" } } }),
    () => ({ status: 200, data: { ...ready, status: undefined } }),
    (read: number) => read === 1 ? { status: 200, data: ready } : { status: 404 },
    (read: number) => ({ status: 200, data: read === 1 ? ready : { ...ready, id: "999" } }),
  ])("falls back before mutation on stale named image identity or readiness (%#)", async namedImage => {
    vi.stubEnv(env, JSON.stringify(pin));
    const h = harness({ namedImage });
    await h.boot();
    expect(h.inserted).toEqual(["projects/octogee-test/global/images/computer-family"]);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("using family computer"));
  });

  it("accepts an ACTIVE image with deprecation metadata", async () => {
    vi.stubEnv(env, JSON.stringify(pin));
    const h = harness({ namedImage: () => ({ status: 200, data: { ...ready, deprecated: { state: "ACTIVE" } } }) });
    await h.boot();
    expect(h.inserted).toEqual(["projects/octogee-test/global/images/computer-baked-a"]);
  });

  it("reports a Compute authorization failure without trying another image", async () => {
    vi.stubEnv(env, JSON.stringify(pin));
    const h = harness({ namedImage: () => ({ status: 403 }) });
    await expect(h.runtime.ensureVm(gatewayId, gatewayImage, ownerUid, "10.1.2.3")).rejects.toThrow("403");
    expect(h.create).not.toHaveBeenCalled();
    expect(h.reads).toHaveLength(1);
  });

  it("preserves the retained-home image contract", async () => {
    vi.stubEnv(env, JSON.stringify(pin));
    const homeDisk = { projectId: "octogee-test", zone: "us-west1-b", name: "computer-home", id: "777", sizeGb: 30,
      diskType: "pd-ssd", source: "projects/octogee-test/zones/us-west1-b/disks/computer-home" };
    const h = harness({ provisioning: { homeDisk }, namedImage: () => ({ status: 200, data: fallback }) });
    const input = await h.boot();
    expect(input.retainedHome).toMatchObject(homeDisk);
    expect(input.image).toMatchObject({ name: fallback.name, id: fallback.id, homeAdmission: true });
    expect(input.freshBuilder).toBeUndefined();
    expect(h.reads.every(url => !url.endsWith(pin.name))).toBe(true);
  });

  it("keeps checkpoint restoration on the gated family", async () => {
    vi.stubEnv(env, JSON.stringify(pin));
    const homeCheckpoint = { name: "20260905T101500Z.tar.gz", size: 2048, sha256: "a".repeat(64),
      generation: "9007199254740995", coverage: "builder-home-v2", writerProtocol: 3, instanceId: "4242", completedAt: 1500 };
    const h = harness({ provisioning: { homeCheckpoint } });
    const input = await h.boot();
    expect(input.metadata["octogee-home-restore"]).toBe("checkpoint");
    expect(input.image).toBeUndefined();
    expect(h.inserted).toEqual(["projects/octogee-test/global/images/computer-family"]);
  });
});
