package internalroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	validUsernameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?$`)
	validProjectRe  = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	validRepoRe     = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,99}$`)
)

type GiteaAdminStore interface {
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
}

type GiteaAdminDeps struct {
	GitHost *hosts.GiteaGitHost
	Store   GiteaAdminStore
}

func requireBoundOrgMatches(w http.ResponseWriter, r *http.Request, org string, deps GiteaAdminDeps) bool {
	bound, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return false
	}
	if bound.Kind == "platform" {
		return true
	}
	if bound.Kind != "gateway" {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return false
	}
	user, err := deps.Store.FindUserBySlug(r.Context(), org)
	if err != nil || user == nil || user.Gateway == nil || user.Gateway.GatewayID != bound.GatewayID {
		server.WriteError(w, http.StatusForbidden, "forbidden")
		return false
	}
	return true
}

func NewGiteaAdminHandler(deps GiteaAdminDeps) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /http-token", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		org, _ := body["org"].(string)
		org = strings.TrimSpace(org)
		if !validUsernameRe.MatchString(org) {
			server.WriteError(w, http.StatusBadRequest, "invalid_org")
			return
		}
		if !requireBoundOrgMatches(w, r, org, deps) {
			return
		}
		if deps.GitHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		bound, _ := middleware.BoundTenantFromContext(r.Context())
		var ttlSec int64 = 900
		if num, ok := body["ttlSeconds"].(json.Number); ok {
			if n, err := num.Int64(); err == nil && n > 0 && n <= 3600 {
				ttlSec = n
			}
		}
		tok, err := deps.GitHost.IssueHTTPToken(r.Context(), org, hosts.IssueGiteaHTTPTokenOptions{
			GatewayID: bound.GatewayID,
			TTL:       time.Duration(ttlSec) * time.Second,
		})
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_token_issue_failed", err.Error())
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		server.WriteJSON(w, http.StatusOK, tok)
	})

	mux.HandleFunc("POST /ensure-project-repo", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		org, _ := body["org"].(string)
		projectSlug, _ := body["projectSlug"].(string)
		org = strings.TrimSpace(org)
		projectSlug = strings.TrimSpace(projectSlug)
		if !validUsernameRe.MatchString(org) || !validProjectRe.MatchString(projectSlug) {
			server.WriteError(w, http.StatusBadRequest, "invalid_project_repo")
			return
		}
		if !requireBoundOrgMatches(w, r, org, deps) {
			return
		}
		if deps.GitHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		if err := deps.GitHost.EnsureOwner(r.Context(), org); err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_ensure_owner_failed", err.Error())
			return
		}
		if err := deps.GitHost.EnsureRepo(r.Context(), org, hosts.GitRepoRole{Kind: "project", ProjectSlug: projectSlug}); err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_ensure_repo_failed", err.Error())
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":   true,
			"org":  hosts.WorkspaceGiteaOrg(org),
			"repo": hosts.ProjectRepoName(projectSlug),
		})
	})

	mux.HandleFunc("POST /provision-project-repo", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		org, _ := body["org"].(string)
		projectSlug, _ := body["projectSlug"].(string)
		org = strings.TrimSpace(org)
		projectSlug = strings.TrimSpace(projectSlug)
		if !validUsernameRe.MatchString(org) || !validProjectRe.MatchString(projectSlug) {
			server.WriteError(w, http.StatusBadRequest, "invalid_project_repo")
			return
		}
		if !requireBoundOrgMatches(w, r, org, deps) {
			return
		}
		if deps.GitHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		if err := deps.GitHost.EnsureOwner(r.Context(), org); err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_ensure_owner_failed", err.Error())
			return
		}
		if err := deps.GitHost.EnsureRepo(r.Context(), org, hosts.GitRepoRole{Kind: "project", ProjectSlug: projectSlug}); err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_ensure_repo_failed", err.Error())
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":   true,
			"org":  hosts.WorkspaceGiteaOrg(org),
			"repo": hosts.ProjectRepoName(projectSlug),
		})
	})

	mux.HandleFunc("POST /delete-project-repo", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		org, _ := body["org"].(string)
		projectSlug, _ := body["projectSlug"].(string)
		org = strings.TrimSpace(org)
		projectSlug = strings.TrimSpace(projectSlug)
		if !validUsernameRe.MatchString(org) || !validProjectRe.MatchString(projectSlug) {
			server.WriteError(w, http.StatusBadRequest, "invalid_project_repo")
			return
		}
		if !requireBoundOrgMatches(w, r, org, deps) {
			return
		}
		if deps.GitHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		err = deps.GitHost.DeleteRepo(r.Context(), hosts.GitRepoRef{
			Owner: hosts.WorkspaceGiteaOrg(org),
			Repo:  hosts.ProjectRepoName(projectSlug),
		})
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_delete_repo_failed", err.Error())
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	mux.HandleFunc("GET /repo-exists", func(w http.ResponseWriter, r *http.Request) {
		org := strings.TrimSpace(r.URL.Query().Get("org"))
		repo := strings.TrimSpace(r.URL.Query().Get("repo"))
		if !validUsernameRe.MatchString(org) || !validRepoRe.MatchString(repo) {
			server.WriteError(w, http.StatusBadRequest, "invalid_repo_ref")
			return
		}
		if !requireBoundOrgMatches(w, r, org, deps) {
			return
		}
		if deps.GitHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		exists, err := deps.GitHost.RepoExists(r.Context(), hosts.GitRepoRef{
			Owner: hosts.WorkspaceGiteaOrg(org),
			Repo:  repo,
		})
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_repo_exists_failed", err.Error())
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"exists": exists})
	})

	mux.HandleFunc("POST /archive-repo", func(w http.ResponseWriter, r *http.Request) {
		body, err := server.ReadJSONMap(r)
		if err != nil {
			server.WriteError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		org, _ := body["org"].(string)
		repo, _ := body["repo"].(string)
		org = strings.TrimSpace(org)
		repo = strings.TrimSpace(repo)
		if !validUsernameRe.MatchString(org) || !validRepoRe.MatchString(repo) {
			server.WriteError(w, http.StatusBadRequest, "invalid_repo_ref")
			return
		}
		if !requireBoundOrgMatches(w, r, org, deps) {
			return
		}
		if deps.GitHost == nil {
			server.WriteError(w, http.StatusServiceUnavailable, "gitea_unavailable")
			return
		}
		err = deps.GitHost.ArchiveRepo(r.Context(), hosts.GitRepoRef{
			Owner: hosts.WorkspaceGiteaOrg(org),
			Repo:  repo,
		})
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_archive_repo_failed", err.Error())
			return
		}
		server.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
	})

	return mux
}
