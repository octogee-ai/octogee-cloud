package projects

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const retryOwnerOnly = "Only the project owner can retry provisioning"

var errCannotRetry = errors.New("Project setup is already running or no longer needs retrying.")

func retryChannelScope(p *platformstate.WorkspaceProject) platformstate.WorkspaceChannelScope {
	return platformstate.WorkspaceChannelScope{WorkspaceSlug: p.WorkspaceSlug, ProjectSlug: &p.ProjectSlug}
}

func retryState(p *platformstate.WorkspaceProject) string {
	if p.ProvisioningState == nil {
		return ""
	}
	return *p.ProvisioningState
}

func claimProjectRetry(ctx context.Context, s *platformstate.Store, p *platformstate.WorkspaceProject, at int64) (*platformstate.WorkspaceProject, string, error) {
	var channel string
	err := s.Transaction(ctx, platformstate.TransactionOptions{Label: "project-retry.claim"}, func(tx *platformstate.Store) error {
		if err := tx.Users.RefuseSetup(ctx, p.OwnerUID); err != nil {
			return err
		}
		wid, pid := p.WorkspaceSlug, p.ProjectSlug
		row, err := tx.Workspaces.GetProject(ctx, wid, pid)
		if err != nil {
			return err
		}
		if row == nil || row.Revision != p.Revision || row.ProvisioningCleanup["status"] == "in_progress" || settingsArchived(row) || row.PendingDeletion != nil && *row.PendingDeletion {
			return errCannotRetry
		}
		ch, err := tx.Workspaces.GetChannel(ctx, retryChannelScope(row), "general")
		if err != nil {
			return err
		}
		if retryState(row) != "failed" && (retryState(row) != "active" || ch != nil) {
			return errCannotRetry
		}
		channel = ""
		if ch != nil && ch.MattermostChannelID != nil {
			channel = *ch.MattermostChannelID
		}
		fields := map[string]any{"provisioningState": "provisioning", "provisioningError": nil, "provisioningCleanup": nil, "updatedAt": at}
		if row.Name == nil {
			fields["name"], fields["tagline"], fields["canvasFile"], fields["memberCount"] = pid, "", "README.md", 1
			if row.Recipe == nil {
				fields["recipe"] = DefaultProjectRecipe("")
			}
		}
		if err := tx.Workspaces.PatchProject(ctx, wid, pid, fields, row.Revision); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	claim, err := s.Workspaces.GetProject(ctx, p.WorkspaceSlug, p.ProjectSlug)
	if err == nil && (claim == nil || claim.OwnerUID != p.OwnerUID || retryState(claim) != "provisioning" || claim.UpdatedAt == nil || *claim.UpdatedAt != at || settingsArchived(claim) || claim.PendingDeletion != nil && *claim.PendingDeletion) {
		return nil, "", errCannotRetry
	}
	return claim, channel, err
}

func (deps ProjectsDeps) retryRepo(ctx context.Context, project *platformstate.WorkspaceProject, visibility string, when time.Time) (int64, error) {
	wid, pid := project.WorkspaceSlug, project.ProjectSlug
	if project.GiteaRepoName != nil && *project.GiteaRepoName != hosts.ProjectRepoName(pid) {
		return 0, errProjectRepo
	}
	name, tagline := pid, ""
	if project.Name != nil && *project.Name != "" {
		name = *project.Name
	}
	if project.Tagline != nil {
		tagline = *project.Tagline
	}
	recipe, _ := project.Recipe.(string)
	if !IsValidProjectRecipe(recipe) {
		recipe = DefaultProjectRecipe("")
	}
	date := when.UTC().Format("2006-01-02")
	docs, starter := deps.Seeds.render(wid, pid, name, tagline, "", recipe, date)
	if tagline == "" {
		tagline = "Octogee project: " + name
	}
	id, created, err := deps.Store.EnsureProjectRepo(ctx, wid, pid, ProjectSeed{Retry: true, ExpectedID: project.GiteaRepoID, Docs: docs, Starter: starter, Description: tagline, Visibility: visibility})
	if err == nil && created && project.RepoSource["provider"] != "github" {
		deps.welcome(ctx, wid, pid, name, id)
	}
	return id, err
}

// NewProductProjectRetryHandler sets up a project again for the owner named in
// actorUid. The caller authenticates as the product, not as the owner.
func NewProductProjectRetryHandler(deps ProjectsDeps) http.Handler {
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	retry := retryProvisioning(deps, now)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		uid, _ := body["actorUid"].(string)
		if err != nil || uid == "" {
			server.WriteError(w, 400, "invalid_retry_input")
			return
		}
		if project := ownedProject(w, r, deps, uid, r.PathValue("slug"), r.PathValue("pid"), retryOwnerOnly, true); project != nil {
			retry(w, r, project, nil)
		}
	})
}

