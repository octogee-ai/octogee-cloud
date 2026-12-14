package internalroutes

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/projects"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

var (
	exportSHA    = regexp.MustCompile(`^[a-f0-9]{40}$`)
	errReconnect = errors.New("reconnect required")
	errExport    = errors.New("github export failed")
)

type githubExport struct {
	directTitle                    string
	d                              PlatformStateAPIDeps
	input                          hosts.GithubCheckpointExport
	slug, uid, branch, base, token string
	githubID                       int64
}

func (x *githubExport) current(ctx context.Context) (*platformstate.WorkspaceProject, error) {
	p, err := x.d.Store.GetWorkspaceProject(ctx, x.input.Workspace, x.slug)
	if err != nil {
		return nil, err
	}
	if p == nil || !activeProject(p) || p.OwnerUID != x.uid || p.CheckoutEnabled != nil && !*p.CheckoutEnabled {
		return nil, hosts.ErrDiverged
	}
	src := p.RepoSource
	copy := agentObject(src["workingCopy"])
	if src["provider"] != "github" || !strings.EqualFold(bodyString(src, "owner"), x.input.Owner) || !strings.EqualFold(bodyString(src, "repo"), x.input.Repo) || copy["id"] != x.input.CheckoutID || copy["ready"] != true || copy["baseCommit"] != x.input.BaseCommit || copy["baseBranch"] != x.base || agentNumber(copy["repositoryId"]) != x.githubID {
		return nil, hosts.ErrCheckpointChanged
	}
	return p, nil
}

func (x *githubExport) request(ctx context.Context, suffix string, body any) (any, error) {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	raw, status, err := x.d.Github.ProjectRequest(ctx, x.input.Owner, x.input.Repo, x.token, method, suffix, body)
	if status == 401 || status == 403 || status == 404 {
		return nil, errReconnect
	}
	if err != nil || status/100 != 2 {
		return nil, errExport
	}
	return raw, nil
}

type pullRequest struct {
	State string `json:"state"`
	URL   string `json:"url"`
}

func (x *githubExport) parsePull(raw any) (*pullRequest, error) {
	row := agentObject(raw)
	num := agentNumber(row["number"])
	state := bodyString(row, "state")
	if num <= 0 || num >= 1<<53 || state == "" {
		return nil, errExport
	}
	return &pullRequest{State: state, URL: "https://github.com/" + x.input.Owner + "/" + x.input.Repo + "/pull/" + strconv.FormatInt(num, 10)}, nil
}

