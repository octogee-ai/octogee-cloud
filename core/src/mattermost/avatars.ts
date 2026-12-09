import { lookup } from "node:dns/promises";
import * as https from "node:https";
import type { IncomingMessage } from "node:http";
import { BlockList, isIP } from "node:net";

import { log } from "../config.js";
import { getMmAdminToken } from "./client.js";

export const AVATAR_MAX_BYTES = 5 * 1024 * 1024;
export const AVATAR_FETCH_TIMEOUT_MS = 10_000;

/* eslint-disable sonarjs/no-hardcoded-ip */
const GKE_SERVICE_CIDR = "34.118.224.0/20";

const RESERVED_CIDRS = [
  "0.0.0.0/8",
  "10.0.0.0/8",
  "100.64.0.0/10",
  "127.0.0.0/8",
  "169.254.0.0/16",
  "172.16.0.0/12",
  "192.0.0.0/24",
  "192.0.2.0/24",
  "192.88.99.0/24",
  "192.168.0.0/16",
  "198.18.0.0/15",
  "198.51.100.0/24",
  "203.0.113.0/24",
  "224.0.0.0/4",
  "240.0.0.0/4",
  GKE_SERVICE_CIDR,
  "::/96",
  "64:ff9b::/96",
  "64:ff9b:1::/48",
  "100::/64",
  "2001::/23",
  "2001:db8::/32",
  "2002::/16",
  "fc00::/7",
  "fe80::/10",
  "ff00::/8",
];
/* eslint-enable sonarjs/no-hardcoded-ip */

const BLOCKED_HOST_SUFFIXES = [".localhost", ".local", ".internal", ".svc"];

interface PinnedAvatarTarget {
  readonly url: URL;
  readonly address: string;
  readonly family: 4 | 6;
}

type TargetResolution =
  | { readonly ok: true; readonly target: PinnedAvatarTarget }
  | { readonly ok: false; readonly reason: string };

interface DownloadedAvatar {
  readonly bytes: Buffer;
  readonly contentType: string;
}

type LookupCallback = (
  err: NodeJS.ErrnoException | null,
  address: string | Array<{ address: string; family: number }>,
  family?: number,
) => void;

function addCidr(list: BlockList, cidr: string): void {
  const [address, prefixText, extra] = cidr.trim().split("/");
  const family = address ? isIP(address) : 0;
  const prefix = Number(prefixText);
  const maxPrefix = family === 4 ? 32 : 128;
  if (!address || family === 0 || extra !== undefined || !/^\d{1,3}$/.test(prefixText ?? "") || prefix > maxPrefix) {
    throw new Error(`not a CIDR range: ${cidr.trim()}`);
  }
  list.addSubnet(address, prefix, family === 4 ? "ipv4" : "ipv6");
}

function reservedRanges(): BlockList {
  const list = new BlockList();
  for (const cidr of RESERVED_CIDRS) addCidr(list, cidr);
  for (const cidr of (process.env.CLUSTER_SERVICE_CIDR ?? "").split(",")) {
    if (cidr.trim()) addCidr(list, cidr);
  }
  return list;
}

export function isPrivateOrReservedIp(ip: string): boolean {
  const address = ip.split("%")[0] ?? "";
  const family = isIP(address);
  if (family === 0) return true;
  return reservedRanges().check(address, family === 4 ? "ipv4" : "ipv6");
}

function normalizeHost(hostname: string): string {
  let host = hostname.toLowerCase();
  if (host.startsWith("[") && host.endsWith("]")) {
    host = host.slice(1, -1);
  }
  while (host.endsWith(".")) {
    host = host.slice(0, -1);
  }
  return host;
}

async function resolvePublicTarget(source: string): Promise<TargetResolution> {
  let url: URL;
  try {
    url = new URL(source);
  } catch {
    return { ok: false, reason: "the image source is not a url" };
  }
  if (url.protocol !== "https:") return { ok: false, reason: "the image source is not an https url" };
  const host = normalizeHost(url.hostname);
  if (host === "localhost" || BLOCKED_HOST_SUFFIXES.some((suffix) => host.endsWith(suffix))) {
    return { ok: false, reason: "the image host is internal" };
  }
  const literalFamily = isIP(host);
  if (literalFamily === 4 || literalFamily === 6) {
    if (isPrivateOrReservedIp(host)) {
      return { ok: false, reason: "the image host is a private or reserved address" };
    }
    return { ok: true, target: { url, address: host, family: literalFamily } };
  }
  const resolved = await lookup(host, { all: true });
  if (resolved.length === 0 || resolved.some(({ address }) => isPrivateOrReservedIp(address))) {
    return { ok: false, reason: "the image host resolves to a private or reserved address" };
  }
  const primary = resolved[0]!;
  return {
    ok: true,
    target: { url, address: primary.address, family: primary.family === 6 ? 6 : 4 },
  };
}

