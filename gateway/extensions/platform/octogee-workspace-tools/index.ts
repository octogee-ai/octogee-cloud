/**
 * Octogee Workspace Tools — `workspace_commit`
 *
 * An exec-free "save now" for agents. Workspace and project agents run exec-off
 * (`tools.deny: ["exec", "process"]`), so they can't `git commit` their
 * workspace. Agents use this tool for an intentional commit and push.
 *
 * Wraps the in-pod gateway-edge endpoint `POST /internal/workspace/commit`.
 * The slug and request proof are derived from the selected agent identity.
 *
 * Imports `openclaw/plugin-sdk/core` and `typebox` resolve at runtime via the
 * gateway base image; this file is not locally typechecked (matches the other
 * octogee-* extensions). Tests target the pure modules + a contract test that
 * vi.mocks the SDK import.
 */

import { definePluginEntry } from "openclaw/plugin-sdk/plugin-entry";
import { jsonResult } from "openclaw/plugin-sdk/tool-results";
import { Type } from "typebox";

import { resolveLane, type WorkspaceToolContext } from "./slug.js";
import { WorkspaceToolError } from "./errors.js";
import { createCommitClient, DEFAULT_CONTROL_URL } from "./commit-client.js";
import { readMattermostAgentProofSecret } from "./mattermost-agent-proof.js";

interface PluginConfig {
  controlUrl?: string;
}

interface ToolCtx extends WorkspaceToolContext {
  agentId?: unknown;
  turnToken?: unknown;
  nativeChannelId?: unknown;
  turnId?: unknown;
  runId?: unknown;
  senderIsOwner?: unknown;
}

interface PluginRegisterApi {
  pluginConfig?: unknown;
  logger?: { debug?: (msg: string) => void };
  registerTool: (factory: (ctx: ToolCtx) => unknown, meta: { name: string }) => void;
}

const COMMIT_DESCRIPTION = [
  "Commit and push your workspace right now.",
  "Use this to commit and push your work explicitly after finishing a task, completing onboarding, or when the user asks.",
  "When onboarding is finished, use complete_onboarding=true to retire the unmodified stock BOOTSTRAP.md and save setup. No separate delete tool is needed.",
  "To delete files, name them in delete_paths; the delete is committed together with your other changes.",
  "Edits remain local until you intentionally commit and push.",
  "Returns whether anything was committed and pushed; a clean no-op if there were no changes.",
].join(" ");

function optionalTrimmed(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed || undefined;
}

function turnCapabilityEnforced(env: NodeJS.ProcessEnv = process.env): boolean {
  const v = env.TURN_CAPABILITY_ENFORCE?.trim().toLowerCase();
  return v === "true" || v === "1";
}

function turnAuthFields(ctx: ToolCtx): {
  turnToken?: string;
  channelId?: string;
  turnId?: string;
  runId?: string;
  senderIsOwner?: boolean;
} {
  const turnToken = optionalTrimmed(ctx.turnToken);
  const channelId = optionalTrimmed(ctx.nativeChannelId);
  const runId = optionalTrimmed(ctx.runId);
  const canonicalTurnId = optionalTrimmed(ctx.turnId);
  const enforce = turnCapabilityEnforced();
  if (enforce && !turnToken && !canonicalTurnId) {
    throw new WorkspaceToolError(
      "control-error",
      "ctx.turnId is required when TURN_CAPABILITY_ENFORCE is enabled",
    );
  }
  let turnId = canonicalTurnId;
  if (channelId && !turnId && !enforce) {
    turnId = runId;
  }
  return {
    ...(turnToken ? { turnToken } : {}),
    ...(channelId ? { channelId } : {}),
    ...(turnId ? { turnId } : {}),
    ...((channelId || turnId) && runId ? { runId } : {}),
    ...(typeof ctx.senderIsOwner === "boolean" ? { senderIsOwner: ctx.senderIsOwner } : {}),
  };
}

function formatCommitResponse(
  result: Awaited<ReturnType<ReturnType<typeof createCommitClient>["commit"]>>,
  complete: boolean,
): Record<string, unknown> {
  return {
    committed: result.committed,
    pushed: result.pushed,
    nothing_to_commit: result.nothingToCommit,
    commit: result.commit,
    diverted_blobs: result.divertedBlobs,
    ...(result.deleted ? { deleted: result.deleted } : {}),
    ...(complete ? { onboarding_complete: true } : {}),
  };
}

export default definePluginEntry({
  id: "octogee-workspace-tools",
  name: "Octogee Workspace Tools",
  description: "Commit + push the user's workspace on demand (exec-free).",
  register(api: PluginRegisterApi) {
    const config = (api.pluginConfig ?? {}) as PluginConfig;
    const controlUrl = config.controlUrl || DEFAULT_CONTROL_URL;
    const client = createCommitClient({
      controlUrl,
      agentProofSecretProvider: async (agentId) => {
        const lane = resolveLane({ agentId });
        const accountId = lane.project ? `${lane.slug}-proj-${lane.project}` : `${lane.slug}-coach`;
        return readMattermostAgentProofSecret(accountId);
      },
    });

    api.registerTool(
      (ctx: ToolCtx) => ({
        name: "workspace_commit",
        description: COMMIT_DESCRIPTION,
        parameters: Type.Object({
          complete_onboarding: Type.Optional(Type.Boolean({
            description: "Workspace coach only. Use once after completing the first-run instructions and recording the user's choices. Leave BOOTSTRAP.md intact for this call.",
          })),
          message: Type.Optional(
            Type.String({
              description: "Optional commit message. Defaults to 'agent: workspace commit'.",
            }),
          ),
          delete_paths: Type.Optional(
            Type.Array(Type.String({ minLength: 1 }), {
              maxItems: 50,
              description:
                "Exact paths of files or folders to delete, relative to your workspace, without patterns. In a project, saved images and other binary files are deleted too; in the main workspace, their stored copies stay. Only saved content can be deleted, so commit new or edited files first. If any path is refused, nothing is deleted or committed.",
            }),
          ),
        }),
        async execute(_toolCallId: string, rawParams: Record<string, unknown>): Promise<unknown> {
          const message = typeof rawParams.message === "string" ? rawParams.message : undefined;
          try {
            const lane = resolveLane(ctx);
            const complete = rawParams.complete_onboarding === true;
            if (complete && lane.project) {
              throw new WorkspaceToolError("not-coach", "Only a workspace coach can complete onboarding.");
            }
            const deletePaths = (rawParams.delete_paths ?? undefined) as string[] | undefined;
            const result = await client.commit(ctx.agentId as string, lane.slug, {
              message,
              project: lane.project ?? undefined,
              completeOnboarding: complete,
              deletePaths,
              ...turnAuthFields(ctx),
            });
            return jsonResult(formatCommitResponse(result, complete));
          } catch (err) {
            return errorResult(err);
          }
        },
      }),
      { name: "workspace_commit" },
    );

    api.logger?.debug?.("[workspace-tools] tools registered: workspace_commit");
  },
});

export function errorResult(err: unknown): unknown {
  const message = err instanceof Error ? err.message : String(err);
  const code = err instanceof WorkspaceToolError ? err.code : "error";
  const edgeCode = err instanceof WorkspaceToolError ? err.edgeCode : undefined;
  const paths = err instanceof WorkspaceToolError ? err.paths : undefined;
  return jsonResult({
    error: `workspace_commit failed: ${message}`,
    code,
    ...(edgeCode ? { edge_code: edgeCode } : {}),
    ...(paths?.length ? { paths } : {}),
    committed: false,
    pushed: false,
  });
}
