import { describe, expect, it, vi } from "vitest";
import type { ScheduleRecord } from "@octogee/shared/types/fleet-controller";
import { OpenclawWireError } from "../lib/gateway-rpc.js";
import { checkSchedules, createScheduleTransfer, removeSchedules, restoreSchedules, snapshotSchedules } from "../lib/schedule-transfer.js";

type Job = Record<string, unknown>;

const ALICE = "octogee-alice-coach";
const ALICE_PROJECT = "octogee-alice-proj-orbit-coach";
const ALICE_AGENTS = new Set([ALICE, ALICE_PROJECT]);

function listedJob(id: string, overrides: Job = {}): Job {
  return {
    id,
    name: `Brief ${id}`,
    agentId: ALICE,
    effectiveAgentId: ALICE,
    sessionKey: `agent:${ALICE}:main`,
    enabled: true,
    createdAtMs: 1,
    updatedAtMs: 2,
    configRevision: `rev-${id}`,
    schedule: { kind: "cron", expr: "0 8 * * 1-5", tz: "America/Chicago" },
    sessionTarget: "isolated",
    wakeMode: "now",
    payload: { kind: "agentTurn", message: "Morning brief", toolsAllow: ["message"] },
    delivery: { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: "channel:abc" },
    owner: { agentId: ALICE, accountId: "alice-coach", sessionKey: `agent:${ALICE}:mattermost:channel:abc` },
    scheduledToolPolicy: { version: 1, mode: "account", ownerSessionKey: `agent:${ALICE}:mattermost:channel:abc`, ownerAccountId: "alice-coach" },
    state: { nextRunAtMs: 10, lastRunStatus: "ok" },
    nextRunAtMs: 10,
    lastRunAtMs: 5,
    lastRunStatus: "ok",
    ...overrides,
  };
}

function fakeGateway(initial: Job[], options: {
  pageSize?: number;
  failRemove?: (id: string) => boolean;
  failAdd?: (job: Job) => boolean;
  scratch?: Record<string, string>;
  failScratch?: "get" | "set";
  reconcileDeclaration?: boolean;
} = {}) {
  const store = initial.map((job) => ({ ...job }));
  const scratch = new Map(Object.entries(options.scratch ?? {}));
  let nextId = 1;
  const call = vi.fn(async (method: string, params: Record<string, unknown>): Promise<unknown> => {
    if (method === "cron.list") {
      const offset = params.offset as number;
      const limit = Math.min(params.limit as number, options.pageSize ?? 200);
      const jobs = store.slice(offset, offset + limit);
      const next = offset + jobs.length;
      const hasMore = next < store.length;
      return { jobs, total: store.length, offset, limit, hasMore, nextOffset: hasMore ? next : null };
    }
    if (method === "cron.scratch.get") {
      if (options.failScratch === "get") throw new Error("scratch read failed");
      const content = scratch.get(String(params.id));
      return { scratch: content === undefined ? null : { content, revision: 1 } };
    }
    if (method === "cron.scratch.set") {
      if (options.failScratch === "set") return { ok: false, reason: "revision-conflict" };
      scratch.set(String(params.id), String(params.content));
      return { ok: true };
    }
    if (method === "cron.update") {
      const job = store.find(job => job.id === params.id)!;
      Object.assign(job, params.patch);
      return job;
    }
    if (method === "cron.remove") {
      const id = params.id as string;
      if (options.failRemove?.(id)) throw new OpenclawWireError("rpc-error", `remove ${id} refused`);
      const index = store.findIndex((job) => job.id === id);
      if (index === -1) return { ok: true, removed: false };
      scratch.delete(id);
      store.splice(index, 1);
      return { ok: true, removed: true };
    }
    if (method === "cron.add") {
      if (options.failAdd?.(params)) throw new OpenclawWireError("rpc-error", `add ${String(params.name)} refused`);
      const existing = store.find(job => job.agentId === params.agentId && job.declarationKey === params.declarationKey);
      if (existing) {
        if (options.reconcileDeclaration) Object.assign(existing, params);
        return { created: false, job: structuredClone(existing) };
      }
      const job = { ...params, id: `new-${nextId++}`, effectiveAgentId: params.agentId, state: {} };
      store.push(job);
      return { created: true, job: structuredClone(job) };
    }
    throw new Error(`unexpected ${method}`);
  });
  return { call, store, scratch };
}

it("reconciles a returning declaration and restores its scratch without duplicating the destination job", async () => {
  const declarationKey = `octogee:coach-monitor:${ALICE}`;
  const existing = listedJob("target-monitor", { declarationKey });
  const destination = fakeGateway([existing], { scratch: { "target-monitor": "old" }, reconcileDeclaration: true });
  const recovered = {
    sourceJobId: "old-gateway-monitor", agentId: ALICE, scratch: "checkpointed",
    job: { ...existing, declarationKey, enabled: true, name: "Recovered monitor" },
  };
  const options = { reconcileDeclarations: true } as const;
  await expect(restoreSchedules(destination.call, ALICE_AGENTS, [recovered], vi.fn(), options)).resolves.toEqual({ created: 0, existing: 1, failed: [] });
  expect(destination.call).toHaveBeenCalledWith("cron.scratch.set", { id: "target-monitor", content: "checkpointed", expectedRevision: 1 });
  expect(destination.call).toHaveBeenCalledWith("cron.update", { id: "target-monitor", patch: { enabled: true } });
  destination.call.mockClear();
  await expect(restoreSchedules(destination.call, ALICE_AGENTS, [recovered], vi.fn(), options)).resolves.toMatchObject({ existing: 1, failed: [] });
  expect(destination.call.mock.calls.map(([method]) => method)).not.toContain("cron.scratch.set");
});

