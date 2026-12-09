import { EventEmitter } from "node:events";
import type { ClientRequest, IncomingMessage } from "node:http";
import type { RequestOptions } from "node:https";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const h = vi.hoisted(() => ({
  log: vi.fn(),
  getMmAdminToken: vi.fn(),
  lookup: vi.fn(),
  httpsRequest: vi.fn(),
}));

vi.mock("node:dns/promises", () => ({ lookup: h.lookup }));
vi.mock("node:https", () => ({ request: h.httpsRequest }));
vi.mock("../config.js", () => ({ log: h.log }));
vi.mock("./client.js", () => ({
  getMmAdminToken: h.getMmAdminToken,
}));

import { AVATAR_MAX_BYTES, isPrivateOrReservedIp, mmUploadAvatar } from "./avatars.js";

const fetchMock = vi.fn();

function mockHttpsResponse(opts: {
  statusCode?: number;
  headers?: Record<string, string>;
  chunks?: Buffer[];
  error?: Error;
}) {
  return (
    _url: URL,
    _options: RequestOptions,
    callback: (res: IncomingMessage) => void,
  ): ClientRequest => {
    const req = Object.assign(new EventEmitter(), {
      end: vi.fn(() => {
        queueMicrotask(() => {
          if (opts.error) {
            req.emit("error", opts.error);
            return;
          }
          const res = Object.assign(new EventEmitter(), {
            statusCode: opts.statusCode ?? 200,
            headers: opts.headers ?? {},
            resume: vi.fn(),
            destroy: vi.fn(),
          }) as unknown as IncomingMessage;
          callback(res);
          for (const chunk of opts.chunks ?? []) {
            if ((res.destroy as ReturnType<typeof vi.fn>).mock.calls.length > 0) break;
            res.emit("data", chunk);
          }
          if ((res.destroy as ReturnType<typeof vi.fn>).mock.calls.length === 0) {
            res.emit("end");
          }
        });
      }),
      destroy: vi.fn(),
    }) as unknown as ClientRequest;
    return req;
  };
}

