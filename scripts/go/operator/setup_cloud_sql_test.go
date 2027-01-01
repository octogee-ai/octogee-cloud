package operator

import (
	"cmp"
	"encoding/json"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/targettest"
)

// sqlInstance is a Terraform-owned database instance and the Secret Manager entries that hold its passwords.
type sqlInstance struct {
	*secretManager
	id        string
	target    deploymentTarget
	settings  map[string]any
	databases []string
	passwords map[string]string
	fail      string
	unready   int
}

const connection = "sql-project:us-central1:octogee-pg"

func newSQLInstance(t *testing.T, id string) *sqlInstance {
	at := target(t, id)
	s := &sqlInstance{secretManager: newSecretManager(nil), id: id, target: at, passwords: map[string]string{"postgres": "owner"},
		databases: []string{"mattermost_" + at.Environment, "gitea_" + at.Environment},
		settings: map[string]any{"state": "RUNNABLE", "region": at.CloudSQL.Region, "connectionName": connection, "settings": map[string]any{
			"retainBackupsOnDelete": true, "deletionProtectionEnabled": true, "backupConfiguration": map[string]any{"enabled": true,
				"pointInTimeRecoveryEnabled": true, "startTime": "04:00", "transactionLogRetentionDays": 7, "backupRetentionSettings": map[string]any{"retainedBackups": 7}}}}}
	for _, name := range []string{at.CloudSQL.MattermostPasswordSecret, at.CloudSQL.GiteaPasswordSecret, at.CloudSQL.ConnectionNameSecret} {
		s.secrets[at.CloudSQL.ProjectID+"/"+name] = nil
	}
	s.bindings[at.CloudSQL.ProjectID+"/"+at.CloudSQL.GiteaPasswordSecret] = []string{"serviceAccount:octogee-release-" + at.Environment + "@example.iam.gserviceaccount.com roles/secretmanager.secretAccessor"}
	return s
}

func (s *sqlInstance) secret(user string) string {
	return s.target.CloudSQL.ProjectID + "/" + map[string]string{"mattermost": s.target.CloudSQL.MattermostPasswordSecret, "gitea": s.target.CloudSQL.GiteaPasswordSecret, "": s.target.CloudSQL.ConnectionNameSecret}[user]
}

func (s *sqlInstance) store(user, payload string) {
	s.secrets[s.secret(user)] = append(s.secrets[s.secret(user)], secretVersion{"ENABLED", payload})
}

func (s *sqlInstance) gcloud(t *testing.T) func(call) reply {
	secrets := s.secretManager.gcloud(t)
	return func(c call) reply {
		words := c.Operands()
		line := strings.Join(words, " ")
		switch {
		case s.fail != "" && strings.HasPrefix(line, s.fail):
			return scripttest.Fail("UNAVAILABLE")
		case c.Flag("--project") != s.target.CloudSQL.ProjectID:
			t.Errorf("reached project %q: %s", c.Flag("--project"), c)
		case !strings.HasPrefix(line, "sql "):
			return secrets(c)
		case strings.HasPrefix(line, "sql instances describe "):
			if s.unready > 0 {
				s.unready--
				return scripttest.Out(`{"state":"MAINTENANCE"}`)
			}
			raw, err := json.Marshal(s.settings)
			if err != nil {
				t.Error(err)
			}
			return scripttest.Out(string(raw))
		case strings.HasPrefix(line, "sql databases describe "):
			if slices.Contains(s.databases, words[3]) {
				return reply{}
			}
			return scripttest.Fail("NOT_FOUND")
		case line == "sql users list":
			return scripttest.Out(strings.Join(slices.Sorted(maps.Keys(s.passwords)), "\n") + "\n")
		case strings.HasPrefix(line, "sql users create "), strings.HasPrefix(line, "sql users set-password "):
			if _, exists := s.passwords[words[3]]; exists == (words[2] == "create") {
				return scripttest.Fail("the user does or does not exist")
			}
			if c.Flag("--password") == "" {
				t.Errorf("gave %s an empty password", words[3])
			}
			s.passwords[words[3]] = c.Flag("--password")
			return reply{}
		}
		t.Errorf("unexpected gcloud call: %s", c)
		return scripttest.Fail("unexpected")
	}
}

func (s *sqlInstance) setup(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	raw, err := registry()
	if err != nil {
		t.Fatal(err)
	}
	targets := filepath.Join(t.TempDir(), "targets.json")
	write(t, targets, string(raw))
	controlPlane := filepath.Join(t.TempDir(), "variables.tf")
	write(t, controlPlane, "variable \"project_id\" {\n  default = \"example\"\n}\n")
	return scripttest.Script{Path: "scripts/setup-cloud-sql.sh", Args: append([]string{"--target=" + s.id}, args...),
		Env:   map[string]string{"OCTOGEE_DEPLOYMENT_TARGETS": targets, "OCTOGEE_CONTROL_PLANE_VARIABLES": controlPlane},
		Tools: tools{"go": targettest.Go(t), "gcloud": s.gcloud(t), "sleep": func(call) reply { return reply{} }}}.Run(t)
}

