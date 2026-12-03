import { describe, expect, it, vi } from "vitest";
import type { GatewayStateReader } from "@octogee/core/gateway-live-release";
import type { FleetRegistryRecord, GatewayRoot } from "@octogee/core/platform-state";
import { releasePayloadHash, type ReleasePayload } from "@octogee/shared/types/gateway-releases";
import { readVerifiedGatewayOpenClawBuild } from "./verified-openclaw-build.js";
import type { SurgePod } from "../surge-user-handoff.js";

const gatewayId = "shared-blue";
const now = 5_000;
const observedAt = now - 100;
const digest = `sha256:${"a".repeat(64)}`;
const openclawSourceSha = "b".repeat(40);
const payload: ReleasePayload = {
  imageRepository: "registry.example/octogee-gateway",
  imageTag: `abcdef0@${digest}`,
  openclawSourceSha,
  profileImages: { isolated: { imageRepository: "registry.example/octogee-gateway-builder", imageTag: `abcdef0@sha256:${"c".repeat(64)}` } },
  gatewayEdgeImage: { imageRepository: "registry.example/gateway-edge", imageTag: `abcdef0@sha256:${"d".repeat(64)}` },
};

function fixture() {
  const root = { gatewayId, desiredRelease: 2, liveRelease: 2, desiredStatus: "running", gatewayClass: "shared" } as GatewayRoot;
  const runtime = {
    gatewayId, release: 2, lifecycle: "serving", runtime: "cluster",
    openclawHealthyBuild: openclawSourceSha,
    heartbeat: { status: "ready", version: "abcdef0", lastHeartbeatAt: observedAt },
  } as FleetRegistryRecord;
  const pod: SurgePod = {
    uid: "pod-uid", name: "gateway-pod", podIP: "10.0.0.2", ready: true,
    terminating: false, crashLooping: false, gatewayContainerRunning: true,
    image: `${payload.imageRepository}:${payload.imageTag}`,
  };
  const store = {
    gateways: {
      roots: { get: vi.fn(async () => root) },
      releases: { get: vi.fn(async () => ({ gatewayId, release: 2, payload })) },
    },
    fleetRegistry: { get: vi.fn(async () => runtime) },
  } as unknown as GatewayStateReader;
  const listClusterPods = vi.fn(async () => ({ observedPodUids: [pod.uid], pods: [pod] }));
  const read = () => readVerifiedGatewayOpenClawBuild(store, gatewayId, 2, { listClusterPods, now });
  return { root, runtime, pod, listClusterPods, read };
}

describe("verified gateway OpenClaw build", () => {
  it("binds runtime evidence to the immutable release payload", async () => {
    const h = fixture();
    await expect(h.read()).resolves.toEqual({ release: 2, imageDigest: digest, isolatedImageDigest: `sha256:${"c".repeat(64)}`, openclawSourceSha, payloadHash: releasePayloadHash(payload) });
  });

  it("uses the running container ID for evidence and rejects a reported immutable mismatch", async () => {
    const h = fixture();
    h.pod.observedGatewayImage = `docker-pullable://${payload.imageRepository}@${digest}`;
    await expect(h.read()).resolves.toMatchObject({ observedImageReference: `${payload.imageRepository}@${digest}` });
    h.pod.observedGatewayImage = `${payload.imageRepository}@sha256:${"c".repeat(64)}`;
    await expect(h.read()).resolves.toBeNull();
  });

  it.each([
    (h: ReturnType<typeof fixture>) => Object.assign(h.root, { desiredRelease: 3 }),
    (h: ReturnType<typeof fixture>) => Object.assign(h.runtime, { openclawHealthyBuild: "c".repeat(40) }),
    (h: ReturnType<typeof fixture>) => { h.pod.image = `${payload.imageRepository}:abcdef0@sha256:${"c".repeat(64)}`; },
    (h: ReturnType<typeof fixture>) => { delete h.pod.gatewayContainerRunning; },
    (h: ReturnType<typeof fixture>) => { h.pod.ready = false; },
    (h: ReturnType<typeof fixture>) => { h.listClusterPods.mockResolvedValue({ observedPodUids: [h.pod.uid, "other"], pods: [h.pod] }); },
  ])("rejects inconsistent or ambiguous pod proof", async change => {
    const h = fixture();
    change(h);
    await expect(h.read()).resolves.toBeNull();
  });

  it("proves VM workload image digests on the current boot", async () => {
    const h = fixture();
    const isolated = payload.profileImages!;
    if (!("isolated" in isolated)) throw new Error("isolated image is required");
    Object.assign(h.root, { gatewayClass: "isolated", imageProfile: "isolated" });
    const observed = {
      instanceId: "42", observedAt, containers: Object.entries({ gateway: isolated.isolated, "gateway-edge": payload.gatewayEdgeImage! })
        .map(([name, image]) => ({
          name, running: true, imageReference: `${image.imageRepository}:${image.imageTag}`,
          digests: [`${image.imageRepository}@${image.imageTag.split("@")[1]}`],
        })),
    };
    Object.assign(h.runtime, { runtime: "gce-vm", vm: { status: "RUNNING", instanceId: "42", startedAt: now - 500 }, vmImages: observed });
    await expect(h.read()).resolves.toMatchObject({ release: 2, imageDigest: digest, openclawSourceSha });
    expect(h.listClusterPods).not.toHaveBeenCalled();
    observed.instanceId = "41";
    await expect(h.read()).resolves.toBeNull();
  });
});
