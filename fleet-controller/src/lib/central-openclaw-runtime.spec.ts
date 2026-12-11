import { createHash } from "node:crypto";
import { createGzip, gzipSync } from "node:zlib";
import { pack, type Header } from "tar-stream";
import { describe, expect, it, vi } from "vitest";
import { createCentralOpenClawRuntimeComparison } from "./central-openclaw-runtime.js";

const repository = "example-docker.pkg.dev/project/central";
const imagePath = "/v2/project/central/octogee-gateway";
const plugin = "usr/local/lib/node_modules/openclaw/dist/extensions/mattermost/index.js";
type Entry = { path: string; contents?: string; type?: Header["type"]; linkname?: string; mode?: number };

function sha(value: Buffer): string {
  return `sha256:${createHash("sha256").update(value).digest("hex")}`;
}

async function layer(entries: Entry[]) {
  const archive = pack();
  for (const { path, contents, type, linkname, mode } of entries) {
    archive.entry({ name: path, type, linkname, mode }, contents ?? "");
  }
  archive.finalize();
  const chunks = [];
  for await (const chunk of archive) {
    if (!Buffer.isBuffer(chunk)) throw new Error("fixture archive chunk is not a buffer");
    chunks.push(chunk);
  }
  const tar = Buffer.concat(chunks);
  return { tar, gzip: gzipSync(tar) };
}

async function oversizedExpandedLayer(byteCount: number) {
  const archive = pack();
  const gzip = createGzip();
  const tarHash = createHash("sha256");
  const gzipChunks: Buffer[] = [];
  const done = new Promise<Buffer>((resolve, reject) => {
    gzip.on("data", chunk => { gzipChunks.push(chunk as Buffer); });
    gzip.on("end", () => resolve(Buffer.concat(gzipChunks)));
    gzip.on("error", reject);
  });
  archive.on("data", chunk => {
    tarHash.update(chunk as Buffer);
    gzip.write(chunk);
  });
  archive.on("end", () => { gzip.end(); });
  const entry = archive.entry({ name: plugin, size: byteCount });
  const block = Buffer.alloc(1024 * 1024);
  for (let remaining = byteCount; remaining > 0;) {
    const slice = remaining >= block.length ? block : block.subarray(0, remaining);
    if (!entry.write(slice)) await new Promise<void>(resolve => entry.once("drain", resolve));
    remaining -= slice.length;
  }
  entry.end(Buffer.alloc(0));
  archive.finalize();
  const gzipped = await done;
  return { diffId: `sha256:${tarHash.digest("hex")}`, gzip: gzipped };
}

async function registryFixture(options?: {
  changed?: Entry[]; environment?: string[]; tamper?: boolean; ancestorMode?: number;
  fixtureId?: string; platformIndex?: boolean; declaredTargetLayerSize?: number;
  distinctBaseLayers?: boolean;
  targetSuffix?: { diffId: string; gzip: Buffer };
}) {
  const sharedBase = await layer([{ path: plugin, contents: "bundled plugin" }]);
  const fetchable = new Map<string, Buffer>();
  const references: string[] = [];
  for (const side of ["source", "target"] as const) {
    const base = options?.distinctBaseLayers && side === "target"
      ? await layer([{ path: plugin, contents: "different base layer" }])
      : sharedBase;
    const suffix = side === "target" && options?.targetSuffix
      ? options.targetSuffix
      : await layer([
        { path: "octogee/scripts/worker.js", contents: (options?.fixtureId ?? "") + side },
        { path: "usr/local/lib", type: "directory", mode: side === "target" ? (options?.ancestorMode ?? 0o755) : 0o755 },
        ...(side === "target" && options?.changed ? options.changed : [{ path: plugin, contents: "installed plugin" }]),
      ]).then(built => ({ diffId: sha(built.tar), gzip: built.gzip }));
    const config = Buffer.from(JSON.stringify({
      os: "linux", architecture: "amd64",
      config: {
        Env: [`BUILD_SHA=${side}`, ...(side === "target" ? options?.environment ?? [] : [])],
        Entrypoint: ["/usr/local/bin/entrypoint.sh"],
      },
      rootfs: { type: "layers", diff_ids: [sha(base.tar), suffix.diffId] },
    }));
    const singlePlatform = {
      schemaVersion: 2,
      config: { digest: sha(config), size: config.length },
      layers: [
        { digest: sha(base.gzip), size: base.gzip.length },
        { digest: sha(suffix.gzip), size: side === "target" ? (options?.declaredTargetLayerSize ?? suffix.gzip.length) : suffix.gzip.length },
      ],
    };
    const manifest = Buffer.from(JSON.stringify(side === "target" && options?.platformIndex
      ? { schemaVersion: 2, manifests: [{ digest: sha(Buffer.from(JSON.stringify(singlePlatform))), platform: { os: "linux", architecture: "amd64" } }] }
      : singlePlatform));
    references.push(`${repository}/octogee-gateway@${sha(manifest)}`);
    fetchable.set(`${imagePath}/manifests/${sha(manifest)}`, manifest);
    fetchable.set(`${imagePath}/blobs/${sha(config)}`, config);
    fetchable.set(`${imagePath}/blobs/${sha(suffix.gzip)}`,
      side === "target" && options?.tamper ? Buffer.from("changed in transit") : suffix.gzip);
  }
  const request = vi.fn<typeof fetch>(async url => {
    const path = new URL(url.toString()).pathname;
    const payload = fetchable.get(path);
    return payload ? new Response(Uint8Array.from(payload)) : new Response(null, { status: 404 });
  });
  const log = vi.fn();
  const compare = createCentralOpenClawRuntimeComparison({
    repository, accessToken: async () => "registry-reader-token", log, request,
  });
  return { compare, request, references: references as [string, string], log };
}

