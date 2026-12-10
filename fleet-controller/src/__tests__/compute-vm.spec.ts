import { describe, it, expect, vi } from "vitest";
import {
  COMPUTER_HOME_RESTORE_METADATA_KEY,
  ComputeOperationError,
  createGatewayVmClient,
  warmStandbyInsertBody,
  warmVmPoolSize,
  WARM_CLAIMED_KEY,
  WARM_POOL_CLAIMED_VALUE,
  WARM_POOL_LABEL_KEY,
  WARM_POOL_STANDBY_VALUE,
  ephemeralComputeWriterExcluded,
  instanceInsertBody,
  type ComputeRequest,
  type CreateGatewayVmInput,
} from "../lib/compute-vm";
import { readComputeInstanceTermination } from "../lib/compute-instance-termination.js";

const IMAGE = { name: "octogee-computer-20260927", id: "222" };

const BASE = "https://compute.googleapis.com/compute/v1/projects/octogee-test";

const input: CreateGatewayVmInput = {
  instanceName: "octogee-gw-b-mama-3-abc-hobby",
  zones: ["us-west1-b"],
  machineType: "n2-standard-4",
  imageFamily: "octogee-computer",
  diskSizeGb: 40, bootDiskType: "pd-ssd", homeDiskSizeGb: 20,
  provisioningModel: "SPOT",
  desktop: "omarchy",
  serviceAccountEmail: "octogee-gw-b-mama-3-abc-hobby@octogee-test.iam.gserviceaccount.com",
  subnetwork: "regions/us-west1/subnetworks/octogee-gateways",
  labels: { "octogee-gateway-id": "b-mama-3-abc-hobby", "octogee-owner-uid": "owner-a", purpose: "octogee-computer" },
  metadata: { "gateway-id": "b-mama-3-abc-hobby", "octogee-environment": "test" },
};

type Call = { url: string; method: string; body?: unknown };

function fakeCompute(script: (call: Call, calls: Call[]) => { status: number; data?: unknown } | Error, image: (typeof IMAGE & { labels?: Record<string, string> }) | null = IMAGE) {
  const calls: Call[] = [];
  const request: ComputeRequest = vi.fn(async (call: Call) => {
    calls.push(call);
    if (image && call.method === "GET" && call.url.includes("/images/family/")) return { status: 200, data: image };
    const out = script(call, calls);
    if (out instanceof Error) throw out;
    return out;
  });
  return { request, calls };
}

function http(status: number): Error {
  return Object.assign(new Error(`http ${status}`), { response: { status } });
}

function clientWith(request: ComputeRequest, journalProvisioningModel?: Parameters<typeof createGatewayVmClient>[0]["journalProvisioningModel"]) {
  const log = vi.fn();
  let clock = 0;
  const client = createGatewayVmClient({
    request,
    journalProvisioningModel,
    projectId: "octogee-test",
    log,
    wait: async () => { clock += 1_000; },
    now: () => clock,
    operationTimeoutMs: 10_000,
    pollIntervalMs: 1_000,
  });
  return { client, log };
}

const instance = (overrides: Record<string, unknown> = {}) => ({
  status: 200,
  data: {
    id: "1234567890",
    name: input.instanceName,
    status: "RUNNING",
    networkInterfaces: [{ networkIP: "10.138.0.9" }],
    scheduling: { provisioningModel: "SPOT" },
    ...overrides,
  },
});

describe("ephemeral Compute writer exclusion", () => {
  const node = { providerId: "gce://octogee-test/us-west1-b/spot-node", instanceId: "170" };
  const instance = { projectId: "octogee-test", zone: "us-west1-b", name: "spot-node", instanceId: "170" };
  const window = { since: Date.parse("2026-11-24T01:00:00Z"), through: Date.parse("2026-11-24T02:00:00Z") };
  const event = {
    logName: "projects/octogee-test/logs/cloudaudit.googleapis.com%2Fsystem_event",
    timestamp: "2026-11-24T01:30:00.123Z",
    resource: { type: "gce_instance", labels: { project_id: "octogee-test", zone: "us-west1-b", instance_id: "170" } },
    protoPayload: { serviceName: "compute.googleapis.com", methodName: "compute.instances.preempted",
      resourceName: "projects/octogee-test/zones/us-west1-b/instances/spot-node", status: { message: "Instance was preempted." } },
  };
  const deletion = {
    ...event, logName: "projects/octogee-test/logs/cloudaudit.googleapis.com%2Factivity",
    operation: { last: true }, protoPayload: { ...event.protoPayload, methodName: "v1.compute.instances.delete",
      resourceName: "projects/1066043548451/zones/us-west1-b/instances/spot-node", status: {} },
  };

  it.each([
    { response: { status: 200, data: { id: "170", status: "TERMINATED" } }, excluded: false },
    { response: { status: 200, data: { id: "450", status: "RUNNING" } }, excluded: true },
    { response: { status: 200, data: {} }, excluded: false },
    { response: http(404), excluded: false },
  ])("checks the observed zone and immutable instance identity (%o)", async ({ response, excluded }) => {
    const { request, calls } = fakeCompute(() => response);
    const { client } = clientWith(request);
    await expect(ephemeralComputeWriterExcluded("octogee-test", client, node)).resolves.toBe(excluded);
    expect(calls).toEqual([{ method: "GET", url: `${BASE}/zones/us-west1-b/instances/spot-node` }]);
  });

  it("refuses foreign project evidence and surfaces provider uncertainty", async () => {
    const { request, calls } = fakeCompute(() => http(503));
    const { client } = clientWith(request);
    await expect(ephemeralComputeWriterExcluded("other-project", client, node)).resolves.toBe(false);
    expect(calls).toEqual([]);
    await expect(ephemeralComputeWriterExcluded("octogee-test", client, node)).rejects.toThrow("http 503");
  });

  it("excludes a missing Autopilot node only after reading its positive provider event", async () => {
    const { request, calls } = fakeCompute(call => call.method === "GET" ? http(404) : { status: 200, data: { entries: [event] } });
    const { client } = clientWith(request);
    await expect(ephemeralComputeWriterExcluded("octogee-test", client, node,
      candidate => readComputeInstanceTermination(request, candidate, window))).resolves.toBe(true);
    expect(calls[1]).toMatchObject({ url: "https://logging.googleapis.com/v2/entries:list", method: "POST", body: {
      resourceNames: ["projects/octogee-test"], orderBy: "timestamp desc",
      filter: expect.stringContaining('resource.labels.instance_id="170"'),
    } });
  });

  it.each([
    ["a different immutable ID", { ...event, resource: { ...event.resource, labels: { ...event.resource.labels, instance_id: "171" } } }],
    ["a preemption before allocation", { ...event, timestamp: "2026-11-23T23:30:00Z" }],
    ["a preemption after the observation", { ...event, timestamp: "2026-11-24T02:02:00Z" }],
    ["an application log", { ...event, logName: "projects/octogee-test/logs/application" }],
    ["a different Compute event", { ...event, protoPayload: { ...event.protoPayload, methodName: "compute.instances.preempt" } }],
    ["a failed event", { ...event, protoPayload: { ...event.protoPayload, status: { code: 7 } } }],
    ["a different named instance", { ...event, protoPayload: { ...event.protoPayload, resourceName: `${event.protoPayload.resourceName}-other` } }],
    ["a started deletion", { ...deletion, operation: { first: true } }],
    ["a failed completed deletion", { ...deletion, protoPayload: { ...deletion.protoPayload, status: { code: 7 } } }],
    ["a malformed event", null],
  ])("refuses %s as preemption evidence", async (_description, candidate) => {
    const request = vi.fn(async () => ({ status: 200, data: { entries: [candidate] } }));
    await expect(readComputeInstanceTermination(request, instance, window)).resolves.toBe(false);
  });

  it("accepts the confirmed deletion of the exact old instance during active migration", async () => {
    const request = vi.fn(async () => ({ status: 200, data: { entries: [deletion] } }));
    await expect(readComputeInstanceTermination(request, instance, window)).resolves.toBe(true);
    expect(request).toHaveBeenCalledWith(expect.objectContaining({ body: expect.objectContaining({
      filter: expect.stringContaining('operation.last=true'),
    }) }));
  });

  it("reports unavailable provider audit evidence to the caller", async () => {
    const request = vi.fn(async () => ({ status: 503 }));
    await expect(readComputeInstanceTermination(request, instance, window)).rejects.toThrow("audit lookup returned HTTP 503");
  });
});


