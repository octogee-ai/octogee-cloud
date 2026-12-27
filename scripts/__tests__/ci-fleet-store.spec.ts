import { describe, expect, it, vi } from "vitest";
import { fleetStoreDependencies, withFleetStore } from "../ci/fleet-store.mjs";

const cluster = vi.hoisted(() => ({ calls: [] as string[][], readable: new Set<string>(), objects: {} as Record<string, unknown> }));

vi.mock("node:child_process", async () => {
  const { EventEmitter } = await import("node:events");
  const { PassThrough } = await import("node:stream");
  return {
    execFile: (_file: string, args: string[], _options: unknown, callback: (error: Error | null, result?: { stdout: string; stderr: string }) => void) => {
      const command = args.slice(4);
      cluster.calls.push(command);
      const pod = command.find((arg) => arg.startsWith("pod/"))?.slice("pod/".length);
      if (command[0] === "wait" && command.includes("--for=create") && pod) cluster.readable.add(pod);
      if (command[0] === "wait" && command.includes("--for=condition=Ready") && pod && !cluster.readable.has(pod)) {
        callback(new Error(`Error from server (NotFound): pods "${pod}" not found`));
        return;
      }
      const object = command[0] === "get" ? cluster.objects[command[1]] : undefined;
      callback(null, { stdout: object === undefined ? "" : JSON.stringify(object), stderr: "" });
    },
    spawn: () => {
      const child = Object.assign(new EventEmitter(), { stdout: new PassThrough(), stderr: new PassThrough(), kill: vi.fn() });
      setImmediate(() => child.stdout.write("Forwarding from 127.0.0.1:43210 -> 15432\n"));
      return child;
    },
  };
});

describe("release fleet store", () => {
  it("passes the deployed PostgreSQL credentials through a temporary tunnel", async () => {
    const close = vi.fn(async () => {});
    const tunnel = vi.fn(async () => ({ port: 15432, close }));
    const run = vi.fn(async (env) => env);
    const result = await withFleetStore({
      inspect: async () => ({ host: "10.89.0.11", port: 5432, database: "platform", user: "runtime", password: "secret", sslmode: "require", image: "image@sha256:abc" }),
      tunnel,
    }, run);
    expect(result).toMatchObject({ PLATFORM_DB_HOST: "127.0.0.1", PLATFORM_DB_PORT: "15432", PLATFORM_DB_USER: "runtime", PLATFORM_DB_PASSWORD: "secret", PLATFORM_DB_SSLMODE: "require" });
    expect(close).toHaveBeenCalledOnce();
  });

  it("closes the tunnel when fleet convergence fails", async () => {
    const close = vi.fn(async () => {});
    await expect(withFleetStore({
      inspect: async () => ({ host: "db", port: 5432, database: "platform", user: "runtime", password: "secret", sslmode: "require", image: "image" }),
      tunnel: async () => ({ port: 15432, close }),
    }, async () => { throw new Error("fleet failed"); })).rejects.toThrow("fleet failed");
    expect(close).toHaveBeenCalledOnce();
  });

  it("passes the original certificate identity and CA through the tunnel", async () => {
    const close = vi.fn(async () => {});
    const result = await withFleetStore({
      inspect: async () => ({
        host: "10.89.0.11", port: 5432, database: "platform",
        user: "runtime", password: "secret", sslmode: "verify-full", image: "image",
        tlsServerIdentity: "db.example.test", caCertificate: "pem",
      }),
      tunnel: async () => ({ port: 15432, close }),
    }, async env => env);
    expect(result).toMatchObject({
      PLATFORM_DB_HOST: "127.0.0.1",
      PLATFORM_DB_SSLMODE: "verify-full",
      PLATFORM_DB_TLS_SERVER_IDENTITY: "db.example.test",
      PLATFORM_DB_CA_CERT: "pem",
    });
    expect(close).toHaveBeenCalledOnce();
  });

  it("refuses plaintext connections through the tunnel", async () => {
    const tunnel = vi.fn();
    await expect(withFleetStore({ inspect: async () => ({ sslmode: "disable" }), tunnel }, async () => {})).rejects.toThrow("disable");
    expect(tunnel).not.toHaveBeenCalled();
  });
});

