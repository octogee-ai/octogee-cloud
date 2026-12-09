import { lookup } from "node:dns/promises";
import { BlockList, isIP } from "node:net";
import { log } from "../config.js";
import { getMmAdminToken } from "./client.js";
export const AVATAR_MAX_BYTES = 5 * 1024 * 1024;
export const AVATAR_FETCH_TIMEOUT_MS = 10_000;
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
const BLOCKED_HOST_SUFFIXES = [".localhost", ".local", ".internal", ".svc"];
function addCidr(list, cidr) {
    const [address, prefixText, extra] = cidr.trim().split("/");
    const family = address ? isIP(address) : 0;
    const prefix = Number(prefixText);
    const maxPrefix = family === 4 ? 32 : 128;
    if (!address || family === 0 || extra !== undefined || !/^\d{1,3}$/.test(prefixText ?? "") || prefix > maxPrefix) {
        throw new Error(`not a CIDR range: ${cidr.trim()}`);
    }
    list.addSubnet(address, prefix, family === 4 ? "ipv4" : "ipv6");
}
function reservedRanges() {
    const list = new BlockList();
    for (const cidr of RESERVED_CIDRS)
        addCidr(list, cidr);
    for (const cidr of (process.env.CLUSTER_SERVICE_CIDR ?? "").split(",")) {
        if (cidr.trim())
            addCidr(list, cidr);
    }
    return list;
}
export function isPrivateOrReservedIp(ip) {
    const address = ip.split("%")[0] ?? "";
    const family = isIP(address);
    if (family === 0)
        return true;
    return reservedRanges().check(address, family === 4 ? "ipv4" : "ipv6");
}
async function refusalReason(source) {
    let url;
    try {
        url = new URL(source);
    }
    catch {
        return "the image source is not a url";
    }
    if (url.protocol !== "https:")
        return "the image source is not an https url";
    const host = url.hostname.toLowerCase().replace(/^\[|\]$/g, "").replace(/\.+$/, "");
    if (host === "localhost" || BLOCKED_HOST_SUFFIXES.some((suffix) => host.endsWith(suffix))) {
        return "the image host is internal";
    }
    if (isIP(host))
        return isPrivateOrReservedIp(host) ? "the image host is a private or reserved address" : null;
    const resolved = await lookup(host, { all: true });
    if (resolved.length === 0 || resolved.some(({ address }) => isPrivateOrReservedIp(address))) {
        return "the image host resolves to a private or reserved address";
    }
    return null;
}
async function readCapped(response, limit) {
    const declared = Number(response.headers.get("content-length") ?? "0");
    if (declared > limit) {
        await response.body?.cancel();
        return null;
    }
    const reader = response.body?.getReader();
    if (!reader)
        return new Uint8Array();
    const chunks = [];
    let total = 0;
    for (;;) {
        const { done, value } = await reader.read();
        if (done)
            break;
        total += value.byteLength;
        if (total > limit) {
            await reader.cancel();
            return null;
        }
        chunks.push(value);
    }
    const bytes = new Uint8Array(total);
    let offset = 0;
    for (const chunk of chunks) {
        bytes.set(chunk, offset);
        offset += chunk.byteLength;
    }
    return bytes;
}
export async function mmUploadAvatar(userId, imageUrl) {
    const MM_URL = process.env.MM_URL;
    const token = await getMmAdminToken();
    if (!MM_URL || !token)
        return false;
    try {
        const refused = await refusalReason(imageUrl);
        if (refused) {
            log(`⚠ [mattermost] avatar source refused: ${refused}`);
            return false;
        }
        const imgResp = await fetch(imageUrl, {
            redirect: "error",
            signal: AbortSignal.timeout(AVATAR_FETCH_TIMEOUT_MS),
        });
        if (!imgResp.ok) {
            await imgResp.body?.cancel();
            return false;
        }
        const bytes = await readCapped(imgResp, AVATAR_MAX_BYTES);
        if (!bytes) {
            log(`⚠ [mattermost] avatar source refused: the image is larger than ${AVATAR_MAX_BYTES} bytes`);
            return false;
        }
        const contentType = imgResp.headers.get("content-type") || "image/png";
        const ext = contentType.includes("jpeg") || contentType.includes("jpg") ? ".jpg" : ".png";
        const blob = new Blob([bytes], { type: contentType });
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
    }
    catch (err) {
        log(`⚠ [mattermost] avatar upload failed: ${err}`);
        return false;
    }
}