describe("instanceInsertBody", () => {
  it("retains an owned home disk independently of the disposable boot disk", () => {
    const body = instanceInsertBody("octogee-test", { ...input, homeDiskSizeGb: 10 }, "us-west1-b", "SPOT", IMAGE) as Record<string, any>;
    expect(body.disks[0].autoDelete).toBe(true);
    expect(body.disks[1]).toMatchObject({ autoDelete: false,
      initializeParams: { diskSizeGb: "10", diskType: "zones/us-west1-b/diskTypes/pd-balanced",
        labels: { "octogee-owner-uid": "owner-a", "octogee-storage": "customer-home" } } });
  });

  it("creates the boot disk with the tier's disk type", () => {
    expect((instanceInsertBody("octogee-test", input, "us-west1-b", "SPOT", IMAGE) as Record<string, any>).disks[0].initializeParams.diskType)
      .toBe("zones/us-west1-b/diskTypes/pd-ssd");
    expect((instanceInsertBody("octogee-test", { ...input, bootDiskType: "pd-balanced" }, "us-west1-b", "SPOT", IMAGE) as Record<string, any>).disks[0].initializeParams.diskType)
      .toBe("zones/us-west1-b/diskTypes/pd-balanced");
  });

  it("refuses a VM without an owner", () => {
    const { "octogee-owner-uid": _owner, ...unowned } = input.labels;
    expect(() => instanceInsertBody("octogee-test", { ...input, labels: unowned }, "us-west1-b", "SPOT", IMAGE)).toThrow(/owner-uid/);
  });

  it("renders a Spot VM from a selected named image with no external IP and the gateway identity", () => {
    const body = instanceInsertBody("octogee-test", input, "us-west1-b", "SPOT", IMAGE) as Record<string, any>;
    expect(body.name).toBe(input.instanceName);
    expect(body.machineType).toBe("zones/us-west1-b/machineTypes/n2-standard-4");
    expect(body.disks[0].initializeParams.sourceImage).toBe("projects/octogee-test/global/images/octogee-computer-20260927");
    expect(body.disks[0].initializeParams.diskSizeGb).toBe("40");
    expect(body.disks[0].autoDelete).toBe(true);
    expect(body.disks[1]).toEqual({
      boot: false,
      autoDelete: false,
      deviceName: "octogee-home",
      initializeParams: {
        diskName: `${input.instanceName}-home`,
        diskSizeGb: "20",
        diskType: "zones/us-west1-b/diskTypes/pd-balanced",
        labels: { "octogee-owner-uid": "owner-a", "octogee-storage": "customer-home" },
      },
    });
    expect(body.networkInterfaces).toEqual([{ subnetwork: input.subnetwork }]);
    expect(body.serviceAccounts).toEqual([
      {
        email: input.serviceAccountEmail,
        scopes: ["https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"],
      },
    ]);
    expect(body.scheduling).toEqual({
      provisioningModel: "SPOT",
      instanceTerminationAction: "STOP",
      automaticRestart: false,
      onHostMaintenance: "TERMINATE",
    });
    expect(body.labels).toEqual(input.labels);
    expect(body.tags).toEqual({ items: ["octogee-computer"] });
    expect(body.metadata.items).toEqual([
      { key: "gateway-id", value: "b-mama-3-abc-hobby" },
      { key: "octogee-environment", value: "test" },
    ]);
  });

  it("sources the image from another project when the spec names one", () => {
    const body = instanceInsertBody("octogee", { ...input, imageProject: "octogee-test" }, "us-west1-b", "SPOT", IMAGE) as Record<string, any>;
    expect(body.disks[0].initializeParams.sourceImage).toBe("projects/octogee-test/global/images/octogee-computer-20260927");
  });

  it("renders on-demand scheduling for STANDARD", () => {
    const body = instanceInsertBody("octogee-test", input, "us-west1-b", "STANDARD", IMAGE) as Record<string, any>;
    expect(body.scheduling).toEqual({ provisioningModel: "STANDARD", automaticRestart: true, onHostMaintenance: "MIGRATE" });
  });
});

describe("createGatewayVmClient.create", () => {
  it("inserts, waits for the zone operation, and describes the instance", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST" && call.url === `${BASE}/zones/us-west1-b/instances`) {
        return { status: 200, data: { name: "op-1", status: "RUNNING" } };
      }
      if (call.url === `${BASE}/zones/us-west1-b/operations/op-1`) {
        return { status: 200, data: { name: "op-1", status: calls.length >= 3 ? "DONE" : "RUNNING" } };
      }
      if (call.method === "GET" && call.url === `${BASE}/zones/us-west1-b/instances/${input.instanceName}`) {
        return instance();
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client } = clientWith(request);

    const result = await client.create(input);

    expect(result.alreadyExisted).toBe(false);
    expect(result.fellBackToStandard).toBe(false);
    expect(result.provisioningModel).toBe("SPOT");
    expect(result.description).toEqual({
      machineType: null,      name: input.instanceName,
      zone: "us-west1-b",
      status: "RUNNING",
      instanceId: "1234567890",
      internalIp: "10.138.0.9",
      provisioningModel: "SPOT",
      gatewayId: null,
      labels: {},
      metadata: {},
      lastStartedAt: null,
      serviceAccounts: [],
    });
    expect(calls.filter((c) => c.method === "POST")).toHaveLength(1);
  });

  it("creates a checkpoint-restoring computer only from an image whose boot keeps writers off until the restore admits them", async () => {
    const restoring = { ...input, metadata: { ...input.metadata, [COMPUTER_HOME_RESTORE_METADATA_KEY]: "checkpoint" } };
    const script = (call: Call) => {
      if (call.method === "POST") return { status: 200, data: { name: "op-1", status: "DONE" } };
      if (call.method === "GET" && call.url.endsWith(`/instances/${input.instanceName}`)) return instance();
      return new Error(`unexpected ${call.method} ${call.url}`);
    };
    for (const labels of [undefined, { "home-restore": "ungated" }]) {
      const ungated = fakeCompute(script, { ...IMAGE, ...(labels ? { labels } : {}) });
      await expect(clientWith(ungated.request).client.create(restoring)).rejects.toThrow(/does not gate .* writers .* checkpoint restore/);
      expect(ungated.calls.filter((c) => c.method === "POST")).toEqual([]);
    }

    const gated = fakeCompute(script, { ...IMAGE, labels: { "home-restore": "gated-v1" } });
    await expect(clientWith(gated.request).client.create(restoring)).resolves.toMatchObject({ alreadyExisted: false });
    const plain = fakeCompute(script);
    await expect(clientWith(plain.request).client.create(input)).resolves.toMatchObject({ alreadyExisted: false });
  });

  it("falls back to on-demand when the zone has no Spot capacity", async () => {
    const posts: unknown[] = [];
    const { request } = fakeCompute((call) => {
      if (call.method === "POST" && call.url.endsWith("/instances")) {
        posts.push(call.body);
        return { status: 200, data: { name: `op-${posts.length}`, status: "RUNNING" } };
      }
      if (call.url.endsWith("/operations/op-1")) {
        return {
          status: 200,
          data: { name: "op-1", status: "DONE", error: { errors: [{ code: "ZONE_RESOURCE_POOL_EXHAUSTED", message: "no spot" }] } },
        };
      }
      if (call.url.endsWith("/operations/op-2")) return { status: 200, data: { name: "op-2", status: "DONE" } };
      if (call.method === "GET" && call.url.endsWith(`/instances/${input.instanceName}`)) {
        return instance({ scheduling: { provisioningModel: "STANDARD" } });
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client, log } = clientWith(request);

    const result = await client.create(input);

    expect(posts).toHaveLength(2);
    expect((posts[0] as any).scheduling.provisioningModel).toBe("SPOT");
    expect((posts[1] as any).scheduling.provisioningModel).toBe("STANDARD");
    expect(result.fellBackToStandard).toBe(true);
    expect(result.provisioningModel).toBe("STANDARD");
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/SPOT capacity exhausted in us-west1-b; retrying on-demand in us-west1-b/));
  });

  it("does not fall back for an on-demand request that fails, and surfaces the code", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: "op-1", status: "RUNNING" } };
      if (call.url.endsWith("/operations/op-1")) {
        return { status: 200, data: { name: "op-1", status: "DONE", error: { errors: [{ code: "QUOTA_EXCEEDED", message: "cpus" }] } } };
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client } = clientWith(request);

    await expect(client.create({ ...input, provisioningModel: "STANDARD" })).rejects.toBeInstanceOf(ComputeOperationError);
    await expect(client.create({ ...input, provisioningModel: "STANDARD" })).rejects.toThrow(/QUOTA_EXCEEDED: cpus/);
    expect(calls.filter((c) => c.method === "POST")).toHaveLength(2);
  });

  it("reuses an existing instance when insert returns 409", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST") return http(409);
      if (call.method === "GET" && call.url.endsWith(`/instances/${input.instanceName}`)) return instance({ status: "TERMINATED" });
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client, log } = clientWith(request);

    const result = await client.create(input);

    expect(result.alreadyExisted).toBe(true);
    expect(result.description.status).toBe("TERMINATED");
    expect(calls.filter((c) => c.method === "POST")).toHaveLength(1);
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/already exists in us-west1-b \(TERMINATED\)/));
  });

  it("fails loudly when the operation never finishes", async () => {
    const { request } = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: "op-1", status: "RUNNING" } };
      if (call.url.endsWith("/operations/op-1")) return { status: 200, data: { name: "op-1", status: "RUNNING" } };
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client } = clientWith(request);

    await expect(client.create(input)).rejects.toThrow(/did not finish within 10000ms/);
  });
});

