import { Router, Request, Response } from "express";
import { strictRateLimit } from "@octogee/core/http/security";
import { platformStateStore } from "@octogee/core/identity/platform-state-store";
import { removeProjectMember, syncProjectMemberCount } from "../../lib/project-platform-state.js";
import { giteaApi } from "@octogee/core/git-host/gitea-client";
import { workspaceGiteaOrg, projectRepoName } from "@octogee/core/gitea-naming";
import { logger } from "@octogee/core/http/logging";
import { isValidUsername } from "@octogee/shared/types/identity";
import { removeChannelMember } from "../../lib/channel-lifecycle.js";
import { addProjectAccess, removeManagedProjectAccess } from "../../lib/project-member-access.js";
import { withProject, type ProjectCtx } from "../../lib/withProject.js";

const router: Router = Router();

interface GuestActor {
  mmUserId: string | undefined;
  slug: string | null;
}

async function guestRemovable(ctx: ProjectCtx, guestUid: string, res: Response): Promise<boolean> {
  if (guestUid === ctx.project.ownerUid) {
    res.status(400).json({ error: "Cannot remove the project owner" });
    return false;
  }

  if (!(await platformStateStore.workspaces.projectMembers.get(ctx.wid, ctx.pid, guestUid))) {
    await syncProjectMemberCount(ctx.wid, ctx.pid);
    res.json({ success: true, notAMember: true });
    return false;
  }

  return true;
}

async function readGuestActor(guestUid: string): Promise<GuestActor> {
  const user = await platformStateStore.users.records.get(guestUid);
  return {
    mmUserId: user?.mattermostUserId ?? undefined,
    slug: user?.slug ?? null,
  };
}

async function revokeGuestGiteaAccess(ctx: ProjectCtx, guest: GuestActor): Promise<void> {
  if (!ctx.project.giteaRepoName || !guest.slug) return;
  try {
    await giteaApi(
      workspaceGiteaOrg(ctx.wid),
      `${projectRepoName(ctx.pid)}/collaborators/ws-${guest.slug}`,
      "DELETE",
    );
  } catch (err) {
    logger.warn(`[projects] Gitea removal failed:`, { err });
  }
}

async function removeProjectGuest(ctx: ProjectCtx, guestUid: string, res: Response): Promise<void> {
  if (!(await guestRemovable(ctx, guestUid, res))) return;

  const guest = await readGuestActor(guestUid);
  if (guest.mmUserId) {
    await removeChannelMember(`${ctx.projectPath}/channels/general`, guest.mmUserId);
  }
  await removeProjectMember(ctx.wid, ctx.pid, guestUid);
  await revokeGuestGiteaAccess(ctx, guest);

  logger.info(`[projects] ${ctx.uid} removed ${guestUid} from ${ctx.wid}/${ctx.pid}`);
  res.json({ success: true });
}

router.delete("/:wid/:pid/members/:guestUid", strictRateLimit, async (req: Request, res: Response) => {
  const { wid, pid, guestUid } = req.params as { wid: string; pid: string; guestUid: string };
  await withProject(req, res, wid, pid, {
    ownerOnly: true,
    ownerErrorMessage: "Only the project owner can remove guests",
    logTag: "[projects] Remove guest failed for",
    errorMessage: "Failed to remove guest",
  }, async (ctx) => {
    if (guestUid !== ctx.project.ownerUid) {
      const result = await removeManagedProjectAccess(ctx, guestUid);
      if (result !== "untracked") {
        res.json({ success: true, ...(result === "not-member" ? { notAMember: true } : {}) });
        return;
      }
    }
    await removeProjectGuest(ctx, guestUid, res);
  });
});

async function addProjectGuest(ctx: ProjectCtx, slug: string, res: Response): Promise<void> {
  const user = await platformStateStore.users.records.findBySlug(slug);
  if (!user) {
    res.status(404).json({ error: "Teammate not found" });
    return;
  }
  if (user.uid === ctx.project.ownerUid) {
    res.status(400).json({ error: "This account already owns the project" });
    return;
  }
  if (!user.mattermostUserId || (user.accountLifecycle && user.accountLifecycle.status !== "active")) {
    res.status(422).json({ error: "Teammate does not have an active chat account" });
    return;
  }
  const result = await addProjectAccess(ctx, { uid: user.uid, slug, chatUserId: user.mattermostUserId });
  switch (result) {
    case "added":
    case "already-member":
      logger.info(`[projects] ${ctx.uid} added ${user.uid} to ${ctx.wid}/${ctx.pid}`);
      res.json({ success: true, ...(result === "already-member" ? { alreadyMember: true } : {}) });
      break;
    case "chat-unavailable":
      res.status(422).json({ error: "Teammate does not have an active chat account" });
      break;
    case "changed":
      res.status(409).json({ error: "Project access changed. Try again." });
      break;
    default:
      res.status(409).json({ error: "Project chat or repository is not ready" });
  }
}

router.post("/:wid/:pid/members", (_req, _res, next) => {
  next(process.env.PROJECT_HOME_ENABLED === "true" ? undefined : "route");
}, strictRateLimit, async (req: Request, res: Response) => {
  const { wid, pid } = req.params as { wid: string; pid: string };
  await withProject(req, res, wid, pid, {
    ownerOnly: true,
    requireActive: true,
    allowStates: ["active"],
    ownerErrorMessage: "Only the project owner can add teammates",
    logTag: "[projects] Add teammate failed for",
    errorMessage: "Could not finish adding the teammate. Retry with the same slug or contact your operator to revoke partial access.",
  }, async (ctx) => {
    const slug = typeof req.body?.slug === "string" ? req.body.slug.trim() : "";
    if (!isValidUsername(slug)) {
      res.status(400).json({ error: "Enter a valid teammate slug" });
      return;
    }
    await addProjectGuest(ctx, slug, res);
  });
});

export default router;
