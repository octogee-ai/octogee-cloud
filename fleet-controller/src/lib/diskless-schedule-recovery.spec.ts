import { expect, it } from "vitest";
import { ownerAutomationDefinition } from "@octogee/shared/types/automations";
import { stageDisklessScheduleRecovery, planDisklessScheduleRecovery } from "./diskless-schedule-recovery.js";

const agentId = "octogee-alice-coach";
const coachChannelId = "a".repeat(26);
const owner = { slug: "alice", mattermostUserId: "mm-alice",
  channels: [{ scope: "workspace" as const, kind: "coach-dm", channelId: coachChannelId }] };

function job(profileId: string, fields: Record<string, unknown> = {}) {
  return { id: profileId, agentId, enabled: true,
    operatorSource: { source: { kind: "gateway", snapshot: { profileId } } }, ...fields };
}

function plan(jobs: ReturnType<typeof job>[]) {
  return planDisklessScheduleRecovery({ migrationId: "move", requesterProfileId: "shared-service", owner,
    snapshot: { version: 1, operationId: "move", agentIds: [agentId], jobs,
      scratch: jobs.map(({ id }) => ({ jobId: id, content: `scratch for ${id}`, revision: 1, updatedAtMs: 42, sourceSha256: null })),
    },
  });
}

it("moves matching scheduler authorities natively and re-creates locked-down owner declarations", () => {
  const definition = ownerAutomationDefinition({ ...owner, agentId, coachChannelId, ownerMattermostUserId: "mm-alice" },
    { key: "briefing", name: "Briefing", prompt: "Summarize my calendar", schedule: { expr: "0 9 * * *", tz: "UTC" } });
  const managed = job("hobby-edge", definition);
  const native = job("shared-service");
  const manual = job("different-user", { name: "Manual job" });
  const recovery = plan([managed, native, manual]);
  expect(recovery.native.jobs).toEqual([native]);
  expect(recovery.native.scratch.map(entry => entry.jobId)).toEqual([native.id]);
  expect(recovery.declarations).toEqual([{ sourceJobId: managed.id, agentId, job: definition, scratch: "scratch for hobby-edge" }]);
  expect(recovery.retained).toEqual([expect.objectContaining({ sourceJobId: manual.id })]);
});

it("retains requester-bound jobs with another owner or expanded tool permissions", () => {
  const tenant = { ...owner, agentId, coachChannelId, ownerMattermostUserId: "mm-bob" };
  const declaration = ownerAutomationDefinition(tenant,
    { key: "briefing", name: "Briefing", prompt: "Summarize my calendar", schedule: { expr: "0 9 * * *", tz: "UTC" } });
  const broad = ownerAutomationDefinition({ ...tenant, ownerMattermostUserId: "mm-alice" },
    { key: "broad", name: "Expanded", prompt: "Use tools", schedule: { expr: "0 9 * * *", tz: "UTC" } });
  broad.payload = { kind: "agentTurn", message: "Use tools", toolsAllow: ["*"] };
  const recovery = plan([job("first", declaration), job("second", broad)]);
  expect(recovery.declarations).toEqual([]);
  expect(recovery.retained.map(entry => entry.sourceJobId)).toEqual(["first", "second"]);
});


it("stages the canonical tenant monitor disabled under the signed child with its source ID and scratch", () => {
  const recovery = plan([job("source-monitor", {
    declarationKey: `octogee:coach-monitor:${agentId}`,
    name: "source name",
    payload: { kind: "agentTurn", message: "source authority" },
    requester: { uid: "source" },
    state: { nextRunAtMs: 2 },
  })]);
  const staged = stageDisklessScheduleRecovery(recovery, "scheduler-child");
  expect(staged).toMatchObject({ version: 1, operationId: "scheduler-child", agentIds: [agentId],
    jobs: [{ id: "source-monitor", agentId, enabled: false, declarationKey: `octogee:coach-monitor:${agentId}`,
      name: `Proactive check (${agentId})`, state: {}, createdAtMs: expect.any(Number), updatedAtMs: expect.any(Number),
      delivery: { channel: "mattermost", to: `channel:${coachChannelId}` } }],
    scratch: [{ jobId: "source-monitor", content: "scratch for source-monitor", revision: 1, updatedAtMs: 42, sourceSha256: null }],
  });
  expect(staged.jobs[0]).not.toHaveProperty("operatorSource");
  expect(staged.jobs[0]).not.toHaveProperty("requester");
  expect(staged.jobs[0].payload).not.toEqual({ kind: "agentTurn", message: "source authority" });
  expect(stageDisklessScheduleRecovery(recovery, "scheduler-child")).toEqual(staged);
  expect(recovery.declarations[0].job.enabled).toBe(true);
});

it("stages the exact canonical owner declaration without retaining source requester authority", () => {
  const canonical = ownerAutomationDefinition({ ...owner, agentId, coachChannelId, ownerMattermostUserId: "mm-alice" },
    { key: "briefing", name: "Briefing", prompt: "Summarize my calendar", schedule: { expr: "0 9 * * *", tz: "UTC" } });
  const planned = plan([job("owner-job", { ...canonical, enabled: false, proof: "source proof", requester: "source requester" })]);
  expect(stageDisklessScheduleRecovery(planned, "child").jobs).toEqual([{
    ...canonical, id: "owner-job", enabled: false, createdAtMs: 0, updatedAtMs: 0, state: {},
  }]);
  expect(planned.declarations[0].job.enabled).toBe(false);
});

it("refuses raw Native jobs and excludes held source rows from the stage", () => {
  expect(() => stageDisklessScheduleRecovery(plan([job("shared-service")]), "child"))
    .toThrow("requires reauthorized declarations");
  const held = plan([job("different-user")]);
  expect(stageDisklessScheduleRecovery(held, "child")).toEqual({
    version: 1, operationId: "child", agentIds: [agentId], jobs: [], scratch: [],
  });
  expect(held.retained).toEqual([expect.objectContaining({ sourceJobId: "different-user" })]);
});

it("merges matching native jobs and disabled declarations with both scratch sets when allowNativeJobs is true", () => {
  const canonical = ownerAutomationDefinition({ ...owner, agentId, coachChannelId, ownerMattermostUserId: "mm-alice" },
    { key: "briefing", name: "Briefing", prompt: "Summarize my calendar", schedule: { expr: "0 9 * * *", tz: "UTC" } });
  const native = job("shared-service", { name: "Native job" });
  const managed = job("hobby-edge", canonical);
  const manual = job("different-user", { name: "Manual job" });
  const recovery = plan([native, managed, manual]);
  const staged = stageDisklessScheduleRecovery(recovery, "child", { allowNativeJobs: true });
  expect(staged).toEqual({
    version: 1,
    operationId: "child",
    agentIds: [agentId],
    jobs: [
      native,
      { ...canonical, id: "hobby-edge", agentId, enabled: false, state: {}, createdAtMs: 0, updatedAtMs: 0 },
    ],
    scratch: [
      { jobId: "shared-service", content: "scratch for shared-service", revision: 1, updatedAtMs: 42, sourceSha256: null },
      { jobId: "hobby-edge", content: "scratch for hobby-edge", revision: 1, updatedAtMs: 42, sourceSha256: null },
    ],
  });
  expect(recovery.declarations[0].job.enabled).toBe(true);
});