func retryProvisioning(deps ProjectsDeps, now func() time.Time) settingsHandler {
	return func(w http.ResponseWriter, r *http.Request, p *platformstate.WorkspaceProject, _ map[string]any) {
		if p.PendingDeletion != nil && *p.PendingDeletion {
			server.WriteJSON(w, 409, map[string]string{"error": "Project is being deleted and cannot be retried.", "code": "project_pending_deletion"})
			return
		}
		store, ok := deps.Store.(*PlatformStateProjectsStore)
		if !ok || store.Store == nil {
			server.WriteError(w, 503, "Retry provisioning unavailable")
			return
		}
		ctx := r.Context()
		row, stored, err := claimProjectRetry(ctx, store.Store, p, now().UnixMilli())
		if errors.Is(err, errCannotRetry) {
			server.WriteJSON(w, 409, map[string]string{"error": errCannotRetry.Error(), "code": "project_not_retryable"})
			return
		}
		if ownerRefused(w, err, "Try setting up this project again in a few minutes.") {
			return
		}
		if err != nil {
			settingsFailure(w, err, "Retry provisioning failed")
			return
		}
		wid, pid := row.WorkspaceSlug, row.ProjectSlug
		fail := func(reason string) {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := store.PatchWorkspaceProject(cleanup, wid, pid, map[string]any{"provisioningState": "failed", "provisioningError": reason, "updatedAt": now().UnixMilli()}, row.Revision); err != nil {
				settingsFailure(w, err, "Retry provisioning failed")
				return
			}
			server.WriteError(w, 502, "Retry failed — "+reason)
		}
		ws, err := store.GetWorkspace(ctx, wid)
		if err != nil || ws == nil || ws.OwnerUID != row.OwnerUID || ws.MattermostTeamID == nil || store.ChatHost == nil {
			fail("workspace chat is not ready")
			return
		}
		display := pid
		if row.Name != nil && *row.Name != "" {
			display = *row.Name
		}
		channel, err := store.ChatHost.RecoverProjectChannel(ctx, stored, *ws.MattermostTeamID, wid+"-proj-"+pid+"-general", display)
		if err != nil {
			fail("could not create chat channel")
			return
		}
		owner, err := store.GetUser(ctx, row.OwnerUID)
		if err != nil || owner == nil || owner.MattermostUserID == nil || *owner.MattermostUserID == "" || store.AddChannelMember(ctx, channel, *owner.MattermostUserID) != nil {
			fail("could not add channel members")
			return
		}
		err = store.PutWorkspaceChannel(ctx, retryChannelScope(row), map[string]any{"channelId": "general", "mattermostChannelId": channel, "kind": "general", "archivedAt": nil, "createdBy": nil, "createdAt": now().UnixMilli()})
		if err != nil {
			fail("could not save chat channel")
			return
		}
		visibility := "private"
		if row.PendingVisibility != nil {
			visibility = *row.PendingVisibility
		} else if row.Visibility != nil {
			visibility = *row.Visibility
		}
		repoID, err := deps.retryRepo(ctx, row, visibility, now())
		if err != nil {
			fail("could not reconcile code repo")
			return
		}
		patch := map[string]any{"provisioningState": "active", "provisioningError": nil, "pendingVisibility": nil, "visibility": visibility, "giteaRepoName": hosts.ProjectRepoName(pid), "giteaRepoId": repoID, "updatedAt": now().UnixMilli()}
		if err := store.PatchWorkspaceProject(ctx, wid, pid, patch, row.Revision); err != nil {
			fail("could not activate project")
			return
		}
		if deps.ProvisionAgent != nil {
			if err := deps.ProvisionAgent(ctx, row.OwnerUID, wid, pid); agentPending(w, err, "Your project is set up, but its agent is not.") {
				return
			} else if err != nil {
				server.WriteJSON(w, 502, map[string]string{"error": "Your project is set up, but its agent is not. Set up the agent from project settings.", "code": "project_agent_failed"})
				return
			}
		}
		server.WriteJSON(w, 200, map[string]any{"success": true, "channelId": channel})
	}
}