it("transitions pre-cutover dormant declarations to active with full delivery, explicit enabled, and failureAlert reconciliation", async () => {
  let accountEnabled = false;
  const store: Job[] = [];
  const scratch = new Map<string, string>();
  let nextId = 1;
  const call = vi.fn(async (method: string, params: Record<string, unknown>): Promise<unknown> => {
    if (method === "cron.list") return { jobs: store.map(j => structuredClone(j)), total: store.length, offset: 0, limit: 200, hasMore: false, nextOffset: null };
    if (method === "cron.scratch.get") {
      const content = scratch.get(String(params.id));
      return { scratch: content === undefined ? null : { content, revision: 1 } };
    }
    if (method === "cron.scratch.set") {
      scratch.set(String(params.id), String(params.content));
      return { ok: true };
    }
    if (method === "cron.update") {
      const job = store.find(j => j.id === params.id)!;
      const patch = params.patch as Record<string, unknown>;
      for (const [k, v] of Object.entries(patch)) {
        if (k === "failureAlert" && v === null) delete job.failureAlert;
        else job[k] = structuredClone(v);
      }
      return structuredClone(job);
    }
    if (method === "cron.add") {
      const delivery = params.delivery as { mode?: string; channel?: string; accountId?: string } | undefined;
      const failureAlert = params.failureAlert as { mode?: string; channel?: string } | false | undefined;
      if (!accountEnabled && delivery?.mode === "announce" && delivery.accountId === "alice-coach") {
        throw new OpenclawWireError("rpc-error", 'invalid cron.add params: delivery.accountId: account "alice-coach" is disabled for channel mattermost');
      }
      if (!accountEnabled && failureAlert && failureAlert.mode !== "webhook" && failureAlert.channel === "mattermost") {
        throw new OpenclawWireError("rpc-error", "invalid cron.add params: failureAlert.channel is not configured: mattermost");
      }
      const existing = store.find(j => j.agentId === params.agentId && j.declarationKey === params.declarationKey);
      if (existing) {
        // Mirror OpenClaw 2026.12.7 applyDeclarativeJobSpec:
        // updates delivery; updates enabled ONLY when explicitly boolean; does NOT update failureAlert.
        existing.delivery = structuredClone(params.delivery);
        if (Object.hasOwn(params, "enabled") && typeof params.enabled === "boolean") {
          existing.enabled = params.enabled;
        }
        return { created: false, job: structuredClone(existing) };
      }
      const created = { ...structuredClone(params), id: `job-${nextId++}`, effectiveAgentId: params.agentId, state: {} };
      store.push(created);
      return { created: true, job: structuredClone(created) };
    }
    throw new Error(`unexpected ${method}`);
  });

  const announceDelivery = { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: "channel:abc" };
  const announceAlert = { mode: "announce", channel: "mattermost", to: "channel:abc", after: 2 };
  const originals: ScheduleRecord[] = [
    {
      sourceJobId: "with-scratch", agentId: ALICE, scratch: "checkpoint-1",
      job: { ...listedJob("with-scratch", { declarationKey: `octogee:coach-monitor:${ALICE}`, enabled: true, delivery: announceDelivery, failureAlert: announceAlert }) },
    },
    {
      sourceJobId: "no-scratch-enabled", agentId: ALICE, scratch: null,
      job: { ...listedJob("no-scratch-enabled", { declarationKey: `octogee:owner-automation:${ALICE}:morning`, enabled: true, delivery: announceDelivery, failureAlert: announceAlert }) },
    },
    {
      sourceJobId: "no-scratch-omitted-enabled", agentId: ALICE, scratch: null,
      job: (() => {
        const j = listedJob("no-scratch-omitted-enabled", { declarationKey: `octogee:owner-automation:${ALICE}:omitted`, delivery: announceDelivery });
        delete j.enabled;
        return j;
      })(),
    },
    {
      sourceJobId: "intentionally-disabled-scratch", agentId: ALICE, scratch: "paused-state",
      job: { ...listedJob("intentionally-disabled-scratch", { declarationKey: `octogee:owner-automation:${ALICE}:paused-scratch`, enabled: false, delivery: announceDelivery, failureAlert: announceAlert }) },
    },
    {
      sourceJobId: "intentionally-disabled-no-scratch", agentId: ALICE, scratch: null,
      job: { ...listedJob("intentionally-disabled-no-scratch", { declarationKey: `octogee:owner-automation:${ALICE}:paused-noscratch`, enabled: false, delivery: announceDelivery }) },
    },
  ];

  // Step 1: Pre-cutover dormant staging while Mattermost account is disabled.
  const dormantStaged = originals.map(rec => {
    const job = { ...rec.job, enabled: false, delivery: { mode: "none" } };
    delete job.failureAlert;
    return { ...rec, job };
  });
  await expect(restoreSchedules(call, ALICE_AGENTS, dormantStaged, vi.fn(), { reconcileDeclarations: true })).resolves.toEqual({
    created: 5, existing: 0, failed: [],
  });
  expect(store.every(j => j.enabled === false && (j.delivery as { mode: string }).mode === "none")).toBe(true);
  expect(scratch.get("job-1")).toBe("checkpoint-1");
  expect(scratch.get("job-4")).toBe("paused-state");

  // Step 2: Release target ingress flips Mattermost account to enabled: true, then post-cutover restore runs with full originals.
  accountEnabled = true;
  await expect(restoreSchedules(call, ALICE_AGENTS, originals, vi.fn(), { reconcileDeclarations: true })).resolves.toEqual({
    created: 0, existing: 5, failed: [],
  });

  expect(store.map(j => ({
    key: j.declarationKey,
    enabled: j.enabled,
    delivery: j.delivery,
    failureAlert: j.failureAlert,
  }))).toEqual([
    { key: `octogee:coach-monitor:${ALICE}`, enabled: true, delivery: announceDelivery, failureAlert: announceAlert },
    { key: `octogee:owner-automation:${ALICE}:morning`, enabled: true, delivery: announceDelivery, failureAlert: announceAlert },
    { key: `octogee:owner-automation:${ALICE}:omitted`, enabled: true, delivery: announceDelivery, failureAlert: undefined },
    { key: `octogee:owner-automation:${ALICE}:paused-scratch`, enabled: false, delivery: announceDelivery, failureAlert: announceAlert },
    { key: `octogee:owner-automation:${ALICE}:paused-noscratch`, enabled: false, delivery: announceDelivery, failureAlert: undefined },
  ]);
});