describe("createGatewayVmClient lifecycle", () => {
  it("reads the attached service account and scopes for reuse", async () => {
    const serviceAccounts = [{ email: input.serviceAccountEmail, scopes: ["old-scope"] }];
    const { request } = fakeCompute(() => instance({ serviceAccounts }));
    expect((await clientWith(request).client.describe(input.instanceName, "us-west1-b"))?.serviceAccounts).toEqual(serviceAccounts);
  });

  it("sets the VM identity and waits for Compute to finish before returning", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: "identity", status: "RUNNING" } };
      return { status: 200, data: { name: "identity", status: "DONE" } };
    });
    await clientWith(request).client.setServiceAccount(input.instanceName, "us-west1-b", input.serviceAccountEmail);
    expect(calls).toEqual([
      { url: `${BASE}/zones/us-west1-b/instances/${input.instanceName}/setServiceAccount`, method: "POST", body: {
        email: input.serviceAccountEmail,
        scopes: ["https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"],
      } },
      { url: `${BASE}/zones/us-west1-b/operations/identity`, method: "GET" },
    ]);
  });

  it("describe returns null for a missing instance", async () => {
    const { request } = fakeCompute(() => http(404));
    const { client } = clientWith(request);
    expect(await client.describe("octogee-gw-nope", "us-west1-b")).toBeNull();
  });

  it("stop and start post the lifecycle verb and wait for the operation", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: `op-${call.url.split("/").pop()}`, status: "DONE" } };
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client } = clientWith(request);

    await client.stop(input.instanceName, "us-west1-b");
    await client.start(input.instanceName, "us-west1-b");

    expect(calls.map((c) => c.url)).toEqual([
      `${BASE}/zones/us-west1-b/instances/${input.instanceName}/stop`,
      `${BASE}/zones/us-west1-b/instances/${input.instanceName}/start`,
    ]);
  });

  it("suspend and resume post the lifecycle verb and wait for the operation", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: `op-${call.url.split("/").pop()}`, status: "RUNNING" } };
      if (call.url.includes("/operations/op-")) return { status: 200, data: { name: call.url.split("/").pop(), status: "DONE" } };
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client } = clientWith(request);

    await client.suspend(input.instanceName, "us-west1-b");
    expect(await client.resume(input.instanceName, "us-west1-b")).toEqual({ fellBackToStandard: false });

    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      `POST ${BASE}/zones/us-west1-b/instances/${input.instanceName}/suspend`,
      `GET ${BASE}/zones/us-west1-b/operations/op-suspend`,
      `POST ${BASE}/zones/us-west1-b/instances/${input.instanceName}/resume`,
      `GET ${BASE}/zones/us-west1-b/operations/op-resume`,
    ]);
  });

  it("delete is idempotent on 404 and reports whether anything was deleted", async () => {
    const present = fakeCompute((call) => {
      if (call.method === "DELETE") return { status: 200, data: { name: "op-del", status: "DONE" } };
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const absent = fakeCompute(() => http(404));

    expect(await clientWith(present.request).client.delete(input.instanceName, "us-west1-b")).toBe(true);
    expect(await clientWith(absent.request).client.delete(input.instanceName, "us-west1-b")).toBe(false);
    expect(present.calls[0]).toMatchObject({ method: "DELETE", url: `${BASE}/zones/us-west1-b/instances/${input.instanceName}` });
  });

  it("describe reads the bound gateway id from instance metadata", async () => {
    const { request } = fakeCompute(() => instance({ metadata: { items: [{ key: "gateway-id", value: "b-x" }, { key: "gateway-image", value: "img" }] } }));
    const { client } = clientWith(request);
    expect((await client.describe(input.instanceName, "us-west1-b"))?.gatewayId).toBe("b-x");
  });

  it("start reschedules a stopped Spot VM on-demand when Spot capacity is exhausted, and only then", async () => {
    const posts: Call[] = [];
    const { request } = fakeCompute((call) => {
      if (call.method === "POST") {
        posts.push(call);
        return { status: 200, data: { name: `op-${posts.length}`, status: "RUNNING" } };
      }
      if (call.url.endsWith("/operations/op-1")) {
        return { status: 200, data: { name: "op-1", status: "DONE", error: { errors: [{ code: "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", message: "no spot" }] } } };
      }
      if (call.url.endsWith(`/instances/${input.instanceName}`)) return instance({ status: "TERMINATED" });
      if (call.url.includes("/operations/op-")) return { status: 200, data: { name: call.url.split("/").pop(), status: "DONE" } };
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const journal = vi.fn<NonNullable<Parameters<typeof createGatewayVmClient>[0]["journalProvisioningModel"]>>(async (_input, action) => action());
    const { client, log } = clientWith(request, journal);

    const result = await client.start(input.instanceName, "us-west1-b");

    expect(result).toEqual({ fellBackToStandard: true });
    expect(posts.map((c) => c.url.split("/").pop())).toEqual(["start", "setScheduling", "start"]);
    expect(posts[1].body).toEqual({ provisioningModel: "STANDARD", automaticRestart: true, onHostMaintenance: "MIGRATE" });
    expect(journal).toHaveBeenCalledExactlyOnceWith({ instanceName: input.instanceName, provisioningModel: "STANDARD", zone: "us-west1-b" }, expect.any(Function));
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/spot capacity exhausted .* restarting on-demand/));

    const other = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: "op-q", status: "RUNNING" } };
      if (call.url.endsWith("/operations/op-q")) {
        return { status: 200, data: { name: "op-q", status: "DONE", error: { errors: [{ code: "QUOTA_EXCEEDED", message: "cpus" }] } } };
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    await expect(clientWith(other.request).client.start(input.instanceName, "us-west1-b")).rejects.toThrow(/QUOTA_EXCEEDED/);
    expect(other.calls.filter((c) => c.method === "POST")).toHaveLength(1);
  });

  it("resume stops and restarts when Spot capacity is exhausted on resume, and only then", async () => {
    const posts: Call[] = [];
    const exhausted = { status: "DONE", error: { errors: [{ code: "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", message: "no spot" }] } };
    const { request } = fakeCompute((call) => {
      if (call.method === "POST") {
        posts.push(call);
        return { status: 200, data: { name: `op-${posts.length}`, status: "RUNNING" } };
      }
      if (call.url.endsWith("/operations/op-1") || call.url.endsWith("/operations/op-3")) {
        return { status: 200, data: { name: call.url.split("/").pop(), ...exhausted } };
      }
      if (call.url.endsWith(`/instances/${input.instanceName}`)) return instance({ status: posts.length === 1 ? "SUSPENDED" : "TERMINATED" });
      if (call.url.includes("/operations/op-")) return { status: 200, data: { name: call.url.split("/").pop(), status: "DONE" } };
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client, log } = clientWith(request);

    const result = await client.resume(input.instanceName, "us-west1-b");

    expect(result).toEqual({ fellBackToStandard: true });
    expect(posts.map((c) => c.url.split("/").pop())).toEqual(["resume", "stop", "start", "setScheduling", "start"]);
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/spot capacity exhausted .* on resume; stopping and restarting/));

    const other = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: "op-q", status: "RUNNING" } };
      if (call.url.endsWith("/operations/op-q")) {
        return { status: 200, data: { name: "op-q", status: "DONE", error: { errors: [{ code: "QUOTA_EXCEEDED", message: "cpus" }] } } };
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    await expect(clientWith(other.request).client.resume(input.instanceName, "us-west1-b")).rejects.toThrow(/QUOTA_EXCEEDED/);
    expect(other.calls.filter((c) => c.method === "POST")).toHaveLength(1);
  });

  it.each(["start", "resume"] as const)("leaves capacity errors on a Standard %s to the caller", async (action) => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method === "POST") return { status: 200, data: { name: "op-capacity", status: "RUNNING" } };
      if (call.url.endsWith("/operations/op-capacity")) {
        return { status: 200, data: { name: "op-capacity", status: "DONE", error: { errors: [{ code: "ZONE_RESOURCE_POOL_EXHAUSTED", message: "no on-demand capacity" }] } } };
      }
      if (call.url.endsWith(`/instances/${input.instanceName}`)) {
        return instance({ status: action === "start" ? "TERMINATED" : "SUSPENDED", scheduling: { provisioningModel: "STANDARD" } });
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });

    await expect(clientWith(request).client[action](input.instanceName, "us-west1-b")).rejects.toThrow(/ZONE_RESOURCE_POOL_EXHAUSTED/);
    expect(calls.filter((call) => call.method === "POST").map((call) => call.url.split("/").pop())).toEqual([action]);
  });

  it("find locates a VM by name across zones and refuses an ambiguous answer", async () => {
    const aggregated = (zones: string[]) => ({
      status: 200,
      data: {
        items: Object.fromEntries([
          ...zones.map((zone) => [`zones/${zone}`, { instances: [{ ...instance().data, zone: `https://www.googleapis.com/compute/v1/projects/octogee-test/zones/${zone}`, status: "TERMINATED" }] }]),
          ["zones/us-east1-b", { warning: { code: "NO_RESULTS_ON_PAGE" } }],
        ]),
      },
    });
    const one = fakeCompute((call) => (call.method === "GET" && call.url.includes("/aggregated/instances?") ? aggregated(["us-west1-b"]) : new Error(`unexpected ${call.url}`)));
    const found = await clientWith(one.request).client.find(input.instanceName);
    expect(found).toMatchObject({ name: input.instanceName, zone: "us-west1-b", status: "TERMINATED", instanceId: "1234567890" });
    expect(one.calls[0].url).toBe(`${BASE}/aggregated/instances?filter=${encodeURIComponent(`name = "${input.instanceName}"`)}`);

    const none = fakeCompute(() => ({ status: 200, data: { items: { "zones/us-west1-b": { warning: { code: "NO_RESULTS_ON_PAGE" } } } } }));
    expect(await clientWith(none.request).client.find(input.instanceName)).toBeNull();

    const two = fakeCompute(() => aggregated(["us-west1-b", "us-central1-a"]));
    await expect(clientWith(two.request).client.find(input.instanceName)).rejects.toThrow(/2 instances named/);
  });

  it("bind replaces the labels and merges the metadata under the current fingerprints", async () => {
    const posts: Call[] = [];
    const { request } = fakeCompute((call) => {
      if (call.method === "GET" && call.url.endsWith(`/instances/${input.instanceName}`)) {
        return instance({
          labelFingerprint: "lf-1",
          labels: { "octogee-gateway-id": "b-old", purpose: "octogee-computer" },
          metadata: { fingerprint: "mf-1", items: [{ key: "gateway-id", value: "b-old" }, { key: "ssh-keys", value: "chris:ssh-ed25519 AAA" }] },
        });
      }
      if (call.method === "POST") {
        posts.push(call);
        return { status: 200, data: { name: `op-${posts.length}`, status: "DONE" } };
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    const { client } = clientWith(request);

    await client.bind(input.instanceName, "us-west1-b", {
      labels: { "octogee-gateway-id": "b-new", purpose: "octogee-computer" },
      metadata: { "gateway-id": "b-new", "gateway-image": "img:2" },
    });

    expect(posts.map((c) => c.url.split("/").pop())).toEqual(["setLabels", "setMetadata"]);
    expect(posts[0].body).toEqual({ labelFingerprint: "lf-1", labels: { "octogee-gateway-id": "b-new", purpose: "octogee-computer" } });
    expect(posts[1].body).toEqual({
      fingerprint: "mf-1",
      items: [
        { key: "gateway-id", value: "b-new" },
        { key: "ssh-keys", value: "chris:ssh-ed25519 AAA" },
        { key: "gateway-image", value: "img:2" },
      ],
    });
  });

  it("propagates non-404 failures from every verb", async () => {
    const { request } = fakeCompute(() => http(403));
    const { client } = clientWith(request);
    await expect(client.describe("x", "us-west1-b")).rejects.toThrow(/http 403/);
    await expect(client.delete("x", "us-west1-b")).rejects.toThrow(/http 403/);
    await expect(client.stop("x", "us-west1-b")).rejects.toThrow(/http 403/);
    await expect(client.list({ labels: { purpose: "octogee-computer" } })).rejects.toThrow(/http 403/);
    await expect(client.findByLabels({ "octogee-owner-uid": "uida" })).rejects.toThrow(/http 403/);
  });
});

describe("createGatewayVmClient listing", () => {
  const pooled = {
    id: "777",
    name: "octogee-computer-test-ab12cd34",
    status: "RUNNING",
    creationTimestamp: "2026-09-05T10:00:00.000-07:00",
    lastStartTimestamp: "2026-09-05T10:01:00.000-07:00",
    networkInterfaces: [{ networkIP: "10.138.0.20" }],
    scheduling: { provisioningModel: "SPOT" },
    labels: { purpose: "octogee-computer", "octogee-environment": "test" },
    labelFingerprint: "lf-1",
    metadata: { fingerprint: "mf-1", items: [{ key: "octogee-environment", value: "test" }] },
  };

  it("describe surfaces labels, metadata, and the last start time", async () => {
    const { request } = fakeCompute(() => ({ status: 200, data: pooled }));
    const { client } = clientWith(request);

    expect(await client.describe(pooled.name, "us-west1-b")).toEqual({
      machineType: null,      name: pooled.name,
      zone: "us-west1-b",
      status: "RUNNING",
      instanceId: "777",
      internalIp: "10.138.0.20",
      provisioningModel: "SPOT",
      gatewayId: null,
      labels: { purpose: "octogee-computer", "octogee-environment": "test" },
      metadata: { "octogee-environment": "test" },
      lastStartedAt: Date.parse("2026-09-05T17:01:00.000Z"),
      serviceAccounts: [],
    });
  });

  it("list finds VMs in every zone of the aggregated listing and follows pagination", async () => {
    const inZone = (zone: string, name: string) => ({ ...pooled, name, zone: `https://www.googleapis.com/compute/v1/projects/octogee-test/zones/${zone}` });
    const { request, calls } = fakeCompute((call) => {
      if (call.method !== "GET" || !call.url.startsWith(`${BASE}/aggregated/instances?`)) return new Error(`unexpected ${call.method} ${call.url}`);
      const url = new URL(call.url);
      if (url.searchParams.get("pageToken") === "p2") {
        return { status: 200, data: { items: { "zones/us-central1-f": { instances: [inZone("us-central1-f", "octogee-computer-test-second")] } } } };
      }
      return {
        status: 200,
        data: {
          items: {
            "zones/us-central1-a": { instances: [inZone("us-central1-a", "octogee-computer-test-legacy")] },
            "zones/us-central1-b": { instances: [inZone("us-central1-b", "octogee-computer-test-ab12cd34")] },
            "zones/us-east1-b": { warning: { code: "NO_RESULTS_ON_PAGE" } },
          },
          nextPageToken: "p2",
        },
      };
    });
    const { client } = clientWith(request);

    const members = await client.list({ labels: { purpose: "octogee-computer", "octogee-environment": "test" } });

    expect(members.map((m) => [m.name, m.zone])).toEqual([
      ["octogee-computer-test-legacy", "us-central1-a"],
      ["octogee-computer-test-ab12cd34", "us-central1-b"],
      ["octogee-computer-test-second", "us-central1-f"],
    ]);
    expect(new URL(calls[0].url).searchParams.get("filter")).toBe("(labels.purpose = \"octogee-computer\") AND (labels.octogee-environment = \"test\")");
  });

  it("findByLabels locates the one instance carrying every label across zones and refuses an ambiguous answer", async () => {
    const labels = { "octogee-owner-uid": "uida", "octogee-environment": "test", purpose: "octogee-computer" };
    const inZone = (zone: string, name: string, extra: Record<string, string> = {}) => ({
      ...pooled, name, zone: `https://www.googleapis.com/compute/v1/projects/octogee-test/zones/${zone}`, labels: { ...labels, ...extra },
    });
    const aggregated = (instances: unknown[]) => ({ status: 200, data: { items: { "zones/us-west1-b": { instances }, "zones/us-east1-b": { warning: { code: "NO_RESULTS_ON_PAGE" } } } } });

    const one = fakeCompute((call) => (call.method === "GET" && call.url.includes("/aggregated/instances?") ? aggregated([inZone("us-west1-b", "octogee-computer-test-claimed", { "octogee-gateway-id": "b-x" })]) : new Error(`unexpected ${call.url}`)));
    const found = await clientWith(one.request).client.findByLabels(labels);
    expect(found).toMatchObject({ name: "octogee-computer-test-claimed", zone: "us-west1-b", labels: { ...labels, "octogee-gateway-id": "b-x" } });
    expect(new URL(one.calls[0].url).searchParams.get("filter")).toBe(
      "(labels.octogee-owner-uid = \"uida\") AND (labels.octogee-environment = \"test\") AND (labels.purpose = \"octogee-computer\")",
    );

    const none = fakeCompute(() => aggregated([{ ...inZone("us-west1-b", "octogee-computer-test-uidb"), labels: { ...labels, "octogee-owner-uid": "uidb" } }]));
    expect(await clientWith(none.request).client.findByLabels(labels)).toBeNull();

    const two = fakeCompute(() => aggregated([inZone("us-west1-b", "octogee-computer-test-uida"), inZone("us-central1-a", "octogee-computer-test-claimed")]));
    await expect(clientWith(two.request).client.findByLabels(labels)).rejects.toThrow(/2 instances match \(octogee-computer-test-uida in us-west1-b, octogee-computer-test-claimed in us-central1-a\)/);
  });

  it("list returns nothing when no zone has matching instances", async () => {
    const { request } = fakeCompute(() => ({ status: 200, data: {} }));
    const { client } = clientWith(request);
    expect(await client.list({ labels: { purpose: "octogee-computer" } })).toEqual([]);
  });
});

describe("createGatewayVmClient — zone walk", () => {
  const input: CreateGatewayVmInput = {
    instanceName: "octogee-computer-test-abc",
    zones: ["us-central1-b", "us-central1-c", "us-central1-f"],
    machineType: "n2-standard-4",
    imageFamily: "octogee-computer",
    diskSizeGb: 40, bootDiskType: "pd-ssd", homeDiskSizeGb: 20,
    provisioningModel: "SPOT",
    desktop: "omarchy",
    serviceAccountEmail: "computer@octogee.iam.gserviceaccount.com",
    subnetwork: "regions/us-central1/subnetworks/default",
    labels: { "octogee-owner-uid": "uida" },
    metadata: {},
  };

  const exhaustedIn = (spot: readonly string[], standard: readonly string[] = []) => {
    const posts: Array<{ zone: string; model: string }> = [];
    let op = 0;
    const gets: string[] = [];
    const { request } = fakeCompute((call) => {
      if (call.method === "POST" && call.url.endsWith("/instances")) {
        const zone = /\/zones\/([^/]+)\/instances$/u.exec(call.url)?.[1] ?? "?";
        posts.push({ zone, model: (call.body as any).scheduling.provisioningModel });
        op += 1;
        return { status: 200, data: { name: `op-${op}`, status: "RUNNING" } };
      }
      const opMatch = /\/operations\/op-(\d+)$/u.exec(call.url);
      if (opMatch) {
        const attempt = posts[Number(opMatch[1]) - 1];
        const exhausted = (attempt.model === "SPOT" ? spot : standard).includes(attempt.zone);
        return exhausted
          ? { status: 200, data: { name: call.url, status: "DONE", error: { errors: [{ code: "ZONE_RESOURCE_POOL_EXHAUSTED", message: "no capacity" }] } } }
          : { status: 200, data: { name: call.url, status: "DONE" } };
      }
      if (call.method === "GET" && call.url.includes(`/instances/${input.instanceName}`)) {
        gets.push(call.url);
        const landed = posts[posts.length - 1];
        return instance({ scheduling: { provisioningModel: landed.model } });
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    return { request, posts, gets };
  };

  it("places the VM in the first zone of the given order and describes it there", async () => {
    const { request, posts, gets } = exhaustedIn([]);
    const { client } = clientWith(request);

    const result = await client.create(input);

    expect(posts).toEqual([{ zone: "us-central1-b", model: "SPOT" }]);
    expect(gets).toEqual([`${BASE}/zones/us-central1-b/instances/octogee-computer-test-abc`]);
    expect(result.description.zone).toBe("us-central1-b");
  });

  it("tries spot in the next zone before paying on-demand", async () => {
    const { request, posts } = exhaustedIn(["us-central1-b"]);
    const { client, log } = clientWith(request);

    const result = await client.create(input);

    expect(posts).toEqual([
      { zone: "us-central1-b", model: "SPOT" },
      { zone: "us-central1-c", model: "SPOT" },
    ]);
    expect(result.fellBackToStandard).toBe(false);
    expect(result.provisioningModel).toBe("SPOT");
    expect(result.description.zone).toBe("us-central1-c");
    expect(log).toHaveBeenCalledWith(expect.stringMatching(/SPOT capacity exhausted in us-central1-b.*retrying SPOT in us-central1-c/));
  });

  it("walks every zone before it gives up on spot, then walks on-demand in the same order", async () => {
    const { request, posts } = exhaustedIn(["us-central1-b", "us-central1-c", "us-central1-f"], ["us-central1-b"]);
    const { client } = clientWith(request);

    const result = await client.create(input);

    expect(posts).toEqual([
      { zone: "us-central1-b", model: "SPOT" },
      { zone: "us-central1-c", model: "SPOT" },
      { zone: "us-central1-f", model: "SPOT" },
      { zone: "us-central1-b", model: "STANDARD" },
      { zone: "us-central1-c", model: "STANDARD" },
    ]);
    expect(result.fellBackToStandard).toBe(true);
    expect(result.provisioningModel).toBe("STANDARD");
    expect(result.description.zone).toBe("us-central1-c");
  });

  it("walks the zones for an on-demand request that hits a stockout", async () => {
    const { request, posts } = exhaustedIn([], ["us-central1-b"]);
    const { client } = clientWith(request);

    const result = await client.create({ ...input, provisioningModel: "STANDARD" });

    expect(posts).toEqual([
      { zone: "us-central1-b", model: "STANDARD" },
      { zone: "us-central1-c", model: "STANDARD" },
    ]);
    expect(result.fellBackToStandard).toBe(false);
  });

  it("surfaces the stockout once every zone refused on-demand too", async () => {
    const all = ["us-central1-b", "us-central1-c", "us-central1-f"];
    const { request, posts } = exhaustedIn(all, all);
    const { client } = clientWith(request);

    await expect(client.create(input)).rejects.toThrow(/ZONE_RESOURCE_POOL_EXHAUSTED/);
    expect(posts).toHaveLength(6);
  });

  it("falls straight to on-demand in the only zone when one zone is configured", async () => {
    const { request, posts } = exhaustedIn(["us-central1-b"]);
    const { client } = clientWith(request);

    const result = await client.create({ ...input, zones: ["us-central1-b"] });

    expect(posts).toEqual([
      { zone: "us-central1-b", model: "SPOT" },
      { zone: "us-central1-b", model: "STANDARD" },
    ]);
    expect(result.fellBackToStandard).toBe(true);
  });

  it("refuses to place a VM with no zones", async () => {
    const { request, posts } = exhaustedIn([]);
    await expect(clientWith(request).client.create({ ...input, zones: [] })).rejects.toThrow(/octogee-computer-test-abc: no zones to place it in/);
    expect(posts).toEqual([]);
  });
});

describe("createGatewayVmClient.lastPreemptedAt", () => {
  const preempted = (instanceName: string, insertTime: string) => ({
    operationType: "compute.instances.preempted",
    targetLink: `https://www.googleapis.com/compute/v1/projects/octogee-test/zones/us-central1-a/instances/${instanceName}`,
    insertTime,
    status: "DONE",
  });

  it("reads the newest Compute preemption of that instance across the zone's operation pages", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.method !== "GET" || !call.url.startsWith(`${BASE}/zones/us-central1-a/operations?`)) return new Error(`unexpected ${call.method} ${call.url}`);
      const url = new URL(call.url);
      if (url.searchParams.get("pageToken") === "p2") {
        return { status: 200, data: { items: [preempted("octogee-computer-test-44847785", "2026-09-25T21:19:43.000-00:00")] } };
      }
      return {
        status: 200,
        data: {
          items: [
            preempted("octogee-computer-test-44847785", "2026-09-24T08:00:00.000-00:00"),
            preempted("octogee-computer-test-other", "2026-09-25T22:00:00.000-00:00"),
          ],
          nextPageToken: "p2",
        },
      };
    });
    const { client } = clientWith(request);

    const at = await client.lastPreemptedAt("octogee-computer-test-44847785", "us-central1-a");

    expect(at).toBe(Date.parse("2026-09-25T21:19:43.000Z"));
    expect(new URL(calls[0].url).searchParams.get("filter")).toBe("operationType = \"compute.instances.preempted\"");
  });

  it("answers null when Compute has no preemption on record for the instance", async () => {
    const { request } = fakeCompute(() => ({ status: 200, data: { items: [preempted("octogee-computer-test-other", "2026-09-25T22:00:00.000Z")] } }));

    expect(await clientWith(request).client.lastPreemptedAt("octogee-computer-test-44847785", "us-central1-a")).toBeNull();
  });

  it("propagates a failed operations read instead of reporting no preemption", async () => {
    const { request } = fakeCompute(() => http(403));

    await expect(clientWith(request).client.lastPreemptedAt("octogee-computer-test-44847785", "us-central1-a")).rejects.toThrow(/http 403/);
  });
});

