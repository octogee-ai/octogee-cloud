import { createHash } from "node:crypto";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, join } from "node:path";
import { afterEach, describe, expect, it, vi } from "vitest";
import {
  BUCKET, checkBuiltSource, evidenceTable, objectName, pinFor, publishBuild, publishObject,
} from "../../gateway/openclaw-tarball/publish.mjs";

const sha = (fill: string) => fill.repeat(40);
const digest = (text: string) => createHash("sha256").update(text).digest("hex");
const scratch: string[] = [];
const temp = () => {
  const directory = mkdtempSync(join(tmpdir(), "refresh-publish-"));
  scratch.push(directory);
  return directory;
};
afterEach(() => {
  for (const directory of scratch.splice(0)) rmSync(directory, { recursive: true, force: true });
});

interface Stored { bytes: string; generation: string }

function fakeCloud(initial: Record<string, Stored> = {}, releaseTarget?: string, isPrerelease = true) {
  const bucket: Record<string, Stored> = { ...initial };
  const calls: string[][] = [];
  let created: string[] | undefined;
  const run = vi.fn((command: string, args: string[]) => {
    calls.push([command, ...args]);
    if (command === "gcloud" && args[2] === "describe") {
      const name = basename(args[3]);
      return bucket[name] ? JSON.stringify({ name, generation: bucket[name].generation }) : "";
    }
    if (command === "gcloud" && args[1] === "cp") {
      const [source, target] = args.slice(-2);
      if (source.startsWith(BUCKET)) {
        const [name] = basename(source).split("#");
        writeFileSync(target, bucket[name].bytes);
      } else {
        const name = basename(target);
        if (bucket[name]) throw new Error("412 precondition failed");
        bucket[name] = { bytes: readFileSync(source, "utf8"), generation: `17${Object.keys(bucket).length}` };
      }
      return "";
    }
    if (command === "gh" && args[1] === "view") return releaseTarget ? JSON.stringify({ targetCommitish: releaseTarget, isPrerelease }) : "";
    if (command === "gh" && args[1] === "create") { created = args; return ""; }
    return "";
  });
  return { bucket, calls, run, created: () => created };
}