it("retries cron.add briefly when reconcileDeclarations hits a transient disabled-channel config-reload window", async () => {
  const declarationKey = `octogee:coach-monitor:${ALICE}`;
  const destination = fakeGateway([], { reconcileDeclaration: true });
  let attempts = 0;
  const call = vi.fn(async (method: string, params: Record<string, unknown>) => {
    if (method === "cron.add" && ++attempts <= 2) {
      throw new OpenclawWireError(
        "rpc-error",
        attempts === 1
          ? 'invalid cron.add params: delivery.accountId: account "alice-coach" is disabled for channel mattermost'
          : "invalid cron.add params: delivery.channel is not configured: mattermost",
      );
    }
    return destination.call(method, params);
  });
  const record: ScheduleRecord = {
    sourceJobId: "monitor-1", agentId: ALICE, scratch: null,
    job: listedJob("monitor-1", { declarationKey }),
  };
  const log = vi.fn();

  await expect(restoreSchedules(call, ALICE_AGENTS, [record], log, {
    reconcileDeclarations: true,
    disabledAccountRetryAttempts: 4,
    disabledAccountRetryDelayMs: 0,
  })).resolves.toEqual({ created: 1, existing: 0, failed: [] });
  expect(attempts).toBe(3);
  expect(log).toHaveBeenCalledWith(expect.stringContaining("disabled channel reload window"));

  // Exhausting bounded retries reports failure cleanly without infinite looping.
  const alwaysDisabled = vi.fn(async (method: string, params: Record<string, unknown>) => {
    if (method === "cron.add") {
      throw new OpenclawWireError("rpc-error", 'invalid cron.add params: delivery.accountId: account "alice-coach" is disabled for channel mattermost');
    }
    return destination.call(method, params);
  });
  const failed = await restoreSchedules(alwaysDisabled, ALICE_AGENTS, [record], vi.fn(), {
    reconcileDeclarations: true,
    disabledAccountRetryAttempts: 2,
    disabledAccountRetryDelayMs: 0,
  });
  expect(failed.failed).toEqual([expect.objectContaining({
    sourceJobId: "monitor-1",
    error: expect.stringContaining('account "alice-coach" is disabled for channel mattermost'),
    retryable: false,
  })]);
  expect(alwaysDisabled.mock.calls.filter(([m]) => m === "cron.add")).toHaveLength(2);
});