describe("createGatewayVmClient boot image currency", () => {
  const IMAGES = "https://www.googleapis.com/compute/v1/projects/octogee/global/images";

  it("reads the image the boot disk was created from, not the home disk's", async () => {
    const { request, calls } = fakeCompute((call) => {
      if (call.url === `${BASE}/zones/us-west1-b/instances/${input.instanceName}`) {
        return instance({ disks: [
          { boot: false, source: `${BASE}/zones/us-west1-b/disks/${input.instanceName}-home` },
          { boot: true, source: `${BASE}/zones/us-west1-b/disks/${input.instanceName}` },
        ] });
      }
      if (call.url === `${BASE}/zones/us-west1-b/disks/${input.instanceName}`) {
        return { status: 200, data: { sourceImage: `${IMAGES}/octogee-computer-20260914`, sourceImageId: "111" } };
      }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });

    expect(await clientWith(request).client.readBootImage(input.instanceName, "us-west1-b")).toEqual({ name: "octogee-computer-20260914", id: "111" });
    expect(calls.every((c) => c.method === "GET")).toBe(true);
  });

  it("refuses to answer for a boot disk that records no source image", async () => {
    const { request } = fakeCompute((call) => call.url.includes("/disks/")
      ? { status: 200, data: {} }
      : instance({ disks: [{ boot: true, source: `${BASE}/zones/us-west1-b/disks/boot` }] }));

    await expect(clientWith(request).client.readBootImage(input.instanceName, "us-west1-b")).rejects.toThrow(/records no source image/);
  });

  it("resolves an image family's current member in the named project, defaulting to the client's", async () => {
    const { request, calls } = fakeCompute(() => ({ status: 200, data: { name: "octogee-computer-20260927", id: "222" } }), null);
    const { client } = clientWith(request);

    expect(await client.readFamilyImage("octogee-computer", "octogee")).toEqual({ name: "octogee-computer-20260927", id: "222" });
    await client.readFamilyImage("octogee-computer");

    expect(calls.map((c) => c.url)).toEqual([
      "https://compute.googleapis.com/compute/v1/projects/octogee/global/images/family/octogee-computer",
      `${BASE}/global/images/family/octogee-computer`,
    ]);
  });
});

 it("reads the observed machine type and resizes a stopped VM through the Compute operation", async () => {
   const { request, calls } = fakeCompute((call) => call.method === "GET" ? instance({ machineType: `${BASE}/zones/us-west1-b/machineTypes/n2-standard-4` }) : { status: 200, data: { name: "resize-1", status: "DONE" } });
   const { client } = clientWith(request);
   expect((await client.describe(input.instanceName, "us-west1-b"))?.machineType).toBe("n2-standard-4");
   await client.setMachineType(input.instanceName, "us-west1-b", "n2-standard-2");
   expect(calls.at(-1)).toEqual({ url: `${BASE}/zones/us-west1-b/instances/${input.instanceName}/setMachineType`, method: "POST", body: { machineType: "zones/us-west1-b/machineTypes/n2-standard-2" } });
 });

 it("journals a provisioning-model change, then sets the stopped VM's scheduling", async () => {
   const request = vi.fn(async () => ({ status: 200, data: { name: "schedule", status: "DONE" } }));
   const journalProvisioningModel = vi.fn(async (_input, action) => action());
   const client = createGatewayVmClient({ request, projectId: "octogee-test", log: vi.fn(), wait: async () => {}, now: () => 0, journalProvisioningModel });
   await client.setProvisioningModel("computer", "us-central1-a", "STANDARD");
   expect(journalProvisioningModel).toHaveBeenCalledWith({ instanceName: "computer", zone: "us-central1-a", provisioningModel: "STANDARD" }, expect.any(Function));
   expect(journalProvisioningModel.mock.invocationCallOrder[0]).toBeLessThan(request.mock.invocationCallOrder[0]);
   expect(request).toHaveBeenCalledWith({ url: `${BASE}/zones/us-central1-a/instances/computer/setScheduling`, method: "POST",
     body: { provisioningModel: "STANDARD", automaticRestart: true, onHostMaintenance: "MIGRATE" } });
 });

 it("journals a capacity change before issuing the Compute mutation", async () => {
   const request = vi.fn(async () => ({ status: 200, data: { name: "resize", status: "DONE" } }));
   const journalMachineType = vi.fn(async (_input, action) => action());
   const client = createGatewayVmClient({ request, projectId: "octogee-test", log: vi.fn(), wait: async () => {}, now: () => 0, journalMachineType });
   await client.setMachineType("computer", "us-central1-a", "n2-standard-2");
   expect(journalMachineType).toHaveBeenCalledWith({ instanceName: "computer", zone: "us-central1-a", machineType: "n2-standard-2" }, expect.any(Function));
   expect(journalMachineType.mock.invocationCallOrder[0]).toBeLessThan(request.mock.invocationCallOrder[0]);
 });


