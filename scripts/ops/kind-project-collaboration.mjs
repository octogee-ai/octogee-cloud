import { placeOnSharedGateway, waitFor } from "./kind-agent-round-trip.mjs";

const PROJECT_HOME = "/api/project-home";
const REVIEW_FILE = "kind-collaboration-check.txt";
const WRITE_ATTEMPTS = 3;

export async function userSessions(deps, name, withGit = true) {
  const { chat: chatCredentials, git: gitCredentials } = deps.fleet(["user", "issue-passwords", name, "--apply"]).response;
  const [chat, git] = await Promise.all([
    deps.signIn(chatCredentials.username, chatCredentials.password),
    withGit ? deps.gitApi(gitCredentials) : null,
  ]);
  const api = await deps.platformApi(chat.token);
  if (withGit) {
    const identity = await git.get("/api/v1/user");
    if (identity?.login !== gitCredentials.username) throw new Error(`Gitea did not authenticate ${name}`);
  }
  return { api, chat, git };
}

function projectFrom(home, workspace, slug) {
  return home.projects.find(project => project.workspaceSlug === workspace && project.projectSlug === slug);
}

async function expectDenied(operation, action) {
  try {
    await operation();
  } catch (error) {
    if (error.status === 403 || error.status === 404) return;
    throw error;
  }
  throw new Error(`Unauthorized teammate could ${action}`);
}

// The gateway's autosave pushes to the same branch, and Gitea refuses a write that such a push overtakes.
// Gitea hides the reason for a 500 from users, so only a branch that moved identifies this refusal.
async function writeReviewFile(deps, git, repoApi, branch, content) {
  const head = async () => (await git.get(`${repoApi}/branches/${encodeURIComponent(branch)}`)).commit.id;
  let before = await head();
  for (let attempt = 1; ; attempt++) {
    try {
      return await git.post(`${repoApi}/contents/${REVIEW_FILE}`, {
        content: Buffer.from(content).toString("base64"),
        message: "Record collaboration smoke evidence",
        branch,
      });
    } catch (error) {
      if (attempt === WRITE_ATTEMPTS || (error.status !== 403 && error.status !== 500)) throw error;
      const after = await head();
      if (after === before) throw error;
      deps.log(`Writing again because ${branch} moved from ${before} to ${after}: ${error.message}`);
      before = after;
    }
  }
}

function resourcePaths(project, workspace, slug) {
  const chatUrl = new URL(project.chatUrl);
  const gitUrl = new URL(project.gitUrl);
  const channelName = `${workspace}-proj-${slug}-general`;
  const repoPath = `/${workspace}/${slug}`;
  if (chatUrl.pathname !== `/${workspace}/channels/${channelName}` || gitUrl.pathname !== repoPath) {
    throw new Error("Project Home returned unexpected project resource paths");
  }
  return { channelName, repoApi: `/api/v1/repos${repoPath}` };
}

export async function startProjectCollaboration(deps, options, slug, existingOwner) {
  const workspace = options.user;
  const teammateUser = await placeOnSharedGateway(deps, { ...options, user: options.teammate });
  const [owner, teammate] = await Promise.all([
    existingOwner ?? userSessions(deps, workspace),
    userSessions(deps, options.teammate),
  ]);
  const project = await waitFor(async () => {
    const status = projectFrom(await owner.api.get(PROJECT_HOME), workspace, slug);
    return status?.role === "owner" && status.readiness === "ready" && status.canAddMember && status.chatUrl && status.gitUrl
      ? status : null;
  }, { timeoutMs: 120_000, intervalMs: 5_000, label: `${workspace}/${slug} to be ready in Project Home` }, deps.clock);
  const { channelName, repoApi } = resourcePaths(project, workspace, slug);
  const teams = await owner.chat.get("/api/v4/users/me/teams");
  const team = teams.find(entry => entry.name === workspace);
  if (!team) throw new Error(`${workspace} has no Mattermost team`);
  const channel = await owner.chat.get(`/api/v4/teams/${team.id}/channels/name/${channelName}`);
  const repo = await owner.git.get(repoApi);
  if (channel.type !== "P" || repo.private !== true) throw new Error("The default project is not private on both hosts");

  const publicChannel = await owner.chat.post("/api/v4/channels", {
    team_id: team.id,
    name: `collaboration-check-${slug}`,
    display_name: "Collaboration check",
    type: "O",
  });
  if (!publicChannel?.id || publicChannel.type !== "O") throw new Error("Could not create the team access check channel");

  const membersPath = `/api/projects/${workspace}/${slug}/members`;
  if (projectFrom(await teammate.api.get(PROJECT_HOME), workspace, slug)) {
    throw new Error("Private project appears in the teammate's Project Home before they were added");
  }
  await expectDenied(() => teammate.chat.get(`/api/v4/channels/${channel.id}/posts`), "read project chat");
  await expectDenied(() => teammate.chat.get(`/api/v4/channels/${publicChannel.id}/posts`), "read team chat before the grant");
  await expectDenied(() => teammate.git.get(repoApi), "read the project repository");
  await expectDenied(() => teammate.api.post(membersPath, { slug: options.teammate }), "add themself to the project");

  const grant = await owner.api.post(membersPath, { slug: options.teammate });
  if (grant?.success !== true) throw new Error("Project owner did not add the teammate");
  const teammateChatUser = await teammate.chat.get("/api/v4/users/me");
  await teammate.chat.post(`/api/v4/channels/${publicChannel.id}/members`, { user_id: teammateChatUser.id });
  await teammate.chat.post("/api/v4/posts", {
    channel_id: publicChannel.id,
    message: "Team chat is available while collaborating on this project.",
  });
  const content = `Kind collaboration check for ${workspace}/${slug}\n`;
  const created = await writeReviewFile(deps, owner.git, repoApi, repo.default_branch, content);
  const commit = created?.commit?.sha;
  if (!/^[a-f0-9]{40}$/u.test(commit ?? "")) throw new Error("Gitea did not record a commit");
  const review = await teammate.chat.post("/api/v4/posts", {
    channel_id: channel.id,
    message: `Reviewed project commit ${commit}`,
  });
  const evidence = {
    owner, teammate, workspace, slug, repoApi, commit, content, review,
    teamId: team.id, publicChannelId: publicChannel.id, teammateUid: teammateUser.id, projectChannelId: channel.id,
  };
  await verifyProjectCollaboration(deps, evidence, "before the move");
  return evidence;
}

