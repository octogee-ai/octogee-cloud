import { expect, it, vi } from "vitest";
import { createGcsUserBlobErasure } from "./gcs-blob-erasure.js";

const artifactId = "a".repeat(64);
const scope = { uid: "uid-ada", slug: "ada", chatArtifactIds: [artifactId] };
const generation = "1234567890123456789";

it("erases only owned prefixes across pages using exact generations", async () => {
  const objects = new Map([
    ["agent-imports/uid-ada/a/source.zip", [generation, "567"]],
    ["agent-imports/uid-adam/a/source.zip", ["22"]],
    ["customers/ada/file", ["33"]],
    ["customers/adams/file", ["44"]],
    [`chat-artifacts/${artifactId}/attempts/1/markdown.md`, ["55"]],
    [`chat-artifacts/${"b".repeat(64)}/attempts/1/markdown.md`, ["66"]],
  ]);
  const request = vi.fn(async (url: URL, method: "GET" | "DELETE") => {
    if (method === "DELETE") {
      const name = decodeURIComponent(url.pathname.split("/").at(-1)!);
      const expected = url.searchParams.get("generation");
      expect(url.searchParams.get("ifGenerationMatch")).toBe(expected);
      objects.set(name, objects.get(name)!.filter((value) => value !== expected));
      return undefined;
    }
    expect(url.searchParams.get("versions")).toBe("true");
    const targets = [...objects].flatMap(([name, values]) => name.startsWith(url.searchParams.get("prefix")!)
      ? values.map((generation) => ({ name, generation })) : []);
    return url.searchParams.has("pageToken") ? { items: targets.slice(1) }
      : { items: targets.slice(0, 1), ...(targets.length > 1 ? { nextPageToken: "page-2" } : {}) };
  });
  const erasure = createGcsUserBlobErasure({ BLOB_STORE_BACKEND: "gcs", BLOB_GCS_BUCKET: "test-bucket" }, request)!;
  await expect(erasure.remaining(scope)).resolves.toHaveLength(3);
  await erasure.erase(scope);
  await expect(erasure.remaining(scope)).resolves.toEqual([]);
  expect([...objects.values()].flat()).toEqual(["22", "44", "66"]);
});

it("rejects malformed identifiers and out-of-scope listing results before deletion", async () => {
  const request = vi.fn(async () => ({ items: [{ name: "agent-imports/other/a", generation }] }));
  const erasure = createGcsUserBlobErasure({ BLOB_STORE_BACKEND: "gcs", BLOB_GCS_BUCKET: "test-bucket" }, request)!;
  await expect(erasure.erase({ ...scope, chatArtifactIds: ["../foreign"] })).rejects.toThrow("invalid user scope");
  expect(request).not.toHaveBeenCalled();
  await expect(erasure.erase(scope)).rejects.toThrow("invalid GCS erasure target");
  expect(request).toHaveBeenCalledTimes(1);
});

it("resumes incomplete erasure and fails verification while an owned generation remains", async () => {
  const generations = new Set(["100", "200"]);
  let fail = true;
  const request = vi.fn(async (url: URL, method: "GET" | "DELETE") => {
    const name = "customers/ada/uploaded.bin";
    if (method === "GET") {
      return url.searchParams.get("prefix") === "customers/ada/"
        ? { items: [...generations].map(generation => ({ name, generation })) }
        : {};
    }
    const target = url.searchParams.get("generation")!;
    if (target === "200" && fail) throw new Error("provider unavailable");
    generations.delete(target);
    return undefined;
  });
  const erasure = createGcsUserBlobErasure({ BLOB_STORE_BACKEND: "gcs", BLOB_GCS_BUCKET: "test-bucket" }, request)!;
  await expect(erasure.erase(scope)).rejects.toThrow("provider unavailable");
  await expect(erasure.remaining(scope)).resolves.toEqual(["gcs/customers/ada/uploaded.bin"]);
  fail = false;
  await erasure.erase(scope);
  await expect(erasure.remaining(scope)).resolves.toEqual([]);
});
