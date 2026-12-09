import { readFile } from "node:fs/promises";

export const DEFAULT_DESKTOP_CONTROL_SECRET_FILE = "/var/run/secrets/octogee-desktop-control/secret";
export const DESKTOP_CONTROL_SECRET_HEADER = "x-octogee-control-secret";
const CONTROL_SECRET_PATTERN = /^[A-Za-z0-9._-]{16,256}$/u;

function validControlSecret(raw: string | null | undefined): string | null {
  const trimmed = raw?.trim() ?? "";
  return CONTROL_SECRET_PATTERN.test(trimmed) ? trimmed : null;
}

export async function resolveDesktopControlSecret(
  explicit?: string | (() => Promise<string | null>),
): Promise<string | null> {
  if (typeof explicit === "function") return validControlSecret(await explicit());
  if (typeof explicit === "string") return validControlSecret(explicit);
  const fromEnv = validControlSecret(process.env.GATEWAY_COMPUTER_CONTROL_SECRET);
  if (fromEnv) return fromEnv;
  const secretPath =
    process.env.GATEWAY_COMPUTER_CONTROL_SECRET_FILE?.trim() || DEFAULT_DESKTOP_CONTROL_SECRET_FILE;
  try {
    return validControlSecret(await readFile(secretPath, "utf8"));
  } catch {
    return null;
  }
}

export async function buildDesktopControlHeaders(
  explicit?: string | (() => Promise<string | null>),
): Promise<Headers | null> {
  const secret = await resolveDesktopControlSecret(explicit);
  if (!secret) return null;
  const headers = new Headers();
  headers.set("content-type", "application/json");
  headers.set(DESKTOP_CONTROL_SECRET_HEADER, secret);
  return headers;
}
