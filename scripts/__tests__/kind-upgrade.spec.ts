import { describe, expect, it } from "vitest";
import { parseUpgradeArgs, seed, verify } from "../ops/kind-upgrade.mjs";

const PREVIOUS = "a".repeat(40);
const CANDIDATE = "b".repeat(40);
const ISOLATED = "b-ada-1";
const BOOT_FILE = "/home/node/.openclaw/workspace-identity-boot";
const READY_FILE = "/home/node/.openclaw/workspace-identity-ready";
const HOME_MARKER = "/home/node/kind-isolated-gateway-marker";
const options = {
  phase: "seed", state: "/state/octogee", fleet: "octogee-fleet", gateway: "shared-a", user: "lin",
  model: null, replyTimeoutMs: 300_000, previous: PREVIOUS, candidate: CANDIDATE,
};

function cluster(scenario: { homeLostOnResume?: boolean; staleReturn?: boolean; staleHeartbeat?: boolean } = {}) {
  let now = 1_000;
  let platform = PREVIOUS;
  let saved: unknown = null;
  let pods = 0;
  let boots = 0;
  const home = new Map<string, string>();
  const mounted: Record<string, string | null> = { lin: null, ada: null };
  const users: Array<{ id: string; name: string; assignedGatewayId: string | null }> = [];
  const gateways: Array<{ gatewayId: string; status: string; desiredRelease: number; liveRelease: number; imageTag: string }> = [];
  const mutations: string[] = [];
  const replies: Record<string, number[]> = { lin: [], ada: [] };
  const boot = () => {
    boots += 1;
    pods = 1;
    if (scenario.homeLostOnResume && boots > 1) home.delete(HOME_MARKER);
    home.set(BOOT_FILE, `boot-${boots}`);
    home.set(READY_FILE, `boot-${boots}`);
    mounted.ada = ISOLATED;
  };

  const deps = {
    log: () => {},
    clock: { now: () => now, sleep: async (ms: number) => { now += ms; } },
    platformBuild: () => platform,
    saveState: (state: unknown) => { saved = structuredClone(state); },
    loadState: () => saved,
    fleet: (args: string[]) => {
      const [noun, verb, subject] = args;
      if (args.includes("--apply") && verb !== "issue-passwords") mutations.push(args.filter(arg => arg !== "--apply").join(" "));
      if (noun === "gateway" && verb === "ls") return { gateways: [...gateways, ...(pods ? [{
        gatewayId: ISOLATED, status: "ready", desiredRelease: 1, liveRelease: 1, mountedUsers: ["ada"],
        lastHeartbeatAt: new Date(scenario.staleHeartbeat ? 0 : now).toISOString(),
      }] : [])] };
      if (noun === "gateway" && verb === "add") {
        gateways.push({ gatewayId: "shared-a", status: "ready", desiredRelease: 1, liveRelease: 1, imageTag: `${platform.slice(0, 7)}@sha256:1` });
        return {};
      }
      if (noun === "gateway" && verb === "park") { pods = 0; return {}; }
      if (noun === "gateway" && verb === "resume") { boot(); return {}; }
      if (noun === "user" && verb === "ls") return { users };
      if (noun === "user" && verb === "add") { users.push({ id: `uid-${subject}`, name: subject, assignedGatewayId: null }); return {}; }
      if (noun === "user" && verb === "assign") {
        users.find(user => user.name === subject)!.assignedGatewayId = "shared-a";
        mounted[subject] = "shared-a";
        return {};
      }
      if (noun === "user" && verb === "inspect") {
        return { user: { id: `uid-${subject}`, name: subject, provisioningStatus: "complete", mountedGatewayId: mounted[subject] } };
      }
      if (noun === "user" && verb === "migrate" && args[3] === "--to-isolated=pod-s") {
        boot();
        return { response: { gatewayId: ISOLATED, operationId: "op-out" } };
      }
      if (noun === "user" && verb === "migrate" && args[3] === "--to=shared-a") {
        mounted.ada = "shared-a";
        return { response: { operationId: "op-back" } };
      }
      if (noun === "ops" && verb === "inspect") return { operation: { status: "succeeded", steps: [] } };
      if (noun === "user" && verb === "issue-passwords") {
        return { response: { chat: { username: subject, password: "secret" } } };
      }
      throw new Error(`unexpected fleet call ${args.join(" ")}`);
    },
    sql: (sql: string) => sql.includes("platform.gateway_assignments") ? (scenario.staleReturn ? "0" : "1") : sql.includes("model_broker_usage_events")
      ? JSON.stringify({ provider: "openrouter", model: "meta/muse-ember", upstreamStatus: 200, totalTokens: 10, costUsd: 0 })
      : "",
    waitForGatewayPod: () => "",
    signIn: async (username: string) => ({
      get: async (path: string) => {
        if (path === `/api/v4/users/username/${username}-coach`) return { id: `bot-${username}`, username: `${username}-coach` };
        if (path === "/api/v4/users/me/teams") return [{ id: "team" }];
        if (path === `/api/v4/teams/team/channels/name/${username}-coach`) return { id: `channel-${username}` };
        if (path.startsWith(`/api/v4/channels/channel-${username}/posts`)) {
          const at = replies[username].at(-1)!;
          return { posts: { reply: { id: "reply", user_id: `bot-${username}`, create_at: at + 1, message: "Hello." } } };
        }
        throw new Error(`unexpected GET ${path}`);
      },
      post: async () => {
        if (platform === CANDIDATE && username === "lin") {
          expect(mutations.at(-1)).toBe(`gateway resume ${ISOLATED}`);
        }
        now += 1_000;
        replies[username].push(now);
        return { id: "sent", create_at: now };
      },
    }),
    setSizingProfile: (name: string) => mutations.push(`sizing set ${name}`),
    readGatewayFile: (_gatewayId: string, path: string) => home.get(path) ?? null,
    writeGatewayFile: (_gatewayId: string, path: string, content: string) => { home.set(path, content); },
    gatewayRunning: () => pods > 0,
    gatewayPodCount: () => pods,
    homeClaimPhase: () => "Bound",
    gatewayLog: () => "",
    previousGatewayLog: () => "",
    gatewayPods: () => [],
    gatewayEvents: () => [],
    networkPolicies: () => [],
  };
  return { deps, mutations, replies, roll: () => { platform = CANDIDATE; }, saved: () => saved };
}

