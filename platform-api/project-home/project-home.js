const element = (id) => document.getElementById(id);
const title = element("title");
const error = element("error");
const notice = element("notice");
const loginForm = element("login-form");
const createForm = element("create-form");
const memberForm = element("member-form");
const refreshButton = element("refresh");
const signInButton = element("sign-in");
let session = null;
let home = null;
let activeProject = null;
let latestRefresh = 0;

const readiness = {
  ready: ["Ready", "The project is ready to use."],
  provisioning: ["Setting up", "Project setup is in progress. Refresh projects to check again."],
  failed: ["Setup failed", "The project could not finish setup. Contact your platform operator."],
  unavailable: ["Unavailable", "Project readiness is currently unavailable."],
};

class RequestError extends Error {
  constructor(status, payload) {
    super(typeof payload?.error === "string" ? payload.error : "The request did not complete. Try again.");
    this.status = status;
    this.mfaRequired = payload?.mfaRequired === true;
  }
}

async function request(path, { method = "GET", body, token = session?.token } = {}) {
  let response;
  try {
    response = await fetch(path, {
      method,
      cache: "no-store",
      credentials: "omit",
      redirect: "error",
      headers: {
        ...(token ? { Authorization: `Bearer ${token}` } : {}),
        ...(body ? { "Content-Type": "application/json" } : {}),
        ...(path === "./session" ? { "X-Project-Home": "1" } : {}),
      },
      body: body ? JSON.stringify(body) : undefined,
    });
  } catch {
    throw new Error("Could not connect to Project home. Try again.");
  }
  const payload = response.status === 204 ? null : await response.json().catch(() => null);
  if (!response.ok) throw new RequestError(response.status, payload);
  return payload;
}

function projectKey(project) {
  return [project.workspaceSlug, project.projectSlug].map(encodeURIComponent).join("/");
}

function routeToProject(project) {
  history.replaceState(null, "", project ? `#${projectKey(project)}` : location.pathname);
}

function currentProject() {
  return home.projects.find((project) => projectKey(project) === location.hash.slice(1)) ?? home.projects[0] ?? null;
}

function renderHome() {
  const selected = currentProject();
  if (selected && !location.hash) routeToProject(selected);
  element("workspace").textContent = home.workspaceSlug ? `Workspace · ${home.workspaceSlug}` : "Your workspace is unavailable.";
  element("create-panel").hidden = !home.canCreateProject;
  element("empty").hidden = home.projects.length > 0;
  const items = home.projects.map((project) => {
    const item = document.createElement("li");
    const link = document.createElement("a");
    const name = document.createElement("strong");
    const workspace = document.createElement("small");
    link.href = `#${projectKey(project)}`;
    if (project === selected) link.setAttribute("aria-current", "location");
    name.textContent = project.name;
    workspace.textContent = project.workspaceSlug;
    link.append(name, workspace);
    item.append(link);
    return item;
  });
  element("projects").replaceChildren(...items);
  renderProject(selected);
}

function safeBrowserUrl(value) {
  if (!value) return null;
  try {
    const url = new URL(value, location.origin);
    if (url.username || url.password) return null;
    if (url.protocol === "https:" ||
        (url.protocol === "http:" && ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname))) return url;
  } catch {
    return null;
  }
  return null;
}

function projectLink(id, value) {
  const anchor = element(id);
  const url = safeBrowserUrl(value);
  anchor.hidden = !url;
  if (url) anchor.href = url.href;
  else anchor.removeAttribute("href");
  return !!url;
}

function renderProject(project) {
  if (!activeProject || !project || projectKey(activeProject) !== projectKey(project)) memberForm.reset();
  activeProject = project;
  element("detail").hidden = !project;
  if (!project) return;
  const [label, description] = readiness[project.readiness] ?? readiness.unavailable;
  const status = element("readiness");
  status.dataset.status = project.readiness;
  status.textContent = `${label} · ${description}`;
  element("project-meta").textContent = `${project.workspaceSlug} / ${project.projectSlug} · ${project.role === "owner" ? "Owner" : "Member"}`;
  element("project-heading").textContent = project.name;
  const hasChat = projectLink("chat", project.chatUrl);
  const hasGit = projectLink("git", project.gitUrl);
  element("service-status").textContent = [
    ...(!hasChat ? ["Chat link unavailable."] : []),
    ...(!hasGit ? ["Repository link unavailable."] : []),
  ].join(" ");
  const agentStatus = element("agent-status");
  agentStatus.hidden = project.readiness !== "ready";
  const agentReadyMessage = hasChat ? "Message your project agent in chat." : "The project agent is ready.";
  agentStatus.textContent = project.agentReady
    ? agentReadyMessage
    : "The project agent is not ready yet. Select Refresh projects to check again.";
  element("member-panel").hidden = !project.canAddMember;
  const control = project.role === "owner" && project.gateway?.controlUiEligible;
  element("control-panel").hidden = !control;
  element("control-wait").hidden = !control || project.gateway.controlUiReady;
}

