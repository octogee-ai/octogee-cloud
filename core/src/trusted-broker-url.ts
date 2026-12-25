function nonBlank(value: string | undefined): string | null {
  const trimmed = value?.trim();
  return trimmed ? trimmed : null;
}

function trimTrailingSlashes(value: string): string {
  let end = value.length;
  while (end > 0 && value[end - 1] === "/") end -= 1;
  return value.slice(0, end);
}

export function trustedBrokerBaseUrl(
  value: string,
  env: Record<string, string | undefined>,
): string {
  const baseUrl = trimTrailingSlashes(value.trim());
  let parsed: URL;
  try {
    parsed = new URL(baseUrl);
  } catch {
    throw new Error("automation authorization broker URL must be an absolute http(s) URL");
  }
  if (parsed.protocol !== "http:" && parsed.protocol !== "https:") {
    throw new Error("automation authorization broker URL must be an absolute http(s) URL");
  }
  const hostname = parsed.hostname.toLowerCase();
  const matchesNamespace = (ns: string | null): boolean =>
    Boolean(
      ns &&
        /^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$/u.test(ns) &&
        hostname === `octogee-api.${ns}.svc.cluster.local`,
    );
  const namespacedService =
    matchesNamespace(nonBlank(env.CONTROL_PLANE_NAMESPACE)) ||
    matchesNamespace(nonBlank(env.K8S_NAMESPACE));
  if (
    hostname !== "octogee-api" &&
    !namespacedService &&
    hostname !== "localhost" &&
    hostname !== "127.0.0.1"
  ) {
    throw new Error("automation authorization broker URL must target octogee-api or localhost");
  }
  return baseUrl;
}
