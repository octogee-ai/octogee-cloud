import { canonicalRegistryHost, registryAuthHeader, registryHostOf } from "./docker-engine.js";
import type { MetadataClient } from "./metadata.js";

export const SECRET_MANAGER_API = "https://secretmanager.googleapis.com/v1";

export type RegistryCredentialProvider =
  | { provider: "google-identity" }
  | { provider: "anonymous" }
  | { provider: "secret-ref"; secret: string };

export type RegistryCredentials = ReadonlyMap<string, RegistryCredentialProvider>;

const GOOGLE_REGISTRY_HOST = /^([a-z0-9-]+-docker\.pkg\.dev|([a-z]+\.)?gcr\.io)$/;
const REGISTRY_HOST = /^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:\d+)?$/;
const SECRET_VERSION = /^projects\/[a-z0-9-]+\/secrets\/[A-Za-z0-9_-]+\/versions\/([1-9]\d*|latest)$/;

function parseEntry(host: string, provider: string | undefined, reference: string | undefined): RegistryCredentialProvider {
  switch (provider) {
    case "google-identity":
      if (!GOOGLE_REGISTRY_HOST.test(host)) throw new Error(`google-identity applies only to Google registries, not ${host}`);
      if (reference) throw new Error(`malformed entry for ${host}`);
      return { provider };
    case "anonymous":
      if (reference) throw new Error(`malformed entry for ${host}`);
      return { provider };
    case "secret-ref":
      if (!reference || !SECRET_VERSION.test(reference)) throw new Error(`malformed secret-ref for ${host}`);
      return { provider, secret: reference };
    default:
      throw new Error(`unknown provider '${provider ?? ""}' for ${host}`);
  }
}

export function parseRegistryCredentials(text: string): RegistryCredentials {
  const credentials = new Map<string, RegistryCredentialProvider>();
  for (const line of text.split("\n")) {
    const fields = line.trim().split(/\s+/).filter(Boolean);
    if (fields.length === 0 || fields[0].startsWith("#")) continue;
    const [named, provider, secret, ...extra] = fields;
    const host = canonicalRegistryHost(named);
    if (!REGISTRY_HOST.test(named)) throw new Error(`registry credentials: malformed registry host ${named}`);
    if (extra.length > 0) throw new Error(`registry credentials: malformed entry for ${host}`);
    if (credentials.has(host)) throw new Error(`registry credentials: ${host} is named twice`);
    try {
      credentials.set(host, parseEntry(host, provider, secret));
    } catch (error) {
      throw new Error(`registry credentials: ${(error as Error).message}`);
    }
  }
  return credentials;
}

export function registryProviderFor(credentials: RegistryCredentials, host: string): RegistryCredentialProvider {
  return credentials.get(host) ?? (GOOGLE_REGISTRY_HOST.test(host) ? { provider: "google-identity" } : { provider: "anonymous" });
}

export interface RegistryAuthDeps {
  metadata: Pick<MetadataClient, "accessToken">;
  fetchImpl: typeof fetch;
  registryCredentials: RegistryCredentials;
}

async function secretCredential(deps: RegistryAuthDeps, host: string, secret: string, accessToken: string): Promise<{ username: string; password: string }> {
  const res = await deps.fetchImpl(`${SECRET_MANAGER_API}/${secret}:access`, {
    headers: { authorization: `Bearer ${accessToken}` },
    signal: AbortSignal.timeout(30_000),
  });
  if (res.status === 404) throw new Error(`registry credential secret ${secret} for ${host} was not found`);
  if (!res.ok) throw new Error(`Secret Manager answered HTTP ${res.status} for ${secret} (${host})`);
  const body = (await res.json()) as { payload?: { data?: unknown } };
  if (typeof body.payload?.data !== "string") throw new Error(`secret ${secret} for ${host} has no payload`);
  let credential = Buffer.from(body.payload.data, "base64").toString("utf8");
  while (credential.endsWith("\n") || credential.endsWith("\r")) credential = credential.slice(0, -1);
  const colon = credential.indexOf(":");
  if (colon <= 0 || colon === credential.length - 1) throw new Error(`secret ${secret} for ${host} must hold username:password`);
  return { username: credential.slice(0, colon), password: credential.slice(colon + 1) };
}

export function createRegistryAuth(deps: RegistryAuthDeps): (imageRef: string) => Promise<string | null> {
  let accessToken: Promise<string> | undefined;
  const token = () => (accessToken ??= deps.metadata.accessToken());
  return async (imageRef) => {
    const host = registryHostOf(imageRef);
    const provider = registryProviderFor(deps.registryCredentials, host);
    switch (provider.provider) {
      case "anonymous":
        return null;
      case "google-identity":
        return registryAuthHeader(host, "oauth2accesstoken", await token());
      case "secret-ref": {
        const { username, password } = await secretCredential(deps, host, provider.secret, await token());
        return registryAuthHeader(host, username, password);
      }
    }
  };
}