describe("schedule snapshot", () => {
  it("records only the user's agents' jobs and leaves every other job running", async () => {
    const gateway = fakeGateway([
      listedJob("a1"),
      listedJob("p1", { agentId: ALICE_PROJECT, effectiveAgentId: ALICE_PROJECT }),
      listedJob("b1", { agentId: "octogee-bob-coach", effectiveAgentId: "octogee-bob-coach" }),
      listedJob("main1", { agentId: undefined, effectiveAgentId: "main" }),
    ]);

    const result = await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn());

    expect(result.records.map((record) => [record.sourceJobId, record.agentId])).toEqual([["a1", ALICE], ["p1", ALICE_PROJECT]]);
    expect(gateway.store.map((job) => [job.id, job.enabled])).toEqual([["a1", false], ["p1", false], ["b1", true], ["main1", true]]);
  });

  it("fences each job before reading its scratch, records its own enabled state, and removes nothing", async () => {
    const gateway = fakeGateway([listedJob("a1"), listedJob("off", { enabled: false })], { scratch: { a1: "checkpoint" } });

    const result = await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn());

    expect(result.records.map(record => [record.sourceJobId, record.job.enabled, record.scratch])).toEqual([["a1", true, "checkpoint"], ["off", false, null]]);
    const calls = gateway.call.mock.calls.map(([method, params]) => `${method}:${String(params.id ?? "")}`);
    expect(calls.indexOf("cron.update:a1")).toBeLessThan(calls.indexOf("cron.scratch.get:a1"));
    expect(calls).not.toContain("cron.update:off");
    expect(calls.some(call => call.startsWith("cron.remove"))).toBe(false);
    expect(gateway.store.map(job => job.enabled)).toEqual([false, false]);
  });

  it("waits for a run that started before the fence to finish before reading scratch", async () => {
    const gateway = fakeGateway([listedJob("a1", { runningAtMs: 5 })], { scratch: { a1: "before" } });
    let lists = 0;
    const call = vi.fn(async (method: string, params: Record<string, unknown>) => {
      if (method === "cron.list" && ++lists === 3) {
        delete gateway.store[0].runningAtMs;
        gateway.scratch.set("a1", "after");
      }
      return gateway.call(method, params);
    });

    const [record] = (await snapshotSchedules(call, ALICE_AGENTS, vi.fn(), { waitMs: 1_000, pollMs: 0 })).records;

    expect(record.scratch).toBe("after");
  });

  it("reads scratch anyway and says so when a run outlasts the wait", async () => {
    const log = vi.fn();
    const gateway = fakeGateway([listedJob("a1", { runningAtMs: 5 })], { scratch: { a1: "mid-run" } });

    const [record] = (await snapshotSchedules(gateway.call, ALICE_AGENTS, log, { waitMs: 0, pollMs: 0 })).records;

    expect(record.scratch).toBe("mid-run");
    expect(log).toHaveBeenCalledWith(expect.stringContaining("a1 still running"));
  });

  it("keeps only cron.add fields, pins the agent, and stays Firestore-safe", async () => {
    const gateway = fakeGateway([listedJob("a1", { description: undefined, pacing: { min: "1h" } })]);

    const [record] = (await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn())).records;

    expect(record).toEqual({
      sourceJobId: "a1",
      scratch: null,
      agentId: ALICE,
      job: {
        name: "Brief a1",
        agentId: ALICE,
        sessionKey: `agent:${ALICE}:main`,
        enabled: true,
        schedule: { kind: "cron", expr: "0 8 * * 1-5", tz: "America/Chicago" },
        pacing: { min: "1h" },
        sessionTarget: "isolated",
        wakeMode: "now",
        payload: { kind: "agentTurn", message: "Morning brief", toolsAllow: ["message"] },
        delivery: { mode: "announce", channel: "mattermost", accountId: "alice-coach", to: "channel:abc" },
        owner: { agentId: ALICE, accountId: "alice-coach", sessionKey: `agent:${ALICE}:mattermost:channel:abc` },
        scheduledToolPolicy: { version: 1, mode: "account", ownerSessionKey: `agent:${ALICE}:mattermost:channel:abc`, ownerAccountId: "alice-coach" },
      },
    });
    expect(Object.hasOwn(record.job, "description")).toBe(false);
  });

  it("carries the job's account-scoped tool policy and authenticated creator so restore keeps its authority", async () => {
    const scheduledToolPolicy = { version: 1, mode: "account", ownerSessionKey: `agent:${ALICE}:mattermost:channel:abc`, ownerAccountId: "alice-coach" };
    const toolsAllowProvenance = { version: 1, source: "authenticated-requester",
      channelRequester: { version: 1, channel: "mattermost", accountId: "alice-coach", senderId: "mm-alice" } };
    const gateway = fakeGateway([listedJob("a1", { scheduledToolPolicy, toolsAllowProvenance })]);

    const [record] = (await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn())).records;

    expect(record.job).toMatchObject({ scheduledToolPolicy, toolsAllowProvenance });
  });

  it("pins a default-agent job to the user agent that runs it", async () => {
    const gateway = fakeGateway([listedJob("d1", { agentId: undefined, effectiveAgentId: ALICE })]);

    const [record] = (await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn())).records;

    expect(record.agentId).toBe(ALICE);
    expect(record.job.agentId).toBe(ALICE);
  });

  it("carries the agent monitor with its own declaration key, since only first provisioning creates it", async () => {
    const key = `octogee:coach-monitor:${ALICE}`;
    const source = fakeGateway([listedJob("monitor", { name: `Proactive check (${ALICE})`, declarationKey: key })]);
    const { records, skipped } = await snapshotSchedules(source.call, ALICE_AGENTS, vi.fn());
    const target = fakeGateway([]);

    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 1, existing: 0, failed: [] });
    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 0, existing: 1, failed: [] });

    expect(skipped).toEqual([]);
    expect(target.store.map(job => [job.agentId, job.declarationKey])).toEqual([[ALICE, key]]);
  });

  it("carries an owner automation with its key and authenticated creator", async () => {
    const key = `octogee:owner-automation:${ALICE}:weekday-brief`;
    const ownerSessionKey = `agent:${ALICE}:mattermost:group:abc`;
    const toolsAllowProvenance = { version: 1, source: "authenticated-requester",
      callerOrigin: { kind: "external", channel: "mattermost" },
      channelRequester: { version: 1, channel: "mattermost", accountId: "alice-coach", senderId: "mm-alice" } };
    const source = fakeGateway([listedJob("brief", {
      declarationKey: key,
      scheduledToolPolicy: { version: 1, mode: "account", ownerSessionKey, ownerAccountId: "alice-coach" },
      toolsAllowProvenance,
    })]);
    const { records, skipped } = await snapshotSchedules(source.call, ALICE_AGENTS, vi.fn());
    const target = fakeGateway([]);

    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 1, existing: 0, failed: [] });

    expect(skipped).toEqual([]);
    expect(target.call).toHaveBeenCalledWith("cron.add", expect.objectContaining({ declarationKey: key, toolsAllowProvenance }));
  });

  it("skips jobs that cannot move safely and leaves them running", async () => {
    const unsafe = [
      listedJob("declared", { declarationKey: "memory-core:memory-dreaming-promotion" }),
      listedJob("plugin", { payloadSource: { kind: "pluginCommand", pluginId: "p", command: "c" } }),
      listedJob("stream", { schedule: { kind: "stream", command: ["tail", "-f", "log"] }, streamExecutionHost: "gateway" }),
      listedJob("on-exit", { schedule: { kind: "on-exit", command: "make build" } }),
      listedJob("command", { payload: { kind: "command", argv: ["ls"] } }),
      listedJob("script", { payload: { kind: "script", script: "echo hi" } }),
      listedJob("dormant", { payload: { kind: "systemEvent", text: "check" } }),
    ];
    const gateway = fakeGateway([...unsafe, listedJob("a1")]);

    const result = await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn());

    expect(result.records.map((record) => record.sourceJobId)).toEqual(["a1"]);
    expect(result.skipped.map((skip) => skip.jobId)).toEqual(unsafe.map((job) => job.id));
    expect(result.skipped.every((skip) => skip.name.startsWith("Brief ") && skip.reason.length > 0)).toBe(true);
    expect(gateway.store.filter(job => job.enabled).map((job) => job.id)).toEqual(unsafe.map((job) => job.id));
  });

  it("reads every page before fencing anything", async () => {
    const gateway = fakeGateway(["a1", "a2", "a3", "a4", "a5"].map((id) => listedJob(id)), { pageSize: 2 });

    const result = await snapshotSchedules(gateway.call, ALICE_AGENTS, vi.fn());

    expect(result.records).toHaveLength(5);
    const methods = gateway.call.mock.calls.map(([method]) => method);
    expect(methods.indexOf("cron.update")).toBe(3);
  });

  it("fails when cron.list does not answer with a page of jobs", async () => {
    const call = vi.fn(async () => ({ total: 1 }));

    await expect(snapshotSchedules(call, ALICE_AGENTS, vi.fn())).rejects.toThrow("cron.list");
  });
});