describe("verified home retention", () => {
  const source = `${BASE}/zones/us-west1-b/disks/customer-home`;
  const home = { projectId: "octogee-test", zone: "us-west1-b", name: "customer-home", id: "777", sizeGb: 30, diskType: "pd-ssd" as const, source: "projects/octogee-test/zones/us-west1-b/disks/customer-home" };
  const disk = (extra = {}) => ({ name: home.name, id: home.id, sizeGb: "30", type: "zones/us-west1-b/diskTypes/pd-ssd", labelFingerprint: "disk-fp", labels: { "octogee-owner-uid": "uida", "octogee-storage": "customer-home" }, ...extra });
  it("disables home auto-delete and confirms the same owned disk without resizing it", async () => {
    let autoDelete = true;
    const { request, calls } = fakeCompute(call => {
      if (call.method === "GET" && call.url.endsWith(`/instances/${input.instanceName}`)) return instance({ metadata: { items: [{ key: "octogee-owner-uid", value: "UidA" }] }, disks: [{ deviceName: "octogee-home", source, autoDelete }] });
      if (call.method === "GET" && call.url === source) return { status: 200, data: disk() };
      if (call.method === "POST" && call.url.includes("/setDiskAutoDelete?")) { autoDelete = false; return { status: 200, data: { name: "keep", status: "DONE" } }; }
      return new Error(`unexpected ${call.method} ${call.url}`);
    });
    await expect(clientWith(request).client.retainHome(input.instanceName, home.zone, "UidA")).resolves.toEqual(home);
    expect(calls.filter(call => call.method !== "GET")).toEqual([{ method: "POST", url: `${BASE}/zones/us-west1-b/instances/${input.instanceName}/setDiskAutoDelete?autoDelete=false&deviceName=octogee-home` }]);
  });
  it.each([{ id: "wrong" }, { users: ["another-instance"] }, { labels: { "octogee-owner-uid": "another-owner" } }])("refuses an unverified detached source before any deletion: %j", async extra => {
    const { request, calls } = fakeCompute(_call => ({ status: 200, data: disk(extra) }));
    await expect(clientWith(request).client.deleteRetainedHome(home, "UidA")).rejects.toThrow(/unverified/);
    expect(calls.every(call => call.method === "GET")).toBe(true);
  });
  it("finishes erasure after a lost successful-delete acknowledgement without re-deleting", async () => {
    let exists = true;
    const { request, calls } = fakeCompute(call => {
      if (call.method === "GET") return exists ? { status: 200, data: disk() } : http(404);
      if (call.method === "DELETE") { exists = false; return http(503); }
      return new Error("unexpected request");
    });
    const client = clientWith(request).client;
    await expect(client.deleteRetainedHome(home, "UidA")).rejects.toThrow("503");
    await expect(client.deleteRetainedHome(home, "UidA")).resolves.toBeUndefined();
    expect(calls.filter(call => call.method === "DELETE")).toHaveLength(1);
  });
  it.each([403, 500, 503])("does not treat HTTP %i as completed erasure", async code => {
    const { request, calls } = fakeCompute(() => http(code));
    await expect(clientWith(request).client.deleteRetainedHome(home, "UidA")).rejects.toThrow(String(code));
    expect(calls.every(call => call.method === "GET")).toBe(true);
  });
  it.each([home.source, source, source.replace("compute.googleapis.com", "www.googleapis.com")])("deletes only a verified stopped boot with normalized home self-link %s", async attachedSource => {
    const { request, calls } = fakeCompute(call => {
      if (call.method === "GET" && call.url.includes("/instances/")) return instance({ id: "4242", status: "TERMINATED", metadata: { items: [{ key: "octogee-owner-uid", value: "UidA" }] }, disks: [{ boot: true, autoDelete: true }, { deviceName: "octogee-home", source: attachedSource, autoDelete: false }] });
      if (call.method === "GET") return { status: 200, data: disk() };
      return { status: 200, data: { name: "delete-boot", status: "DONE" } };
    });
    await clientWith(request).client.deleteRetainingHome(input.instanceName, home.zone, "UidA", home, "4242");
    expect(calls.filter(call => call.method === "DELETE")).toEqual([{ url: `${BASE}/zones/${home.zone}/instances/${input.instanceName}`, method: "DELETE" }]);
  });
  it.each(["running", "instance-changed", "owner-changed", "home-auto-delete", "other-auto-delete", "disk-changed", "other-project", "other-zone"])("refuses unsafe retained-boot deletion before any DELETE: %s", async scenario => {
    const disks = [{ boot: true, autoDelete: true }, { deviceName: "octogee-home", source: scenario === "other-project" ? source.replace("octogee-test", "another-project") : scenario === "other-zone" ? source.replace(home.zone, "us-west1-c") : home.source, autoDelete: scenario === "home-auto-delete" }];
    if (scenario === "other-auto-delete") disks.push({ deviceName: "unverified-user-disk", source: "extra", autoDelete: true });
    const { request, calls } = fakeCompute(call => call.url.includes("/instances/")
      ? instance({ id: scenario === "instance-changed" ? "999" : "4242", status: scenario === "running" ? "RUNNING" : "TERMINATED", metadata: { items: [{ key: "octogee-owner-uid", value: scenario === "owner-changed" ? "Other" : "UidA" }] }, disks })
      : { status: 200, data: disk(scenario === "disk-changed" ? { id: "888" } : {}) });
    await expect(clientWith(request).client.deleteRetainingHome(input.instanceName, home.zone, "UidA", home, "4242")).rejects.toThrow();
    expect(calls.every(call => call.method === "GET")).toBe(true);
  });
  it("attaches an existing 30-GiB home while leaving its capacity and contents intact", () => {
    const body = instanceInsertBody("octogee-test", { ...input, homeDiskSizeGb: 10, retainedHome: home }, home.zone, "SPOT", IMAGE) as Record<string, any>;
    expect(body.disks[1]).toEqual({ boot: false, autoDelete: false, deviceName: "octogee-home", source: home.source, mode: "READ_WRITE" });
    expect(body.disks[1]).not.toHaveProperty("initializeParams");
  });
});


