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
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	validUsernameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,37}[a-z0-9])?$`)
	validProjectRe  = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
	validRepoRe     = regexp.MustCompile(`^(?:[a-z0-9][a-z0-9-]{0,99}|system_config|github_checkpoint_[0-9a-f]{32})$`)
)

type GiteaAdminStore interface {
	GetGatewayRoot(context.Context, string) (*platformstate.GatewayRoot, error)
	GetFleetRegistry(context.Context, string) (*platformstate.FleetRegistryRecord, error)
	ListOperationsForUID(context.Context, string, string, []string) ([]platformstate.OperationRecord, error)
	FindUserBySlug(ctx context.Context, slug string) (*platformstate.PlatformUserRecord, error)
	GetWorkspaceProject(ctx context.Context, workspaceSlug, projectSlug string) (*platformstate.WorkspaceProject, error)
}

type GiteaAdminDeps struct {
	ProvisioningService *fleetbroker.ProvisioningService
	GitHost             *hosts.GiteaGitHost
	Store               GiteaAdminStore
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

func gitUser(w http.ResponseWriter, r *http.Request, deps GiteaAdminDeps, slug string) (*platformstate.PlatformUserRecord, string) {
	b, ok := middleware.BoundTenantFromContext(r.Context())
	if !ok || b.Kind != "gateway" || b.GatewayID == "" {
		server.WriteError(w, 403, "forbidden")
		return nil, ""
	}
	u, err := deps.Store.FindUserBySlug(r.Context(), slug)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil, ""
	}
	if u == nil || u.Slug == nil || *u.Slug != slug || b.OwnerUID != "" && b.OwnerUID != u.UID {
		server.WriteError(w, 403, "forbidden")
		return nil, ""
	}
	rt, err := deps.Store.GetFleetRegistry(r.Context(), b.GatewayID)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil, ""
	}
	if rt != nil {
		candidate, _ := rt.VMHome["durableRebuildCandidate"].(map[string]any)
		if candidate["phase"] == "preparing" || u.Fences.RestoreFence["freshRuntimeStores"] == true && u.Fences.RestoreFence["gatewayId"] == b.GatewayID {
			store, ok := deps.Store.(fleetbroker.FleetBrokerStore)
			action := r.Method + " /internal/gitea" + r.URL.Path
			if ok && middleware.HeldGitActionAllowed(action) {
				if _, err := fleetbroker.RestoreAuthority(r.Context(), store, b, u.UID, slug, time.Now().UnixMilli()); err == nil {
					return u, "write:repository"
				}
			}
			server.WriteError(w, 403, "forbidden")
			return nil, ""
		}
		if rt.Runtime != nil && *rt.Runtime == "gce-vm" && (b.PodUID == "" || b.PodUID != rt.VM["instanceId"] || b.PodName != "octogee-gateway-"+b.GatewayID+"-vm-"+b.PodUID) {
			server.WriteError(w, 403, "forbidden")
			return nil, ""
		}
	}
	if u.Gateway != nil && u.Gateway.GatewayID == b.GatewayID {
		return u, "write:repository"
	}
	ops, err := deps.Store.ListOperationsForUID(r.Context(), u.UID, "migrate-user", []string{"running"})
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil, ""
	}
	for _, op := range ops {
		if op.Input["uid"] == u.UID && op.Input["toGatewayId"] == b.GatewayID {
			return u, "write:repository"
		}
	}
	root, err := deps.Store.GetGatewayRoot(r.Context(), b.GatewayID)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil, ""
	}
	if !middleware.ConfiguredBootstrapAllowed(root, b.GatewayID, b.PodName, slug) {
		server.WriteError(w, 403, "forbidden")
		return nil, ""
	}
	if u.Gateway != nil {
		return u, "read:repository"
	}
	return u, "write:repository"
}

func gitUserBody(w http.ResponseWriter, r *http.Request, deps GiteaAdminDeps) (*platformstate.PlatformUserRecord, string, map[string]any) {
	body, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_request")
		return nil, "", nil
	}
	slug, _ := body["slug"].(string)
	org, _ := body["org"].(string)
	if slug == "" {
		slug = org
	}
	if !validUsernameRe.MatchString(slug) || org != "" && slug != org {
		server.WriteError(w, 400, "invalid_org")
		return nil, "", nil
	}
	u, scope := gitUser(w, r, deps, slug)
	return u, scope, body
}

func NewGiteaAdminHandler(deps GiteaAdminDeps) http.Handler {
	mux := http.NewServeMux()
	for endpoint, role := range map[string]string{"ensure-org": "", "ensure-workspace-repo": "workspace", "ensure-system-config-repo": "system-config", "ensure-project-coach-repo": "project-coaches"} {
		mux.HandleFunc("POST /"+endpoint, func(w http.ResponseWriter, r *http.Request) {
			u, _, _ := gitUserBody(w, r, deps)
			if u == nil {
				return
			}
			deps.ProvisioningService.GitReadiness(r.Context(), w, u, role)
		})
	}
	mux.HandleFunc("POST /http-token", func(w http.ResponseWriter, r *http.Request) {
		u, scope, body := gitUserBody(w, r, deps)
		if u == nil {
			return
		}
		org := *u.Slug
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
			GatewayID: bound.GatewayID, Scopes: []string{scope},
			TTL: time.Duration(ttlSec) * time.Second,
		})
		if err != nil {
			server.WriteError(w, http.StatusBadGateway, "gitea_token_issue_failed")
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
		if org == "" && projectSlug == "" {
			org, _ = body["workspaceId"].(string)
			projectSlug, _ = body["slug"].(string)
		}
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
		if org == "" && projectSlug == "" {
			org, _ = body["workspaceId"].(string)
			projectSlug, _ = body["slug"].(string)
		}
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
		if org == "" && projectSlug == "" {
			org, _ = body["workspaceId"].(string)
			projectSlug, _ = body["slug"].(string)
		}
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
		if u, _ := gitUser(w, r, deps, org); u == nil {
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
