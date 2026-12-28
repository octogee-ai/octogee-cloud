package operator

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const platformPAT = "octogee platform admin PAT"

type accessToken struct {
	ID          string `json:"id"`
	UserID      string `json:"user_id"`
	Description string `json:"description"`
	Active      bool   `json:"is_active"`
	Token       string `json:"token,omitempty"`
}

// mattermostInstall is an environment whose Mattermost answers over HTTP. Its accounts are managed through mmctl.
type mattermostInstall struct {
	*installation
	server           *httptest.Server
	deployed, search string
	databasePassword string
	admin, password  string // empty until an account exists
	session          string
	tokens           []*accessToken
	team, member     bool
	refuseTokens     bool
}

func newMattermostInstall(t *testing.T, targetID, namespace string) *mattermostInstall {
	m := &mattermostInstall{installation: newInstallation(t, targetID, namespace, map[string]string{"OTHER": "kept"}), deployed: "deployment.apps/mattermost"}
	m.cluster.drifts = true
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { m.serve(t, w, r) }))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mattermostInstall) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	answer := func(value any) {
		if err := json.NewEncoder(w).Encode(value); err != nil {
			t.Error(err)
		}
	}
	refuse := func(status int) {
		w.WriteHeader(status)
		answer(object{"status_code": status, "id": "api.error"})
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	bearer := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	allowed := bearer != "" && (bearer == m.session || slices.ContainsFunc(m.tokens, func(token *accessToken) bool { return token.Active && token.Token == bearer }))
	path := strings.TrimPrefix(r.URL.Path, "/api/v4/")
	request := r.Method + " " + path
	switch {
	case request == "GET system/ping":
	case request == "POST users/login":
		if m.admin == "" || body["login_id"] != m.admin || body["password"] != m.password {
			refuse(http.StatusUnauthorized)
			return
		}
		m.session = "session"
		w.Header().Set("Token", m.session)
		answer(object{"id": "admin-id"})
	case !allowed:
		refuse(http.StatusUnauthorized)
	case request == "GET users/me":
		answer(object{"id": "admin-id", "username": m.admin, "roles": "system_user system_admin"})
	case request == "GET users/admin-id/tokens":
		answer(m.tokens)
	case request == "POST users/admin-id/tokens":
		if m.refuseTokens {
			refuse(http.StatusForbidden)
			return
		}
		number := len(m.tokens) + 1
		token := &accessToken{fmt.Sprintf("pat-%d", number), "admin-id", fmt.Sprint(body["description"]), true, fmt.Sprintf("secret-%d", number)}
		m.tokens = append(m.tokens, token)
		answer(token)
	case request == "POST users/tokens/revoke":
		for _, token := range m.tokens {
			if token.ID == body["token_id"] {
				token.Active = false
			}
		}
	case strings.HasPrefix(request, "GET users/tokens/"):
		for _, token := range m.tokens {
			if token.ID == strings.TrimPrefix(path, "users/tokens/") {
				shown := *token
				shown.Token = ""
				answer(shown)
				return
			}
		}
		refuse(http.StatusNotFound)
	case request == "GET teams/name/octogee":
		if !m.team {
			refuse(http.StatusNotFound)
			return
		}
		answer(object{"id": "team-id"})
	case request == "POST teams":
		if body["name"] != "octogee" || body["type"] != "I" {
			t.Errorf("created team %v", body)
		}
		m.team = true
		answer(object{"id": "team-id"})
	case request == "POST teams/team-id/members":
		m.member = true
	case request == "GET teams/team-id/members/admin-id":
		if !m.member {
			refuse(http.StatusNotFound)
			return
		}
		answer(object{"user_id": "admin-id"})
	case request == "PUT config/patch":
	default:
		t.Errorf("unexpected Mattermost request %s", request)
		refuse(http.StatusNotFound)
	}
}