function createPinnedLookup(address: string, family: 4 | 6) {
  return (
    _hostname: string,
    options: { all?: boolean } | LookupCallback,
    callback?: LookupCallback,
  ): void => {
    const cb = typeof options === "function" ? options : callback;
    const all = typeof options === "object" && options !== null && options.all === true;
    if (!cb) return;
    if (all) {
      cb(null, [{ address, family }]);
      return;
    }
    cb(null, address, family);
  };
}

function readIncomingCapped(
  res: IncomingMessage,
  limit: number,
  onDone: (result: { kind: "ok"; bytes: Buffer } | { kind: "oversize" } | { kind: "error"; err: Error }) => void,
): void {
  const declared = Number(res.headers["content-length"] ?? "0");
  if (declared > limit) {
    res.destroy();
    onDone({ kind: "oversize" });
    return;
  }
  const chunks: Buffer[] = [];
  let total = 0;
  let settled = false;
  const finish = (result: { kind: "ok"; bytes: Buffer } | { kind: "oversize" } | { kind: "error"; err: Error }) => {
    if (settled) return;
    settled = true;
    onDone(result);
  };
  res.on("data", (chunk: Buffer | Uint8Array) => {
    const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk);
    total += buf.byteLength;
    if (total > limit) {
      res.destroy();
      finish({ kind: "oversize" });
      return;
    }
    chunks.push(buf);
  });
  res.on("end", () => finish({ kind: "ok", bytes: Buffer.concat(chunks, total) }));
  res.on("error", (err) => finish({ kind: "error", err }));
}

function downloadPinnedAvatar(target: PinnedAvatarTarget): Promise<DownloadedAvatar | "oversize" | null> {
  return new Promise((resolve, reject) => {
    let settled = false;
    const finish = (value: DownloadedAvatar | "oversize" | null) => {
      if (settled) return;
      settled = true;
      resolve(value);
    };
    const fail = (err: unknown) => {
      if (settled) return;
      settled = true;
      reject(err);
    };
    const req = https.request(
      target.url,
      {
        method: "GET",
        lookup: createPinnedLookup(target.address, target.family) as https.RequestOptions["lookup"],
        signal: AbortSignal.timeout(AVATAR_FETCH_TIMEOUT_MS),
      },
      (res) => {
        const status = res.statusCode ?? 0;
        if (status < 200 || status >= 300) {
          res.resume();
          finish(null);
          return;
        }
        const rawContentType = res.headers["content-type"];
        const contentType = Array.isArray(rawContentType)
          ? rawContentType[0] || "image/png"
          : rawContentType || "image/png";
        readIncomingCapped(res, AVATAR_MAX_BYTES, (outcome) => {
          if (outcome.kind === "oversize") {
            req.destroy();
            finish("oversize");
          } else if (outcome.kind === "error") {
            fail(outcome.err);
          } else {
            finish({ bytes: outcome.bytes, contentType });
          }
        });
      },
    );
    req.on("error", fail);
    req.end();
  });
}

export async function mmUploadAvatar(userId: string, imageUrl: string): Promise<boolean> {
  const MM_URL = process.env.MM_URL;
  const token = await getMmAdminToken();
  if (!MM_URL || !token) return false;

  try {
    const resolved = await resolvePublicTarget(imageUrl);
    if (!resolved.ok) {
      log(`⚠ [mattermost] avatar source refused: ${resolved.reason}`);
      return false;
    }
    const downloaded = await downloadPinnedAvatar(resolved.target);
    if (downloaded === "oversize") {
      log(`⚠ [mattermost] avatar source refused: the image is larger than ${AVATAR_MAX_BYTES} bytes`);
      return false;
    }
    if (!downloaded) return false;
    const ext = downloaded.contentType.includes("jpeg") || downloaded.contentType.includes("jpg") ? ".jpg" : ".png";

    const blob = new Blob([new Uint8Array(downloaded.bytes)], { type: downloaded.contentType });
    const form = new FormData();
    form.append("image", blob, `avatar${ext}`);

    const resp = await fetch(`${MM_URL}/api/v4/users/${userId}/image`, {
      method: "POST",
      headers: { Authorization: `Bearer ${token}` },
      body: form,
    });
    if (!resp.ok) {
      const text = await resp.text().catch(() => "");
      log(`⚠ [mattermost] avatar upload ${resp.status}: ${text.slice(0, 200)}`);
      return false;
    }
    return true;
  } catch (err) {
    log(`⚠ [mattermost] avatar upload failed: ${err}`);
    return false;
  }
}
