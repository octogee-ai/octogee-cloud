import * as fs from "node:fs";
import * as os from "node:os";
import * as path from "node:path";
import { afterAll, afterEach, describe, expect, it, vi } from "vitest";

const TEST_ROOT = fs.mkdtempSync(path.join(os.tmpdir(), "octogee-service-git-key-"));
const KEYS_DIR = path.join(TEST_ROOT, "keys");
afterAll(() => fs.rmSync(TEST_ROOT, { recursive: true, force: true }));

vi.mock("../lib/internal-fetch.js", () => ({ internalFetch: vi.fn(async () => new Response(null, { status: 204 })) }));

const logged = vi.hoisted(() => ({ lines: [] as string[], failures: [] as string[] }));

vi.mock("../lib/config.js", () => ({
  log: (line: string, fields?: { status?: string }) => {
    logged.lines.push(line);
    if (fields?.status === "failed") logged.failures.push(line);
  },
  dlog: () => {},
  GIT_API_URL: "https://gitea.test/api/v1",
  GIT_SSH_HOST: "gitea.test",
  OPENCLAW_DIR: TEST_ROOT,
  CUSTOMERS_DIR: path.join(TEST_ROOT, "customers"),
  CUSTOMER_KEYS_DIR: KEYS_DIR,
  AGENTS_DIR: path.join(TEST_ROOT, "agents"),
}));

const { prepareServiceGitKey, generateUserSshKey, readLocalUserPubKey } = await import("../lib/git.js");
const { serviceGitKeyHolder } = await import("../lib/service-git-key-holder.js");
const { brokeredGitHost } = await import("../lib/gitea-admin-broker-client.js");
const { internalFetch } = await import("../lib/internal-fetch.js");

const HOLDER = "shared-blue/octogee-gateway-shared-blue-5bc59-p946t";

afterEach(() => {
  fs.rmSync(KEYS_DIR, { recursive: true, force: true });
  logged.lines.length = 0;
  logged.failures.length = 0;
  vi.mocked(internalFetch).mockClear();
});

describe("retired per-pod SSH key generation and broker registration", () => {
  it("writes zero SSH key files to disk in prepareServiceGitKey and generateUserSshKey", () => {
    const key = prepareServiceGitKey("lin", HOLDER);

    expect(key.publicKey).toBe("");
    key.registered();
    expect(generateUserSshKey("lin")).toBe("");
    expect(readLocalUserPubKey("lin")).toBeNull();
    expect(serviceGitKeyHolder("lin")).toBeNull();
    expect(fs.existsSync(path.join(KEYS_DIR, "lin"))).toBe(false);
  });

  it("still validates non-empty holder and canonical slug", () => {
    expect(() => prepareServiceGitKey("lin", "")).toThrow("needs the holder");
    expect(() => generateUserSshKey("../bad")).toThrow("Invalid SSH key owner");
    expect(fs.existsSync(KEYS_DIR)).toBe(false);
  });

  it("makes zero HTTP calls from retired brokeredGitHost SSH key methods", async () => {
    await expect(brokeredGitHost.registerKey("lin", "ssh-ed25519 AAAA")).resolves.toBeUndefined();
    await expect(brokeredGitHost.listKeys("lin")).resolves.toEqual([]);
    await expect(brokeredGitHost.releaseKey("lin", "ssh-ed25519 AAAA")).resolves.toBeUndefined();
    expect(internalFetch).not.toHaveBeenCalled();
  });
});