describe("cold placement image identity", () => {
  it("resolves one named image before every zone/model attempt even when the family advances during fallback", async () => {
    const posts: Array<Record<string, any>> = [];
    const familyReads: string[] = [];
    const request: ComputeRequest = vi.fn(async call => {
      if (call.url.includes("/images/family/")) {
        familyReads.push(call.url);
        return { status: 200, data: { name: familyReads.length === 1 ? "vm-image-a" : "vm-image-b", id: "111" } };
      }
      if (call.method === "POST" && call.url.endsWith("/instances")) {
        posts.push(call.body as Record<string, any>);
        if (posts.length < 3) throw new ComputeOperationError("no capacity", ["ZONE_RESOURCE_POOL_EXHAUSTED"]);
        return { status: 200, data: { name: "created", status: "DONE" } };
      }
      return instance({ scheduling: { provisioningModel: "STANDARD" } });
    });
    await clientWith(request).client.create({ ...input, zones: ["us-west1-b", "us-west1-c"], imageProject: "octogee" });
    expect(familyReads).toEqual(["https://compute.googleapis.com/compute/v1/projects/octogee/global/images/family/octogee-computer"]);
    expect(posts).toHaveLength(3);
    expect(posts.map(post => post.disks[0].initializeParams.sourceImage)).toEqual(Array(3).fill("projects/octogee/global/images/vm-image-a"));
  });
  it.each(["changed-id", "missing-admission"])("rejects an unsafe pinned retained-home image before insertion: %s", async scenario => {
    const request: ComputeRequest = vi.fn(async () => ({ status: 200, data: { ...IMAGE, id: scenario === "changed-id" ? "333" : IMAGE.id } }));
    await expect(clientWith(request).client.create({ ...input, image: IMAGE, retainedHome: { projectId: "octogee-test", zone: input.zones[0], name: "home", id: "777", sizeGb: 30, diskType: "pd-ssd", source: "projects/octogee-test/zones/us-west1-b/disks/home" } })).rejects.toThrow(/identity changed|admission contract/);
    expect(vi.mocked(request).mock.calls.every(([call]) => call.method === "GET")).toBe(true);
    expect(vi.mocked(request).mock.calls[0][0].url).toBe(`${BASE}/global/images/${IMAGE.name}`);
  });
  it.each([{}, { name: "vm-image-a" }, { name: "../family/other", id: "111" }])("rejects an unresolvable image identity before Compute mutations", async data => {
    const request: ComputeRequest = vi.fn(async call => call.url.includes("/images/family/") ? { status: 200, data }
      : call.method === "POST" ? { status: 200, data: { name: "created", status: "DONE" } } : instance());
    await expect(clientWith(request).client.create(input)).rejects.toThrow(/image/);
    expect(vi.mocked(request).mock.calls.every(([call]) => call.method === "GET")).toBe(true);
  });
});