describe("write-once package publication", () => {
  it("derives the object name from the first eight characters of the full hash", () => {
    expect(objectName("root", digest("root"))).toBe(`openclaw-fork-${digest("root").slice(0, 8)}.tgz`);
    expect(objectName("mattermost", digest("mm"))).toBe(`openclaw-mattermost-${digest("mm").slice(0, 8)}.tgz`);
    expect(() => objectName("root", "abc")).toThrow("full sha256");
  });

  it("creates a missing object with generation-zero precondition and reads back its bytes", () => {
    const directory = temp();
    const file = join(directory, "root.tgz");
    writeFileSync(file, "root bytes");
    const cloud = fakeCloud();
    const result = publishObject({ kind: "root", file }, cloud.run, directory);
    expect(result).toEqual({ kind: "root", name: `openclaw-fork-${digest("root bytes").slice(0, 8)}.tgz`, generation: "170", sha256: digest("root bytes"), outcome: "created" });
    expect(cloud.calls).toContainEqual(["gcloud", "storage", "cp", "--if-generation-match=0", file, `${BUCKET}/${result.name}`]);
    expect(cloud.calls).toContainEqual(expect.arrayContaining(["gcloud", "storage", "cp", `${BUCKET}/${result.name}#170`]));
  });

  it("reuses an existing object only when its complete hash matches the packed archive", () => {
    const directory = temp();
    const file = join(directory, "root.tgz");
    writeFileSync(file, "root bytes");
    const name = `openclaw-fork-${digest("root bytes").slice(0, 8)}.tgz`;
    const same = fakeCloud({ [name]: { bytes: "root bytes", generation: "99" } });
    expect(publishObject({ kind: "root", file }, same.run, directory)).toMatchObject({ generation: "99", outcome: "reused" });
    expect(same.calls.some(call => call.includes("--if-generation-match=0"))).toBe(false);
    const collision = fakeCloud({ [name]: { bytes: "other bytes with the same prefix", generation: "98" } });
    expect(() => publishObject({ kind: "root", file }, collision.run, directory)).toThrow("never overwrite it");
  });

  it("refuses a dirty checkout, an archive from another commit, or a Mattermost archive of another version", () => {
    const checkout = temp();
    mkdirSync(join(checkout, "dist"));
    writeFileSync(join(checkout, "dist/build-info.json"), JSON.stringify({ commit: sha("a") }));
    const archives = (mattermostVersion: string, mattermostCommit = sha("a")) => vi.fn((command: string, args: string[]) => {
      if (command === "git") return "";
      const mattermost = args[1].includes("mm");
      if (args.at(-1) === "package/dist/build-info.json") return JSON.stringify({ commit: mattermost ? mattermostCommit : sha("a") });
      return JSON.stringify({ version: mattermost ? mattermostVersion : "2026.12.1" });
    });
    expect(() => checkBuiltSource({ checkout, root: "root.tgz", mattermost: "mm.tgz", sourceSha: sha("a") }, archives("2026.12.1"))).not.toThrow();
    expect(() => checkBuiltSource({ checkout, root: "root.tgz", mattermost: "mm.tgz", sourceSha: sha("a") }, archives("2026.11.9"))).toThrow("mm.tgz is version 2026.11.9, not the root package version 2026.12.1");
    expect(() => checkBuiltSource({ checkout, root: "root.tgz", mattermost: "mm.tgz", sourceSha: sha("a") }, archives("2026.12.1", sha("b")))).toThrow(`mm.tgz was built from ${sha("b")}`);
    expect(() => checkBuiltSource({ checkout, root: "root.tgz", mattermost: "mm.tgz", sourceSha: sha("b") }, archives("2026.12.1"))).toThrow("dist/build-info.json was built from");
    expect(() => checkBuiltSource({ checkout, root: "root.tgz", mattermost: "mm.tgz", sourceSha: sha("a") }, () => " M src/file.ts")).toThrow("must be clean");
  });

  it("publishes both archives, mirrors them on the release, verifies the mirror and writes the pin", async () => {
    const checkout = temp();
    mkdirSync(join(checkout, "dist"));
    writeFileSync(join(checkout, "dist/build-info.json"), JSON.stringify({ commit: sha("a") }));
    const root = join(checkout, "root.tgz"), mattermost = join(checkout, "mm.tgz");
    writeFileSync(root, "root bytes");
    writeFileSync(mattermost, "mattermost bytes");
    const cloud = fakeCloud();
    const run = vi.fn((command: string, args: string[]) => {
      if (command === "git") return args.includes("rev-parse") ? `${sha("a")}\n` : "";
      if (command === "tar") return args.at(-1) === "package/package.json" ? JSON.stringify({ version: "2026.12.1" }) : JSON.stringify({ commit: sha("a") });
      return cloud.run(command, args);
    });
    const download = vi.fn(async (url: string) => Buffer.from(url.endsWith(objectName("root", digest("root bytes"))) ? "root bytes" : "mattermost bytes"));
    const pins: object[] = [];
    const result = await publishBuild({ checkout, root, mattermost, "release-tag": "gateway-aaaaaaaaaaaa-20261202" }, { run, download, writePin: pin => pins.push(pin) });
    const expectedPin = {
      upstreamRef: "main", sourceSha: sha("a"),
      openclawObject: objectName("root", digest("root bytes")), mattermostObject: objectName("mattermost", digest("mattermost bytes")),
      openclawSha256: digest("root bytes"), mattermostSha256: digest("mattermost bytes"),
      releaseRepository: "ceckert/openclaw", releaseTag: "gateway-aaaaaaaaaaaa-20261202",
    };
    expect(pins).toEqual([expectedPin]);
    expect(result.pin).toEqual(expectedPin);
    expect(result.objects.map(object => object.outcome)).toEqual(["created", "created"]);
    const created = cloud.created()!;
    expect(created.slice(0, 7)).toEqual(["release", "create", "gateway-aaaaaaaaaaaa-20261202", "--repo", "ceckert/openclaw", "--target", sha("a")]);
    expect(created.slice(-2).map(asset => basename(asset))).toEqual([expectedPin.openclawObject, expectedPin.mattermostObject]);
    expect(download.mock.calls.map(([url]) => url)).toEqual(result.mirror);
    expect(result.evidence).toBe(evidenceTable(result.objects));
    expect(result.evidence).toContain(`| \`${expectedPin.openclawObject}\` | \`170\` | \`${digest("root bytes")}\` |`);
  });

  it("keeps an existing release only when it is a prerelease targeting the published commit, and refuses a tampered mirror", async () => {
    const checkout = temp();
    mkdirSync(join(checkout, "dist"));
    writeFileSync(join(checkout, "dist/build-info.json"), JSON.stringify({ commit: sha("a") }));
    const root = join(checkout, "root.tgz"), mattermost = join(checkout, "mm.tgz");
    writeFileSync(root, "root bytes");
    writeFileSync(mattermost, "mattermost bytes");
    const make = (target: string, isPrerelease = true) => {
      const cloud = fakeCloud({}, target, isPrerelease);
      const run = vi.fn((command: string, args: string[]) => {
        if (command === "git") return args.includes("rev-parse") ? sha("a") : "";
        if (command === "tar") return args.at(-1) === "package/package.json" ? JSON.stringify({ version: "2026.12.1" }) : JSON.stringify({ commit: sha("a") });
        return cloud.run(command, args);
      });
      return { cloud, run };
    };
    const wrongTarget = make(sha("b"));
    await expect(publishBuild({ checkout, root, mattermost, "release-tag": "t" }, { run: wrongTarget.run, download: async () => Buffer.from(""), writePin: vi.fn() }))
      .rejects.toThrow(`Release t targets ${sha("b")}, not ${sha("a")}`);
    const fullRelease = make(sha("a"), false);
    await expect(publishBuild({ checkout, root, mattermost, "release-tag": "t" }, { run: fullRelease.run, download: async () => Buffer.from(""), writePin: vi.fn() }))
      .rejects.toThrow("Release t is not a prerelease");
    const tampered = make(sha("a"));
    const writePin = vi.fn();
    await expect(publishBuild({ checkout, root, mattermost, "release-tag": "t" }, { run: tampered.run, download: async () => Buffer.from("tampered"), writePin }))
      .rejects.toThrow("Mirror asset");
    expect(tampered.cloud.created()).toBeUndefined();
    expect(writePin).not.toHaveBeenCalled();
  });

  it("publishes root and mattermost concurrently when runAsync is provided", async () => {
    const checkout = temp();
    mkdirSync(join(checkout, "dist"));
    writeFileSync(join(checkout, "dist/build-info.json"), JSON.stringify({ commit: sha("a") }));
    const root = join(checkout, "root.tgz"), mattermost = join(checkout, "mm.tgz");
    writeFileSync(root, "root bytes");
    writeFileSync(mattermost, "mattermost bytes");
    const cloud = fakeCloud();
    const run = vi.fn((command: string, args: string[]) => {
      if (command === "git") return args.includes("rev-parse") ? `${sha("a")}\n` : "";
      if (command === "tar") return args.at(-1) === "package/package.json" ? JSON.stringify({ version: "2026.12.1" }) : JSON.stringify({ commit: sha("a") });
      return cloud.run(command, args);
    });
    let inFlight = 0;
    let peakInFlight = 0;
    const runAsync = vi.fn(async (command: string, args: string[]) => {
      inFlight += 1;
      peakInFlight = Math.max(peakInFlight, inFlight);
      await new Promise(done => setTimeout(done, 10));
      try {
        return cloud.run(command, args);
      } finally {
        inFlight -= 1;
      }
    });
    const download = vi.fn(async (url: string) => Buffer.from(url.endsWith(objectName("root", digest("root bytes"))) ? "root bytes" : "mattermost bytes"));
    const result = await publishBuild({ checkout, root, mattermost, "release-tag": "gateway-aaaaaaaaaaaa-20261208" }, { run, runAsync, download, writePin: vi.fn() });
    expect(peakInFlight).toBe(2);
    expect(result.objects.map(object => object.outcome)).toEqual(["created", "created"]);
  });

  it("requires the checkout and both archives", async () => {
    await expect(publishBuild({ root: "r", mattermost: "m" }, { run: vi.fn(), download: vi.fn() })).rejects.toThrow("--checkout is required");
  });

  it("builds the pin from the published objects", () => {
    const objects = [
      { kind: "root", name: "openclaw-fork-11111111.tgz", sha256: "1".repeat(64), generation: "1" },
      { kind: "mattermost", name: "openclaw-mattermost-22222222.tgz", sha256: "2".repeat(64), generation: "2" },
    ];
    expect(pinFor({ sourceSha: sha("a"), objects, repository: "r/o", tag: "t" })).toMatchObject({ openclawObject: "openclaw-fork-11111111.tgz", mattermostSha256: "2".repeat(64), releaseRepository: "r/o" });
  });
});
