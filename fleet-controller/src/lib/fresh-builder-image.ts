import { MalformedRecordError, type GatewayRoot, type PlatformStateStore, type PlatformUserRecord, type FleetRegistryVmFields } from "@octogee/core/platform-state";
import { isReleasePayload, releasePayloadHash } from "@octogee/shared/types/gateway-releases";
import { gatewayImageIn } from "../converge-gateway.js";
import { readyFreshBuilderImage } from "./compute-boot-image.js";
import type { CreateGatewayVmInput, GatewayVmClient } from "./compute-vm.js";

type FreshBuilderImage = {
  project: string;
  name: string;
  id: string;
  gatewayDigest: string;
  edgeDigest: string;
};

const digest = /^sha256:[0-9a-f]{64}$/u;
const projectId = /^[a-z][a-z0-9-]{4,28}[a-z0-9]$/u;
const imageName = /^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$/u;

function validImageId(id: unknown): id is string {
  return typeof id === "string" && /^[1-9]\d{0,19}$/u.test(id) && BigInt(id) <= 18446744073709551615n;
}

function parseFreshBuilderImage(raw: string): FreshBuilderImage | null {
  let value: unknown;
  try {
    value = JSON.parse(raw);
  } catch {
    return null;
  }
  if (!value || typeof value !== "object" || Object.keys(value).length !== 5) return null;
  const { project, name, id, gatewayDigest, edgeDigest } = value as Record<string, unknown>;
  if (typeof project !== "string" || !projectId.test(project) ||
      typeof name !== "string" || !imageName.test(name) ||
      !validImageId(id)) return null;
  if (typeof gatewayDigest !== "string" || !digest.test(gatewayDigest) ||
      typeof edgeDigest !== "string" || !digest.test(edgeDigest)) return null;
  return { project, name, id, gatewayDigest, edgeDigest };
}

async function matchesRelease(store: PlatformStateStore, root: GatewayRoot, image: string, pin: FreshBuilderImage) {
  const release = await store.gateways.releases.get(root.gatewayId, root.desiredRelease).catch((error: unknown) => {
    if (error instanceof MalformedRecordError) return null;
    throw error;
  });
  if (!release || release.gatewayId !== root.gatewayId || release.release !== root.desiredRelease ||
      !isReleasePayload(release.payload) || release.payloadHash !== releasePayloadHash(release.payload)) return false;
  const builder = gatewayImageIn(root, release.payload);
  return builder && image === `${builder.imageRepository}:${builder.imageTag}` &&
    builder.imageTag.endsWith(`@${pin.gatewayDigest}`) &&
    release.payload.gatewayEdgeImage?.imageTag.endsWith(`@${pin.edgeDigest}`);
}

// A missing VM can also mean a retained computer is being replaced. Never
// turn one of those operations into a first boot when the instance disappears.
export function freshBuilderRoot(
  root: GatewayRoot | null, owner: PlatformUserRecord | null, runtime: FleetRegistryVmFields | undefined, prewarming: boolean,
): GatewayRoot | null {
  if (!owner || prewarming || runtime?.vm || runtime?.vmHome?.restoreCheckpoint) return null;
  if (owner.home.computer || owner.home.homeArchive || owner.home.homeDisk ||
      owner.fences.computerRecovery || owner.fences.restoreFence) return null;
  return root;
}

type SelectorDeps = {
  store: PlatformStateStore;
  vm: Pick<GatewayVmClient, "readImage">;
  computeProjectId?: string;
  log: (message: string) => void;
};

export async function freshBuilderInput(
  deps: SelectorDeps, root: GatewayRoot, input: CreateGatewayVmInput,
): Promise<CreateGatewayVmInput> {
  const raw = process.env.OCTOGEE_FRESH_BUILDER_IMAGE;
  if (!raw || input.image || input.retainedHome || root.imageProfile === "standard") return input;
  const fallback = (reason: string) => {
    deps.log(`[vm-gateway-runtime] ${root.gatewayId}: fresh Builder using family ${input.imageFamily} (${reason})`);
    return input;
  };
  const pin = parseFreshBuilderImage(raw);
  if (!pin) return fallback("invalid image configuration");
  if (pin.project !== (input.imageProject ?? deps.computeProjectId)) return fallback("different image project");
  const image = input.metadata["gateway-image"];
  if (!image.endsWith(`@${pin.gatewayDigest}`) || !await matchesRelease(deps.store, root, image, pin)) {
    return fallback("release mismatch");
  }
  if (!await readyFreshBuilderImage(deps.vm.readImage, pin, pin.project)) return fallback("image missing or stale");
  deps.log(`[vm-gateway-runtime] ${root.gatewayId}: fresh Builder selected ${pin.project}/${pin.name} id=${pin.id}`);
  return { ...input, image: { name: pin.name, id: pin.id }, imageProject: pin.project, freshBuilder: true };
}