describe("schedule restore", () => {
  async function snapshotOf(jobs: Job[]): Promise<ScheduleRecord[]> {
    return (await snapshotSchedules(fakeGateway(jobs).call, ALICE_AGENTS, vi.fn())).records;
  }

  it("creates each missing job with plain cron.add", async () => {
    const records = await snapshotOf([listedJob("a1"), listedJob("p1", { agentId: ALICE_PROJECT, effectiveAgentId: ALICE_PROJECT })]);
    const target = fakeGateway([]);

    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 2, existing: 0, failed: [] });
    expect(target.call).toHaveBeenCalledWith("cron.add", { ...records[0].job, declarationKey: expect.stringMatching(/^octogee:transfer:/) });
    expect(target.store.map((job) => [job.agentId, job.name])).toEqual([[ALICE, "Brief a1"], [ALICE_PROJECT, "Brief p1"]]);
  });

  it("does not merge distinct jobs with the same agent, name and schedule", async () => {
    const records = await snapshotOf([listedJob("a1"), listedJob("a2", {
      name: "Brief a1", payload: { kind: "agentTurn", message: "A different brief", toolsAllow: ["message"] },
    })]);
    const target = fakeGateway([listedJob("unrelated", { name: "Brief a1" })]);
    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 2, existing: 0, failed: [] });
    expect(target.store).toHaveLength(3);
  });

  it("recognizes a source job left behind when rolling back", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    const source = fakeGateway([listedJob("a1")]);
    await expect(restoreSchedules(source.call, ALICE_AGENTS, [record], vi.fn())).resolves.toEqual({ created: 0, existing: 1, failed: [] });
  });

  it.each(["", "Last checked invoice 42"])("moves scratch before enabling the recreated job: %j", async content => {
    const source = fakeGateway([listedJob("a1")], { scratch: { a1: content } });
    const { records } = await snapshotSchedules(source.call, ALICE_AGENTS, vi.fn());
    const target = fakeGateway([]);
    expect(records[0].scratch).toBe(content);
    await restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn());
    expect(target.scratch.get("new-1")).toBe(content);
    expect(target.call.mock.calls.map(([method]) => method)).toEqual(["cron.list", "cron.add", "cron.scratch.set", "cron.update"]);
    expect(target.call).toHaveBeenCalledWith("cron.add", expect.objectContaining({ enabled: false }));
    expect(target.store[0].enabled).toBe(true);
  });

  it("lifts the fence and leaves a job running on the source when its scratch cannot be read", async () => {
    const source = fakeGateway([listedJob("a1")], { failScratch: "get" });
    expect(await snapshotSchedules(source.call, ALICE_AGENTS, vi.fn())).toMatchObject({
      records: [], skipped: [{ jobId: "a1", reason: "scratch read failed" }],
    });
    expect(source.store.map(job => [job.id, job.enabled])).toEqual([["a1", true]]);
  });

  it("re-enables a fenced source job when rolling back instead of recreating it", async () => {
    const source = fakeGateway([listedJob("a1")]);
    const { records } = await snapshotSchedules(source.call, ALICE_AGENTS, vi.fn());

    await expect(restoreSchedules(source.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 0, existing: 1, failed: [] });
    expect(source.store.map(job => [job.id, job.enabled])).toEqual([["a1", true]]);
    expect(source.call.mock.calls.some(([method]) => method === "cron.add")).toBe(false);
  });

  it("sends cron.add only the fields it accepts, whatever the stored record carries", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    const stored = { ...record, job: { ...record.job, id: "a1", state: { runningAtMs: 1 }, createdAtMs: 1, configRevision: "rev" } };
    const target = fakeGateway([]);

    await restoreSchedules(target.call, ALICE_AGENTS, [stored], vi.fn());

    const added = target.call.mock.calls.find(([method]) => method === "cron.add")![1];
    expect(added).toEqual({ ...record.job, declarationKey: expect.stringMatching(/^octogee:transfer:/) });
  });

  it("reports scratch failure for good and leaves that job disabled while restoring the rest", async () => {
    const records = await snapshotOf([listedJob("a1"), listedJob("a2")]);
    records[0].scratch = "checkpoint";
    const target = fakeGateway([], { failScratch: "set" });
    expect(await restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).toMatchObject({
      created: 1, failed: [{ name: "Brief a1", error: "cron.scratch.set did not restore scratch", retryable: false }],
    });
    expect(target.store.map(job => job.enabled)).toEqual([false, true]);
    expect(await restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).toMatchObject({
      created: 0, existing: 1, failed: [{ name: "Brief a1", error: expect.stringContaining("incomplete scratch restore"), retryable: false }],
    });
  });

  it("refuses for good a record whose job cannot move here", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    const target = fakeGateway([]);

    const result = await restoreSchedules(target.call, ALICE_AGENTS, [{ ...record, job: { ...record.job, payload: { kind: "script" } } }], vi.fn());

    expect(result.failed).toEqual([expect.objectContaining({ name: "Brief a1", error: "host exec payload", retryable: false })]);
    expect(target.store).toEqual([]);
  });

  it("keeps disabled jobs disabled after restoring scratch", async () => {
    const records = await snapshotOf([listedJob("a1", { enabled: false })]);
    records[0].scratch = "checkpoint";
    const target = fakeGateway([]);
    await restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn());
    expect(target.store[0].enabled).toBe(false);
    expect(target.call.mock.calls.some(([method]) => method === "cron.update")).toBe(false);
  });

  it("preserves transfer identity and scratch through a second move", async () => {
    const records = await snapshotOf([listedJob("a1")]);
    records[0].scratch = "checkpoint";
    const middle = fakeGateway([]);
    await restoreSchedules(middle.call, ALICE_AGENTS, records, vi.fn());
    const key = middle.store[0].declarationKey;
    const moved = await snapshotSchedules(middle.call, ALICE_AGENTS, vi.fn());
    const target = fakeGateway([]);
    await restoreSchedules(target.call, ALICE_AGENTS, moved.records, vi.fn());
    expect(moved.skipped).toEqual([]);
    expect(target.store[0].declarationKey).toBe(key);
    expect(target.scratch.get("new-1")).toBe("checkpoint");
  });

  it("treats the same name on another schedule or agent as a different job", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    const target = fakeGateway([
      listedJob("other-time", { name: "Brief a1", schedule: { kind: "cron", expr: "0 9 * * 1-5", tz: "America/Chicago" } }),
      listedJob("other-agent", { name: "Brief a1", agentId: ALICE_PROJECT, effectiveAgentId: ALICE_PROJECT }),
    ]);

    await expect(restoreSchedules(target.call, ALICE_AGENTS, [record], vi.fn())).resolves.toMatchObject({ created: 1, existing: 0 });
  });

  it("collects per-record failures and keeps restoring the rest", async () => {
    const log = vi.fn();
    const records = await snapshotOf([listedJob("a1"), listedJob("a2"), listedJob("a3")]);
    const target = fakeGateway([], { failAdd: (job) => job.name === "Brief a2" });

    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, log)).resolves.toEqual({
      created: 2,
      existing: 0,
      failed: [{ name: "Brief a2", agentId: records[1].agentId, sourceJobId: "a2", error: "add Brief a2 refused", retryable: false }],
    });
    expect(log).toHaveBeenCalledWith(expect.stringContaining("add Brief a2 refused"));
  });

  it("names the agent and source job of a failed record whose name another agent's schedule shares", async () => {
    const records = await snapshotOf([
      listedJob("a1", { name: "Daily brief" }),
      listedJob("p1", { name: "Daily brief", agentId: ALICE_PROJECT, effectiveAgentId: ALICE_PROJECT }),
    ]);
    const target = fakeGateway([], { failAdd: (job) => job.agentId === ALICE_PROJECT });

    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({
      created: 1,
      existing: 0,
      failed: [{ name: "Daily brief", agentId: ALICE_PROJECT, sourceJobId: "p1", error: "add Daily brief refused", retryable: false }],
    });
  });

  it("marks a record retryable unless the gateway refused it outright", async () => {
    const records = await snapshotOf(["a1", "a2", "a3", "a4", "a5", "a6"].map(id => listedJob(id)));
    const target = fakeGateway([]);
    const failures: Record<string, Error> = {
      "Brief a1": new OpenclawWireError("timeout", "cron.add response timed out after 30000ms"),
      "Brief a2": new OpenclawWireError("connect-failed", "socket closed before cron.add response"),
      "Brief a3": new OpenclawWireError("rpc-error",
        'invalid cron.add params: Auth profile "platform-openai:default" is temporarily unavailable for platform-openai/gpt-6.1-terra.'),
      "Brief a4": new Error("OpenClaw workspace identities are not initialized for this boot"),
      "Brief a5": new OpenclawWireError("rpc-error", "invalid cron.add params: schedule.expr is invalid"),
      "Brief a6": new TypeError("Cannot read properties of undefined (reading 'id')"),
    };
    const call = vi.fn(async (method: string, params: Record<string, unknown>) => {
      const failure = method === "cron.add" ? failures[String(params.name)] : undefined;
      if (failure) throw failure;
      return target.call(method, params);
    });

    const result = await restoreSchedules(call, ALICE_AGENTS, records, vi.fn());

    expect(result.failed.map(({ sourceJobId, retryable }) => [sourceJobId, retryable]))
      .toEqual([["a1", true], ["a2", true], ["a3", true], ["a4", true], ["a5", false], ["a6", true]]);
  });

  it("refuses a record for an agent the user does not own here, for good", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    const forged = { ...record, agentId: "octogee-bob-coach", job: { ...record.job, agentId: "octogee-bob-coach" } };
    const target = fakeGateway([]);

    const result = await restoreSchedules(target.call, ALICE_AGENTS, [forged], vi.fn());

    expect(result).toMatchObject({ created: 0, existing: 0, failed: [{ name: "Brief a1", retryable: false }] });
    expect(target.store).toEqual([]);
  });

  it("runs the job as the record's agent even if the job body names another", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    const target = fakeGateway([]);

    await restoreSchedules(target.call, ALICE_AGENTS, [{ ...record, job: { ...record.job, agentId: "octogee-bob-coach" } }], vi.fn());

    expect(target.store.map((job) => job.agentId)).toEqual([ALICE]);
  });

  it("is idempotent: a second restore creates nothing", async () => {
    const records = await snapshotOf([listedJob("a1"), listedJob("a2")]);
    const target = fakeGateway([]);

    await restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn());
    await expect(restoreSchedules(target.call, ALICE_AGENTS, records, vi.fn())).resolves.toEqual({ created: 0, existing: 2, failed: [] });
    expect(target.store).toHaveLength(2);
  });

  it("does not create a duplicate when the same record arrives twice in one restore", async () => {
    const [record] = await snapshotOf([listedJob("a1")]);
    record.scratch = "checkpoint";
    const target = fakeGateway([]);

    await expect(restoreSchedules(target.call, ALICE_AGENTS, [record, record], vi.fn())).resolves.toEqual({ created: 1, existing: 1, failed: [] });
  });
});