beforeEach(() => {
  vi.clearAllMocks();
  fetchMock.mockReset();
  h.httpsRequest.mockReset();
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
  it("pins the validated IP at connect time and uploads the image to Mattermost", async () => {
    h.httpsRequest.mockImplementationOnce(
      mockHttpsResponse({
        statusCode: 200,
        headers: { "content-type": "image/jpeg" },
        chunks: [Buffer.from([1, 2, 3])],
      }),
    );
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 200 }));

    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.jpg")).resolves.toBe(true);

    expect(h.lookup).toHaveBeenCalledTimes(1);
    expect(h.lookup).toHaveBeenCalledWith("images.test", { all: true });
    const [url, options] = h.httpsRequest.mock.calls[0] as [URL, RequestOptions];
    expect(url.toString()).toBe("https://images.test/avatar.jpg");
    expect(options.signal).toBeInstanceOf(AbortSignal);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock).toHaveBeenCalledWith("https://mm.test/api/v4/users/user-1/image", {
      method: "POST",
      headers: { Authorization: "Bearer admin-token" },
      body: expect.any(FormData),
    });
  });

  it("prevents DNS rebinding by pinning the connect-time lookup without re-querying DNS", async () => {
    h.lookup
      .mockResolvedValueOnce([{ address: "93.184.216.34", family: 4 }])
      .mockResolvedValueOnce([{ address: "169.254.169.254", family: 4 }]);
    let pinnedSingle: [string | null, number | undefined] = [null, undefined];
    let pinnedAll: Array<{ address: string; family: number }> = [];
    h.httpsRequest.mockImplementationOnce((url, options, callback) => {
      const lookupFn = options.lookup as (
        hostname: string,
        opts: { all?: boolean } | ((err: Error | null, addr: string, fam: number) => void),
        cb?: (err: Error | null, addrs: Array<{ address: string; family: number }>) => void,
      ) => void;
      lookupFn("rebind.test", (_err, addr, fam) => {
        pinnedSingle = [addr, fam];
      });
      lookupFn("rebind.test", { all: true }, (_err, addrs) => {
        pinnedAll = addrs;
      });
      return mockHttpsResponse({
        statusCode: 200,
        headers: { "content-type": "image/png" },
        chunks: [Buffer.from([1, 2])],
      })(url, options, callback);
    });
    fetchMock.mockResolvedValueOnce(new Response(null, { status: 200 }));

    await expect(mmUploadAvatar("user-1", "https://rebind.test/avatar.png")).resolves.toBe(true);
    expect(h.lookup).toHaveBeenCalledTimes(1);
    expect(pinnedSingle).toEqual(["93.184.216.34", 4]);
    expect(pinnedAll).toEqual([{ address: "93.184.216.34", family: 4 }]);
  });

  it("refuses HTTP redirects without following them", async () => {
    h.httpsRequest.mockImplementationOnce(
      mockHttpsResponse({
        statusCode: 302,
        headers: { location: "https://169.254.169.254/latest/meta-data/" },
      }),
    );

    await expect(mmUploadAvatar("user-1", "https://images.test/redirect.png")).resolves.toBe(false);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses non-https URLs without DNS lookup or request", async () => {
    await expect(mmUploadAvatar("user-1", "http://images.test/avatar.png")).resolves.toBe(false);
    await expect(mmUploadAvatar("user-1", "file:///etc/passwd")).resolves.toBe(false);
    await expect(mmUploadAvatar("user-1", "not a url")).resolves.toBe(false);
    expect(h.lookup).not.toHaveBeenCalled();
    expect(h.httpsRequest).not.toHaveBeenCalled();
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
    expect(h.httpsRequest).not.toHaveBeenCalled();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("refuses a multi-record DNS answer if any resolved IP is private", async () => {
    h.lookup.mockResolvedValueOnce([
      { address: "93.184.216.34", family: 4 },
      { address: "10.0.0.1", family: 4 },
    ]);
    await expect(mmUploadAvatar("user-1", "https://rebind.test/avatar.png")).resolves.toBe(false);
    expect(h.httpsRequest).not.toHaveBeenCalled();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("enforces the 5 MB streamed response limit on both content-length and chunked streams", async () => {
    h.httpsRequest.mockImplementationOnce(
      mockHttpsResponse({
        statusCode: 200,
        headers: { "content-length": String(AVATAR_MAX_BYTES + 1), "content-type": "image/png" },
        chunks: [Buffer.from([1])],
      }),
    );
    await expect(mmUploadAvatar("user-1", "https://images.test/huge-header.png")).resolves.toBe(false);
    expect(fetchMock).not.toHaveBeenCalled();

    const chunkSize = 1024 * 1024;
    const oversizedChunks = Array.from({ length: 6 }, () => Buffer.alloc(chunkSize));
    h.httpsRequest.mockImplementationOnce(
      mockHttpsResponse({
        statusCode: 200,
        headers: { "content-type": "image/png" },
        chunks: oversizedChunks,
      }),
    );
    await expect(mmUploadAvatar("user-1", "https://images.test/huge-stream.png")).resolves.toBe(false);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("returns false without Mattermost configuration, admin token, or a readable source image", async () => {
    delete process.env.MM_URL;
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);

    process.env.MM_URL = "https://mm.test";
    h.getMmAdminToken.mockResolvedValueOnce(null);
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);

    h.getMmAdminToken.mockResolvedValueOnce("admin-token");
    h.httpsRequest.mockImplementationOnce(mockHttpsResponse({ statusCode: 404 }));
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);
  });

  it("refuses trailing-dot internal hostnames and .svc cluster hostnames before DNS lookup or request", async () => {
    for (const url of [
      "https://localhost./avatar.png",
      "https://metadata.google.internal./avatar.png",
      "https://octogee-api.octogee.svc/avatar.png",
      "https://octogee-api.octogee.svc./avatar.png",
    ]) {
      h.lookup.mockClear();
      h.httpsRequest.mockClear();
      await expect(mmUploadAvatar("user-1", url)).resolves.toBe(false);
      expect(h.lookup, url).not.toHaveBeenCalled();
      expect(h.httpsRequest, url).not.toHaveBeenCalled();
    }
  });

  it("logs Mattermost upload failures and thrown download errors", async () => {
    h.httpsRequest.mockImplementationOnce(
      mockHttpsResponse({ statusCode: 200, chunks: [Buffer.from([1])] }),
    );
    fetchMock.mockResolvedValueOnce(new Response("too large", { status: 413 }));

    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("avatar upload 413: too large"));

    h.httpsRequest.mockImplementationOnce(
      mockHttpsResponse({ error: new Error("network down") }),
    );
    await expect(mmUploadAvatar("user-1", "https://images.test/avatar.png")).resolves.toBe(false);
    expect(h.log).toHaveBeenCalledWith(expect.stringContaining("avatar upload failed: Error: network down"));
  });
});