describe("verifyBootReplacement", () => {
  const targetLink = `https://www.googleapis.com/compute/v1/projects/octogee-test/zones/us-west1-b/instances/${input.instanceName}`;
  const deleted = { operationType: "delete", status: "DONE", targetLink, targetId: "1",
    insertTime: "2026-11-21T16:52:43Z", endTime: "2026-11-21T16:52:48Z" };
  const inserted = { operationType: "insert", status: "DONE", targetLink, targetId: "2",
    insertTime: "2026-11-21T16:52:51Z", endTime: "2026-11-21T16:53:21Z" };
  const window = { instanceName: input.instanceName, zone: "us-west1-b", previousInstanceId: "1", instanceId: "2",
    startedAt: Date.parse("2026-11-21T16:44:00Z"), endedAt: Date.parse("2026-11-21T17:04:00Z") };

  it("accepts the exact completed delete followed by insertion", async () => {
    const old = { ...inserted, targetId: "3", insertTime: "2026-11-21T16:13:00Z" };
    const compute = fakeCompute(() => ({ status: 200, data: { items: [inserted, deleted, old] } }));
    await expect(clientWith(compute.request).client.verifyBootReplacement(window)).resolves.toBe(true);
    expect(compute.calls).toHaveLength(1);
    const request = new URL(compute.calls[0].url);
    expect(request.pathname).toBe("/compute/v1/projects/octogee-test/zones/us-west1-b/operations");
    expect(request.searchParams.get("filter")).toBe(`targetLink eq "${targetLink.replaceAll(".", "\\.")}"`);
  });

  it.each([
    { items: [deleted] },
    { items: [deleted, inserted], nextPageToken: "truncated" },
    { items: [deleted, inserted, { ...deleted, targetId: "3" }] },
    { items: [deleted, { ...inserted, targetLink: `${targetLink}-different` }] },
    { items: [deleted, { ...inserted, targetId: "3" }] },
    { items: [deleted, { ...inserted, error: { errors: [{ code: "FAILED" }] } }] },
    { items: [deleted, { ...inserted, insertTime: "2026-11-21T16:52:47Z" }] },
    { items: [deleted, { ...inserted, endTime: "2026-11-21T17:04:01Z" }] },
  ])("refuses an incomplete or conflicting provider history %#", async data => {
    const compute = fakeCompute(() => ({ status: 200, data }));
    await expect(clientWith(compute.request).client.verifyBootReplacement(window)).resolves.toBe(false);
  });
});

