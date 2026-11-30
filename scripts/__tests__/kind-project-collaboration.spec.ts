import { describe, expect, it, vi } from "vitest";
import { parseArgs } from "../ops/kind-agent-round-trip.mjs";
import { startProjectCollaboration, verifyProjectCollaboration } from "../ops/kind-project-collaboration.mjs";

const PROJECT = "tide-smoke";
const REPO = `/api/v1/repos/lin/${PROJECT}`;
const FILE = `${REPO}/contents/kind-collaboration-check.txt`;
const MEMBERS = `/api/projects/lin/${PROJECT}/members`;
const SHA = "a".repeat(40);
const DENIED = Object.assign(new Error("access denied"), { status: 403 });
const options = { user: "lin", gateway: "shared-a", teammate: "ada" };

function fakeCluster() {
  let admitted = false;
  let content = "";
  let review: { id: string; message: string } | undefined;
  const project = {
    workspaceSlug: "lin",
    projectSlug: PROJECT,
    readiness: "ready",
    chatUrl: `http://localhost:8065/lin/channels/lin-proj-${PROJECT}-general`,
    gitUrl: `http://localhost:3000/lin/${PROJECT}`,
  };
  const gitGet = vi.fn(async (owner: boolean, path: string) => {
    if (path === "/api/v1/user") return { login: owner ? "ws-lin" : "ws-ada" };
    if (!owner && !admitted) throw DENIED;
    if (path === REPO) return { private: true, default_branch: "main", permissions: { pull: true, push: owner } };
    if (path === `${FILE}?ref=${SHA}`) return { content };
    throw new Error(`unexpected Gitea path ${path}`);
  });
  const apiPost = vi.fn(async (owner: boolean, path: string, body: unknown) => {
    expect(path).toBe(MEMBERS);
    expect(body).toEqual({ slug: "ada" });
    if (!owner) throw DENIED;
    admitted = true;
    return { success: true };
  });
  const chatGet = vi.fn(async (owner: boolean, path: string) => {
    if (path === "/api/v4/users/me/teams") return [{ id: "team-1", name: "lin" }];
    if (path === `/api/v4/teams/team-1/channels/name/lin-proj-${PROJECT}-general`) return { id: "channel", type: "P" };
    if (!owner && !admitted) throw DENIED;
    if (path === "/api/v4/posts/review") return review;
    if (path === "/api/v4/channels/channel/posts") return { posts: {} };
    throw new Error(`unexpected Mattermost path ${path}`);
  });
  return {
    gitGet,
    apiPost,
    chatGet,
    log: vi.fn(),
    clock: { now: () => 0, sleep: () => { throw new Error("should not need to poll"); } },
    fleet: (args: string[]) => {
      if (args[0] === "gateway" && args[1] === "ls") return { gateways: [{ gatewayId: "shared-a", status: "ready" }] };
      if (args[0] === "user" && args[1] === "ls") return { users: [{ name: "ada", assignedGatewayId: "shared-a" }] };
      if (args[0] === "user" && args[1] === "inspect") return { user: { provisioningStatus: "complete", mountedGatewayId: "shared-a" } };
      if (args[0] === "user" && args[1] === "issue-passwords") {
        return { response: { chat: { username: args[2] }, git: { username: `ws-${args[2]}` } } };
      }
      throw new Error(`unexpected fleet call ${args.join(" ")}`);
    },
    waitForGatewayPod: vi.fn(),
    signIn: async (username: string) => ({
      token: username,
      get: (path: string) => chatGet(username === "lin", path),
      post: async (path: string, body: { channel_id: string; message: string }) => {
        expect(username).toBe("ada");
        expect(path).toBe("/api/v4/posts");
        expect(body.channel_id).toBe("channel");
        if (!admitted) throw DENIED;
        review = { id: "review", message: body.message };
        return review;
      },
    }),
    platformApi: async (token: string) => ({
      get: async (path: string) => {
        expect(path).toBe("/api/project-home");
        return { projects: token === "lin" ? [{ ...project, role: "owner", canAddMember: true }]
          : admitted ? [{ ...project, role: "member", canAddMember: false, gateway: null }] : [] };
      },
      post: (path: string, body: unknown) => apiPost(token === "lin", path, body),
    }),
    gitApi: async ({ username }: { username: string }) => ({
      get: (path: string) => gitGet(username === "ws-lin", path),
      post: async (path: string, body: { content: string }) => {
        expect(username).toBe("ws-lin");
        expect(path).toBe(FILE);
        content = body.content;
        return { commit: { sha: SHA } };
      },
    }),
  };
}

describe("kind collaboration smoke", () => {
  it("accepts a distinct teammate only in the isolated smoke", () => {
    expect(parseArgs(["--state=/tmp/octogee", "--teammate=ada"], { allowTeammate: true })).toMatchObject({ teammate: "ada" });
    expect(() => parseArgs(["--state=/tmp/octogee", "--teammate=lin"], { allowTeammate: true })).toThrow(/different/);
    expect(() => parseArgs(["--state=/tmp/octogee", "--teammate=ada"])).toThrow(/Unknown option/);
  });

  it("checks pre-invite denial and verifies the same Gitea commit and chat review after a move", async () => {
    const deps = fakeCluster();
    const evidence = await startProjectCollaboration(deps, options, PROJECT);
    expect(deps.apiPost.mock.calls).toEqual([[false, MEMBERS, { slug: "ada" }], [true, MEMBERS, { slug: "ada" }]]);
    expect(deps.gitGet).toHaveBeenCalledWith(false, REPO);
    expect(deps.chatGet).toHaveBeenCalledWith(false, "/api/v4/channels/channel/posts");

    await verifyProjectCollaboration(deps, evidence, "after the move");
    expect(deps.gitGet.mock.calls.filter(([, path]) => path === `${FILE}?ref=${SHA}`)).toHaveLength(2);
    for (const owner of [true, false]) {
      expect(deps.chatGet.mock.calls.filter(([asOwner, path]) => asOwner === owner && path === "/api/v4/posts/review")).toHaveLength(2);
    }
  });

  it("fails if the teammate can read the private repo before being invited or loses chat after a move", async () => {
    const exposed = fakeCluster();
    const get = exposed.gitGet.getMockImplementation()!;
    exposed.gitGet.mockImplementation((owner, path) => !owner && path === REPO ? Promise.resolve({ private: true }) : get(owner, path));
    await expect(startProjectCollaboration(exposed, options, PROJECT)).rejects.toThrow(/Unauthorized teammate could read the project repository/);

    const deps = fakeCluster();
    const evidence = await startProjectCollaboration(deps, options, PROJECT);
    const read = deps.chatGet.getMockImplementation()!;
    deps.chatGet.mockImplementation((owner, path) => owner ? read(owner, path) : Promise.reject(DENIED));
    await expect(verifyProjectCollaboration(deps, evidence, "after the move")).rejects.toThrow("access denied");
  });
});
