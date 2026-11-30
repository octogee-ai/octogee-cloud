import { describe, expect, it, vi } from "vitest";
import {
  SECRET_MANAGER_API,
  createRegistryAuth,
  parseRegistryCredentials,
  registryProviderFor,
} from "../../lib/vm-gateway-agent/registry-credentials";

const PRIVATE_HOST = "registry.example:5000";
const SECRET = "projects/fixture/secrets/registry-pull/versions/3";
const PRIVATE_IMAGE = `${PRIVATE_HOST}/operator/gateway@sha256:${"a".repeat(64)}`;
const GOOGLE_IMAGE = `us-central1-docker.pkg.dev/octogee/octogee/gateway@sha256:${"b".repeat(64)}`;

function decode(header: string | null): unknown {
  return header === null ? null : JSON.parse(Buffer.from(header, "base64url").toString());
}

function secretResponse(credential: string, status = 200): Response {
  const body = status === 200
    ? { name: SECRET, payload: { data: Buffer.from(credential).toString("base64"), dataCrc32c: "1" } }
    : { error: { code: status } };
  return new Response(JSON.stringify(body), { status, headers: { "content-type": "application/json" } });
}

function auth(config: string, response: () => Response = () => secretResponse("robot$pull:s3cret:with-colon\n")) {
  const accessToken = vi.fn(async () => "vm-token");
  const fetchImpl = vi.fn(async (_url: string | URL | Request, _init?: RequestInit) => response());
  const registryAuth = createRegistryAuth({
    metadata: { accessToken },
    fetchImpl: fetchImpl as unknown as typeof fetch,
    registryCredentials: parseRegistryCredentials(config),
  });
  return { registryAuth, accessToken, fetchImpl };
}

describe("registry credential providers", () => {
  it("reads one provider per registry host and ignores comments and blank lines", () => {
    const credentials = parseRegistryCredentials(`# operator registries\n\n${PRIVATE_HOST} secret-ref ${SECRET}\nghcr.io anonymous\nus-central1-docker.pkg.dev google-identity\n`);
    expect(registryProviderFor(credentials, PRIVATE_HOST)).toEqual({ provider: "secret-ref", secret: SECRET });
    expect(registryProviderFor(credentials, "ghcr.io")).toEqual({ provider: "anonymous" });
    expect(registryProviderFor(credentials, "us-central1-docker.pkg.dev")).toEqual({ provider: "google-identity" });
  });

  it("uses the VM identity for Google registries and pulls anonymously from unconfigured hosts", () => {
    const credentials = parseRegistryCredentials("");
    for (const host of ["us-central1-docker.pkg.dev", "gcr.io", "eu.gcr.io"]) expect(registryProviderFor(credentials, host)).toEqual({ provider: "google-identity" });
    for (const host of ["ghcr.io", "docker.io", "evilgcr.io", "docker.pkg.dev.example"]) expect(registryProviderFor(credentials, host)).toEqual({ provider: "anonymous" });
  });

  it.each([
    [`${PRIVATE_HOST} vault ${SECRET}`, `unknown provider 'vault' for ${PRIVATE_HOST}`],
    [`${PRIVATE_HOST} secret-ref registry-pull`, `malformed secret-ref for ${PRIVATE_HOST}`],
    [`${PRIVATE_HOST} secret-ref`, `malformed secret-ref for ${PRIVATE_HOST}`],
    [`${PRIVATE_HOST} google-identity`, `google-identity applies only to Google registries, not ${PRIVATE_HOST}`],
    [`${PRIVATE_HOST} anonymous ${SECRET}`, `malformed entry for ${PRIVATE_HOST}`],
    [`${PRIVATE_HOST} secret-ref ${SECRET} extra`, `malformed entry for ${PRIVATE_HOST}`],
    [`${PRIVATE_HOST} anonymous\n${PRIVATE_HOST} secret-ref ${SECRET}`, `${PRIVATE_HOST} is named twice`],
    [`https://${PRIVATE_HOST} anonymous`, "malformed registry host https://registry.example:5000"],
  ])("refuses the provider entry %j", (config, message) => {
    expect(() => parseRegistryCredentials(config)).toThrow(message);
  });
});

