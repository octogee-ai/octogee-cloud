package internalroutes

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const syncConflictNames = 50

var errStore = errors.New("store unavailable")

type githubSync struct {
	d          PlatformStateAPIDeps
	in         hosts.GithubCheckpointSync
	slug, uid  string
	repository int64
}

// current returns the project only while it still names the working copy
// this request started from.
func (x *githubSync) current(ctx context.Context) (*platformstate.WorkspaceProject, error) {
	p, err := x.d.Store.GetWorkspaceProject(ctx, x.in.Workspace, x.slug)
	if err != nil {
		return nil, errStore
	}
	src := map[string]any{}
	if p != nil {
		src = p.RepoSource
	}
	copy := agentObject(src["workingCopy"])
	if !p.Active() || p.OwnerUID != x.uid || p.CheckoutEnabled != nil && !*p.CheckoutEnabled || src["provider"] != "github" || !strings.EqualFold(bodyString(src, "owner"), x.in.Owner) || !strings.EqualFold(bodyString(src, "repo"), x.in.Repo) || copy["id"] != x.in.CheckoutID || copy["ready"] != true || copy["baseCommit"] != x.in.BaseCommit || copy["baseBranch"] != x.in.Branch || agentNumber(copy["repositoryId"]) != x.repository {
		return nil, hosts.ErrCheckpointChanged
	}
	return p, nil
}

func (x *githubSync) github(ctx context.Context, token, suffix string) (map[string]any, error) {
	raw, status, err := x.d.Github.ProjectRequest(ctx, x.in.Owner, x.in.Repo, token, "GET", suffix, nil)
	if status == 404 && suffix != "" {
		// The repository itself was just read, so access is not the problem.
		return nil, hosts.ErrCheckpointChanged
	}
	if status == 401 || status == 403 || status == 404 {
		return nil, errReconnect
	}
	row := agentObject(raw)
	if err != nil || status != 200 || row == nil {
		return nil, errExport
	}
	return row, nil
}

// branchCommit reads the tracked branch by its full name, because a short name
// also matches a tag when the branch is gone.
func (x *githubSync) branchCommit(ctx context.Context, token string) (string, error) {
	segments := strings.Split(x.in.Branch, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	row, err := x.github(ctx, token, "/git/ref/heads/"+strings.Join(segments, "/"))
	if err != nil {
		return "", err
	}
	target := agentObject(row["object"])
	sha := bodyString(target, "sha")
	if row["ref"] != "refs/heads/"+x.in.Branch || target["type"] != "commit" || !exportSHA.MatchString(sha) {
		return "", errExport
	}
	return sha, nil
}

func (x *githubSync) run(ctx context.Context, answer map[string]any) (map[string]any, error) {
	token, _, err := x.d.ReadFreshToken(ctx, x.uid, "github")
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errReconnect
	}
	repo, err := x.github(ctx, token, "")
	if err != nil {
		return nil, err
	}
	if agentNumber(repo["id"]) != x.repository {
		return nil, hosts.ErrCheckpointChanged
	}
	if x.in.Upstream, err = x.branchCommit(ctx, token); err != nil {
		return nil, err
	}
	if x.in.Upstream == x.in.BaseCommit {
		return map[string]any{"state": "current", "upstream": x.in.Upstream}, nil
	}
	if bodyString(answer, "upstream") == x.in.Upstream {
		x.in.Prefer, x.in.Head = bodyString(answer, "prefer"), bodyString(answer, "head")
	}
	result, err := x.d.Syncer.SyncCheckpoint(ctx, x.in, token, func() error {
		_, err := x.current(ctx)
		return err
	})
	unrelated, unresolvable := errors.Is(err, hosts.ErrUnrelated), errors.Is(err, hosts.ErrUnresolvable)
	if err != nil && !unrelated && !unresolvable {
		return nil, err
	}
	// The project can change hands while Git runs. Its file names are only for
	// the owner.
	p, gone := x.current(ctx)
	if gone != nil {
		return nil, gone
	}
	switch {
	case unrelated:
		return map[string]any{"state": "unrelated", "upstream": x.in.Upstream}, nil
	case unresolvable || len(result.Conflicts) > 0:
		return map[string]any{"state": "conflict", "upstream": x.in.Upstream, "head": result.Head, "files": hosts.ConflictNames(result.Conflicts, syncConflictNames), "fileCount": len(result.Conflicts), "resolvable": !unresolvable}, nil
	}
	source := maps.Clone(p.RepoSource)
	copy := maps.Clone(agentObject(source["workingCopy"]))
	copy["baseCommit"] = x.in.Upstream
	source["workingCopy"] = copy
	if err = x.d.Store.PatchWorkspaceProject(ctx, x.in.Workspace, x.slug, map[string]any{"repoSource": source}, p.Revision); err != nil {
		var moved *platformstate.FenceMismatchError
		if errors.As(err, &moved) {
			return nil, hosts.ErrCheckpointChanged
		}
		return nil, err
	}
	return map[string]any{"state": "updated", "upstream": x.in.Upstream, "head": result.Head, "merged": result.Merged}, nil
}

