package internalroutes

import (
	"net/http"
	"net/url"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const ownerGitTokenHolder = "owner-git"

var ownerGitScopes = map[string]string{"read": "read:repository", "write": "write:repository"}

func registerProjectGitCredential(mux *http.ServeMux, d PlatformStateAPIDeps) {
	tokens := newScopedGitTokenCache(d.GitHost, d.Now)
	mux.HandleFunc("POST /workspaces/{slug}/projects/{pid}/git-credential", func(w http.ResponseWriter, r *http.Request) {
		b, err := server.ReadJSONMap(r)
		uid, scope := bodyString(b, "actorUid"), ownerGitScopes[bodyString(b, "access")]
		if err != nil || !isSafeUID(uid) || scope == "" {
			server.WriteError(w, 400, "invalid_git_credential_request")
			return
		}
		p := projectForRequest(w, r, d)
		if p == nil {
			return
		}
		if p.OwnerUID != uid || !p.Active() {
			server.WriteError(w, 403, "project_owner_required")
			return
		}
		// The Git identity reaches every repository of the workspace, so its
		// credential is only for whoever owns the whole workspace.
		workspace, err := d.Store.GetWorkspace(r.Context(), p.WorkspaceSlug)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return
		}
		if workspace == nil || workspace.OwnerUID != uid {
			server.WriteError(w, 403, "project_owner_required")
			return
		}
		if p.RepoSource["provider"] == "github" {
			server.WriteError(w, 409, "external_repo_not_supported")
			return
		}
		if d.GitHost == nil {
			server.WriteError(w, 503, "project_repo_unavailable")
			return
		}
		token, err := tokens.issue(r.Context(), ownerGitTokenHolder, p.WorkspaceSlug, scope)
		if err != nil {
			server.WriteError(w, 502, "git_credential_failed")
			return
		}
		repo := nativeProjectRepo(p)
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, 200, map[string]any{
			"remoteUrl":           token.RemoteBaseURL + "/" + url.PathEscape(repo.Owner) + "/" + url.PathEscape(repo.Repo) + ".git",
			"authorizationHeader": token.AuthorizationHeader,
			"expiresAt":           token.ExpiresAt,
		})
	})
}
