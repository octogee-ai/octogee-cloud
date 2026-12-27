// Command reconcile-gitea-org resumes transfers of legacy workspace repositories.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/hosts"
	"github.com/octogee-ai/octogee-cloud/core/go/internal/operator"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type options struct {
	env, slug string
	apply     bool
}

var slugRE = regexp.MustCompile("^[a-z0-9-]+$")

func parse(args []string) (options, error) {
	var o options
	f := flag.NewFlagSet("reconcile-gitea-org", flag.ContinueOnError)
	f.StringVar(&o.env, "env", "", "test or prod")
	f.StringVar(&o.slug, "slug", "", "workspace slug")
	f.BoolVar(&o.apply, "apply", false, "execute the plan")
	if err := f.Parse(args); err != nil {
		return o, err
	}
	if f.NArg() != 0 || o.env != "test" && o.env != "prod" || !slugRE.MatchString(o.slug) {
		return o, errors.New("expected --env=test|prod --slug=<workspace> [--apply]")
	}
	return o, nil
}

func repointURL(raw, old, slug string) (string, error) {
	suffix := ""
	if strings.HasSuffix(raw, ".git") {
		suffix = ".git"
	}
	for _, sep := range []string{"/", ":"} {
		dest := sep + slug + "/" + hosts.WorkspaceRepo + suffix
		if strings.HasSuffix(raw, dest) {
			return raw, nil
		}
		if stem, ok := strings.CutSuffix(raw, sep+"octogee/"+old+suffix); ok {
			return stem + dest, nil
		}
	}
	return "", errors.New("workspace URL does not identify the expected repository")
}

type client struct{ base, token string }
type action struct {
	method, path string
	body         map[string]any
}