describe("warm standby GCE VM pool claiming", () => {
  it("defaults OCTOGEE_WARM_VM_POOL_SIZE to 0 and parses valid non-negative integers", () => {
    expect(warmVmPoolSize({})).toBe(0);
    expect(warmVmPoolSize({ OCTOGEE_WARM_VM_POOL_SIZE: "" })).toBe(0);
    expect(warmVmPoolSize({ OCTOGEE_WARM_VM_POOL_SIZE: "-2" })).toBe(0);
    expect(warmVmPoolSize({ OCTOGEE_WARM_VM_POOL_SIZE: "abc" })).toBe(0);
    expect(warmVmPoolSize({ OCTOGEE_WARM_VM_POOL_SIZE: "3" })).toBe(3);
  });

  it("builds a boot-only warm standby VM body with standby labels and unbound metadata", () => {
    const body = warmStandbyInsertBody("octogee-test", {
      instanceName: "octogee-warm-dev-1",
      zones: ["us-west1-b"],
      machineType: "e2-standard-4",
      imageFamily: "octogee-computer",
      diskSizeGb: 50,
      bootDiskType: "pd-ssd",
      provisioningModel: "SPOT",
      desktop: "omarchy",
      serviceAccountEmail: "gw@octogee-test.iam.gserviceaccount.com",
      subnetwork: "regions/us-west1/subnetworks/default",
      environment: "dev",
      gatewayImage: "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64),
    }, "us-west1-b", "SPOT", { name: "vm-image-a", id: "111" });

    expect(body.disks).toHaveLength(1);
    expect(body.labels).toEqual({
      [WARM_POOL_LABEL_KEY]: WARM_POOL_STANDBY_VALUE,
      [WARM_CLAIMED_KEY]: "false",
      "octogee-environment": "dev",
      purpose: "octogee-computer",
    });
    const meta = Object.fromEntries((body.metadata as { items: Array<{ key: string; value: string }> }).items.map((item) => [item.key, item.value]));
    expect(meta).toEqual({
      [WARM_CLAIMED_KEY]: "false",
      "octogee-environment": "dev",
      "octogee-computer-desktop": "omarchy",
      "gateway-image": "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64),
    });
    expect(meta["gateway-id"]).toBeUndefined();
    expect(meta["octogee-api-url"]).toBeUndefined();
    expect(meta["octogee-owner-uid"]).toBeUndefined();
  });

  it("claims an unclaimed warm VM via optimistic setMetadata fingerprint CAS, attaches home disk before publishing gateway-id, and prevents dual claims", async () => {
    type StoredVm = {
      name: string;
      zone: string;
      id: string;
      status: string;
      machineType: string;
      labels: Record<string, string>;
      labelFingerprint: string;
      metadata: { fingerprint: string; items: Array<{ key: string; value: string }> };
      disks: Array<{ boot?: boolean; source?: string; deviceName?: string; autoDelete?: boolean }>;
      networkInterfaces: Array<{ networkIP: string }>;
      scheduling: { provisioningModel: string };
      serviceAccounts: Array<{ email: string; scopes: string[] }>;
    };
    const vms = new Map<string, StoredVm>([
      ["warm-1", {
        name: "warm-1",
        zone: "projects/octogee-test/zones/us-west1-b",
        id: "9001",
        status: "RUNNING",
        machineType: "zones/us-west1-b/machineTypes/e2-standard-4",
        labels: {
          [WARM_POOL_LABEL_KEY]: WARM_POOL_STANDBY_VALUE,
          [WARM_CLAIMED_KEY]: "false",
          "octogee-environment": "dev",
          purpose: "octogee-computer",
        },
        labelFingerprint: "lfp-1",
        metadata: {
          fingerprint: "mfp-1",
          items: [
            { key: WARM_CLAIMED_KEY, value: "false" },
            { key: "octogee-environment", value: "dev" },
            { key: "octogee-computer-desktop", value: "omarchy" },
            { key: "gateway-image", value: "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64) },
          ],
        },
        disks: [{ boot: true, autoDelete: true, source: "projects/octogee-test/zones/us-west1-b/disks/warm-1" }],
        networkInterfaces: [{ networkIP: "10.10.0.5" }],
        scheduling: { provisioningModel: "SPOT" },
        serviceAccounts: [{ email: "gw@octogee-test.iam.gserviceaccount.com", scopes: [
          "https://www.googleapis.com/auth/cloud-platform",
          "https://www.googleapis.com/auth/userinfo.email",
        ] }],
      }],
    ]);
    const events: string[] = [];
    let fpSeq = 1;
    const request: ComputeRequest = vi.fn(async ({ url, method, body }) => {
      if (method === "GET" && url.includes("/aggregated/instances")) {
        return { status: 200, data: { items: { "zones/us-west1-b": { instances: [...vms.values()].map((v) => structuredClone(v)) } } } };
      }
      if (method === "GET" && /\/instances\/([^/?]+)$/.test(url)) {
        const name = url.split("/").at(-1)!;
        const found = vms.get(name);
        if (!found) throw Object.assign(new Error("not found"), { code: 404 });
        return { status: 200, data: structuredClone(found) };
      }
      if (method === "POST" && url.endsWith("/setMetadata")) {
        const name = url.split("/").at(-2)!;
        const target = vms.get(name)!;
        const payload = body as { fingerprint: string; items: Array<{ key: string; value: string }> };
        if (payload.fingerprint !== target.metadata.fingerprint) {
          events.push(`setMetadata:412:${payload.fingerprint}`);
          throw Object.assign(new Error("Precondition Failed"), { code: 412 });
        }
        const meta = Object.fromEntries(payload.items.map((item) => [item.key, item.value]));
        events.push(`setMetadata:ok:claimed=${meta[WARM_CLAIMED_KEY]}:gw=${meta["gateway-id"] ?? "none"}`);
        fpSeq += 1;
        target.metadata = { fingerprint: `mfp-${fpSeq}`, items: payload.items };
        return { status: 200, data: { name: `op-meta-${fpSeq}`, status: "DONE" } };
      }
      if (method === "POST" && /\/zones\/[^/]+\/disks$/.test(url)) {
        const payload = body as { name: string };
        events.push(`createDisk:${payload.name}`);
        return { status: 200, data: { name: "op-disk", status: "DONE" } };
      }
      if (method === "POST" && url.endsWith("/attachDisk")) {
        const name = url.split("/").at(-2)!;
        const target = vms.get(name)!;
        const payload = body as { source: string; deviceName: string; autoDelete: boolean };
        events.push(`attachDisk:${payload.deviceName}`);
        target.disks.push({ boot: false, autoDelete: payload.autoDelete, deviceName: payload.deviceName, source: payload.source });
        return { status: 200, data: { name: "op-attach", status: "DONE" } };
      }
      if (method === "POST" && url.endsWith("/setLabels")) {
        const name = url.split("/").at(-2)!;
        const target = vms.get(name)!;
        const payload = body as { labelFingerprint: string; labels: Record<string, string> };
        if (payload.labelFingerprint !== target.labelFingerprint) {
          throw Object.assign(new Error("Precondition Failed"), { code: 412 });
        }
        events.push(`setLabels:${payload.labels[WARM_POOL_LABEL_KEY]}:${payload.labels[WARM_CLAIMED_KEY]}`);
        target.labels = payload.labels;
        target.labelFingerprint = "lfp-2";
        return { status: 200, data: { name: "op-labels", status: "DONE" } };
      }
      throw new Error(`unexpected ${method} ${url}`);
    });

    const { client } = clientWith(request);
    const makeClaim = (uid: string, gatewayId: string) => client.claimWarmStandby!({
      environment: "dev",
      zones: ["us-west1-b"],
      machineType: "e2-standard-4",
      desktop: "omarchy",
      serviceAccountEmail: "gw@octogee-test.iam.gserviceaccount.com",
      homeDiskSizeGb: 30,
      labels: { "octogee-gateway-id": gatewayId, "octogee-owner-uid": uid, "octogee-environment": "dev", purpose: "octogee-computer" },
      metadata: {
        "gateway-id": gatewayId,
        "octogee-owner-uid": uid,
        "octogee-environment": "dev",
        "gateway-image": "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64),
        "octogee-api-url": "http://10.0.0.1:3001",
        "octogee-computer-desktop": "omarchy",
      },
    });

    const [first, second] = await Promise.all([makeClaim("uid-alice", "gw-alice"), makeClaim("uid-bob", "gw-bob")]);
    const winners = [first, second].filter((item) => item !== null);
    expect(winners).toHaveLength(1);
    expect(winners[0]).toMatchObject({
      name: "warm-1",
      zone: "us-west1-b",
      status: "RUNNING",
      labels: expect.objectContaining({
        [WARM_POOL_LABEL_KEY]: WARM_POOL_CLAIMED_VALUE,
        [WARM_CLAIMED_KEY]: "true",
      }),
      metadata: expect.objectContaining({
        [WARM_CLAIMED_KEY]: "true",
        "octogee-api-url": "http://10.0.0.1:3001",
      }),
    });
    expect(events.some((event) => event.startsWith("setMetadata:412:"))).toBe(true);
    const claimIdx = events.indexOf("setMetadata:ok:claimed=true:gw=none");
    const attachIdx = events.indexOf("attachDisk:octogee-home");
    const bindIdx = events.findIndex((event) => event.startsWith("setMetadata:ok:claimed=true:gw=gw-"));
    expect(events.some((event) => event === "createDisk:gw-alice-home" || event === "createDisk:gw-bob-home")).toBe(true);
    expect(events.some((event) => event === "createDisk:warm-1-home")).toBe(false);
    expect(claimIdx).toBeGreaterThanOrEqual(0);
    expect(attachIdx).toBeGreaterThan(claimIdx);
    expect(bindIdx).toBeGreaterThan(attachIdx);
  });

  it("deletes newly created warm home disk on attachDisk failure and refuses cross-tenant 409 disk reuse", async () => {
    const vm = {
      name: "warm-2",
      zone: "projects/octogee-test/zones/us-west1-b",
      id: "9002",
      status: "RUNNING",
      machineType: "zones/us-west1-b/machineTypes/e2-standard-4",
      labels: {
        [WARM_POOL_LABEL_KEY]: WARM_POOL_STANDBY_VALUE,
        [WARM_CLAIMED_KEY]: "false",
        "octogee-environment": "dev",
        purpose: "octogee-computer",
      },
      labelFingerprint: "lfp-1",
      metadata: {
        fingerprint: "mfp-1",
        items: [
          { key: WARM_CLAIMED_KEY, value: "false" },
          { key: "octogee-environment", value: "dev" },
          { key: "octogee-computer-desktop", value: "omarchy" },
          { key: "gateway-image", value: "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64) },
        ],
      },
      disks: [{ boot: true, autoDelete: true, source: "projects/octogee-test/zones/us-west1-b/disks/warm-2" }],
      networkInterfaces: [{ networkIP: "10.10.0.6" }],
      scheduling: { provisioningModel: "SPOT" },
      serviceAccounts: [{ email: "gw@octogee-test.iam.gserviceaccount.com", scopes: [
        "https://www.googleapis.com/auth/cloud-platform",
        "https://www.googleapis.com/auth/userinfo.email",
      ] }],
    };
    const disks = new Map<string, { name: string; labels: Record<string, string> }>([
      ["gw-conflict-home", { name: "gw-conflict-home", labels: { "octogee-owner-uid": "uid-other" } }],
    ]);
    const events: string[] = [];
    let fp = 1;
    const request: ComputeRequest = vi.fn(async ({ url, method, body }) => {
      if (method === "GET" && url.includes("/aggregated/instances")) {
        return { status: 200, data: { items: { "zones/us-west1-b": { instances: [structuredClone(vm)] } } } };
      }
      if (method === "GET" && url.endsWith("/instances/warm-2")) {
        return { status: 200, data: structuredClone(vm) };
      }
      if (method === "POST" && url.endsWith("/setMetadata")) {
        const payload = body as { fingerprint: string; items: Array<{ key: string; value: string }> };
        if (payload.fingerprint !== vm.metadata.fingerprint) throw Object.assign(new Error("412"), { code: 412 });
        const meta = Object.fromEntries(payload.items.map((item) => [item.key, item.value]));
        events.push(`setMetadata:claimed=${meta[WARM_CLAIMED_KEY]}`);
        fp += 1;
        vm.metadata = { fingerprint: `mfp-${fp}`, items: payload.items };
        return { status: 200, data: { name: `op-meta-${fp}`, status: "DONE" } };
      }
      if (method === "POST" && /\/zones\/[^/]+\/disks$/.test(url)) {
        const payload = body as { name: string; labels: Record<string, string> };
        if (disks.has(payload.name)) {
          events.push(`createDisk:409:${payload.name}`);
          throw Object.assign(new Error("Already Exists"), { code: 409 });
        }
        disks.set(payload.name, { name: payload.name, labels: payload.labels });
        events.push(`createDisk:${payload.name}`);
        return { status: 200, data: { name: "op-disk", status: "DONE" } };
      }
      if (method === "GET" && /\/zones\/[^/]+\/disks\/([^/?]+)$/.test(url)) {
        const diskName = url.split("/").at(-1)!;
        const found = disks.get(diskName);
        if (!found) throw Object.assign(new Error("not found"), { code: 404 });
        events.push(`getDisk:${diskName}`);
        return { status: 200, data: structuredClone(found) };
      }
      if (method === "DELETE" && /\/zones\/[^/]+\/disks\/([^/?]+)$/.test(url)) {
        const diskName = url.split("/").at(-1)!;
        disks.delete(diskName);
        events.push(`deleteDisk:${diskName}`);
        return { status: 200, data: { name: "op-del-disk", status: "DONE" } };
      }
      if (method === "POST" && url.endsWith("/attachDisk")) {
        events.push("attachDisk:fail");
        throw new Error("attachDisk transient failure");
      }
      throw new Error(`unexpected ${method} ${url}`);
    });

    const { client } = clientWith(request);
    await expect(client.claimWarmStandby!({
      environment: "dev",
      zones: ["us-west1-b"],
      machineType: "e2-standard-4",
      desktop: "omarchy",
      serviceAccountEmail: "gw@octogee-test.iam.gserviceaccount.com",
      homeDiskSizeGb: 30,
      labels: { "octogee-gateway-id": "gw-alice", "octogee-owner-uid": "uid-alice", "octogee-environment": "dev", purpose: "octogee-computer" },
      metadata: {
        "gateway-id": "gw-alice",
        "octogee-owner-uid": "uid-alice",
        "octogee-environment": "dev",
        "gateway-image": "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64),
        "octogee-api-url": "http://10.0.0.1:3001",
        "octogee-computer-desktop": "omarchy",
      },
    })).rejects.toThrow("attachDisk transient failure");
    expect(events).toEqual([
      "setMetadata:claimed=true",
      "createDisk:gw-alice-home",
      "attachDisk:fail",
      "deleteDisk:gw-alice-home",
      "setMetadata:claimed=false",
    ]);
    expect(disks.has("gw-alice-home")).toBe(false);

    events.length = 0;
    await expect(client.claimWarmStandby!({
      environment: "dev",
      zones: ["us-west1-b"],
      machineType: "e2-standard-4",
      desktop: "omarchy",
      serviceAccountEmail: "gw@octogee-test.iam.gserviceaccount.com",
      homeDiskSizeGb: 30,
      labels: { "octogee-gateway-id": "gw-conflict", "octogee-owner-uid": "uid-bob", "octogee-environment": "dev", purpose: "octogee-computer" },
      metadata: {
        "gateway-id": "gw-conflict",
        "octogee-owner-uid": "uid-bob",
        "octogee-environment": "dev",
        "gateway-image": "ghcr.io/octogee/gateway@sha256:" + "a".repeat(64),
        "octogee-api-url": "http://10.0.0.1:3001",
        "octogee-computer-desktop": "omarchy",
      },
    })).rejects.toThrow("belongs to another owner");
    expect(events).toEqual([
      "setMetadata:claimed=true",
      "createDisk:409:gw-conflict-home",
      "getDisk:gw-conflict-home",
      "setMetadata:claimed=false",
    ]);
  });
});