func syncGithubProject(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	b, err := server.ReadJSONMap(r)
	ws, slug := r.PathValue("slug"), r.PathValue("pid")
	x := githubSync{d: d, slug: slug, uid: bodyString(b, "actorUid"), in: hosts.GithubCheckpointSync{Workspace: ws, CheckoutID: bodyString(b, "checkoutId"), BaseCommit: bodyString(b, "baseCommit")}}
	answer := agentObject(b["resolve"])
	prefer := bodyString(answer, "prefer")
	if err != nil || !platformstate.ValidUsername(ws) || !productProjectSlug.MatchString(slug) || !isSafeUID(x.uid) || !checkpointID.MatchString(x.in.CheckoutID) || !exportSHA.MatchString(x.in.BaseCommit) ||
		b["resolve"] != nil && (prefer != hosts.PreferProject && prefer != hosts.PreferGithub || !exportSHA.MatchString(bodyString(answer, "head")) || !exportSHA.MatchString(bodyString(answer, "upstream"))) {
		server.WriteError(w, 400, "invalid_sync_request")
		return
	}
	p, err := d.Store.GetWorkspaceProject(r.Context(), ws, slug)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if p == nil || p.OwnerUID != x.uid || !p.Active() {
		server.WriteError(w, 403, "project_owner_required")
		return
	}
	copy := agentObject(p.RepoSource["workingCopy"])
	x.in.Owner, x.in.Repo, x.in.Branch = bodyString(p.RepoSource, "owner"), bodyString(p.RepoSource, "repo"), bodyString(copy, "baseBranch")
	x.repository = agentNumber(copy["repositoryId"])
	src := &projects.GithubRepoSource{Provider: bodyString(p.RepoSource, "provider"), Owner: x.in.Owner, Repo: x.in.Repo}
	if !projects.IsValidGithubRepoSource(src) || copy["ready"] != true || !validGitRef(x.in.Branch) || x.repository <= 0 || x.repository >= 1<<53 {
		server.WriteError(w, 409, "waiting_for_upstream")
		return
	}
	if d.Syncer == nil && d.GitHost != nil {
		x.d.Syncer = d.GitHost
	}
	if x.d.Syncer == nil || d.ReadFreshToken == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return
	}
	if d.Github == nil {
		x.d.Github = projects.NewGithubClient(nil)
	}
	if _, err = x.current(r.Context()); err != nil {
		writeSyncError(w, err)
		return
	}
	result, err := x.run(r.Context(), answer)
	if err != nil {
		writeSyncError(w, err)
		return
	}
	server.WriteJSON(w, 200, result)
}

func writeSyncError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errReconnect):
		server.WriteError(w, 422, "needs_reconnect")
	case errors.Is(err, hosts.ErrCheckpointChanged):
		server.WriteError(w, 409, "checkpoint_changed")
	case errors.Is(err, errStore):
		server.WriteError(w, 503, "store_unavailable")
	default:
		server.WriteError(w, 502, "github_sync_failed")
	}
}
