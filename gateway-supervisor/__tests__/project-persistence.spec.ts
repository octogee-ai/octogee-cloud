import { afterEach, describe, expect, it, vi } from "vitest";
import { autosaveSharedUserFiles, checkpointBuilderWorkspace, persistUserProjects, persistSharedUserFiles, persistAssignedSharedUsers, sharedPersistenceIdle, startProjectAutosave } from "../lib/project-persistence.js";
import { withUserClaim } from "./helpers/user-claim.js";

afterEach(() => vi.useRealTimers());
describe("project remote save client", () => {
  it("uses Shared projected workload auth without a platform secret and acknowledges only confirmed saves", async () => {
    const deps = { env: { GATEWAY_CLASS: "shared", OCTOGEE_API_SA_TOKEN_PATH: "/projected/gateway/token" }, readToken: vi.fn(async () => "workload-token\n"), fetch: vi.fn(async () => Response.json({ projects: 0 })) };
    await persistSharedUserFiles("alice", deps);
    expect(deps.fetch).toHaveBeenCalledWith("http://127.0.0.1:3001/internal/projects/flush", expect.objectContaining({
      headers: { "content-type": "application/json", "x-k8s-sa-token": "workload-token" }, body: '{"slug":"alice"}',
    }));
    expect(deps.readToken).toHaveBeenCalledWith("/projected/gateway/token");
    deps.fetch.mockResolvedValueOnce(new Response("", { status: 503 }));
    await expect(persistSharedUserFiles("alice", deps)).rejects.toThrow(/retain/);
    deps.fetch.mockResolvedValueOnce(Response.json({ projects: "saved" }));
    await expect(persistSharedUserFiles("alice", deps)).rejects.toThrow(/acknowledgement/);
    await expect(persistSharedUserFiles("alice", { ...deps, env: { GATEWAY_CLASS: "isolated" } })).rejects.toThrow(/identity/);
  });
  it("defers only background ticks and retries with the next Shared roster", async () => {
    const deps = { env: { GATEWAY_CLASS: "shared" }, readToken: vi.fn(async () => "fixture"),
      fetch: vi.fn(async () => Response.json({ projects: 0, deferred: true })) };
    await autosaveSharedUserFiles("alice", deps);
    expect(deps.fetch).toHaveBeenCalledWith("http://127.0.0.1:3001/internal/projects/flush",
      expect.objectContaining({ body: JSON.stringify({ slug: "alice", autosave: true }) }));
    await expect(persistSharedUserFiles("alice", deps)).rejects.toThrow(/acknowledgement/);
    deps.fetch.mockResolvedValueOnce(Response.json({ projects: 1 }));
    await autosaveSharedUserFiles("alice", deps);
    expect(deps.fetch).toHaveBeenCalledTimes(3);
  });

  it("allows the anchor shortcut only with a positive Shared queue acknowledgment", async () => {
    const deps = { env: { GATEWAY_CLASS: "shared" }, readToken: vi.fn(async () => "fixture"),
      fetch: vi.fn(async () => Response.json({ idle: true })) };
    expect(await sharedPersistenceIdle("alice", deps)).toBe(true);
    expect(deps.fetch).toHaveBeenCalledWith("http://127.0.0.1:3001/internal/projects/idle",
      expect.objectContaining({ body: JSON.stringify({ slug: "alice" }) }));
    deps.fetch.mockResolvedValueOnce(Response.json({ idle: false })).mockResolvedValueOnce(Response.json({ projects: 0 }))
      .mockResolvedValueOnce(new Response("", { status: 404 })).mockRejectedValueOnce(new Error("offline"));
    for (let attempt = 0; attempt < 4; attempt++) expect(await sharedPersistenceIdle("alice", deps)).toBe(false);
  });

  it("rechecks the Shared handoff and each mount on every autosave", async () => {
    let released = false;
    const mounted = new Set(["alice"]);
    const readUsers = vi.fn(async () => [{ slug: "alice" }, { slug: "bob" }]);
    const persist = vi.fn(async () => undefined);
    const log = vi.fn();
    const tick = () => persistAssignedSharedUsers({
      readUsers, persist, log, released: async () => released, mounted: slug => mounted.has(slug),
    });
    await tick();
    expect(readUsers).not.toHaveBeenCalled();
    released = true;
    await tick();
    expect(persist.mock.calls).toEqual([["alice"]]);
    expect(log).toHaveBeenCalledWith(expect.stringContaining("deferred 1"));
    mounted.add("bob");
    persist.mockImplementationOnce(async () => { released = false; });
    await tick();
    released = true;
    await tick();
    expect(persist.mock.calls).toEqual([["alice"], ["alice"], ["alice"], ["bob"]]);
  });

  it("reads each fresh Shared roster and isolates one user's remote-save failure", async () => {
    const readUsers = vi.fn().mockResolvedValueOnce([{ slug: "alice" }, { slug: "bob" }]).mockResolvedValueOnce([{ slug: "bob" }]);
    const persist = vi.fn().mockRejectedValueOnce(new Error("offline")).mockResolvedValue(undefined);
    const log = vi.fn();
    const deps = { readUsers, persist, log, released: async () => true, mounted: () => true };
    await persistAssignedSharedUsers(deps);
    await persistAssignedSharedUsers(deps);
    expect(persist.mock.calls.map(([slug]) => slug)).toEqual(["alice", "bob", "bob"]);
    expect(log).toHaveBeenCalledOnce();
    expect(log).toHaveBeenCalledWith(expect.stringContaining("alice"));
  });
  it("requires the same owner and a current workload token", async () => {
    const deps = { env: withUserClaim({}, "alice"), readToken: vi.fn(async () => "jwt\n"), fetch: vi.fn(async () => Response.json({ projects: 2 })) };
    await expect(persistUserProjects("bob", deps)).rejects.toThrow(/slug/);
    expect(deps.readToken).not.toHaveBeenCalled();
    await persistUserProjects("alice", deps);
    expect(deps.fetch).toHaveBeenCalledWith("http://127.0.0.1:3001/internal/projects/flush", expect.objectContaining({ headers: expect.objectContaining({ "x-k8s-sa-token": "jwt" }), body: '{"slug":"alice"}' }));
    deps.readToken.mockResolvedValue("");
    await expect(persistUserProjects("alice", deps)).rejects.toThrow(/credential/);
  });
  it("requires the dedicated checkpoint route and its explicit persistence receipt", async () => {
    const deps = {
      env: withUserClaim({}, "alice"),
      readToken: vi.fn(async () => "jwt"),
      fetch: vi.fn(async () => Response.json({ projects: 0 })).mockResolvedValueOnce(Response.json({ projects: 0, workspaceCheckpoint: true })),
    };
    await expect(checkpointBuilderWorkspace("bob", deps)).rejects.toThrow(/slug/);
    await checkpointBuilderWorkspace("alice", deps);
    expect(deps.fetch).toHaveBeenCalledExactlyOnceWith("http://127.0.0.1:3001/internal/projects/checkpoint", expect.objectContaining({
      headers: expect.objectContaining({ "x-k8s-sa-token": "jwt" }),
      body: '{"slug":"alice"}',
    }));
    await expect(checkpointBuilderWorkspace("alice", deps)).rejects.toThrow(/acknowledgement/);
  });

  it.each([new Response("", { status: 503 }), Response.json({ projects: "1" }), Response.json({})])("refuses an unsuccessful or malformed acknowledgement", async response => {
    await expect(persistUserProjects("alice", { env: withUserClaim({}, "alice"), readToken: async () => "jwt", fetch: vi.fn(async () => response) })).rejects.toThrow();
  });
  it("does not overlap slow saves and retries after a logged failure", async () => {
    vi.useFakeTimers();
    let release!: () => void;
    const save = vi.fn().mockImplementationOnce(() => new Promise<void>(resolve => { release = resolve; })).mockRejectedValueOnce(new Error("offline")).mockResolvedValue(undefined);
    const log = vi.fn();
    const autosave = startProjectAutosave({ save, log }, 100);
    await vi.advanceTimersByTimeAsync(500);
    expect(save).toHaveBeenCalledTimes(1);
    release();
    await vi.advanceTimersByTimeAsync(100);
    expect(log).toHaveBeenCalledWith(expect.stringContaining("offline"));
    await vi.advanceTimersByTimeAsync(100);
    expect(save).toHaveBeenCalledTimes(4);
    autosave.close();
    await vi.advanceTimersByTimeAsync(1000);
    expect(save).toHaveBeenCalledTimes(4);
  });

  it("keeps a mount-triggered wake that arrived during the first save", async () => {
    let release!: () => void;
    const save = vi.fn().mockImplementationOnce(() => new Promise<void>(resolve => { release = resolve; })).mockResolvedValue(undefined);
    const autosave = startProjectAutosave({ save, log: vi.fn(), startImmediately: true });
    try {
      autosave.wake();
      expect(save).toHaveBeenCalledTimes(1);
      release();
      await vi.waitFor(() => expect(save).toHaveBeenCalledTimes(2));
    } finally {
      autosave.close();
    }
  });
});