describe("registry auth for an image pull", () => {
  it("pulls a secret-ref registry with the credential its Secret Manager version holds", async () => {
    const { registryAuth, fetchImpl } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`);
    expect(decode(await registryAuth(PRIVATE_IMAGE))).toEqual({ username: "robot$pull", password: "s3cret:with-colon", serveraddress: PRIVATE_HOST });
    expect(fetchImpl).toHaveBeenCalledTimes(1);
    const [url, init] = fetchImpl.mock.calls[0];
    expect(url).toBe(`${SECRET_MANAGER_API}/${SECRET}:access`);
    expect(init?.headers).toEqual({ authorization: "Bearer vm-token" });
  });

  it("keeps the VM identity for a Google registry without reading Secret Manager", async () => {
    const { registryAuth, fetchImpl } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`);
    expect(decode(await registryAuth(GOOGLE_IMAGE))).toEqual({ username: "oauth2accesstoken", password: "vm-token", serveraddress: "us-central1-docker.pkg.dev" });
    expect(fetchImpl).not.toHaveBeenCalled();
  });

  it("pulls an unconfigured registry anonymously without fetching any token", async () => {
    const { registryAuth, accessToken, fetchImpl } = auth("");
    expect(await registryAuth(`ghcr.io/operator/gateway@sha256:${"c".repeat(64)}`)).toBeNull();
    expect(accessToken).not.toHaveBeenCalled();
    expect(fetchImpl).not.toHaveBeenCalled();
  });

  it.each(["registry.example", "registry.example:5001", "other.example", `evil.${PRIVATE_HOST}`])("never offers the credential for %s's neighbour", async (host) => {
    const { registryAuth, accessToken, fetchImpl } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`);
    expect(await registryAuth(`${host}/operator/gateway:latest`)).toBeNull();
    expect(accessToken).not.toHaveBeenCalled();
    expect(fetchImpl).not.toHaveBeenCalled();
  });

  it.each(["nginx", "org/img:1", "docker.io/org/img", "index.docker.io/org/img", "registry-1.docker.io/org/img"])(
    "offers a Docker Hub secret-ref to the Docker Hub image %s",
    async (image) => {
      for (const host of ["docker.io", "index.docker.io", "registry-1.docker.io"]) {
        const { registryAuth } = auth(`${host} secret-ref ${SECRET}`);
        expect(decode(await registryAuth(image))).toEqual({ username: "robot$pull", password: "s3cret:with-colon", serveraddress: "docker.io" });
      }
    },
  );

  it("keeps a Docker Hub secret-ref away from look-alike hosts", async () => {
    const { registryAuth, fetchImpl } = auth(`docker.io secret-ref ${SECRET}`);
    for (const image of ["docker.io.example/org/img", "mirror.docker.io/org/img", "localhost/org/img", `${PRIVATE_HOST}/org/img`]) {
      expect(await registryAuth(image)).toBeNull();
    }
    expect(fetchImpl).not.toHaveBeenCalled();
  });

  it.each([
    ["robot:pass\r\n", "robot", "pass"],
    ["robot:pass\r", "robot", "pass"],
    ["robot:pass\n\r\n", "robot", "pass"],
    ["ro\tbot:pa\u0001ss\u001f", "ro\tbot", "pa\u0001ss\u001f"],
    ["robot:line\nbreak\u007f\"\\é", "robot", "line\nbreak\u007f\"\\é"],
  ])("reads the secret %j as the shell helper does", async (credential, username, password) => {
    const { registryAuth } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`, () => secretResponse(credential));
    expect(decode(await registryAuth(PRIVATE_IMAGE))).toEqual({ username, password, serveraddress: PRIVATE_HOST });
  });

  it("fails clearly when the secret is missing", async () => {
    const { registryAuth } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`, () => secretResponse("", 404));
    await expect(registryAuth(PRIVATE_IMAGE)).rejects.toThrow(`registry credential secret ${SECRET} for ${PRIVATE_HOST} was not found`);
  });

  it("fails when Secret Manager refuses the VM", async () => {
    const { registryAuth } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`, () => secretResponse("", 403));
    await expect(registryAuth(PRIVATE_IMAGE)).rejects.toThrow(`Secret Manager answered HTTP 403 for ${SECRET} (${PRIVATE_HOST})`);
  });

  it.each(["token-only", ":hunter2", "robot:"])("refuses a secret %j that is not username:password without echoing it", async (credential) => {
    const { registryAuth } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`, () => secretResponse(credential));
    const error = await registryAuth(PRIVATE_IMAGE).then(() => null, (failure: Error) => failure);
    expect(error?.message).toBe(`secret ${SECRET} for ${PRIVATE_HOST} must hold username:password`);
  });

  it("fetches the VM token once across pulls", async () => {
    const { registryAuth, accessToken } = auth(`${PRIVATE_HOST} secret-ref ${SECRET}`);
    await registryAuth(PRIVATE_IMAGE);
    await registryAuth(GOOGLE_IMAGE);
    expect(accessToken).toHaveBeenCalledTimes(1);
  });
});