func (c client) call(ctx context.Context, a action) (bool, error) {
	var body io.Reader
	if a.body != nil {
		data, err := json.Marshal(a.body)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, a.method, c.base+a.path, body)
	if err != nil {
		return false, err
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json")
	h := http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := h.Do(req)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 404 && a.method == "GET" {
		return false, nil
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return false, fmt.Errorf("Gitea %s %s returned HTTP %d", a.method, a.path, resp.StatusCode)
	}
	return true, nil
}
func (c client) exists(ctx context.Context, p string) (bool, error) {
	return c.call(ctx, action{"GET", p, nil})
}

type plan struct {
	changes   []action
	workspace *platformstate.WorkspaceRecord
	owner     *platformstate.PlatformUserRecord
	projects  []platformstate.WorkspaceProject
	nextURL   string
	stale     bool
}

func value(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
func (c client) inspect(ctx context.Context, db *platformstate.Store, slug string) (plan, error) {
	var p plan
	ws, err := db.Workspaces.Get(ctx, slug)
	if err != nil {
		return p, err
	}
	if ws == nil || ws.OwnerUID == "" {
		return p, errors.New("missing workspace or owner")
	}
	p.workspace = ws
	p.owner, err = db.Users.Get(ctx, ws.OwnerUID)
	if err != nil {
		return p, err
	}
	if p.owner == nil {
		return p, errors.New("workspace owner missing")
	}
	p.projects, err = db.Workspaces.ListProjects(ctx, slug)
	if err != nil {
		return p, err
	}
	old := value(ws.GiteaRepoName)
	if old == "" || old == hosts.WorkspaceRepo {
		old = slug + "-workspace"
	}
	p.nextURL, err = repointURL(p.owner.Provisioning.GitRepoURL, old, slug)
	if err != nil {
		return p, err
	}
	p.stale = p.nextURL != p.owner.Provisioning.GitRepoURL || value(ws.GiteaOrgName) != slug || value(ws.GiteaRepoName) != hosts.WorkspaceRepo
	org, err := c.exists(ctx, "/orgs/"+slug)
	if err != nil {
		return p, err
	}
	if !org {
		p.changes = append(p.changes, action{"POST", "/orgs", map[string]any{"username": slug, "visibility": "private"}})
	}
	config, err := c.exists(ctx, "/repos/"+slug+"/"+hosts.SystemConfigRepo)
	if err != nil {
		return p, err
	}
	if !config {
		p.changes = append(p.changes, action{"POST", "/orgs/" + slug + "/repos", map[string]any{"name": hosts.SystemConfigRepo, "private": true, "auto_init": false, "description": "Octogee gateway system config for " + slug}})
	}
	if err = c.locate(ctx, &p, slug, old, hosts.WorkspaceRepo); err != nil {
		return p, err
	}
	for _, proj := range p.projects {
		if proj.OwnerUID != ws.OwnerUID || proj.ProjectSlug == hosts.WorkspaceRepo || proj.ProjectSlug == hosts.SystemConfigRepo {
			return p, errors.New("ambiguous project ownership or reserved repository name")
		}
		from := value(proj.GiteaRepoName)
		if from != proj.ProjectSlug {
			p.stale = true
		}
		if from == "" {
			from = slug + "-" + proj.ProjectSlug
		}
		if err = c.locate(ctx, &p, slug, from, proj.ProjectSlug); err != nil {
			return p, err
		}
	}
	return p, nil
}

// A previous run may have stopped after a transfer but before its rename.
func (c client) locate(ctx context.Context, p *plan, slug, from, to string) error {
	if from == "" || to == "" || from == "." || from == ".." || to == "." || to == ".." || strings.ContainsAny(from+to, "/\\") {
		return errors.New("invalid repository name")
	}
	dest := "/repos/" + slug + "/"
	done, err := c.exists(ctx, dest+url.PathEscape(to))
	if err != nil {
		return err
	}
	if from == to {
		if !done {
			return fmt.Errorf("missing migrated repository %s/%s", slug, to)
		}
		return nil
	}
	if from != slug+"-"+to {
		return fmt.Errorf("unverified legacy repository %q for %s", from, slug)
	}
	old := url.PathEscape(from)
	moved, err := c.exists(ctx, dest+old)
	if err != nil {
		return err
	}
	source := "/repos/octogee/" + old
	exists, err := c.exists(ctx, source)
	if err != nil {
		return err
	}
	if done {
		if moved || exists {
			return fmt.Errorf("occupied destination for %s", from)
		}
		return nil
	}
	if moved && exists {
		return fmt.Errorf("ambiguous transfer state for %s", from)
	}
	if !moved {
		if !exists {
			return fmt.Errorf("cannot locate %s for %s", from, slug)
		}
		p.changes = append(p.changes, action{"POST", source + "/transfer", map[string]any{"new_owner": slug}})
	}
	p.changes = append(p.changes, action{"PATCH", dest + old, map[string]any{"name": to}})
	return nil
}

func (p plan) publish(ctx context.Context, tx *platformstate.Store) error {
	ws := p.workspace
	if err := tx.Workspaces.Patch(ctx, ws.Slug, map[string]any{"giteaOrgName": ws.Slug, "giteaRepoName": hosts.WorkspaceRepo}, ws.Revision); err != nil {
		return err
	}
	if p.nextURL != p.owner.Provisioning.GitRepoURL {
		patch := map[string]any{"provisioning": map[string]any{"gitRepoUrl": p.nextURL}}
		if err := tx.Users.Patch(ctx, ws.OwnerUID, patch, &platformstate.UserFence{Revision: p.owner.Revision}); err != nil {
			return err
		}
	}
	for _, proj := range p.projects {
		if value(proj.GiteaRepoName) == proj.ProjectSlug {
			continue
		}
		if err := tx.Workspaces.PatchProject(ctx, ws.Slug, proj.ProjectSlug, map[string]any{"giteaRepoName": proj.ProjectSlug}, proj.Revision); err != nil {
			return err
		}
	}
	return nil
}

func reconcile(ctx context.Context, db *platformstate.Store, c client, slug string, apply bool, out io.Writer) error {
	if !apply {
		return execute(ctx, db, c, slug, false, out)
	}
	// Never replay external writes on a transaction retry. A subsequent explicit
	// run inspects both source and destination before resuming the transfer.
	err := db.Transaction(ctx, platformstate.TransactionOptions{Label: "operator.repointGitea", MaxAttempts: 1, IdleInTxSessionTimeout: "120s"}, func(tx *platformstate.Store) error {
		if err := tx.Workspaces.LockRepositorySelection(ctx, slug); err != nil {
			return err
		}
		return execute(ctx, tx, c, slug, true, out)
	})
	if err != nil {
		return err
	}
	next, err := c.inspect(ctx, db, slug)
	if err != nil {
		return err
	}
	if next.stale || len(next.changes) > 0 {
		return errors.New("reconciliation incomplete")
	}
	fmt.Fprintln(out, "Reconciled", slug)
	return nil
}

func execute(ctx context.Context, db *platformstate.Store, c client, slug string, apply bool, out io.Writer) error {
	p, err := c.inspect(ctx, db, slug)
	if err != nil {
		return err
	}
	for _, a := range p.changes {
		fmt.Fprintln(out, a.method, a.path, a.body)
	}
	if p.stale {
		fmt.Fprintln(out, "Update platform records for", slug)
	}
	if !apply {
		fmt.Fprintln(out, "Dry run. Pass --apply to execute.")
		return nil
	}
	if len(p.changes) == 0 && !p.stale {
		fmt.Fprintln(out, "Already reconciled", slug)
		return nil
	}
	for _, a := range p.changes {
		if _, err = c.call(ctx, a); err != nil {
			return err
		}
	}
	if len(p.changes) > 0 {
		verified, err := c.inspect(ctx, db, slug)
		if err != nil {
			return err
		}
		if len(verified.changes) > 0 {
			return errors.New("Gitea has not converged, leaving platform records unchanged")
		}
	}
	if p.stale {
		if err = p.publish(ctx, db); err != nil {
			return err
		}
	}
	return nil
}

func run(ctx context.Context) error {
	o, err := parse(os.Args[1:])
	if err != nil {
		return err
	}
	c := client{strings.TrimRight(os.Getenv("GITEA_API_URL"), "/"), os.Getenv("GITEA_ADMIN_TOKEN")}
	if c.base == "" || c.token == "" {
		return errors.New("run via reconcile-gitea-org.sh with an explicit target")
	}
	d, err := operator.SelectDeployment(o.env)
	if err != nil {
		return err
	}
	db, err := d.Open(ctx)
	if err != nil {
		return err
	}
	defer db.Close()
	return reconcile(ctx, db, c, o.slug, o.apply, os.Stdout)
}

func main() {
	if err := run(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