func (m *mattermostInstall) setup(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	script := m.script(t, "setup-mattermost.sh", args...)
	delete(script.Tools, "curl")
	secrets, manager := m.cluster.kubectl(t), m.manager.gcloud(t)
	script.Tools["gcloud"] = func(c call) reply {
		if strings.HasPrefix(strings.Join(c.Args, " "), "sql users set-password mattermost ") {
			m.databasePassword = c.Flag("--password")
			return reply{}
		}
		return manager(c)
	}
	script.Tools["kubectl"] = func(c call) reply {
		words := operands(c, "--address", "--context", "--namespace", "-n", "-o", "-f", "-c")
		line := strings.Join(words, " ")
		if slices.Contains([]string{"get", "exec", "port-forward"}, words[0]) && words[1] != "secret" && words[1] != "namespace" {
			if c.Flag("--context") != m.cluster.context || c.Flag("-n") != m.cluster.namespace {
				t.Errorf("reached another environment: %s", c)
			}
		}
		const mmctl = "exec deploy/mattermost /mattermost/bin/mmctl user "
		switch {
		case line == "get deployment mattermost":
			if m.deployed == "forbidden" {
				return scripttest.Fail("Forbidden")
			}
			return scripttest.Out(m.deployed)
		case strings.HasPrefix(line, mmctl+"search "):
			if m.search != "" {
				return scripttest.Fail(m.search)
			}
			if m.admin != words[len(words)-1] {
				return scripttest.Fail("Error: user " + words[len(words)-1] + " not found")
			}
			return scripttest.Out("username: " + m.admin)
		case strings.HasPrefix(line, mmctl+"create"):
			if !c.Has("--system-admin") || !c.Has("--local") {
				t.Errorf("created an account without administration: %s", c)
			}
			m.admin, m.password = c.Flag("--username"), c.Flag("--password")
			return reply{}
		case strings.HasPrefix(line, mmctl+"change-password "):
			m.password = c.Flag("--password")
			return reply{}
		case line == "port-forward svc/mattermost 0:8065":
			return scripttest.Out("Forwarding from " + strings.TrimPrefix(m.server.URL, "http://") + " -> 8065\n")
		}
		return secrets(c)
	}
	result := script.Run(t)
	leavesNoKeyFiles(t, result)
	result.Stdout = color.ReplaceAllString(result.Stdout, "")
	return result
}

// complete checks that the namespace holds working admin credentials and the env file agrees with it.
func (m *mattermostInstall) complete(t *testing.T, token string) {
	t.Helper()
	secret := m.cluster.secrets["mattermost-gateway"]
	index := slices.IndexFunc(m.tokens, func(candidate *accessToken) bool { return candidate.Token == token })
	if index < 0 || !m.tokens[index].Active || m.tokens[index].Description != platformPAT {
		t.Fatalf("%s is not an active platform token", token)
	}
	want := map[string]string{
		"admin_user": m.admin, "admin_pass": m.password, "admin_token": token, "admin_token_id": m.tokens[index].ID,
		"admin_token_fingerprint": fmt.Sprintf("%x", sha256.Sum256([]byte(token))), "admin_user_id": "admin-id", "team_id": "team-id",
	}
	if !reflect.DeepEqual(secret, want) {
		t.Errorf("mattermost-gateway holds\n%v, want\n%v", secret, want)
	}
	if got := m.cluster.secrets["mattermost-cloud-sql"]["password"]; got != "mattermost-database" || !m.member {
		t.Errorf("database password %q, team member %v", got, m.member)
	}
	path := filepath.Join(m.root, m.envFile)
	content := read(t, path)
	for _, line := range []string{"MM_ADMIN_PAT=" + token, "MM_ADMIN_PASS=" + m.password, "MM_TEAM_ID=team-id"} {
		if strings.Count(content, line+"\n") != 1 {
			t.Errorf("%s lacks %s", m.envFile, line)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%s is readable by others: %v", m.envFile, err)
	}
}

func TestMattermostSetup(t *testing.T) {
	t.Parallel()
	west := []string{"--env=test", "--deployment-target=test-west", "--yes"}
	t.Run("bootstraps a fresh database and reruns without rotating", func(t *testing.T) {
		t.Parallel()
		m := newMattermostInstall(t, "test-west", "")
		m.setup(t, west...).Succeeded(t).Ordered(t, "sql users set-password", "rollout restart deployment/mattermost", "rollout status deployment/mattermost", "port-forward", "user search", "user create")
		m.complete(t, "secret-1")
		if m.databasePassword != "mattermost-database" {
			t.Errorf("Cloud SQL has password %q", m.databasePassword)
		}
		m.setup(t, west...).Succeeded(t).Never(t, "user create")
		m.complete(t, "secret-1")
		if len(m.tokens) != 1 {
			t.Errorf("a rerun created %d tokens", len(m.tokens)-1)
		}
	})
	t.Run("sets up a custom namespace on its exact target", func(t *testing.T) {
		t.Parallel()
		m := newMattermostInstall(t, "test-west", "feature-a")
		m.setup(t, "--env=custom", "--namespace=feature-a", "--deployment-target=test-west", "--yes").Succeeded(t)
		m.complete(t, "secret-1")
	})
	t.Run("replaces the credentials of a migrated database", func(t *testing.T) {
		t.Parallel()
		m := newMattermostInstall(t, "test-west", "")
		m.setup(t, west...).Succeeded(t)
		before := m.password
		m.setup(t, append(west, "--rotate-platform-credentials")...).Refused(t, "requires --confirm-platform-migration=test-west").Never(t, "kubectl")
		m.setup(t, append(west, "--rotate-platform-credentials", "--confirm-platform-migration=test-west", "--skip-cloud-sql-password-sync")...).
			Succeeded(t).Never(t, "sql users set-password")
		m.complete(t, "secret-2")
		if m.password == before || m.tokens[0].Active {
			t.Error("the old credentials still work")
		}
		central := newMattermostInstall(t, "test-central", "")
		central.setup(t, "--env=test", "--rotate-platform-credentials", "--confirm-platform-migration=test-central").Refused(t, "restricted to WEST").Never(t, "kubectl")
	})
	t.Run("prints the installation when Mattermost is missing", func(t *testing.T) {
		t.Parallel()
		m := newMattermostInstall(t, "test-west", "")
		m.deployed = ""
		result := m.setup(t, west...).Succeeded(t)
		result.Never(t, "port-forward")
		upgradesOnlyWithTargetValues(t, result.Stdout, "test-west", m.target.context(), 1)
		if strings.Contains(result.Stdout, "Mattermost setup complete") {
			t.Error("announced a complete setup")
		}
	})
}

// The platform uses one token that it created itself. Anything else that logs in as an administrator is replaced.
func TestMattermostSetupReplacesAnUnprovenToken(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*mattermostInstall, map[string]string){
		"revoked":           func(m *mattermostInstall, _ map[string]string) { m.tokens[0].Active = false },
		"wrong fingerprint": func(_ *mattermostInstall, secret map[string]string) { secret["admin_token_fingerprint"] = "other" },
		"no record":         func(_ *mattermostInstall, secret map[string]string) { delete(secret, "admin_token_id") },
		"another purpose":   func(m *mattermostInstall, _ map[string]string) { m.tokens[0].Description = "gateway-edge" },
		"login session": func(m *mattermostInstall, secret map[string]string) {
			secret["admin_token"], secret["admin_token_fingerprint"] = "session", fmt.Sprintf("%x", sha256.Sum256([]byte("session")))
			m.tokens[0].Active = false
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := existingMattermost(t)
			change(m, m.cluster.secrets["mattermost-gateway"])
			m.setup(t, "--env=test", "--deployment-target=test-west").Succeeded(t)
			m.complete(t, "secret-2")
			if m.tokens[0].Active {
				t.Error("the old token still works")
			}
		})
	}
}