describe("the kind upgrade smoke", () => {
  it("seeds a shared and a parked isolated user on the previous build, then requires both to work on the candidate", async () => {
    const { deps, mutations, replies, roll, saved } = cluster();

    await seed(deps, options);
    expect(saved()).toMatchObject({ previous: PREVIOUS, candidate: CANDIDATE, isolated: { gatewayId: ISOLATED, bootBeforePark: "boot-1" } });
    expect(mutations).toEqual([
      "gateway add --id=shared-a", "user add lin --email=lin@example.com", "user assign lin --to=shared-a",
      "user add ada --email=ada@example.com", "user assign ada --to=shared-a", "sizing set pod-s",
      "user migrate ada --to-isolated=pod-s", `gateway park ${ISOLATED}`,
    ]);

    roll();
    await verify(deps, { ...options, phase: "verify" });
    expect(mutations.slice(8)).toEqual([`gateway resume ${ISOLATED}`, "user migrate ada --to=shared-a"]);
    expect(replies).toEqual({ lin: [expect.any(Number), expect.any(Number)], ada: [expect.any(Number), expect.any(Number), expect.any(Number)] });
  });

  it("parks the vacated guest after the retained replies when another pair needs the runner", async () => {
    const { deps, mutations, replies, roll } = cluster();
    await seed(deps, options);
    roll();
    const verifyArgs = parseUpgradeArgs(["verify", "--park-returned", "--state=/s", `--previous=${PREVIOUS}`, `--candidate=${CANDIDATE}`]);
    await verify(deps, verifyArgs);
    expect(mutations.slice(-2)).toEqual(["user migrate ada --to=shared-a", `gateway park ${ISOLATED}`]);
    expect(replies.ada).toHaveLength(3);
    expect(deps.gatewayPodCount()).toBe(0);
    expect(deps.homeClaimPhase()).toBe("Bound");
  });

  it("never posts to a resumed coach based on the previous heartbeat", async () => {
    const { deps, roll, replies } = cluster({ staleHeartbeat: true });
    await seed(deps, options);
    roll();
    await expect(verify(deps, { ...options, phase: "verify" })).rejects.toThrow("fresh serving heartbeat");
    expect(replies.ada).toHaveLength(1);
  });

  it("fails the upgrade if the returned coach still references the prior Builder", async () => {
    const { deps, roll } = cluster({ staleReturn: true });
    await seed(deps, options);
    roll();
    await expect(verify(deps, { ...options, phase: "verify" })).rejects.toThrow("Returned agent octogee-ada-coach");
  });

  it("fails naming the step and both builds when the platform did not roll to the candidate", async () => {
    const { deps } = cluster();
    await seed(deps, options);

    await expect(verify(deps, { ...options, phase: "verify" })).rejects.toThrow(
      `Upgrade step "the platform runs the candidate" failed with the previous build ${PREVIOUS} and the candidate ${CANDIDATE}: `
        + `the fleet controller runs ${PREVIOUS}`,
    );
  });

  it("fails naming the resume step when the parked gateway comes back without its home", async () => {
    const { deps, roll } = cluster({ homeLostOnResume: true });
    await seed(deps, options);
    roll();

    await expect(verify(deps, { ...options, phase: "verify" })).rejects.toThrow(
      `Upgrade step "parked isolated gateway ${ISOLATED} resumes with its home and replies" failed with the previous build ${PREVIOUS} `
        + `and the candidate ${CANDIDATE}: ${ISOLATED} lost its home`,
    );
  });

  it("refuses to seed on a platform that is not the previous build", async () => {
    const { deps, roll } = cluster();
    roll();

    await expect(seed(deps, options)).rejects.toThrow(`the platform runs ${CANDIDATE}, not the previous build`);
  });

  it("refuses to verify a cluster seeded for other builds", async () => {
    const { deps, roll } = cluster();
    await seed(deps, options);
    roll();

    await expect(verify(deps, { ...options, phase: "verify", previous: "c".repeat(40) }))
      .rejects.toThrow("The cluster was not seeded for the previous build");
  });
});

describe("parseUpgradeArgs", () => {
  const builds = [`--previous=${PREVIOUS}`, `--candidate=${CANDIDATE}`, "--state=/s"];

  it("takes a phase and two different full build SHAs", () => {
    expect(parseUpgradeArgs(["verify", ...builds])).toMatchObject({ phase: "verify", previous: PREVIOUS, candidate: CANDIDATE, state: "/s" });
    expect(() => parseUpgradeArgs(["roll", ...builds])).toThrow("The first argument is seed or verify");
    expect(() => parseUpgradeArgs(["seed", "--previous=abc", `--candidate=${CANDIDATE}`, "--state=/s"]))
      .toThrow("--previous needs a full 40-character commit SHA");
    expect(() => parseUpgradeArgs(["seed", `--previous=${PREVIOUS}`, `--candidate=${PREVIOUS}`, "--state=/s"]))
      .toThrow("--previous and --candidate name the same build");
  });
});
