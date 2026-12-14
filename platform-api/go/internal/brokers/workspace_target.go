package brokers

import (
	"context"
	"math"
	"net/http"
	"regexp"
	"unicode/utf16"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type workspaceTargetStore interface {
	GetWorkspaceProject(context.Context, string, string) (*platformstate.WorkspaceProject, error)
	ListProjectMembers(context.Context, string, string, string) ([]platformstate.WorkspaceProjectMember, error)
}

type workspaceFileResolver func(ctx context.Context, slug, projectSlug, callerUID, callerWS, access string) (repository map[string]any, status int, message, reason string)

var (
	checkpointID     = regexp.MustCompile("^[a-f0-9]{32}$")
	checkpointCommit = regexp.MustCompile("^[a-f0-9]{40}$")
)

func validRepositoryID(id any) bool {
	switch n := id.(type) {
	case float64:
		return n > 0 && n < 1<<53 && n == math.Trunc(n)
	case int64:
		return n > 0 && n < 1<<53
	case int:
		return n > 0 && int64(n) < 1<<53
	}
	return false
}

// Match shared/types/project.ts. A partial working copy still refers to GitHub,
// never to the private checkpoint or to an old Gitea repository ID.
func checkoutRepository(p *platformstate.WorkspaceProject) map[string]any {
	if p == nil {
		return map[string]any{"kind": "workspace"}
	}
	src := p.RepoSource
	if src["provider"] == "github" && stringValue(src["owner"]) != "" && stringValue(src["repo"]) != "" {
		wc, _ := src["workingCopy"].(map[string]any)
		branch := stringValue(wc["baseBranch"])
		if wc["ready"] == true && checkpointID.MatchString(stringValue(wc["id"])) &&
			validRepositoryID(wc["repositoryId"]) && branch != "" &&
			len(utf16.Encode([]rune(branch))) <= 255 && checkpointCommit.MatchString(stringValue(wc["baseCommit"])) {
			return map[string]any{"kind": "project-checkpoint"}
		}
		return map[string]any{"kind": "github-checkout"}
	}
	if p.GiteaRepoID == nil {
		return map[string]any{"kind": "unrecorded-project"}
	}
	if !validRepositoryID(*p.GiteaRepoID) {
		return nil
	}
	return map[string]any{"kind": "repository", "id": *p.GiteaRepoID}
}

// NewWorkspaceFileResolver authorizes the gateway Git lane. Unlike the files
// API, this lane never impersonates the owner for workspace members.
func NewWorkspaceFileResolver(store workspaceTargetStore) workspaceFileResolver {
	return func(ctx context.Context, slug, projectSlug, uid, callerWS, access string) (map[string]any, int, string, string) {
		if projectSlug == "" {
			if callerWS != slug {
				return nil, http.StatusForbidden, "Forbidden", ""
			}
			return checkoutRepository(nil), http.StatusOK, "", ""
		}
		p, err := store.GetWorkspaceProject(ctx, slug, projectSlug)
		if err != nil {
			return nil, http.StatusServiceUnavailable, "store_unavailable", ""
		}
		if p == nil {
			return nil, http.StatusNotFound, "Project not found", ""
		}
		if p.OwnerUID != uid {
			members, err := store.ListProjectMembers(ctx, slug, projectSlug, uid)
			if err != nil {
				return nil, http.StatusServiceUnavailable, "store_unavailable", ""
			}
			if len(members) == 0 {
				return nil, http.StatusForbidden, "Forbidden", ""
			}
		}
		if access == "write" && !p.Active() {
			return nil, http.StatusConflict, "Project is archived", "project_archived"
		}
		repo := checkoutRepository(p)
		if repo == nil {
			return nil, http.StatusServiceUnavailable, "invalid_repository_id", ""
		}
		if repo["kind"] == "project-checkpoint" && p.OwnerUID != uid {
			return nil, http.StatusForbidden, "Private project checkpoint is only available to its owner", ""
		}
		return repo, http.StatusOK, "", ""
	}
}
