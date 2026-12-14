package internalroutes

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	gitFilePath        = regexp.MustCompile(`^[a-zA-Z0-9_./\s-]+$`)
	gitFileSHA         = regexp.MustCompile(`^[0-9a-fA-F]{4,64}$`)
	productProjectSlug = regexp.MustCompile(`^[a-z0-9]{1,16}$`)
)

func repositoryProject(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) *platformstate.WorkspaceProject {
	if !platformstate.ValidUsername(r.PathValue("slug")) || !productProjectSlug.MatchString(r.PathValue("pid")) {
		server.WriteError(w, 400, "invalid_project_ref")
		return nil
	}
	return projectForRequest(w, r, d)
}

func activeProject(p *platformstate.WorkspaceProject) bool {
	return p.OwnerActive != nil && *p.OwnerActive && p.ProvisioningState != nil && *p.ProvisioningState == "active" && (p.Archived == nil || !*p.Archived) && (p.PendingDeletion == nil || !*p.PendingDeletion) && (p.CommercialLifecycleStatus == nil || *p.CommercialLifecycleStatus == "active")
}

type repoBinding struct {
	OwnerUID     string `json:"ownerUid"`
	AccountID    int64  `json:"accountId"`
	AccountLogin string `json:"accountLogin"`
	RepositoryID int64  `json:"repositoryId"`
	RepoOwner    string `json:"repoOwner"`
	RepoName     string `json:"repoName"`
	CanWrite     bool   `json:"canWrite"`
	source       map[string]any
	updated      *int64
}

func readRepoBinding(ctx context.Context, d PlatformStateAPIDeps, p *platformstate.WorkspaceProject) (*repoBinding, error) {
	if p == nil || !activeProject(p) || !isSafeUID(p.OwnerUID) {
		return nil, nil
	}
	repo, ok := projectReadRepo(p)
	if !ok {
		return nil, nil
	}
	var id int64
	if p.RepoSource != nil {
		if p.RepoSource["provider"] != "github" {
			return nil, nil
		}
		raw := agentObject(p.RepoSource["workingCopy"])["repositoryId"]
		id = agentNumber(raw)
		if n, ok := raw.(float64); ok && n != float64(id) {
			return nil, nil
		}
	} else if p.GiteaRepoID != nil {
		id = *p.GiteaRepoID
	}
	if id <= 0 || id >= 1<<53 {
		return nil, nil
	}
	user, err := d.Store.GetUser(ctx, p.OwnerUID)
	if err != nil || user == nil || user.Slug == nil || !platformstate.ValidUsername(*user.Slug) {
		return nil, err
	}
	return &repoBinding{OwnerUID: p.OwnerUID, AccountLogin: hosts.GiteaUsername(*user.Slug), RepositoryID: id, RepoOwner: repo.Owner, RepoName: repo.Repo, source: p.RepoSource, updated: p.UpdatedAt}, nil
}

func writeRepositoryAccess(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	p := repositoryProject(w, r, d)
	if p == nil {
		return
	}
	ctx := r.Context()
	binding, err := readRepoBinding(ctx, d, p)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if binding == nil {
		server.WriteError(w, 404, "not_found")
		return
	}
	if d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return
	}
	account, err := d.GitHost.NativeAccountID(ctx, binding.AccountLogin)
	if repoFailed(w, err) {
		return
	}
	if account == 0 {
		server.WriteError(w, 404, "not_found")
		return
	}
	raw, status, err := d.GitHost.ProjectRequest(ctx, hosts.GitRepoRef{Owner: binding.RepoOwner, Repo: binding.RepoName}, binding.AccountLogin, "GET", "", nil)
	if repoFailed(w, err) {
		return
	}
	if status != 403 && status != 404 && status/100 != 2 {
		server.WriteError(w, 502, "invalid_git_response")
		return
	}
	repo := agentObject(raw)
	if status/100 != 2 || repo["id"] != float64(binding.RepositoryID) || repo["name"] != binding.RepoName || agentObject(repo["owner"])["login"] != binding.RepoOwner {
		server.WriteError(w, 404, "not_found")
		return
	}
	latest := repositoryProject(w, r, d)
	if latest == nil {
		return
	}
	current, err := readRepoBinding(ctx, d, latest)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if !reflect.DeepEqual(binding, current) {
		server.WriteError(w, 404, "not_found")
		return
	}
	binding.AccountID = account
	binding.CanWrite = agentObject(repo["permissions"])["push"] == true
	w.Header().Set("Cache-Control", "no-store")
	server.WriteJSON(w, 200, binding)
}