// converged requires that each application can log in with the password that Secret Manager holds.
func (s *sqlInstance) converged(t *testing.T) {
	t.Helper()
	for _, user := range []string{"mattermost", "gitea"} {
		if password := s.passwords[user]; password == "" || password != s.latest(s.secret(user)) {
			t.Errorf("%s has password %q but Secret Manager holds %+v", user, password, s.secrets[s.secret(user)])
		}
	}
	if s.latest(s.secret("")) != connection {
		t.Errorf("connection name is %+v", s.secrets[s.secret("")])
	}
}

func TestCloudSQLCredentialsSurviveAFailureAtAnyStep(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args    []string
		arrange func(*sqlInstance)
		steps   string
		kept    bool
	}{
		"complete": {kept: true, steps: "users list,versions describe,versions access", arrange: func(s *sqlInstance) {
			s.passwords["mattermost"], s.passwords["gitea"] = "one", "two"
			s.store("mattermost", "one")
			s.store("gitea", "two")
			s.store("", connection)
		}},
		"users missing": {kept: true, steps: "users list,users create,versions describe,versions access", arrange: func(s *sqlInstance) {
			s.store("mattermost", "one")
			s.store("gitea", "two")
			s.store("", "an:old:name")
		}},
		"secrets missing": {steps: "users set-password,versions add", arrange: func(s *sqlInstance) { s.passwords["mattermost"], s.passwords["gitea"] = "one", "two" }},
		"new":             {steps: "users create,versions add", arrange: func(*sqlInstance) {}},
		"rotate a mismatched pair": {args: []string{"--rotate"}, steps: "users list,users set-password,versions describe,versions access,versions add", arrange: func(s *sqlInstance) {
			s.passwords["mattermost"], s.passwords["gitea"] = "stale", "two"
			s.store("mattermost", "one")
			s.store("gitea", "two")
			s.store("", connection)
		}},
	} {
		for _, step := range append(strings.Split(tc.steps, ","), "") {
			t.Run(name+"/"+step, func(t *testing.T) {
				t.Parallel()
				s := newSQLInstance(t, "test-west")
				tc.arrange(s)
				if step != "" {
					s.fail = map[bool]string{true: "sql ", false: "secrets "}[strings.HasPrefix(step, "users")] + step
					secrets, passwords := maps.Clone(s.secrets), maps.Clone(s.passwords)
					s.setup(t, tc.args...).Refused(t)
					for _, user := range []string{"mattermost", "gitea"} {
						if tc.kept && (len(s.secrets[s.secret(user)]) != len(secrets[s.secret(user)]) || passwords[user] != "" && passwords[user] != s.passwords[user]) {
							t.Errorf("changed the credentials of %s after a failed %s", user, step)
						}
					}
					s.fail = ""
				}
				before := s.latest(s.secret("mattermost"))
				s.setup(t, tc.args...).Succeeded(t)
				s.converged(t)
				if tc.args != nil && s.latest(s.secret("mattermost")) == before {
					t.Error("did not rotate")
				}
				if tc.kept && s.latest(s.secret("mattermost")) != "one" {
					t.Error("replaced a password that was in use")
				}
			})
		}
	}
}

func TestCloudSQLSetupRequiresWhatTerraformOwns(t *testing.T) {
	t.Parallel()
	backup := func(s *sqlInstance) map[string]any {
		return s.settings["settings"].(map[string]any)["backupConfiguration"].(map[string]any)
	}
	for name, tc := range map[string]struct {
		target  string
		arrange func(*sqlInstance)
		reason  string
	}{
		"starting instance":     {arrange: func(s *sqlInstance) { s.unready = 2 }},
		"never ready":           {arrange: func(s *sqlInstance) { s.unready = 1000 }, reason: "did not become RUNNABLE"},
		"no point-in-time copy": {arrange: func(s *sqlInstance) { backup(s)["pointInTimeRecoveryEnabled"] = false }, reason: "backup policy drifted"},
		"opted out":             {target: "test-central", arrange: func(s *sqlInstance) { backup(s)["pointInTimeRecoveryEnabled"] = false }},
		"undeclared copy":       {target: "test-central", arrange: func(*sqlInstance) {}, reason: "backup policy drifted"},
		"no database":           {arrange: func(s *sqlInstance) { s.databases = s.databases[:1] }, reason: "database 'gitea_test' is absent"},
		"no secret":             {arrange: func(s *sqlInstance) { delete(s.secrets, s.secret("mattermost")) }, reason: "is absent"},
		"no release access":     {arrange: func(s *sqlInstance) { clear(s.bindings) }, reason: "secretAccessor IAM binding is absent"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := newSQLInstance(t, cmp.Or(tc.target, "test-west"))
			tc.arrange(s)
			result := s.setup(t)
			if tc.reason == "" {
				result.Succeeded(t)
				s.converged(t)
				return
			}
			result.Refused(t, tc.reason).Never(t, "sql users")
			result.Never(t, "versions add")
		})
	}
}
