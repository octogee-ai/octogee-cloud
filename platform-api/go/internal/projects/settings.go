package projects

import (
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/voice"
)

var (
	settingsWorkspace = regexp.MustCompile("^[a-z0-9]+(-[a-z0-9]+)*$")
)

func settingsSource(row map[string]any) map[string]any {
	owner, _ := row["owner"].(string)
	repo, _ := row["repo"].(string)
	if row["provider"] != "github" || owner == "" || repo == "" {
		return nil
	}
	source := map[string]any{"provider": "github", "owner": owner, "repo": repo}
	copy, _ := row["workingCopy"].(map[string]any)
	id, _ := copy["id"].(string)
	repository := workingRepositoryID(copy["repositoryId"])
	branch, _ := copy["baseBranch"].(string)
	commit, _ := copy["baseCommit"].(string)
	ready, ok := copy["ready"].(bool)
	if ok && workingID.MatchString(id) && repository > 0 && branch != "" && len(branch) <= 255 && workingCommit.MatchString(commit) {
		out := map[string]any{"id": id, "repositoryId": repository, "baseBranch": branch, "baseCommit": commit, "ready": ready}
		if pr, ok := copy["pullRequestUrl"].(string); ok {
			out["pullRequestUrl"] = pr
		}
		source["workingCopy"] = out
	}
	return source
}

func settingsPatch(body map[string]any) (map[string]any, string) {
	fields := map[string]any{}
	if raw, ok := body["visibility"]; ok {
		v, _ := raw.(string)
		if !slices.Contains([]string{"private", "public", "unlisted"}, v) {
			return nil, "visibility must be private, public or unlisted"
		}
		fields["visibility"] = v
	}
	if raw, ok := body["status"]; ok {
		v, _ := raw.(string)
		if !slices.Contains([]string{"idea", "building", "launched", "paused"}, v) {
			return nil, "status must be idea, building, launched or paused"
		}
		fields["status"] = v
	}
	if raw, ok := body["checkoutEnabled"]; ok {
		v, valid := raw.(bool)
		if !valid {
			return nil, "checkoutEnabled must be a boolean"
		}
		fields["checkoutEnabled"] = v
	}
	if len(fields) == 0 {
		return nil, "No settings to change"
	}
	return fields, ""
}

func settingsArchived(p *platformstate.WorkspaceProject) bool {
	return p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived" || p.ArchivedAt != nil || p.Archived != nil && *p.Archived || p.OwnerActive != nil && !*p.OwnerActive
}
func rejectArchived(w http.ResponseWriter) {
	server.WriteJSON(w, 409, map[string]any{"error": "Project is archived", "code": "PROJECT_ARCHIVED"})
}
func settingsFailure(w http.ResponseWriter, err error, msg string) {
	var mismatch *platformstate.FenceMismatchError
	if errors.As(err, &mismatch) {
		server.WriteError(w, 409, "Project changed, refresh and try again")
		return
	}
	server.WriteError(w, 500, msg)
}

// ownerRefused answers a change that a move of the owner's workspace, another
// writer or a closed account refused. Callers show the text to the user.
func ownerRefused(w http.ResponseWriter, err error, next string) bool {
	status, code := server.OwnerRefusal(w, err)
	text := ""
	switch code {
	case "":
		return false
	case "account_inactive":
		text = "This account is not active."
	case "owner_moving":
		text = "Your workspace is being moved right now. " + next
	default:
		text = "Your workspace is busy right now. " + next
	}
	server.WriteJSON(w, status, map[string]string{"error": text, "code": code})
	return true
}

// agentPending answers a request that set up the project but not its agent.
// Repeating the request cannot finish the job, so it has its own code.
func agentPending(w http.ResponseWriter, err error, done string) bool {
	if !errors.Is(err, platformstate.ErrUserMoving) && !platformstate.IsBusy(err) {
		return false
	}
	server.WriteJSON(w, 502, map[string]string{"error": done + " Set up the agent from project settings in a few minutes.", "code": "project_agent_pending"})
	return true
}

type settingsHandler func(http.ResponseWriter, *http.Request, *platformstate.WorkspaceProject, map[string]any)

// ownedProject loads a project for its owner and answers every other caller.
func ownedProject(w http.ResponseWriter, r *http.Request, deps ProjectsDeps, uid, wid, pid, ownerMessage string, requireActive bool) *platformstate.WorkspaceProject {
	if !settingsWorkspace.MatchString(wid) || !validProjectIDRe.MatchString(pid) {
		server.WriteError(w, 404, "Project not found")
		return nil
	}
	project, err := deps.Store.GetWorkspaceProject(r.Context(), wid, pid)
	if err != nil {
		server.WriteError(w, 500, "Operation failed")
		return nil
	}
	if project == nil {
		server.WriteError(w, 404, "Project not found")
		return nil
	}
	if project.OwnerUID != uid {
		server.WriteError(w, 403, ownerMessage)
		return nil
	}
	if requireActive && project.OwnerActive != nil && !*project.OwnerActive {
		ownerRefused(w, platformstate.ErrAccountInactive, "")
		return nil
	}
	if requireActive && settingsArchived(project) {
		rejectArchived(w)
		return nil
	}
	return project
}

