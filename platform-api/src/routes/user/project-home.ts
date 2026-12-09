import { Router } from "express";
import { requireAuth } from "@octogee/core/http/auth";
import {
  authenticatedRequestLimit,
  authenticationFailureLimit,
} from "@octogee/core/http/authenticated-request-limit";
import { workspaceGiteaOrg } from "@octogee/core/gitea-naming";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import type { PlatformStateRepositories, WorkspaceProject, WorkspaceRecord } from "@octogee/core/platform-state";
import { userAccounts } from "@octogee/core/identity/user-accounts";
import type { GatewayControlListEntry } from "@octogee/shared/types/gateway-control";
import { isValidProjectId, projectGeneralChannelName, USERNAME_RE } from "@octogee/shared/types/identity";
import { userEntitlements } from "@octogee/shared/types/user-entitlements";
import {
  managedProjectChannel,
  managedProjectRepo,
  managedWorkspaceOrg,
  managedWorkspaceTeam,
  projectLifecycleUnavailable,
} from "../../lib/project-host-bindings.js";
import { currentOwnerGatewayFor } from "./gateways.js";

type Readiness = "ready" | "provisioning" | "failed" | "unavailable";
type ProjectRole = "owner" | "member";

function publicOrigin(value: string | undefined): string | null {
  if (!value) return null;
  const url = URL.parse(value);
  if (!url || (url.protocol !== "https:" && url.protocol !== "http:")) return null;
  if (url.username || url.password || url.href !== `${url.origin}/`) return null;
  return url.origin;
}

function resourceUrl(origin: string | null, ...segments: string[]): string | null {
  if (!origin || segments.some((segment) =>
    !/^[A-Za-z0-9_.-]+$/u.test(segment) || segment === "." || segment === "..")) return null;
  return `${origin}/${segments.join("/")}`;
}

function projectKey(project: Pick<WorkspaceProject, "workspaceSlug" | "projectSlug">): string {
  return `${project.workspaceSlug}/${project.projectSlug}`;
}

async function visibleProjects(state: PlatformStateRepositories, uid: string) {
  const { projects, projectMembers } = state.workspaces;
  const [owned, memberships] = await Promise.all([projects.listByOwner(uid), projectMembers.listForUid(uid)]);
  const memberProjects = await Promise.all(memberships.map(({ workspaceSlug, projectSlug }) =>
    projects.get(workspaceSlug, projectSlug)));
  const visible = new Map<string, WorkspaceProject>();
  for (const project of [...memberProjects, ...owned]) {
    if (project && USERNAME_RE.test(project.workspaceSlug) && isValidProjectId(project.projectSlug)) {
      visible.set(projectKey(project), project);
    }
  }
  return [...visible.values()].sort((a, b) => projectKey(a).localeCompare(projectKey(b)));
}

function projectReadiness(project: WorkspaceProject, workspace: WorkspaceRecord | null): Readiness {
  if (workspace?.ownerUid !== project.ownerUid || projectLifecycleUnavailable(project)) return "unavailable";
  switch (project.provisioningState) {
    case "active": return "ready";
    case "provisioning": return "provisioning";
    case "failed": return "failed";
    default: return "unavailable";
  }
}

interface LinkOrigins {
  chat: string | null;
  git: string | null;
}

async function projectDetails(
  state: PlatformStateRepositories,
  project: WorkspaceProject,
  uid: string,
  origins: LinkOrigins,
) {
  const { workspaceSlug, projectSlug } = project;
  const role: ProjectRole = project.ownerUid === uid ? "owner" : "member";
  const workspace = await state.workspaces.records.get(workspaceSlug);
  const readiness = projectReadiness(project, workspace);
  const channel = readiness === "ready" && managedWorkspaceTeam(workspace)
    ? await state.workspaces.channels.get({ workspaceSlug, projectSlug }, "general")
    : null;
  const hasChat = !!managedProjectChannel(channel);
  const repo = readiness === "ready" ? managedProjectRepo(project) : null;
  const org = managedWorkspaceOrg(workspace);
  const canAddMember = role === "owner" && hasChat && !!repo && org === workspaceGiteaOrg(workspaceSlug);
  return {
    workspaceSlug,
    projectSlug,
    name: project.name || projectSlug,
    role,
    canAddMember,
    readiness,
    agentReady: readiness === "ready" && hasChat && project.agent?.status === "ready",
    chatUrl: hasChat
      ? resourceUrl(origins.chat, workspaceSlug, "channels", projectGeneralChannelName(workspaceSlug, projectSlug))
      : null,
    gitUrl: repo && org ? resourceUrl(origins.git, org, repo) : null,
  };
}

function publicGateway(gateway: GatewayControlListEntry) {
  return {
    gatewayId: gateway.gatewayId,
    gatewayClass: gateway.gatewayClass ?? null,
    controlUiEligible: gateway.controlUiEnabled,
    controlUiReady: gateway.controlUiReady,
  };
}

const router: Router = Router();
router.get("/", (_req, res, next) => {
  if (process.env.PROJECT_HOME_ENABLED !== "true") {
    res.status(404).json({ error: "not-found" });
    return;
  }
  res.set("Cache-Control", "no-store");
  next();
}, authenticationFailureLimit, requireAuth, authenticatedRequestLimit(120), async (req, res) => {
  const origins = { chat: publicOrigin(process.env.MM_PUBLIC_URL), git: publicOrigin(process.env.GITEA_PUBLIC_URL) };
  const uid = req.uid!;
  const workspaceSlug = req.workspaceSlug ?? null;
  const { projects, workspace } = await platformStateStore.transaction({ label: "user.project-home", readOnly: true }, async (state) => {
    const records = await visibleProjects(state, uid);
    const [projects, workspace] = await Promise.all([
      Promise.all(records.map((project) => projectDetails(state, project, uid, origins))),
      workspaceSlug ? state.workspaces.records.get(workspaceSlug) : null,
    ]);
    return { projects, workspace };
  });
  const [gateway, ownerMayAddMembers] = await Promise.all([
    workspaceSlug && projects.some((project) => project.role === "owner" && project.workspaceSlug === workspaceSlug)
      ? currentOwnerGatewayFor(uid, workspaceSlug)
      : null,
    projects.some((project) => project.canAddMember)
      ? userAccounts().get(uid).then((account) => userEntitlements().projectMode(account?.planInputs ?? {}) === "active")
      : false,
  ]);
  const assignedGateway = gateway ? publicGateway(gateway) : null;
  res.json({
    workspaceSlug,
    canCreateProject: workspace?.ownerUid === uid && !!req.user?.mattermost?.userId && !!managedWorkspaceTeam(workspace) &&
      userEntitlements().projectMode(req.user) === "active",
    projects: projects.map((project) => ({
      ...project,
      canAddMember: project.canAddMember && ownerMayAddMembers,
      gateway: project.role === "owner" && project.workspaceSlug === workspaceSlug ? assignedGateway : null,
    })),
  });
});

export default router;
