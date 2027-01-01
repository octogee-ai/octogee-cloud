package operator

import (
	"cmp"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
	"gopkg.in/yaml.v3"
)

const (
	scratch     = "feat-alice"
	valuesFile  = "charts/octogee/values." + scratch + ".yaml"
	releaseSHA  = "0123456789abcdef0123456789abcdef01234567"
	postgresDSN = "postgres://user:fixture@192.0.2.7/agents"
)

// provisioning runs provision-namespace.sh with its child scripts and the cluster replaced by fakes.
type provisioning struct {
	root      string
	terraform string
	target    deploymentTarget
	selected  string
	exists    bool
	fail      string
	tools     tools
}

func newProvisioning(t *testing.T) *provisioning {
	t.Helper()
	files := map[string]string{
		".env.test": "ANTHROPIC_API_KEY=shared\nMM_ADMIN_PASS=private\nGIT_API_TOKEN=private\n",
		valuesFile:  "stale: true\n",
		"scripts/distribution/render-release-helm-values.sh": "#!/bin/sh\nexec release-values \"$@\"\n",
		"scripts/package-umbrella-chart.sh":                  "#!/bin/sh\necho chart.tgz\n",
	}
	for _, child := range []string{"setup-secrets", "setup-mattermost", "setup-gitea"} {
		files["scripts/"+child+".sh"] = "#!/bin/sh\nexec " + child + " \"$@\"\n"
	}
	targets, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	files["deployment-targets.json"] = string(targets)
	p := &provisioning{root: checkout(t, files), terraform: t.TempDir(), target: target(t, "test-west"), exists: true, selected: "another-cluster"}
	manager := newSecretManager(map[string]string{
		p.target.CloudSQL.ProjectID + "/" + p.target.CloudSQL.MattermostPasswordSecret:  "mattermost-database",
		p.target.CloudSQL.ProjectID + "/" + p.target.CloudSQL.GiteaPasswordSecret:       "gitea-database",
		p.target.FirebaseProjectID + "/agent-store-postgres-" + scratch + "-admin-dsn":  postgresDSN,
		p.target.FirebaseProjectID + "/agent-store-postgres-" + scratch + "-client-dsn": postgresDSN,
	})
	p.tools = tools{"go": targettest.Go(t), "kubectl": p.kubectl(t)}
	for name, answer := range map[string]func(call) reply{
		"gcloud": manager.gcloud(t), "helm": nil, "terraform": nil, "psql": nil, "cloud-sql-proxy": nil, "sleep": nil,
		"release-values": nil, "setup-secrets": nil, "setup-mattermost": nil, "setup-gitea": nil,
	} {
		p.tools[name] = func(c call) reply {
			if p.fail != "" && strings.HasPrefix(c.String(), p.fail) {
				return scripttest.Fail("injected failure")
			}
			if answer == nil {
				return reply{}
			}
			return answer(c)
		}
	}
	return p
}

func (p *provisioning) kubectl(t *testing.T) func(call) reply {
	return func(c call) reply {
		switch {
		case c.Has("config use-context"):
			p.selected = c.Args[2]
			return reply{}
		case c.Has("config current-context"):
			selected := p.selected
			p.selected = "another-cluster"
			return scripttest.Out(selected + "\n")
		case c.Flag("--context") != p.target.context():
			t.Errorf("reached cluster %q: %s", cmp.Or(c.Flag("--context"), p.selected), c)
		case !strings.Contains(c.String(), scratch) && c.Args[0] != "apply":
			t.Errorf("reached another namespace: %s", c)
		}
		switch {
		case c.Has("get namespace "+scratch) && !p.exists:
			return scripttest.Fail("NotFound")
		case c.Has("get namespace " + scratch + " -o json"):
			return scripttest.Out(`{"spec":{"finalizers":["kubernetes"]}}`)
		case c.Has("get pvc"):
			return scripttest.Out("persistentvolumeclaim/mattermost-data\n")
		case c.Has("replace"):
			if strings.Contains(c.Stdin, "kubernetes") {
				t.Errorf("kept the finalizer: %s", c.Stdin)
			}
			p.exists = false
		}
		return reply{}
	}
}