func existingMattermost(t *testing.T) *mattermostInstall {
	m := newMattermostInstall(t, "test-west", "")
	m.admin, m.password, m.team = "admin", "admin pass", true
	m.tokens = []*accessToken{{"pat-1", "admin-id", platformPAT, true, "secret-1"}}
	m.cluster.secrets["mattermost-gateway"] = map[string]string{
		"admin_user": "admin", "admin_pass": "admin pass", "admin_token": "secret-1", "admin_token_id": "pat-1",
		"admin_token_fingerprint": fmt.Sprintf("%x", sha256.Sum256([]byte("secret-1"))), "admin_user_id": "admin-id", "team_id": "team-id",
	}
	return m
}

func TestMattermostSetupFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange func(*mattermostInstall)
		reason  string
	}{
		"no database password":         {func(m *mattermostInstall) { m.manager.secrets = map[string][]secretVersion{} }, "Secret Manager password is required before Mattermost bootstrap"},
		"unreadable database password": {func(m *mattermostInstall) { m.manager.sealed = m.target.CloudSQL.MattermostPasswordSecret }, "Could not read Secret Manager secret"},
		"unreadable admin":             {func(m *mattermostInstall) { m.cluster.sealed = "cluster mattermost-gateway" }, "Could not read Kubernetes secret"},
		"unreadable deployment":        {func(m *mattermostInstall) { m.deployed = "forbidden" }, "Could not read the Mattermost deployment"},
		"another password":             {func(m *mattermostInstall) { m.password = "changed" }, "refusing to treat an active database as fresh"},
		"accounts unreadable":          {func(m *mattermostInstall) { m.password, m.search = "changed", "connection refused" }, "Could not inspect Mattermost admin state"},
		"no new token":                 {func(m *mattermostInstall) { m.tokens[0].Active, m.refuseTokens = false, true }, "refusing to write a partial secret"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			m := existingMattermost(t)
			tc.arrange(m)
			before := maps.Clone(m.cluster.secrets["mattermost-gateway"])
			result := m.setup(t, "--env=test", "--deployment-target=test-west").Refused(t, tc.reason)
			result.Never(t, "user create")
			if strings.Contains(result.Stdout, "helm upgrade") || strings.Contains(result.Stdout, "Mattermost setup complete") {
				t.Error("told the operator to go on")
			}
			if after := m.cluster.secrets["mattermost-gateway"]; !reflect.DeepEqual(after, before) {
				t.Errorf("replaced the admin credentials with %v", after)
			}
		})
	}
}