func mountSettings(mux *http.ServeMux, deps ProjectsDeps, now func() time.Time) {
	const voiceRoute = "PUT /{wid}/{pid}/agent/voice"
	const agentRoute = "POST /{wid}/{pid}/agent"
	mount := func(pattern, ownerMessage string, requireActive bool, handler settingsHandler) {
		var route http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			user, ok := middleware.AuthUserFromContext(r.Context())
			if !ok || user.UID == "" {
				server.WriteError(w, 401, "unauthorized")
				return
			}
			wid, pid := r.PathValue("wid"), r.PathValue("pid")
			if pattern == agentRoute {
				slug := user.WorkspaceSlug
				if slug == "" {
					rec, err := deps.Store.GetUser(r.Context(), user.UID)
					if err != nil {
						server.WriteError(w, 500, "Failed to provision project agent")
						return
					}
					slug = callerWorkspaceSlug(user, rec)
				}
				if slug != wid {
					server.WriteError(w, 403, "Not your workspace")
					return
				}
				if !validProjectIDRe.MatchString(pid) {
					server.WriteError(w, 400, "Invalid project")
					return
				}
			}
			if !settingsWorkspace.MatchString(wid) || !validProjectIDRe.MatchString(pid) {
				server.WriteError(w, 404, "Project not found")
				return
			}
			var body map[string]any
			if pattern == voiceRoute || r.Method == http.MethodPatch {
				var err error
				body, err = server.ReadJSONMap(r)
				if pattern == voiceRoute {
					v, isString := body["voice"].(string)
					if err != nil || len(body) != 1 || !isString || !voice.IsTalkVoiceID(v) {
						server.WriteError(w, 400, "Invalid project agent voice")
						return
					}
				} else if err != nil {
					server.WriteError(w, 400, "Invalid project settings")
					return
				}
			}
			if project := ownedProject(w, r, deps, user.UID, wid, pid, ownerMessage, requireActive); project != nil {
				handler(w, r, project, body)
			}
		})
		if deps.CreateLimiter != nil {
			route = deps.CreateLimiter.Middleware("user", route)
		}
		mux.Handle(pattern, middleware.RequireAuthenticatedUser(deps.VerifyToken, route))
	}
	const owner = "Only the project owner can perform this action"
	mount("GET /{wid}/{pid}/settings", owner, false, func(w http.ResponseWriter, _ *http.Request, p *platformstate.WorkspaceProject, _ map[string]any) {
		server.WriteJSON(w, 200, map[string]any{"checkoutEnabled": p.CheckoutEnabled == nil || *p.CheckoutEnabled, "repoSource": settingsSource(p.RepoSource)})
	})
	mount("PATCH /{wid}/{pid}/settings", "Only the project owner can change project settings", false, func(w http.ResponseWriter, r *http.Request, p *platformstate.WorkspaceProject, body map[string]any) {
		fields, msg := settingsPatch(body)
		if msg != "" {
			server.WriteError(w, 400, msg)
			return
		}
		result := maps.Clone(fields)
		if source := settingsSource(p.RepoSource); fields["checkoutEnabled"] == true && source != nil {
			if settingsArchived(p) {
				rejectArchived(w)
				return
			}
			err := enableGithubProjectCheckout(r.Context(), deps, p.WorkspaceSlug, p.ProjectSlug, p.OwnerUID, source)
			var gh *githubProjectError
			if errors.As(err, &gh) {
				server.WriteError(w, gh.status, gh.Error())
				return
			}
			if err != nil {
				settingsFailure(w, err, "Could not update project settings")
				return
			}
			delete(fields, "checkoutEnabled")
			next, err := deps.Store.GetWorkspaceProject(r.Context(), p.WorkspaceSlug, p.ProjectSlug)
			if err != nil || next == nil || next.OwnerUID != p.OwnerUID || settingsArchived(next) || next.RepoSource["owner"] != source["owner"] || next.RepoSource["repo"] != source["repo"] || next.CheckoutEnabled == nil || !*next.CheckoutEnabled {
				server.WriteError(w, 409, "Project changed, refresh and try again")
				return
			}
			p = next
		}
		fields["updatedAt"] = now().UnixMilli()
		if err := deps.Store.PatchWorkspaceProject(r.Context(), p.WorkspaceSlug, p.ProjectSlug, fields, p.Revision); err != nil {
			settingsFailure(w, err, "Could not update project settings")
			return
		}
		result["success"] = true
		server.WriteJSON(w, 200, result)
	})
	mount(voiceRoute, owner, true, func(w http.ResponseWriter, r *http.Request, p *platformstate.WorkspaceProject, body map[string]any) {
		if p.Agent == nil {
			server.WriteError(w, 409, "Project agent is not configured")
			return
		}
		agent := maps.Clone(p.Agent)
		at := now().UnixMilli()
		agent["voice"], agent["updatedAt"] = body["voice"], at
		if err := deps.Store.PatchWorkspaceProject(r.Context(), p.WorkspaceSlug, p.ProjectSlug, map[string]any{"agent": agent, "updatedAt": at}, p.Revision); err != nil {
			settingsFailure(w, err, "Operation failed")
			return
		}
		server.WriteJSON(w, 200, body)
	})
	mount(agentRoute, "Only the project owner can manage its agent", true, func(w http.ResponseWriter, r *http.Request, p *platformstate.WorkspaceProject, _ map[string]any) {
		err := errors.New("agent provisioning is not configured")
		if deps.ProvisionAgent != nil {
			err = deps.ProvisionAgent(r.Context(), p.OwnerUID, p.WorkspaceSlug, p.ProjectSlug)
		}
		if ownerRefused(w, err, "Try setting up this agent again in a few minutes.") {
			return
		}
		if err != nil {
			server.WriteError(w, 502, "Project Agent provisioning failed - retry from project settings")
			return
		}
		server.WriteJSON(w, 200, map[string]any{"success": true, "status": "provisioning", "provisioned": true})
	})
	mount("POST /{wid}/{pid}/retry-provisioning", retryOwnerOnly, true, retryProvisioning(deps, now))
}