describe("schedule remove", () => {
  it("removes only this user's jobs and counts a job already gone as removed", async () => {
    const gateway = fakeGateway([listedJob("a1"), listedJob("b1", { agentId: "octogee-bob-coach", effectiveAgentId: "octogee-bob-coach" })]);

    const result = await removeSchedules(gateway.call, ALICE_AGENTS, ["a1", "b1", "gone"], vi.fn());

    expect(result).toEqual({ removed: 2, failed: [{ jobId: "b1", error: "not this user's job" }] });
    expect(gateway.store.map(job => job.id)).toEqual(["b1"]);
  });

  it("reports a job it could not remove and keeps going", async () => {
    const log = vi.fn();
    const gateway = fakeGateway([listedJob("a1"), listedJob("a2")], { failRemove: (id) => id === "a1" });

    const result = await removeSchedules(gateway.call, ALICE_AGENTS, ["a1", "a2"], log);

    expect(result).toEqual({ removed: 1, failed: [{ jobId: "a1", error: "remove a1 refused" }] });
    expect(log).toHaveBeenCalledWith(expect.stringContaining("remove a1 refused"));
  });
});

describe("schedule check", () => {
  const record = (sourceJobId: string, name: string, overrides: Partial<ScheduleRecord> = {}): ScheduleRecord =>
    ({ sourceJobId, agentId: ALICE, scratch: null, job: { name, schedule: { kind: "cron", expr: "0 9 * * *" } }, ...overrides });

  it("reports each record whose agent already has a different live schedule of the same name, and changes nothing", async () => {
    const monitorKey = `octogee:coach-monitor:${ALICE}`;
    const gateway = fakeGateway([
      listedJob("hand-made", { name: "Daily digest" }),
      listedJob("kept", { name: "Morning brief" }),
      listedJob("monitor-2", { name: "Coach monitor", declarationKey: monitorKey }),
      listedJob("orbit", { name: "Standup", agentId: ALICE_PROJECT, effectiveAgentId: ALICE_PROJECT }),
    ]);
    const records = [
      record("old-digest", "Daily digest"),
      record("kept", "Morning brief"),
      record("monitor-1", "Coach monitor", { job: { name: "Coach monitor", declarationKey: monitorKey } }),
      record("standup", "Standup"),
      record("fresh", "Weekly review"),
    ];

    await expect(checkSchedules(gateway.call, ALICE_AGENTS, records))
      .resolves.toEqual({ conflicts: [{ name: "Daily digest", agentId: ALICE, sourceJobId: "old-digest", jobId: "hand-made" }] });

    expect(gateway.call.mock.calls.map(([method]) => method)).toEqual(["cron.list"]);
  });

  it("reports records that would duplicate each other by name when none of them is live yet", async () => {
    const gateway = fakeGateway([]);
    const records = [
      record("digest-1", "Daily digest"),
      record("digest-2", "Daily digest"),
      record("review", "Weekly review"),
      record("review", "Weekly review"),
      record("orbit-review", "Weekly review", { agentId: ALICE_PROJECT }),
    ];

    await expect(checkSchedules(gateway.call, ALICE_AGENTS, records)).resolves.toEqual({
      conflicts: [
        { name: "Daily digest", agentId: ALICE, sourceJobId: "digest-1", jobId: null },
        { name: "Daily digest", agentId: ALICE, sourceJobId: "digest-2", jobId: null },
      ],
    });
  });
});

