package internalroutes

import (
	"context"
	"net/http"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

type fileObject = map[string]any

type workspaceTarget struct {
	*issueTarget
	blobs                             fleetbroker.BlobStore
	actor                             middleware.AuthUser
	slug, project, prefix, checkpoint string
	member                            bool
}

func NewPublicWorkspaceHandler(d PlatformStateAPIDeps, blobs fleetbroker.BlobStore) http.Handler {
	mux := http.NewServeMux()
	bind := func(route string, handle func(*workspaceTarget, http.ResponseWriter, *http.Request, fileObject)) {
		mux.HandleFunc(route, func(w http.ResponseWriter, r *http.Request) {
			var b fileObject
			if r.URL.Path == "/upload-blob" {
				var ok bool
				b, ok = multipartWorkspace(w, r, publicAssetUpload)
				if !ok {
					return
				}
			} else if (r.Method == "POST" || r.Method == "PATCH") && !strings.HasPrefix(r.Header.Get("Content-Type"), "multipart/form-data") {
				var err error
				b, err = server.ReadJSONMap(r)
				if err != nil {
					server.WriteError(w, 400, "Invalid request")
					return
				}
			}
			if t := resolveWorkspaceTarget(w, r, d, blobs, b); t != nil {
				w.Header().Set("Cache-Control", "no-store")
				handle(t, w, r, b)
			}
		})
	}
	for _, route := range []string{"GET /branches", "GET /tree", "GET /files", "GET /file", "GET /files/commits", "POST /files/commits", "POST /save", "POST /upload"} {
		bind(route, (*workspaceTarget).fileRequest)
	}
	bind("GET /pulse", (*workspaceTarget).pulse)
	for _, route := range []string{"GET /issues", "POST /issues", "GET /issues/{number}", "PATCH /issues/{number}", "POST /issues/{number}/comments", "PATCH /issues/{number}/move", "POST /issues/{number}/attachments", "DELETE /issues/{number}/attachments/{assetId}"} {
		bind(route, (*workspaceTarget).issueRequest)
	}
	for _, route := range []string{"POST /upload-blob", "POST /delete-blob", "POST /extract-zip"} {
		bind(route, (*workspaceTarget).blobRequest)
	}
	return mux
}

func fileQuery(r *http.Request, b fileObject, key string) string {
	if s := r.URL.Query().Get(key); s != "" {
		return s
	}
	return bodyString(b, key)
}

func resolveWorkspaceTarget(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps, blobs fleetbroker.BlobStore, b fileObject) *workspaceTarget {
	ctx := r.Context()
	actor, ok := middleware.AuthUserFromContext(ctx)
	if !ok || actor.UID == "" {
		server.WriteError(w, 401, "Unauthorized")
		return nil
	}
	slug, pid := fileQuery(r, b, "slug"), fileQuery(r, b, "project")
	if !platformstate.ValidUsername(slug) || pid != "" && !productProjectSlug.MatchString(pid) {
		server.WriteError(w, 400, "Invalid workspace or project slug")
		return nil
	}
	user, err := d.Store.GetUser(ctx, actor.UID)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil
	}
	if user == nil || user.Slug == nil || !platformstate.ValidUsername(*user.Slug) {
		server.WriteError(w, 403, "Forbidden")
		return nil
	}
	actor.WorkspaceSlug = *user.Slug
	t := &workspaceTarget{actor: actor, slug: slug, project: pid, prefix: "customers/" + slug, blobs: blobs}
	issues := strings.HasPrefix(r.URL.Path, "/issues") || r.URL.Path == "/pulse"
	write := r.Method != "GET" && r.URL.Path != "/files/commits"
	repo := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(slug), Repo: hosts.WorkspaceRepoName()}
	login := hosts.GiteaUsername(slug)
	if pid == "" {
		if issues {
			message := "Project required"
			if r.URL.Path == "/pulse" {
				message = "Pulse is project-scoped"
			}
			server.WriteJSON(w, 403, fileObject{"error": message, "code": "PROJECT_ONLY"})
			return nil
		}
		if *user.Slug != slug {
			if !write || r.URL.Path == "/save" {
				members, err := d.Store.ListWorkspaceMembers(ctx, slug)
				if err != nil {
					server.WriteError(w, 503, "store_unavailable")
					return nil
				}
				for _, m := range members {
					if m.UID == actor.UID && publicroutes.IsCanonicalWorkspaceMembership(&m) && user.MattermostUserID != nil && *user.MattermostUserID == *m.MattermostUserID {
						t.member = true
						break
					}
				}
			}
			if !t.member {
				server.WriteError(w, 403, "Forbidden")
				return nil
			}
		}
	} else {
		p, err := d.Store.GetWorkspaceProject(ctx, slug, pid)
		if err != nil {
			server.WriteError(w, 503, "store_unavailable")
			return nil
		}
		if p == nil {
			server.WriteError(w, 404, "Project not found")
			return nil
		}
		if p.OwnerUID != actor.UID {
			members, err := d.Store.ListProjectMembers(ctx, slug, pid, actor.UID)
			if err != nil {
				server.WriteError(w, 503, "store_unavailable")
				return nil
			}
			if len(members) == 0 {
				server.WriteError(w, 403, "Forbidden")
				return nil
			}
		}
		if write && !p.Active() {
			server.WriteJSON(w, 409, fileObject{"error": "Project is archived", "reason": "project_archived"})
			return nil
		}
		t.prefix += "/projects/" + pid
		login = hosts.GiteaUsername(*user.Slug)
		repo = nativeProjectRepo(p)
		if p.RepoSource["provider"] == "github" {
			if write && !issues && r.URL.Path != "/save" {
				server.WriteJSON(w, 409, fileObject{"error": "Not available for GitHub-backed projects", "code": "GITHUB_READ_ONLY"})
				return nil
			}
			if copy, ok := projectReadRepo(p); ok && !issues {
				if p.OwnerUID != actor.UID {
					server.WriteError(w, 403, "Private project checkpoint is only available to its owner")
					return nil
				}
				repo = copy
				t.checkpoint = "octogee-" + strings.TrimPrefix(repo.Repo, "github_checkpoint_")
				login = hosts.GiteaUsername(slug)
			} else {
				if write && !issues {
					server.WriteError(w, 403, "GitHub files are read-only")
					return nil
				}
				t.issueTarget = resolveIssueProvider(w, r, d, p, actor.UID, actor.UID)
				if t.issueTarget == nil {
					return nil
				}
				return t
			}
		}
	}
	if d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return nil
	}
	t.issueTarget = &issueTarget{request: func(ctx context.Context, method, path string, body any) (any, int, error) {
		return d.GitHost.ProjectRequest(ctx, repo, login, method, path, body)
	}}
	return t
}