func validateFilePath(path string, write bool) string {
	trimmed := strings.TrimSpace(path)
	switch {
	case path == "":
		return "Path is required"
	case trimmed == "":
		return "Path is empty"
	case len(trimmed) > 500:
		return "Path too long (max 500 chars)"
	case strings.HasPrefix(trimmed, "/"):
		return "Absolute paths not allowed"
	case strings.Contains(trimmed, "\x00"):
		return "Null bytes not allowed"
	case strings.Contains(trimmed, ".."):
		return "Path traversal (..) not allowed"
	case strings.Contains(trimmed, "//"):
		return "Double slashes not allowed"
	case strings.Contains(trimmed, "\\"):
		return "Backslashes not allowed"
	case !gitFilePath.MatchString(trimmed):
		return "Path contains invalid characters"
	case write && (strings.HasSuffix(trimmed, "/") || strings.Contains("/"+trimmed+"/", "/./")):
		return "invalid_file_path"
	}
	return ""
}

func fileSuffix(path string) string {
	suffix := "/contents"
	if path != "" {
		for _, part := range strings.Split(path, "/") {
			suffix += "/" + url.PathEscape(part)
		}
	}
	return suffix
}

func formattedFile(raw any, path string) map[string]any {
	if rows, ok := raw.([]any); ok {
		entries := make([]map[string]any, 0, len(rows))
		for _, item := range rows {
			row, ok := item.(map[string]any)
			if !ok {
				continue
			}
			typ, ok := row["type"].(string)
			if !ok {
				typ = "file"
			}
			entries = append(entries, map[string]any{"name": bodyString(row, "name"), "path": bodyString(row, "path"), "type": typ, "size": agentNumber(row["size"]), "sha": nonEmpty(row["sha"])})
		}
		return map[string]any{"kind": "dir", "path": path, "entries": entries}
	}
	row, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	encoding, ok := row["encoding"].(string)
	if !ok {
		encoding = "base64"
	}
	if upstream, ok := row["path"].(string); ok {
		path = upstream
	}
	content := bodyString(row, "content")
	result := map[string]any{"kind": "file", "name": bodyString(row, "name"), "path": path, "size": agentNumber(row["size"]), "sha": nonEmpty(row["sha"]), "encoding": encoding, "contentBase64": content}
	if encoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(content)
		if err != nil {
			return nil
		}
		result["content"] = string(decoded)
	}
	return result
}

func projectFileRead(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	q := r.URL.Query()
	path := q.Get("path")
	if path != "" {
		if reason := validateFilePath(path, false); reason != "" {
			server.WriteError(w, 400, reason)
			return
		}
	}
	suffix := fileSuffix(path)
	if ref := q.Get("ref"); q.Has("ref") {
		if !validGitRef(ref) {
			server.WriteError(w, 400, "invalid_ref")
			return
		}
		suffix += "?ref=" + url.QueryEscape(ref)
	}
	p := repositoryProject(w, r, d)
	if p == nil {
		return
	}
	if d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return
	}
	raw, status, err := d.GitHost.ProjectRequest(r.Context(), nativeProjectRepo(p), "", "GET", suffix, nil)
	if status == 404 {
		server.WriteError(w, 404, "not_found")
		return
	}
	out := formattedFile(raw, path)
	if err != nil || status/100 != 2 || out == nil {
		server.WriteError(w, 502, "invalid_git_response")
		return
	}
	server.WriteJSON(w, 200, out)
}