func (x *githubExport) findPull(ctx context.Context) (*pullRequest, error) {
	q := url.Values{"state": {"all"}, "head": {x.input.Owner + ":" + x.branch}, "base": {x.base}}
	raw, err := x.request(ctx, "/pulls?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	rows, ok := raw.([]any)
	if !ok || len(rows) > 1 {
		return nil, hosts.ErrDiverged
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return x.parsePull(rows[0])
}

func (x *githubExport) confirmBase(ctx context.Context) error {
	if x.directTitle != "" {
		_, err := x.current(ctx)
		return err
	}
	raw, err := x.request(ctx, "/commits/"+url.PathEscape(x.base), nil)
	if err != nil {
		return err
	}
	if agentObject(raw)["sha"] != x.input.BaseCommit {
		return hosts.ErrDiverged
	}
	_, err = x.current(ctx)
	return err
}

func (x *githubExport) run(ctx context.Context) (*pullRequest, error) {
	if _, err := x.current(ctx); err != nil {
		return nil, err
	}
	token, _, err := x.d.ReadFreshToken(ctx, x.uid, "github")
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, errReconnect
	}
	x.token = token
	var pull *pullRequest
	err = x.d.Publisher.PublishCheckpoint(ctx, x.input, token, func() error {
		raw, err := x.request(ctx, "", nil)
		if err != nil {
			return err
		}
		repo := agentObject(raw)
		branch := bodyString(repo, "default_branch")
		if repo["id"] != float64(x.githubID) || branch == "" || x.branch == branch || x.branch == x.base {
			return hosts.ErrDiverged
		}
		pull, err = x.findPull(ctx)
		if err != nil {
			return err
		}
		if pull != nil && pull.State != "open" {
			return hosts.ErrDiverged
		}
		return x.confirmBase(ctx)
	})
	if err != nil {
		return nil, err
	}
	if pull == nil {
		if err = x.confirmBase(ctx); err != nil {
			return nil, err
		}
		title := x.directTitle
		if title == "" {
			title = "Update " + x.slug
		}
		raw, err := x.request(ctx, "/pulls", map[string]any{"title": title, "head": x.branch, "base": x.base, "draft": true})
		if err == nil {
			pull, err = x.parsePull(raw)
		}
		if err != nil {
			existing, retry := x.findPull(ctx)
			if retry != nil || existing == nil {
				return nil, err
			}
			pull = existing
		}
	}
	p, err := x.current(ctx)
	if err != nil {
		return nil, err
	}
	source := maps.Clone(p.RepoSource)
	copy := maps.Clone(agentObject(source["workingCopy"]))
	copy["pullRequestUrl"] = pull.URL
	source["workingCopy"] = copy
	if err = x.d.Store.PatchWorkspaceProject(ctx, x.input.Workspace, x.slug, map[string]any{"repoSource": source}, p.Revision); err != nil {
		return nil, err
	}
	return pull, nil
}

func publishGithubExport(w http.ResponseWriter, r *http.Request, d PlatformStateAPIDeps) {
	b, err := server.ReadJSONMap(r)
	slug, ws := r.PathValue("pid"), r.PathValue("slug")
	actor := bodyString(b, "actorUid")
	in := hosts.GithubCheckpointExport{Workspace: ws, PrivateID: agentNumber(b["repoId"]), CheckoutID: bodyString(b, "checkoutId"), Commit: bodyString(b, "commit"), BaseCommit: bodyString(b, "baseCommit")}
	if err != nil || !platformstate.ValidUsername(ws) || !productProjectSlug.MatchString(slug) || !isSafeUID(actor) || !exportSHA.MatchString(in.Commit) || in.Commit == strings.Repeat("0", 40) || !exportSHA.MatchString(in.BaseCommit) || !checkpointID.MatchString(in.CheckoutID) || in.PrivateID < 1 || in.PrivateID >= 1<<53 {
		server.WriteError(w, 400, "invalid_export_request")
		return
	}
	d.publishProject(w, r, slug, actor, in, false)
}

func (d PlatformStateAPIDeps) ProjectPullRequest(w http.ResponseWriter, r *http.Request, actor string) {
	ws, slug := r.PathValue("wid"), r.PathValue("pid")
	if !platformstate.ValidUsername(ws) || !productProjectSlug.MatchString(slug) || !isSafeUID(actor) {
		server.WriteError(w, 400, "invalid_project")
		return
	}
	d.publishProject(w, r, slug, actor, hosts.GithubCheckpointExport{Workspace: ws}, true)
}

func (d PlatformStateAPIDeps) publishProject(w http.ResponseWriter, r *http.Request, slug, actor string, in hosts.GithubCheckpointExport, direct bool) {
	ws := in.Workspace
	p, err := d.Store.GetWorkspaceProject(r.Context(), ws, slug)
	if err != nil {
		server.WriteError(w, 503, "store_unavailable")
		return
	}
	if p == nil || p.OwnerUID != actor || !activeProject(p) {
		server.WriteError(w, 403, "project_owner_required")
		return
	}
	copy := agentObject(p.RepoSource["workingCopy"])
	in.Owner, in.Repo = bodyString(p.RepoSource, "owner"), bodyString(p.RepoSource, "repo")
	src := &projects.GithubRepoSource{Provider: bodyString(p.RepoSource, "provider"), Owner: in.Owner, Repo: in.Repo}
	base := bodyString(copy, "baseBranch")
	id := agentNumber(copy["repositoryId"])
	if !projects.IsValidGithubRepoSource(src) || copy["ready"] != true || !validGitRef(base) || id <= 0 || id >= 1<<53 {
		server.WriteError(w, 409, "waiting_for_upstream")
		return
	}
	title := ""
	if direct {
		in.CheckoutID, in.BaseCommit = bodyString(copy, "id"), bodyString(copy, "baseCommit")
		if !checkpointID.MatchString(in.CheckoutID) || !exportSHA.MatchString(in.BaseCommit) || p.CheckoutEnabled != nil && !*p.CheckoutEnabled {
			server.WriteError(w, 409, "checkpoint_changed")
			return
		}
		if d.GitHost == nil {
			server.WriteError(w, 503, "project_repo_unavailable")
			return
		}
		ref := hosts.GitRepoRef{Owner: hosts.WorkspaceGiteaOrg(ws), Repo: "github_checkpoint_" + in.CheckoutID}
		in.PrivateID, err = d.GitHost.RepositoryID(r.Context(), ref)
		if err != nil || in.PrivateID < 1 {
			server.WriteError(w, 409, "checkpoint_changed")
			return
		}
		head, status, err := d.GitHost.ProjectRequest(r.Context(), ref, "", "GET", "/branches/octogee-"+in.CheckoutID, nil)
		in.Commit = bodyString(agentObject(agentObject(head)["commit"]), "id")
		if err != nil || status != 200 || !exportSHA.MatchString(in.Commit) {
			server.WriteError(w, 409, "checkpoint_changed")
			return
		}
		name := slug
		if p.Name != nil && *p.Name != "" {
			name = *p.Name
		}
		chars := []rune("Update " + name)
		title = string(chars[:min(256, len(chars))])
	}
	if copy["id"] != in.CheckoutID || copy["baseCommit"] != in.BaseCommit {
		server.WriteError(w, 409, "checkpoint_changed")
		return
	}
	if d.Publisher == nil && d.GitHost != nil {
		d.Publisher = d.GitHost
	}
	if d.Publisher == nil || d.ReadFreshToken == nil {
		server.WriteError(w, 503, "project_repo_unavailable")
		return
	}
	if d.Github == nil {
		d.Github = projects.NewGithubClient(nil)
	}
	x := githubExport{directTitle: title, d: d, input: in, uid: actor, slug: slug, base: base, branch: "octogee-" + in.CheckoutID, githubID: id}
	result, err := x.run(r.Context())
	switch {
	case errors.Is(err, errReconnect):
		server.WriteError(w, 422, "needs_reconnect")
	case errors.Is(err, hosts.ErrCheckpointChanged):
		server.WriteError(w, 409, "checkpoint_changed")
	case errors.Is(err, hosts.ErrDiverged):
		server.WriteError(w, 409, "diverged")
	case err != nil:
		server.WriteError(w, 502, "github_export_failed")
	default:
		server.WriteJSON(w, 200, result)
	}
}