describe("schedule transfer wiring", () => {
  function deps(jobs: Job[], config: unknown = { agents: { entries: { [ALICE]: {}, [ALICE_PROJECT]: {}, "octogee-bob-coach": {} } } }) {
    const gateway = fakeGateway(jobs);
    const close = vi.fn();
    return {
      gateway,
      close,
      deps: {
        readConfig: vi.fn(async () => config),
        localAgentIds: vi.fn(() => [ALICE]),
        connect: vi.fn(async () => ({ request: gateway.call, close })),
        log: vi.fn(),
      },
    };
  }

  it("snapshots the user's local and rostered agents and answers with the transfer envelope", async () => {
    const { gateway, close, deps: transferDeps } = deps([
      listedJob("a1"),
      listedJob("p1", { agentId: ALICE_PROJECT, effectiveAgentId: ALICE_PROJECT }),
      listedJob("b1", { agentId: "octogee-bob-coach", effectiveAgentId: "octogee-bob-coach" }),
    ]);

    const result = await createScheduleTransfer(transferDeps)({ migrationId: "m1", slug: "alice", op: "snapshot" });

    expect(result).toMatchObject({ migrationId: "m1", slug: "alice", op: "snapshot", skipped: [] });
    expect(transferDeps.localAgentIds).toHaveBeenCalledWith("alice");
    expect(gateway.store.filter(job => job.enabled).map((job) => job.id)).toEqual(["b1"]);
    expect(close).toHaveBeenCalledOnce();

    await expect(createScheduleTransfer(transferDeps)({ migrationId: "m1", slug: "alice", op: "remove", jobIds: ["a1", "p1"] }))
      .resolves.toEqual({ migrationId: "m1", slug: "alice", op: "remove", removed: 2, failed: [] });
    expect(gateway.store.map((job) => job.id)).toEqual(["b1"]);
  });

  it("checks records against the live schedules into the envelope", async () => {
    const { close, deps: transferDeps } = deps([listedJob("hand-made", { name: "Daily digest" })]);
    const records: ScheduleRecord[] = [{ sourceJobId: "old-digest", agentId: ALICE, scratch: null, job: { name: "Daily digest" } }];

    await expect(createScheduleTransfer(transferDeps)({ migrationId: "m1", slug: "alice", op: "check", records })).resolves.toEqual({
      migrationId: "m1", slug: "alice", op: "check", conflicts: [{ name: "Daily digest", agentId: ALICE, sourceJobId: "old-digest", jobId: "hand-made" }],
    });
    expect(close).toHaveBeenCalledOnce();
  });

  it("restores into the envelope and closes the gateway connection even when the gateway fails", async () => {
    const { close, deps: transferDeps } = deps([]);
    const records = (await snapshotSchedules(fakeGateway([listedJob("a1")]).call, ALICE_AGENTS, vi.fn())).records;

    await expect(createScheduleTransfer(transferDeps)({ migrationId: "m1", slug: "alice", op: "restore", records }))
      .resolves.toEqual({ migrationId: "m1", slug: "alice", op: "restore", created: 1, existing: 0, failed: [] });

    transferDeps.connect.mockResolvedValueOnce({ request: vi.fn(async () => { throw new Error("gateway down"); }), close });
    await expect(createScheduleTransfer(transferDeps)({ migrationId: "m1", slug: "alice", op: "snapshot" })).rejects.toThrow("gateway down");
    expect(close).toHaveBeenCalledTimes(2);
  });
});
