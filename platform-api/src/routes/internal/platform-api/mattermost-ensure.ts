import type { Response, Router } from "express";
import { mmApi } from "../../../lib/mattermost.js";
import {
  asyncRoute, isNotFoundError, isPlainObject, isValidMmId, MM_CHANNEL_NAME_RE,
  type PlatformStateApiDeps,
} from "./shared.js";

interface NamedResource {
  name: string;
  display_name: string;
  type: string;
  team_id?: string;
  purpose?: string;
}

function namedResource(input: unknown, channel: boolean): NamedResource | null {
  if (!isPlainObject(input)) return null;
  const { name, displayName, type, teamId, purpose } = input;
  if (typeof name !== "string" || !MM_CHANNEL_NAME_RE.test(name)
    || typeof displayName !== "string" || !displayName.trim() || displayName.length > 64) return null;
  if (channel) {
    if (!isValidMmId(teamId) || (type !== "O" && type !== "P")
      || typeof purpose !== "string" || purpose.length > 250) return null;
    return { name, display_name: displayName.trim(), type, team_id: teamId, purpose };
  }
  if (type !== "I" && type !== "O") return null;
  return { name, display_name: displayName.trim(), type };
}

async function lookup(mm: typeof mmApi, path: string): Promise<unknown> {
  try {
    return await mm(path);
  } catch (error) {
    if (isNotFoundError(error)) return undefined;
    throw error;
  }
}

async function ensureResource(mm: typeof mmApi, body: NamedResource): Promise<unknown> {
  const path = body.team_id ? `/teams/${body.team_id}/channels/name/${body.name}` : `/teams/name/${body.name}`;
  const existing = await lookup(mm, path);
  if (existing !== undefined) return existing;
  try {
    return await mm(body.team_id ? "/channels" : "/teams", "POST", body);
  } catch (error) {
    const status = (error as { status?: number } | null)?.status;
    if (status !== 400 && status !== 409) throw error;
    const winner = await lookup(mm, path);
    if (winner === undefined) throw error;
    return winner;
  }
}

function sendResource(res: Response, body: NamedResource, resource: unknown): void {
  if (!isPlainObject(resource) || !isValidMmId(resource.id) || resource.name !== body.name
    || (body.team_id && resource.team_id !== body.team_id)) {
    res.status(502).json({ error: "invalid_mattermost_response" });
    return;
  }
  if (resource.type !== body.type || (resource.delete_at ?? 0) !== 0) {
    res.status(409).json({ error: "mattermost_resource_conflict" });
    return;
  }
  res.json({ id: resource.id });
}

export function mountMattermostEnsureRoutes(router: Router, deps: PlatformStateApiDeps): void {
  for (const collection of ["teams", "channels"]) {
    router.post(`/mattermost/${collection}/ensure`, asyncRoute(async (req, res) => {
      const body = namedResource(req.body, collection === "channels");
      if (!body) {
        res.status(400).json({ error: "invalid_mattermost_resource" });
        return;
      }
      sendResource(res, body, await ensureResource(deps.mmApi ?? mmApi, body));
    }));
  }
}