describe("CENTRAL OpenClaw runtime comparison", () => {
  it("compares the changed suffix from immutable OCI digests and reuses the verified pair", async () => {
    const { compare, request, references: [source, target] } = await registryFixture();
    expect(await Promise.all([compare(source, target), compare(target, source)])).toEqual(["same", "same"]);
    expect(await compare(target, source)).toBe("same");
    expect(request).toHaveBeenCalledTimes(6);
    expect(request).toHaveBeenCalledWith(expect.stringContaining("https://example-docker.pkg.dev/v2/"),
      expect.objectContaining({ headers: expect.objectContaining({ Authorization: "Bearer registry-reader-token" }) }));
  });

  it("detects a different installed Mattermost payload under the same native source", async () => {
    const { compare, references } = await registryFixture({ changed: [{ path: plugin, contents: "different plugin bytes" }] });
    expect(await compare(...references)).toBe("different");
  });

  it.each([
    { path: "usr/.wh.local" },
    { path: "usr/local/lib/node_modules/openclaw/.wh..wh..opq" },
    { path: "usr/local/lib", type: "symlink" as const, linkname: "/mutable" },
    { path: plugin, type: "link" as const, linkname: "/mutable/mattermost" },
  ])("classifies unsupported runtime overlay %j as budget-exceeded so compatibility cannot be proven", async entry => {
    const { compare, log, references } = await registryFixture({ changed: [entry] });
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(log).toHaveBeenCalledOnce();
  });

  it("classifies image pairs with no shared layer prefix as budget-exceeded and caches the result", async () => {
    const { compare, log, request, references } = await registryFixture({ distinctBaseLayers: true });
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(request).toHaveBeenCalledTimes(4);
    expect(log).toHaveBeenCalledWith(expect.stringContaining("lack a shared layer prefix"));
  });

  it("does not accept a changed traversal policy on a protected ancestor directory", async () => {
    const { compare, references } = await registryFixture({ ancestorMode: 0o700 });
    expect(await compare(...references)).toBe("different");
  });

  it("retries a transient registry timeout without caching it as an unproven artifact", async () => {
    const { compare, request, references } = await registryFixture();
    request.mockRejectedValueOnce(new DOMException("registry response timed out", "TimeoutError"));
    expect(await compare(...references)).toBe("unavailable");
    expect(await compare(...references)).toBe("same");
  });

  it.each([401, 403])("treats rejected registry credentials (%d) as unproven", async status => {
    const { compare, log, request, references } = await registryFixture();
    request.mockResolvedValueOnce(new Response(null, { status }));
    expect(await compare(...references)).toBe("unknown");
    expect(log).toHaveBeenCalledWith(expect.stringContaining(`registry returned ${status}`));
  });

  it("keeps whole-proof deadline exhaustion unproven", async () => {
    const { compare, request, references } = await registryFixture();
    const deadline = new AbortController();
    const timeout = vi.spyOn(AbortSignal, "timeout").mockReturnValueOnce(deadline.signal);
    try {
      request.mockImplementationOnce(async (_url, init) => {
        deadline.abort(new DOMException("comparison deadline", "TimeoutError"));
        init?.signal?.throwIfAborted();
        return new Response(null, { status: 503 });
      });
      expect(await compare(...references)).toBe("unknown");
    } finally {
      timeout.mockRestore();
    }
  });

  it("bounds a stalled credential provider and lets the next comparison proceed", async () => {
    const { references, request } = await registryFixture();
    const credentialTimeout = new AbortController();
    const timeout = vi.spyOn(AbortSignal, "timeout")
      .mockReturnValueOnce(new AbortController().signal)
      .mockReturnValueOnce(credentialTimeout.signal);
    const accessToken = vi.fn<() => Promise<string>>()
      .mockImplementationOnce(() => new Promise(() => undefined))
      .mockResolvedValue("registry-reader-token");
    const compare = createCentralOpenClawRuntimeComparison({ repository, request, accessToken, log: vi.fn() });
    try {
      const stalled = compare(...references);
      await vi.waitFor(() => expect(accessToken).toHaveBeenCalledOnce());
      credentialTimeout.abort(new DOMException("credential lookup timed out", "TimeoutError"));
      await expect(stalled).resolves.toBe("unavailable");
      await expect(compare(...references)).resolves.toBe("same");
    } finally {
      timeout.mockRestore();
    }
  });

  it("rejects oversized layer descriptors before downloading either archive", async () => {
    const { compare, request, references } = await registryFixture({ declaredTargetLayerSize: 49 * 1024 * 1024 });
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(request).toHaveBeenCalledTimes(4);
  });

  it("reports budget-exceeded and caches the result when an expanded layer exceeds its uncompressed byte budget", async () => {
    const targetSuffix = await oversizedExpandedLayer(192 * 1024 * 1024 + 512);
    const { compare, log, request, references } = await registryFixture({ targetSuffix });
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(request).toHaveBeenCalledTimes(6);
    expect(log).toHaveBeenCalledWith(expect.stringContaining("OCI layer exceeded its byte budget"));
  });

  it("reports budget-exceeded and caches the result when a layer exceeds the tracked runtime entry budget", async () => {
    const changed = Array.from({ length: 30_001 }, (_, index) => ({
      path: `usr/local/lib/node_modules/openclaw/dist/f-${index}.js`,
    }));
    const { compare, log, request, references } = await registryFixture({ changed });
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(request).toHaveBeenCalledTimes(6);
    expect(log).toHaveBeenCalledWith(expect.stringContaining("OCI runtime has too many changed files"));
  });

  it("rejects a compressed layer that exceeds the declared transfer size", async () => {
    const { compare, log, references } = await registryFixture({ declaredTargetLayerSize: 1 });
    expect(await compare(...references)).toBe("unknown");
    expect(log).toHaveBeenCalledWith(expect.stringContaining("exceeds the compressed descriptor size"));
  });

  it("classifies runtime search path changes as different and keeps registry content mismatches unknown", async () => {
    const env = await registryFixture({ environment: ["NODE_PATH=/mutable/node_modules"] });
    expect(await env.compare(...env.references)).toBe("different");
    expect(env.request).toHaveBeenCalledTimes(4);
    const corrupted = await registryFixture({ tamper: true });
    expect(await corrupted.compare(...corrupted.references)).toBe("unknown");
    expect(corrupted.log).toHaveBeenCalledOnce();
  });

  it("requires an observed platform manifest and classifies an OCI index as budget-exceeded", async () => {
    const { compare, log, references } = await registryFixture({ platformIndex: true });
    expect(await compare(...references)).toBe("budget-exceeded");
    expect(log).toHaveBeenCalledWith(expect.stringContaining("observed platform image manifest"));
  });

  it("serializes distinct overlapping image pairs and serves both with their own evidence", async () => {
    const first = await registryFixture({ fixtureId: "first-" });
    const second = await registryFixture({ fixtureId: "second-" });
    let release!: () => void;
    const gate = new Promise<void>(resolve => { release = resolve; });
    const compare = createCentralOpenClawRuntimeComparison({
      repository,
      accessToken: async () => "reader",
      log: vi.fn(),
      request: async (url, init) => {
        await gate;
        const result = await first.request(url, init);
        return result.status === 404 ? second.request(url, init) : result;
      },
    });
    const firstResult = compare(...first.references);
    const secondResult = compare(...second.references);
    expect(first.request).not.toHaveBeenCalled();
    release();
    await expect(firstResult).resolves.toBe("same");
    await expect(secondResult).resolves.toBe("same");
    expect(second.request).toHaveBeenCalledTimes(6);
  });

  it("never retrieves evidence from an external or mutable selected image", async () => {
    const { compare, request, references: [source] } = await registryFixture();
    expect(await compare(source, "elsewhere.invalid/image@sha256:" + "0".repeat(64))).toBe("unknown");
    expect(await compare(source, `${repository}/octogee-gateway:latest`)).toBe("unknown");
    expect(request).not.toHaveBeenCalled();
  });
});
