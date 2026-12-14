package projects

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"maps"
	"net/url"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type githubProjectError struct {
	status  int
	message string
}

func (e *githubProjectError) Error() string { return e.message }

var errCheckoutChanged = &githubProjectError{409, "The project checkout changed. Reload its settings and retry."}
var errCheckoutAccess = &githubProjectError{422, "GitHub access is unavailable. Your private checkpoint is retained."}
var workingID = regexp.MustCompile("^[0-9a-f]{32}$")
var workingCommit = regexp.MustCompile("^[0-9a-f]{40}$")

func checkoutSource(raw map[string]any) GithubRepoSource {
	provider, _ := raw["provider"].(string)
	owner, _ := raw["owner"].(string)
	repo, _ := raw["repo"].(string)
	return GithubRepoSource{Provider: provider, Owner: owner, Repo: repo}
}
func workingRepositoryID(raw any) int64 {
	switch n := raw.(type) {
	case float64:
		if n > 0 && n < 1<<53 && n == float64(int64(n)) {
			return int64(n)
		}
	case int64:
		if n > 0 && n < 1<<53 {
			return n
		}
	case int:
		return workingRepositoryID(int64(n))
	}
	return 0
}

func enableGithubProjectCheckout(ctx context.Context, deps ProjectsDeps, wid, pid, uid string, source map[string]any) error {
	src := checkoutSource(source)
	if !IsValidGithubRepoSource(&src) || !platformstate.ValidUsername(wid) || uid == "" {
		return errCheckoutChanged
	}
	load := func() (*platformstate.WorkspaceProject, error) {
		p, err := deps.Store.GetWorkspaceProject(ctx, wid, pid)
		if err != nil {
			return nil, err
		}
		if p == nil || p.OwnerUID != uid || p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived" || p.Archived != nil && *p.Archived || p.PendingDeletion != nil && *p.PendingDeletion {
			return nil, errCheckoutChanged
		}
		live := checkoutSource(p.RepoSource)
		if live.Provider != "github" || !strings.EqualFold(src.Owner, live.Owner) || !strings.EqualFold(src.Repo, live.Repo) {
			return nil, errCheckoutChanged
		}
		return p, nil
	}
	p, err := load()
	if err != nil {
		return err
	}
	copy, _ := p.RepoSource["workingCopy"].(map[string]any)
	if copy != nil && copy["ready"] == true && p.CheckoutEnabled != nil && *p.CheckoutEnabled {
		return nil
	}
	token, err := deps.Store.ReadConnectorAccessToken(ctx, uid, "github")
	if err != nil {
		return err
	}
	if token == "" {
		return errCheckoutAccess
	}
	client := deps.Github
	if client == nil {
		client = NewGithubClient(nil)
	}
	request := func(suffix string) (map[string]any, error) {
		raw, code, err := client.ProjectRequest(ctx, src.Owner, src.Repo, token, "GET", suffix, nil)
		if code == 401 || code == 403 || code == 404 {
			return nil, errCheckoutAccess
		}
		obj, ok := raw.(map[string]any)
		if err != nil || code != 200 || !ok {
			return nil, errors.New("GitHub repository lookup failed")
		}
		return obj, nil
	}
	repo, err := request("")
	if err != nil {
		return err
	}
	repoID := workingRepositoryID(repo["id"])
	branch, _ := repo["default_branch"].(string)
	if repoID == 0 || branch == "" || len(branch) > 255 || strings.Contains(branch, "..") {
		return errCheckoutChanged
	}
	if copy == nil {
		commit, err := request("/commits/" + url.PathEscape(branch))
		if err != nil {
			return err
		}
		var id [16]byte
		if _, err = rand.Read(id[:]); err != nil {
			return err
		}
		copy = map[string]any{"id": hex.EncodeToString(id[:]), "repositoryId": repoID, "baseBranch": branch, "baseCommit": commit["sha"], "ready": false}
	}
	id, _ := copy["id"].(string)
	base, _ := copy["baseCommit"].(string)
	if !workingID.MatchString(id) || !workingCommit.MatchString(base) || workingRepositoryID(copy["repositoryId"]) != repoID {
		return errCheckoutChanged
	}
	reserved := maps.Clone(p.RepoSource)
	reserved["workingCopy"] = copy
	if err = deps.Store.PatchWorkspaceProject(ctx, wid, pid, map[string]any{"repoSource": reserved, "checkoutEnabled": true}, p.Revision); err != nil {
		return err
	}
	if copy["ready"] == true {
		return nil
	}
	current := func() error {
		latest, err := load()
		if err != nil {
			return err
		}
		now, _ := latest.RepoSource["workingCopy"].(map[string]any)
		if latest.CheckoutEnabled == nil || !*latest.CheckoutEnabled || now["id"] != id || now["baseCommit"] != base || now["baseBranch"] != copy["baseBranch"] || workingRepositoryID(now["repositoryId"]) != repoID {
			return errCheckoutChanged
		}
		p = latest
		return nil
	}
	if deps.SeedCheckout == nil {
		return errors.New("project checkout unavailable")
	}
	in := hosts.GithubCheckpointExport{Owner: src.Owner, Repo: src.Repo, Workspace: wid, CheckoutID: id, BaseCommit: base}
	if err = deps.SeedCheckout(ctx, in, token, current); err != nil {
		return err
	}
	if err = current(); err != nil {
		return err
	}
	updated := maps.Clone(p.RepoSource)
	ready := maps.Clone(updated["workingCopy"].(map[string]any))
	ready["ready"] = true
	updated["workingCopy"] = ready
	return deps.Store.PatchWorkspaceProject(ctx, wid, pid, map[string]any{"repoSource": updated}, p.Revision)
}
