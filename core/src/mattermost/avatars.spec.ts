import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({
  log: vi.fn(),
  getMmAdminToken: vi.fn(),
  lookup: vi.fn(),
}));

vi.mock("node:dns/promises", () => ({ lookup: h.lookup }));
vi.mock("../config.js", () => ({ log: h.log }));
vi.mock("./client.js", () => ({
  getMmAdminToken: h.getMmAdminToken,
}));

import { AVATAR_MAX_BYTES, isPrivateOrReservedIp, mmUploadAvatar } from "./avatars.js";

const fetchMock = vi.fn();

beforeEach(() => {
  vi.clearAllMocks();
  fetchMock.mockReset();
  vi.stubGlobal("fetch", fetchMock);
  process.env.MM_URL = "https://mm.test";
  delete process.env.CLUSTER_SERVICE_CIDR;
  h.getMmAdminToken.mockResolvedValue("admin-token");
  h.lookup.mockResolvedValue([{ address: "93.184.216.34", family: 4 }]);
});

afterEach(() => {
  vi.unstubAllGlobals();
  delete process.env.MM_URL;
  delete process.env.CLUSTER_SERVICE_CIDR;
});

describe("isPrivateOrReservedIp", () => {
  it.each([
    "127.0.0.1",
    "10.0.0.1",
    "172.16.0.1",
    "172.31.255.254",
    "192.168.1.1",
    "169.254.169.254",
    "100.64.0.1",
    "0.0.0.0",
    "224.0.0.1",
    "255.255.255.255",
    "34.118.224.1",
    "34.118.239.254",
    "::1",
    "::",
    "fe80::1",
    "fe80::1%eth0",
    "fc00::1",
    "fd12:3456::1",
    "::ffff:127.0.0.1",
    "::ffff:169.254.169.254",
    "::ffff:34.118.224.1",
    "::ffff:2276:e001",
    "not-an-ip",
  ])("rejects private or reserved IP %s", (ip) => {
    expect(isPrivateOrReservedIp(ip)).toBe(true);
  });

  it.each([
    "93.184.216.34",
    "1.1.1.1",
    "34.118.223.255",
    "34.118.240.0",
    "2606:2800:220:1:248:1893:25c8:1946",
  ])("allows public IP %s", (ip) => {
    expect(isPrivateOrReservedIp(ip)).toBe(false);
  });

  it("rejects IPs inside env CLUSTER_SERVICE_CIDR", () => {
    process.env.CLUSTER_SERVICE_CIDR = "198.51.200.0/24, 2001:db9::/32";
    expect(isPrivateOrReservedIp("198.51.200.42")).toBe(true);
    expect(isPrivateOrReservedIp("::ffff:198.51.200.42")).toBe(true);
    expect(isPrivateOrReservedIp("2001:db9::1")).toBe(true);
    expect(isPrivateOrReservedIp("198.51.201.1")).toBe(false);
  });
});