func (p *provisioning) run(t *testing.T, stdin string, args ...string) scripttest.Result {
	t.Helper()
	return scripttest.Script{Path: filepath.Join(p.root, "scripts/provision-namespace.sh"), Args: args, Stdin: stdin, Dir: p.root,
		Env: map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": filepath.Join(p.root, "deployment-targets.json"), "OCTOGEE_NAMESPACE_TERRAFORM": p.terraform}, Tools: p.tools}.Run(t)
}

func TestNamespaceIsRebuiltInOrderFromTheSelectedTarget(t *testing.T) {
	t.Parallel()
	p := newProvisioning(t)
	result := p.run(t, "", scratch, "--sha="+releaseSHA, "--deployment-target=test-west", "--yes").Succeeded(t)
	child := " --env=custom --namespace=" + scratch + " --yes --deployment-target=test-west"
	result.Ordered(t,
		"release-values "+releaseSHA, "secrets versions access latest", "delete namespace "+scratch, "DROP DATABASE IF EXISTS mattermost_feat_alice", "DROP DATABASE IF EXISTS gitea_feat_alice",
		"terraform init -reconfigure -backend-config=prefix=custom/"+scratch, "terraform apply -var=namespace="+scratch, "create namespace "+scratch,
		"setup-secrets"+child+" --phase=bootstrap", "helm upgrade --install octogee", "setup-mattermost"+child, "setup-gitea"+child, "setup-secrets"+child+" --phase=launch", "rollout restart")
	for _, c := range result.Matching("terraform ") {
		want, wantErr := os.Stat(p.terraform)
		got, gotErr := os.Stat(c.Dir)
		if wantErr != nil || gotErr != nil || !os.SameFile(want, got) {
			t.Errorf("ran Terraform in %s, want %s", c.Dir, p.terraform)
		}
	}
	for _, c := range result.Matching("psql") {
		if want := c.Flag("-U") + "-database"; c.Getenv("PGPASSWORD") != want {
			t.Errorf("connected with another password: %s", c)
		}
	}

	rendered := read(t, filepath.Join(p.root, valuesFile))
	if strings.Contains(rendered, "__") {
		t.Errorf("left placeholders:\n%s", rendered)
	}
	var values struct {
		Global struct {
			DeploymentTargetID string   `yaml:"deploymentTargetId"`
			PublicAppOrigins   []string `yaml:"publicAppOrigins"`
		}
		Edge struct{ Env map[string]string } `yaml:"gateway-edge"`
		API  struct{ Env map[string]string } `yaml:"octogee-api"`
	}
	if err := yaml.Unmarshal([]byte(rendered), &values); err != nil {
		t.Fatal(err)
	}
	site, app, data := p.target.SiteOrigin, p.target.AppOrigin, p.target.FirebaseProjectID
	origins := []string{site, app, "https://app-" + p.target.HostingProjectID + ".web.app", "https://" + data + ".firebaseapp.com", "https://app-" + data + ".firebaseapp.com"}
	if values.Global.DeploymentTargetID != "test-west" || !slices.Equal(values.Global.PublicAppOrigins, origins) {
		t.Errorf("rendered target %q with origins %v, want %v", values.Global.DeploymentTargetID, values.Global.PublicAppOrigins, origins)
	}
	if values.Edge.Env["APP_URL"] != app || values.Edge.Env["SITE_URL"] != site || values.API.Env["API_PUBLIC_URL"] != site {
		t.Errorf("services use %v and %v", values.Edge.Env, values.API.Env)
	}
	if !strings.Contains(rendered, "192.0.2.7/32") || strings.Contains(rendered, "fixture@") {
		t.Error("the values need the agent database address without its credentials")
	}

	file := filepath.Join(p.root, ".env."+scratch)
	if got := read(t, file); got != "ANTHROPIC_API_KEY=shared\n" {
		t.Errorf("seeded the namespace with %q", got)
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("provider keys are readable by others: %v %v", info, err)
	}
}

func TestDestroyingANamespaceBuildsNothing(t *testing.T) {
	t.Parallel()
	p := newProvisioning(t)
	result := p.run(t, "", "--destroy", scratch, "--deployment-target=test-west").Succeeded(t)
	result.Ordered(t, "delete namespace "+scratch, "DROP DATABASE IF EXISTS mattermost_feat_alice", "DROP DATABASE IF EXISTS gitea_feat_alice")
	for _, built := range []string{"terraform ", "helm upgrade", "setup-", "CREATE DATABASE", "release-values", "apply"} {
		result.Never(t, built)
	}
	if _, err := os.Stat(filepath.Join(p.root, valuesFile)); !os.IsNotExist(err) {
		t.Errorf("kept the rendered values: %v", err)
	}
}

func TestDestroyingANamespaceWithoutDatabasePasswordsKeepsTheDatabases(t *testing.T) {
	t.Parallel()
	p := newProvisioning(t)
	p.tools["gcloud"] = newSecretManager(nil).gcloud(t)
	result := p.run(t, "", "--destroy", scratch, "--deployment-target=test-west").Succeeded(t)
	result.Ordered(t, "secrets versions access latest", "delete namespace "+scratch)
	result.Never(t, "psql")
	if !strings.Contains(result.Output(), "skipping DB drop") {
		t.Errorf("did not report the databases it kept:\n%s", result.Output())
	}
}

func TestNamespaceIsNotRebuiltOnDatabasesThatWereNotDropped(t *testing.T) {
	t.Parallel()
	p, inUse := newProvisioning(t), true
	p.tools["psql"] = func(c call) reply {
		if inUse && c.Has("DROP DATABASE") && c.Flag("-U") == "mattermost" {
			return scripttest.Fail("being accessed by other users")
		}
		return reply{}
	}
	result := p.run(t, "", scratch, "--sha="+releaseSHA, "--deployment-target=test-west", "--yes").Refused(t, "being accessed by other users", "DB drop failed: mattermost_feat_alice")
	result.Ordered(t, "DROP DATABASE IF EXISTS mattermost_feat_alice", "DROP DATABASE IF EXISTS gitea_feat_alice")
	for _, built := range []string{"terraform ", "helm upgrade", "setup-", "CREATE DATABASE", "create namespace"} {
		result.Never(t, built)
	}
	if p.exists {
		t.Fatal("the namespace outlived the first run")
	}
	inUse = false
	again := p.run(t, "", scratch, "--sha="+releaseSHA, "--deployment-target=test-west", "--yes").Succeeded(t)
	again.Never(t, "delete namespace")
	again.Ordered(t, "DROP DATABASE IF EXISTS mattermost_feat_alice", "DROP DATABASE IF EXISTS gitea_feat_alice", "terraform apply", "create namespace "+scratch, "helm upgrade --install octogee", "rollout restart")
}

func TestNamespaceProvisioningRefusals(t *testing.T) {
	t.Parallel()
	const sha = " --sha=" + releaseSHA
	for name, tc := range map[string]struct {
		args, stdin, fail, reason string
		noTerraform, declined     bool
	}{
		"no release":                     {args: scratch + " --yes", reason: "requires --sha="},
		"short release":                  {args: scratch + " --yes --sha=0123456", reason: "requires --sha="},
		"invalid name":                   {args: "Feat_Alice --yes" + sha, reason: "Invalid namespace name"},
		"name too long":                  {args: strings.Repeat("a", 64) + " --yes" + sha, reason: "too long"},
		"cluster namespace":              {args: "kube-system --yes" + sha, reason: "Reserved K8s namespace"},
		"managed cluster namespace":      {args: "gke-system --destroy --yes", reason: "Reserved K8s namespace"},
		"unattended production":          {args: "octogee --destroy --yes", reason: "--yes is forbidden"},
		"unattended second region":       {args: "octogee-west --destroy --yes", reason: "--yes is forbidden"},
		"production without the phrase":  {args: "octogee --destroy", stdin: "yes\n", reason: "Cancelled"},
		"production target":              {args: scratch + " --yes --deployment-target=prod-central" + sha, reason: "does not belong to environment 'test'"},
		"unknown flag":                   {args: scratch + " --force" + sha, reason: "Unknown flag: --force"},
		"two names":                      {args: scratch + " feat-bob" + sha, reason: "Extra arg: feat-bob"},
		"unpublished release":            {args: scratch + " --yes" + sha, fail: "release-values", reason: "injected failure"},
		"no agent database credentials":  {args: scratch + " --yes" + sha, fail: "gcloud secrets versions access", reason: "Prepare non-empty agent-store-postgres-" + scratch},
		"unreadable Mattermost password": {args: scratch + " --destroy", fail: "gcloud secrets versions access latest --secret=MM_DB_PASSWORD", reason: "The Mattermost DB password is unreadable; nothing has been deleted"},
		"unreadable Gitea password":      {args: scratch + " --yes" + sha, fail: "gcloud secrets versions access latest --secret=gitea-db-password", reason: "The Gitea DB password is unreadable; nothing has been deleted"},
		"no Terraform root":              {args: scratch + " --yes" + sha, noTerraform: true, reason: "nothing has been deleted"},
		"declined":                       {args: scratch + sha, declined: true},
		"longest name":                   {args: strings.Repeat("a", 63) + " --yes" + sha, reason: "Prepare non-empty agent-store-postgres-" + strings.Repeat("a", 63)},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newProvisioning(t)
			p.fail = tc.fail
			if tc.noTerraform {
				p.terraform = filepath.Join(p.terraform, "absent")
			}
			args := strings.Fields(tc.args)
			if !strings.Contains(tc.args, "--deployment-target") {
				args = append(args, "--deployment-target=test-west")
			}
			result := p.run(t, tc.stdin, args...)
			if tc.declined {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reason)
			}
			for _, c := range result.Calls {
				if !slices.Contains([]string{"go", "gcloud", "release-values"}, c.Tool) && !c.Has("config") {
					t.Errorf("went ahead with %s", c)
				}
			}
			if got := read(t, filepath.Join(p.root, valuesFile)); got != "stale: true\n" {
				t.Errorf("changed the rendered values to %q", got)
			}
		})
	}
}