func validateFileInput(b map[string]any) string {
	path, ok := b["path"].(string)
	if !ok {
		return "invalid_file_path"
	}
	if reason := validateFilePath(path, true); reason != "" {
		return reason
	}
	content, ok := b["content"].(string)
	if !ok || len(content) > 1<<20 {
		return "invalid_file_content"
	}
	message := bodyString(b, "message")
	if strings.TrimSpace(message) == "" || utf8.RuneCountInString(message) > 500 {
		return "invalid_commit_message"
	}
	if _, set := b["branch"]; set && !validGitRef(bodyString(b, "branch")) {
		return "invalid_branch"
	}
	if _, set := b["sha"]; set && !gitFileSHA.MatchString(bodyString(b, "sha")) {
		return "invalid_sha"
	}
	if _, set := b["actorUid"]; set && !isSafeUID(bodyString(b, "actorUid")) {
		return "invalid_actor_uid"
	}
	return ""
}

func resolveProjectActor(ctx context.Context, d PlatformStateAPIDeps, p *platformstate.WorkspaceProject, actor string) (string, error) {
	uid := actor
	if uid == "" {
		uid = p.OwnerUID
	}
	user, err := d.Store.GetUser(ctx, uid)
	if err != nil {
		return "", err
	}
	if user != nil && user.Slug != nil && platformstate.ValidUsername(*user.Slug) {
		return hosts.GiteaUsername(*user.Slug), nil
	}
	if actor != "" {
		return "", nil
	}
	return hosts.GiteaUsername(p.WorkspaceSlug), nil
}

func projectFileWrite(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	b, err := server.ReadJSONMap(r)
	if err != nil {
		server.WriteError(w, 400, "invalid_file_write_body")
		return
	}
	if reason := validateFileInput(b); reason != "" {
		server.WriteError(w, 400, reason)
		return
	}
	p := repositoryProject(w, r, d)
	if p == nil {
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
	actor, err := resolveProjectActor(r.Context(), d, p, bodyString(b, "actorUid"))
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if actor == "" {
		server.WriteError(w, 404, "unknown_actor")
		return
	}
	method := "POST"
	path := strings.TrimSpace(bodyString(b, "path"))
	body := map[string]any{"message": strings.TrimSpace(bodyString(b, "message")), "content": base64.StdEncoding.EncodeToString([]byte(bodyString(b, "content")))}
	if b["sha"] != nil {
		method = "PUT"
		body["sha"] = b["sha"]
	}
	if b["branch"] != nil {
		body["branch"] = b["branch"]
	}
	raw, status, err := d.GitHost.ProjectRequest(r.Context(), nativeProjectRepo(p), actor, method, fileSuffix(path), body)
	if err != nil || status/100 != 2 {
		reason := map[int]string{403: "forbidden", 404: "not_found", 409: "file_conflict", 422: "invalid_git_write"}[status]
		if reason == "" {
			status, reason = 502, "invalid_git_response"
		}
		server.WriteError(w, status, reason)
		return
	}
	content := agentObject(agentObject(raw)["content"])
	server.WriteJSON(w, 200, map[string]any{"ok": true, "path": nonEmpty(content["path"], path), "sha": nonEmpty(content["sha"])})
}
func registerProjectFiles(mux *http.ServeMux, d PlatformStateAPIDeps) {
	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/repository-access", func(w http.ResponseWriter, r *http.Request) { writeRepositoryAccess(w, r, d) })
	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/files", func(w http.ResponseWriter, r *http.Request) { projectFileRead(w, r, d) })
	mux.HandleFunc("PUT /workspaces/{slug}/projects/{pid}/files", func(w http.ResponseWriter, r *http.Request) { projectFileWrite(w, r, d) })
}