describe("mmUploadAvatar", () => {
  it("downloads the image with redirect error and uploads it to the Mattermost user image endpoint", async () => {
    fetchMock
      .mockResolvedValueOnce(new Response(new Uint8Array([1, 2, 3]), {
        status: 200,
        headers: { "content-type": "image/jpeg" },
      }))
      .mockResolvedValueOnce(new Response(null, { status: 200 }));

    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.jpg")).resolves.toBe(true);

    expect(h.lookup).toHaveBeenCalledWith("images.test", { all: true });
    expect(fetchMock).toHaveBeenNthCalledWith(1, "https://images.test/avatar.jpg", {
      redirect: "error",
      signal: expect.any(AbortSignal),
    });
    expect(fetchMock).toHaveBeenNthCalledWith(2, "https://mm.test/api/v4/users/user-1/image", {
      method: "POST",
      headers: { Authorization: "Bearer admin-token" },
      body: expect.any(FormData),
    });
  });

  it("refuses non-https URLs without DNS lookup or fetch", async () => {
    await expect(mmUploadAvatar("user-1", "http://images.test/avatar.png")).resolves.toBe(false);
    await expect(mmUploadAvatar("user-1", "file:///etc/passwd")).resolves.toBe(false);
    await expect(mmUploadAvatar("user-1", "not a url")).resolves.toBe(false);
    expect(h.lookup).not.toHaveBeenCalled();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses hosts that resolve to private, metadata, GKE service CIDR, or CLUSTER_SERVICE_CIDR IPs", async () => {
    process.env.CLUSTER_SERVICE_CIDR = "203.0.114.0/24";

    for (const ip of ["169.254.169.254", "10.0.0.5", "34.118.224.1", "203.0.114.7", "::1"]) {
      h.lookup.mockResolvedValueOnce([{ address: ip, family: ip.includes(":") ? 6 : 4 }]);
      await expect(mmUploadAvatar("user-1", "https://evil.test/avatar.png")).resolves.toBe(false);
    }
    await expect(mmUploadAvatar("user-1", "https://169.254.169.254/latest")).resolves.toBe(false);
    await expect(mmUploadAvatar("user-1", "https://34.118.224.1/api")).resolves.toBe(false);
    await expect(mmUploadAvatar("user-1", "https://metadata.google.internal/computeMetadata/v1/")).resolves.toBe(false);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses a multi-record DNS answer if any resolved IP is private", async () => {
    h.lookup.mockResolvedValueOnce([
      { address: "93.184.216.34", family: 4 },
      { address: "10.0.0.1", family: 4 },
    ]);
    await expect(mmUploadAvatar("user-1", "https://rebind.test/avatar.png")).resolves.toBe(false);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("enforces the 5 MB streamed response limit on both content-length and chunked streams", async () => {
    fetchMock.mockResolvedValueOnce(new Response(new Uint8Array([1]), {
      status: 200,
      headers: { "content-length": String(AVATAR_MAX_BYTES + 1), "content-type": "image/png" },
    }));
    await expect(mmUploadAvatar("user-1", "https://images.test/huge-header.png")).resolves.toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(1);

    const chunkSize = 1024 * 1024;
    let emitted = 0;
    const oversizedStream = new ReadableStream<Uint8Array>({
      pull(controller) {
        if (emitted > AVATAR_MAX_BYTES) {
          controller.close();
          return;
        }
        emitted += chunkSize;
        controller.enqueue(new Uint8Array(chunkSize));
      },
    });
    fetchMock.mockReset().mockResolvedValueOnce(new Response(oversizedStream, {
      status: 200,
      headers: { "content-type": "image/png" },
    }));
    await expect(mmUploadAvatar("user-1", "https://images.test/huge-stream.png")).resolves.toBe(false);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("returns false without Mattermost configuration, admin token, or a readable source image", async () => {
    delete process.env.MM_URL;
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);

    process.env.MM_URL = "https://mm.test";
    h.getMmAdminToken.mockResolvedValueOnce(null);
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);

    h.getMmAdminToken.mockResolvedValueOnce("admin-token");
    fetchMock.mockResolvedValueOnce(new Response("missing", { status: 404 }));
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);
  });

  it("refuses trailing-dot internal hostnames and .svc cluster hostnames before DNS lookup or fetch", async () => {
    for (const url of [
      "https://localhost./avatar.png",
      "https://metadata.google.internal./avatar.png",
      "https://octogee-api.octogee.svc/avatar.png",
      "https://octogee-api.octogee.svc./avatar.png",
    ]) {
      h.lookup.mockClear();
      fetchMock.mockClear();
      await expect(mmUploadAvatar("user-1", url)).resolves.toBe(false);
      expect(h.lookup, url).not.toHaveBeenCalled();
      expect(fetchMock, url).not.toHaveBeenCalled();
    }
  });

  it("passes an abort timeout signal when fetching the source image", async () => {
    fetchMock
      .mockResolvedValueOnce(new Response(new Uint8Array([1, 2]), { status: 200, headers: { "content-type": "image/png" } }))
      .mockResolvedValueOnce(new Response("ok", { status: 200 }));

    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(true);
    const [, init] = fetchMock.mock.calls[0] as [string, RequestInit];
    expect(init.redirect).toBe("error");
    expect(init.signal).toBeInstanceOf(AbortSignal);
  });

  it("logs Mattermost upload failures and thrown fetch errors", async () => {
    fetchMock
      .mockResolvedValueOnce(new Response(new Uint8Array([1]), { status: 200 }))
      .mockResolvedValueOnce(new Response("too large", { status: 413 }));

    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("avatar upload 413: too large"));

    fetchMock.mockReset().mockRejectedValueOnce(new Error("network down"));
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("avatar upload failed: Error: network down"));
  });
});