function displayLogin() {
  session = null;
  home = null;
  activeProject = null;
  element("home").hidden = true;
  element("sign-out").hidden = true;
  element("login-panel").hidden = false;
  loginForm.reset();
  createForm.reset();
  memberForm.reset();
  element("projects").replaceChildren();
  element("detail").hidden = true;
  setMfa(false);
  element("login").focus();
}

function setMfa(required) {
  element("mfa-field").hidden = !required;
  element("mfa").required = required;
  element("mfa").value = "";
}

async function refresh() {
  const currentSession = session;
  const generation = ++latestRefresh;
  try {
    const data = await request("/api/project-home");
    if (session !== currentSession || generation !== latestRefresh) return false;
    home = data;
    renderHome();
    return true;
  } catch (problem) {
    if (session !== currentSession || generation !== latestRefresh) return false;
    throw problem;
  }
}

function handleError(problem) {
  if (problem.status === 401) {
    displayLogin();
    error.textContent = "Your session ended. Sign in again.";
  } else {
    error.textContent = problem.message;
  }
}

function startAction(button) {
  error.textContent = "";
  notice.textContent = "";
  button.disabled = true;
}

loginForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  const password = element("password");
  const mfa = element("mfa");
  startAction(signInButton);
  try {
    try {
      const { token } = await request("./session", {
        method: "POST",
        body: { login: element("login").value.trim(), password: password.value, ...(mfa.value ? { mfaCode: mfa.value } : {}) },
      });
      session = { token };
    } catch (problem) {
      setMfa(problem.mfaRequired === true);
      if (problem.mfaRequired) mfa.focus();
      else password.focus();
      throw problem;
    }
    try {
      await refresh();
    } catch (problem) {
      const token = session?.token;
      session = null;
      await request("./session", { method: "DELETE", token }).catch(() => {});
      if (problem.status === 401 || problem.status === 403) {
        throw new Error("This Mattermost account does not have access to Project home.");
      }
      throw problem;
    }
    loginForm.reset();
    setMfa(false);
    element("login-panel").hidden = true;
    element("home").hidden = false;
    element("sign-out").hidden = false;
    title.focus();
  } catch (problem) {
    error.textContent = problem.message;
  } finally {
    if (element("mfa-field").hidden) password.value = "";
    signInButton.disabled = false;
  }
});

element("sign-out").addEventListener("click", async () => {
  const token = session?.token;
  error.textContent = "";
  notice.textContent = "";
  displayLogin();
  signInButton.disabled = true;
  routeToProject(null);
  try {
    await request("./session", { method: "DELETE", token });
    notice.textContent = "Signed out.";
  } catch (problem) {
    error.textContent = `Signed out here. ${problem.message}`;
  } finally {
    signInButton.disabled = false;
  }
});

refreshButton.addEventListener("click", async () => {
  const currentSession = session;
  startAction(refreshButton);
  try {
    if (await refresh()) notice.textContent = "Projects refreshed.";
  } catch (problem) {
    if (session === currentSession) handleError(problem);
  } finally {
    refreshButton.disabled = false;
  }
});

createForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = createForm.querySelector("button");
  const currentSession = session;
  const workspaceSlug = home.workspaceSlug;
  const projectSlug = element("project-slug").value.trim();
  startAction(button);
  try {
    await request("/api/projects", {
      method: "POST",
      body: { name: element("project-name").value.trim(), slug: projectSlug },
    });
    if (session !== currentSession) return;
    createForm.reset();
    try {
      const project = { workspaceSlug, projectSlug };
      routeToProject(project);
      const refreshed = await refresh();
      if (session !== currentSession) return;
      notice.textContent = "Project created.";
      if (refreshed && activeProject && projectKey(activeProject) === projectKey(project)) {
        element("project-heading").focus();
      }
    } catch (problem) {
      if (session !== currentSession) return;
      handleError(problem);
      if (session) notice.textContent = "Project created. Refresh projects to see it.";
    }
  } catch (problem) {
    if (session === currentSession) handleError(problem);
  } finally {
    button.disabled = false;
  }
});

memberForm.addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = memberForm.querySelector("button");
  const currentSession = session;
  const project = activeProject;
  startAction(button);
  try {
    await request(`/api/projects/${projectKey(project)}/members`, {
      method: "POST",
      body: { slug: element("member-slug").value.trim() },
    });
    if (session !== currentSession) return;
    if (activeProject === project) memberForm.reset();
    notice.textContent = `Teammate added to ${project.name}.`;
  } catch (problem) {
    if (session === currentSession) handleError(problem);
  } finally {
    button.disabled = false;
  }
});

window.addEventListener("hashchange", () => {
  if (!home) return;
  renderHome();
  if (activeProject) element("project-heading").focus();
});
signInButton.disabled = !window.isSecureContext;
if (!window.isSecureContext) error.textContent = "Open this page over HTTPS or on localhost to sign in.";
