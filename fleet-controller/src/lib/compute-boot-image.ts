import type { ComputeRequest, ComputeImageRef, GatewayVmClient, GatewayVmClientDeps, CreateGatewayVmInput } from "./compute-vm.js";

export const COMPUTER_HOME_RESTORE_METADATA_KEY = "octogee-home-restore";

export type NamedComputeImage = ComputeImageRef & { status?: string; deprecated?: boolean };

interface ComputeImage {
  status?: string;
  deprecated?: { state?: string };
  name?: string;
  id?: string;
  labels?: Record<string, string>;
}

class InvalidComputeImage extends Error {}

// An optional cache miss is safe. Permission failures and service errors must remain visible.
export async function readyFreshBuilderImage(
  read: GatewayVmClient["readImage"], pin: ComputeImageRef, project: string,
): Promise<ComputeImageRef | null> {
  try {
    const image = await read(pin.name, project);
    return image.name === pin.name && image.id === pin.id && image.status === "READY" && !image.deprecated
      ? image : null;
  } catch (error) {
    const failure = error as { response?: { status?: number }; code?: number };
    if (error instanceof InvalidComputeImage || (failure?.response?.status ?? failure?.code) === 404) return null;
    throw error;
  }
}

function namedImageStatus(path: string, image: ComputeImage) {
  if (path.startsWith("family/") || !image.status) return {};
  return { status: image.status, deprecated: (image.deprecated?.state ?? "ACTIVE") !== "ACTIVE" };
}

export async function readImageRef(request: ComputeRequest, path: string, project: string): Promise<NamedComputeImage> {
  const res = await request({ url: `https://compute.googleapis.com/compute/v1/projects/${project}/global/images/${path}`, method: "GET" });
  if (res.status === 404) throw new InvalidComputeImage("Compute image not found");
  if (res.status !== 200) throw new Error("Compute image request failed with HTTP " + res.status);
  const image = (res.data ?? {}) as ComputeImage;
  const { name, id } = image;
  if (typeof name !== "string" || !/^[a-z](?:[-a-z0-9]{0,61}[a-z0-9])?$/u.test(name) || typeof id !== "string" || !/^[1-9]\d{0,19}$/u.test(id)) throw new InvalidComputeImage(`image ${project}/${path}: compute returned no valid current image`);
  return {
    name, id,
    ...namedImageStatus(path, image),
    ...(image.labels?.["home-admission"] === "retained-v1" ? { homeAdmission: true as const } : {}),
    ...(image.labels?.["home-restore"] === "gated-v1" ? { restoreGate: true as const } : {}),
  };
}

export async function readFamilyImage(request: ComputeRequest, family: string, project: string): Promise<ComputeImageRef> {
  return readImageRef(request, `family/${family}`, project);
}

export async function imageForCreate(deps: GatewayVmClientDeps, input: CreateGatewayVmInput): Promise<ComputeImageRef> {
  const project = input.imageProject ?? deps.projectId;
  const readImage = (name: string) => readImageRef(deps.request, name, project);
  const pin = input.image;
  if (!pin) return readFamilyImage(deps.request, input.imageFamily, project);
  if (input.freshBuilder && !input.retainedHome && !input.metadata[COMPUTER_HOME_RESTORE_METADATA_KEY]) {
    const ready = await readyFreshBuilderImage(readImage, pin, project);
    if (ready) return ready;
    deps.log(`[gateway-vm] ${input.instanceName}: fresh Builder image changed before insert; using family ${input.imageFamily}`);
    return readFamilyImage(deps.request, input.imageFamily, project);
  }
  const image = await readImage(pin.name);
  if (image.name !== pin.name || image.id !== pin.id) throw new Error("pinned VM image identity changed before creation");
  return image;
}
