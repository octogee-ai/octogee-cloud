package internalroutes

import (
	"errors"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	gitRefPattern = regexp.MustCompile("^[A-Za-z0-9._/-]{1,255}$")
	checkpointID  = regexp.MustCompile("^[a-f0-9]{32}$")
	projectID     = regexp.MustCompile("^[a-z0-9][a-z0-9_-]{0,63}$")
)

func validGitRef(ref string) bool {
	if !gitRefPattern.MatchString(ref) || strings.Contains(ref, "..") {
		return false
	}
	for _, s := range strings.Split(ref, "/") {
		if s == "" || s == "." {
			return false
		}
	}
	return true
}

func nativeProjectRepo(project *platformstate.WorkspaceProject) hosts.GitRepoRef {
	repo := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(project.WorkspaceSlug), Repo: hosts.ProjectRepoName(project.ProjectSlug)}
	if project.GiteaRepoName != nil && *project.GiteaRepoName != "" {
		repo.Repo = *project.GiteaRepoName
	}
	return repo
}
func projectReadRepo(project *platformstate.WorkspaceProject) (hosts.GitRepoRef, bool) {
	repo := nativeProjectRepo(project)
	if project.RepoSource["provider"] == "github" {
		working, _ := project.RepoSource["workingCopy"].(map[string]any)
		id, _ := working["id"].(string)
		if working["ready"] != true || !checkpointID.MatchString(id) {
			return hosts.GitRepoRef{}, false
		}
		repo.Repo = "github_checkpoint_" + id
	}
	return repo, true
}
func projectForRequest(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) *platformstate.WorkspaceProject {
	slug, pid := r.PathValue("slug"), r.PathValue("pid")
	if !projectID.MatchString(slug) || !projectID.MatchString(pid) {
		server.WriteError(w, 400, "invalid_project_ref")
		return nil
	}
	p, err := d.Store.GetWorkspaceProject(r.Context(), slug, pid)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return nil
	}
	if p == nil {
		server.WriteError(w, 404, "not_found")
		return nil
	}
	return p
}
func projectReadTarget(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) (hosts.GitRepoRef, bool) {
	p := projectForRequest(w, r, d)
	if p == nil {
		return hosts.GitRepoRef{}, false
	}
	repo, ok := projectReadRepo(p)
	if !ok {
		server.WriteError(w, 409, "external_repo_not_supported")
		return repo, false
	}
	if d.GitHost == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return repo, false
	}
	return repo, true
}
func repoFailed(w http.ResponseWriter, err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, hosts.ErrRepoNotFound) {
		server.WriteError(w, 404, "not_found")
	} else {
		server.WriteError(w, 502, "invalid_git_response")
	}
	return true
}
func nonEmpty(values ...any) any {
	for _, v := range values {
		if s, ok := v.(string); ok && s != "" {
			return s
		}
	}
	return nil
}
func gitCommit(raw any) map[string]any {
	entry, ok := raw.(map[string]any)
	if !ok {
		return nil
	}
	commit, _ := entry["commit"].(map[string]any)
	tree, _ := commit["tree"].(map[string]any)
	committer, _ := commit["committer"].(map[string]any)
	author, _ := commit["author"].(map[string]any)
	user, _ := entry["author"].(map[string]any)
	return map[string]any{"sha": bodyString(entry, "sha"), "treeSha": nonEmpty(tree["sha"]), "message": bodyString(commit, "message"), "committedAt": nonEmpty(committer["date"], author["date"], entry["created"]), "authorName": nonEmpty(author["name"], user["full_name"], user["login"])}
}
func registerProjectReads(mux *http.ServeMux, d PlatformStateAPIDeps) {
	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/commits", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		limit := queryNumber(r, "limit", 30, 1, 100)
		if limit < 0 {
			server.WriteError(w, 400, "invalid_limit")
			return
		}
		if q.Has("sha") && !validGitRef(q.Get("sha")) {
			server.WriteError(w, 400, "invalid_sha")
			return
		}
		repo, ok := projectReadTarget(w, r, d)
		if !ok {
			return
		}
		raw, err := d.GitHost.ListCommits(r.Context(), repo, q.Get("sha"), limit)
		if repoFailed(w, err) {
			return
		}
		commits := make([]map[string]any, len(raw))
		for i, row := range raw {
			commits[i] = gitCommit(row)
			if commits[i] == nil {
				server.WriteError(w, 502, "invalid_git_response")
				return
			}
		}
		server.WriteJSON(w, 200, map[string]any{"commits": commits})
	})
	mux.HandleFunc("GET /workspaces/{slug}/projects/{pid}/archive", func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		ref, format := "main", "tar.gz"
		if q.Has("ref") {
			ref = q.Get("ref")
		}
		if q.Has("format") {
			format = q.Get("format")
		}
		if !validGitRef(ref) {
			server.WriteError(w, 400, "invalid_ref")
			return
		}
		ct := map[string]string{"zip": "application/zip", "tar.gz": "application/gzip", "bundle": "application/octet-stream"}[format]
		if ct == "" {
			server.WriteError(w, 400, "invalid_archive_format")
			return
		}
		repo, ok := projectReadTarget(w, r, d)
		if !ok {
			return
		}
		resp, err := d.GitHost.OpenArchive(r.Context(), repo, ref, format)
		if repoFailed(w, err) {
			return
		}
		defer resp.Body.Close()
		w.Header().Set("Content-Type", ct)
		w.Header().Set("Content-Disposition", "attachment; filename=\""+r.PathValue("pid")+"."+format+"\"")
		w.Header().Set("Cache-Control", "no-store")
		if resp.ContentLength > 0 {
			w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
		}
		w.WriteHeader(http.StatusOK)
		if _, err := io.Copy(w, resp.Body); err != nil {
			panic(http.ErrAbortHandler)
		}
	})
}
