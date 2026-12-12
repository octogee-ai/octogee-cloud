import { platformApiV1 } from "@octogee/shared/server/platform-api-v1";
import { dispatch as send } from "./in-process-http.js";

const routes = Object.values(platformApiV1).filter(route => route.path.startsWith("/internal/platform/"));

function canonicalPath(input: string) {
  return input.split("?")[0]
    .replace("/users/batch-get", "/users:batchGet")
    .replace("/config/platform/", "/config/")
    .replace("/config/sizing-profiles/", "/sizing-profiles/");
}

// Run the same decoder as the service client against JSON serialized by the real Express router.
export const dispatch: typeof send = async (app, request) => {
  const response = await send(app, request);
  if (response.status < 200 || response.status >= 300) return response;
  const path = canonicalPath(request.path);
  if (request.method === "GET" && path.endsWith("/archive")) return response;
  const parts = path.split("/");
  const route = routes.find(({ method, path: template }) => {
    const segments = template.split("/");
    return method === request.method && parts.length === segments.length &&
      segments.every((segment, i) => segment.startsWith(":") || segment === parts[i]);
  });
  if (!route) throw new Error("No versioned response contract for " + request.method + " " + path);
  if (!route.check(response.body)) throw new Error("Invalid response for " + request.method + " " + route.path);
  return response;
};