export async function verifyProjectCollaboration(deps, evidence, stage) {
  const { owner, teammate, workspace, slug, repoApi, commit, content, review } = evidence;
  const [home, repo, file, ownerReview, teammateReview] = await Promise.all([
    teammate.api.get(PROJECT_HOME),
    teammate.git.get(repoApi),
    teammate.git.get(`${repoApi}/contents/${REVIEW_FILE}?ref=${commit}`),
    owner.chat.get(`/api/v4/posts/${review.id}`),
    teammate.chat.get(`/api/v4/posts/${review.id}`),
  ]);
  const project = projectFrom(home, workspace, slug);
  if (project?.role !== "member" || project.readiness !== "ready" || project.canAddMember || project.gateway !== null) {
    throw new Error(`Unexpected teammate access in Project Home ${stage}`);
  }
  if (repo.permissions?.pull !== true || repo.permissions?.push !== true || repo.permissions?.admin !== false ||
      Buffer.from(file.content, "base64").toString("utf8") !== content) {
    throw new Error(`The teammate could not read commit ${commit} with non-admin write repository access ${stage}`);
  }
  if ([ownerReview, teammateReview].some(post => post.id !== review.id || post.message !== review.message)) {
    throw new Error(`The owner and teammate could not both read the same review ${stage}`);
  }
  deps.log(`Verified private project ${workspace}/${slug}: teammate chat review and write access to commit ${commit} ${stage}`);
}

export async function revokeProjectCollaboration(deps, evidence) {
  const { owner, teammate, workspace, slug, repoApi, publicChannelId, teamId, teammateUid, projectChannelId } = evidence;
  const removal = await owner.api.delete(`/api/projects/${workspace}/${slug}/members/${teammateUid}`);
  if (removal?.success !== true) throw new Error("Project owner did not remove the teammate");

  const [home, teams] = await Promise.all([
    teammate.api.get(PROJECT_HOME),
    teammate.chat.get("/api/v4/users/me/teams"),
  ]);
  if (projectFrom(home, workspace, slug)) throw new Error("Revoked project still appears in the teammate’s Project Home");
  if (teams.some(team => team.id === teamId)) throw new Error("Teammate still belongs to the project’s Mattermost team");
  await Promise.all([
    expectDenied(() => teammate.chat.get(`/api/v4/channels/${projectChannelId}/posts`), "read project chat after removal"),
    expectDenied(() => teammate.chat.get(`/api/v4/channels/${publicChannelId}/posts`), "read team chat after removal"),
    expectDenied(() => teammate.chat.post("/api/v4/posts", {
      channel_id: publicChannelId, message: "Team access must be denied after the project grant is removed.",
    }), "post to team chat after removal"),
    expectDenied(() => teammate.git.get(repoApi), "read the project repository after removal"),
  ]);
  deps.log(`Verified revocation of project and team chat and repository access for ${workspace}/${slug}`);
}