describe("platform database tunnel", () => {
  it("waits for its pod to be readable before waiting for it to become ready", async () => {
    const tunnel = await fleetStoreDependencies("prod").tunnel({ host: "10.89.0.12", port: 5432, image: "fleet-controller@sha256:abc" });

    expect(tunnel.port).toBe(43210);
    const verbs = cluster.calls.map((command) => command.slice(0, 2).join(" "));
    expect(verbs.indexOf("wait --for=create")).toBeGreaterThan(verbs.indexOf(`run ${cluster.calls[0][1]}`));
    expect(verbs.indexOf("wait --for=condition=Ready")).toBeGreaterThan(verbs.indexOf("wait --for=create"));
    await tunnel.close();
    expect(cluster.calls.at(-1)).toEqual(expect.arrayContaining(["delete", "pod", cluster.calls[0][1]]));
  });

  it("runs the Go controller's database relay without copying credentials into the pod", async () => {
    cluster.calls.length = 0;
    const tunnel = await fleetStoreDependencies("prod").tunnel({ host: "10.89.0.12", port: 5432, image: "fleet-controller@sha256:abc", desktopRuntime: "go" });
    await tunnel.close();

    const run = cluster.calls.find((command) => command[0] === "run");
    const overrides = JSON.parse(run?.find((arg) => arg.startsWith("--overrides="))?.slice("--overrides=".length) ?? "{}");
    const [container] = overrides.spec.containers;
    expect(container.command).toEqual(["/usr/local/bin/octogee-fleet-controller", "desktop-postgres"]);
    expect(container.env).toEqual([
      { name: "PLATFORM_DB_HOST", valueFrom: { secretKeyRef: { name: "platform-state-postgres", key: "host", optional: false } } },
      { name: "PLATFORM_DB_PORT", valueFrom: { secretKeyRef: { name: "platform-state-postgres", key: "port", optional: true } } },
    ]);
    expect(JSON.stringify(overrides)).not.toContain("10.89.0.12");
  });

  it("refuses a controller runtime it cannot relay through", async () => {
    cluster.calls.length = 0;
    await expect(fleetStoreDependencies("prod").tunnel({ host: "10.89.0.12", port: 5432, image: "fleet-controller@sha256:abc", desktopRuntime: "rust" }))
      .rejects.toThrow("Unsupported controller runtime");
    expect(cluster.calls.some((command) => command[0] === "run")).toBe(false);
  });
});

describe("deployed platform database settings", () => {
  const secret = (data: Record<string, string>) => ({
    data: Object.fromEntries(Object.entries(data).map(([key, value]) => [key, Buffer.from(value).toString("base64")])),
  });
  const deployment = (annotations?: Record<string, string>) => ({
    metadata: annotations ? { annotations } : {},
    spec: { template: { spec: { containers: [{ name: "glm-controller", image: "fleet-controller@sha256:abc" }] } } },
  });
  const credentials = secret({ host: "10.89.0.12", database: "platform", "runtime-user": "runtime", "runtime-password": "secret", sslmode: "require" });

  it("reads the controller's relay runtime from its deployment annotation", async () => {
    cluster.objects = { deployment: deployment({ "octogee.com/desktop-publication-runtime": "go" }), secret: credentials };
    await expect(fleetStoreDependencies("prod").inspect()).resolves.toMatchObject({ desktopRuntime: "go", image: "fleet-controller@sha256:abc" });
  });

  it("treats an unannotated controller as the Node runtime", async () => {
    cluster.objects = { deployment: deployment(), secret: credentials };
    await expect(fleetStoreDependencies("prod").inspect()).resolves.toMatchObject({ desktopRuntime: "legacy" });
  });
});
