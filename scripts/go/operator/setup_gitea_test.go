package operator

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const giteaAdmin = "octogee-admin"

// giteaInstall is an environment whose Gitea answers over HTTP. A fresh one rejects its admin until the password is set
// inside the pod.
type giteaInstall struct {
	*installation
	server            *httptest.Server
	password          string
	tokens            map[string]string // token to login
	org, issues       bool
	orgStatus, minted int
	broken            string // a consumer that does not accept its token
	indented          bool   // the new token arrives printed over several lines
}

func newGiteaInstall(t *testing.T, targetID, namespace string) *giteaInstall {
	g := &giteaInstall{installation: newInstallation(t, targetID, namespace, map[string]string{"OTHER": "kept"}), tokens: map[string]string{}, issues: true, orgStatus: http.StatusCreated}
	suffix := map[bool]string{true: "test", false: "custom"}[namespace == ""]
	g.manager.secrets[g.target.CloudSQL.ProjectID+"/gitea-admin-password-"+suffix] = []secretVersion{{"ENABLED", "admin pass"}}
	g.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { g.serve(t, w, r) }))
	t.Cleanup(g.server.Close)
	return g
}

func (g *giteaInstall) serve(t *testing.T, w http.ResponseWriter, r *http.Request) {
	name, password, basic := r.BasicAuth()
	login := g.tokens[strings.TrimPrefix(r.Header.Get("Authorization"), "token ")]
	if basic && name == giteaAdmin && password == g.password {
		login = giteaAdmin
	}
	const tokens = "/api/v1/users/" + giteaAdmin + "/tokens"
	request := r.Method + " " + r.URL.Path
	switch {
	case request == "GET /api/v1/settings/api":
		w.WriteHeader(http.StatusForbidden)
	case login == "":
		w.WriteHeader(http.StatusUnauthorized)
	case request == "GET /api/v1/user":
		fmt.Fprintf(w, `{"login":%q}`, login)
	case request == "GET /api/v1/repos/issues/search":
		if !g.issues {
			w.WriteHeader(http.StatusForbidden)
		}
	case request == "GET /api/v1/orgs/octogee":
		if !g.org {
			w.WriteHeader(http.StatusNotFound)
		}
	case request == "POST /api/v1/orgs":
		g.org = g.orgStatus == http.StatusCreated
		w.WriteHeader(g.orgStatus)
	case request == "DELETE "+tokens+"/octogee-gateway-token":
		g.tokens = map[string]string{}
	case request == "POST "+tokens:
		var body struct{ Scopes []string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !slices.Contains(body.Scopes, "write:issue") {
			t.Errorf("asked for a token with %v: %v", body.Scopes, err)
		}
		g.minted++
		token := fmt.Sprintf("minted-%d", g.minted)
		g.tokens[token] = giteaAdmin
		w.WriteHeader(http.StatusCreated)
		if g.indented {
			fmt.Fprintf(w, "{\n  \"sha1\": %q\n}\n", token)
			return
		}
		fmt.Fprintf(w, `{"sha1":%q}`, token)
	default:
		t.Errorf("unexpected Gitea request %s", request)
		w.WriteHeader(http.StatusNotFound)
	}
}

func (g *giteaInstall) setup(t *testing.T, args ...string) scripttest.Result {
	t.Helper()
	return g.runWith(t, g.script(t, "setup-gitea.sh", args...))
}

func (g *giteaInstall) runWith(t *testing.T, script scripttest.Script) scripttest.Result {
	t.Helper()
	delete(script.Tools, "curl")
	secrets := g.cluster.kubectl(t)
	script.Tools["kubectl"] = func(c call) reply {
		words := c.Operands("--address", "--context", "--namespace", "-n", "-o", "-f", "-l", "-c")
		line := strings.Join(words, " ")
		if slices.Contains([]string{"get", "wait", "exec", "port-forward"}, words[0]) && words[1] != "secret" {
			if c.Flag("--context") != g.cluster.context || c.Flag("-n") != g.cluster.namespace {
				t.Errorf("reached another environment: %s", c)
			}
		}
		switch {
		case line == "get deployment", strings.HasPrefix(line, "wait "):
			return reply{}
		case line == "get pod":
			return scripttest.Out("gitea-0")
		case line == "get pods":
			return scripttest.Out(fmt.Sprintf(`{"items":[{"metadata":{"name":"%s-1"},"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`, strings.TrimPrefix(c.Flag("-l"), "app=")))
		case strings.HasPrefix(line, "exec gitea-0 gitea admin user change-password "):
			g.password = c.Flag("--password")
			return reply{}
		case strings.HasPrefix(line, "exec "):
			if c.Flag("-c") == g.broken {
				return scripttest.Fail("HTTP 401")
			}
			return platformConsumer(t, c, g.cluster.namespace, g.cluster.secrets["gitea-token"]["token"], g.server.URL)
		case line == "port-forward svc/octogee-gitea-http 0:3000":
			return scripttest.Out("Forwarding from " + strings.TrimPrefix(g.server.URL, "http://") + " -> 3000\n")
		}
		return secrets(c)
	}
	result := script.Run(t)
	leavesNoKeyFiles(t, result)
	result.Stdout = color.ReplaceAllString(result.Stdout, "")
	return result
}

// holds checks that every place services and later scripts read the token from has this one.
func (g *giteaInstall) holds(t *testing.T, secret, token string) {
	t.Helper()
	if got := g.manager.latest(g.target.CloudSQL.ProjectID + "/" + secret); got != token {
		t.Errorf("Secret Manager %s holds %q, want %q", secret, got, token)
	}
	if got := g.cluster.secrets["gitea-token"]["token"]; got != token {
		t.Errorf("the namespace holds %q, want %q", got, token)
	}
	path := filepath.Join(g.root, g.envFile)
	if content := read(t, path); strings.Count(content, "GIT_API_TOKEN=") != 1 || !strings.Contains(content, "GIT_API_TOKEN="+token+"\n") || !strings.Contains(content, "OTHER=") {
		t.Errorf("%s holds:\n%s", g.envFile, content)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("%s is readable by others: %v %v", g.envFile, info.Mode(), err)
	}
}

func TestGiteaSetup(t *testing.T) {
	t.Parallel()
	t.Run("bootstraps a fresh server and reruns without rotating", func(t *testing.T) {
		t.Parallel()
		g := newGiteaInstall(t, "test-west", "")
		first := g.setup(t, "--env=test", "--deployment-target=test-west", "--yes").Succeeded(t)
		secret := "gitea-api-token-test"
		g.holds(t, secret, "minted-1")
		if !g.org {
			t.Error("created no organization")
		}
		first.Ordered(t, "rollout restart deployment/octogee-api", "rollout status deployment/octogee-api", "octogee-api-1 -c octogee-api",
			"rollout restart deployment/glm-controller", "rollout status deployment/glm-controller", "glm-controller-1 -c glm-controller")
		g.setup(t, "--env=test", "--deployment-target=test-west", "--yes").Succeeded(t)
		g.holds(t, secret, "minted-1")
	})
	t.Run("rotates a token that lost its access", func(t *testing.T) {
		t.Parallel()
		for name, token := range map[string]map[string]string{"revoked": {}, "another account": {"old": "alice"}} {
			g := newGiteaInstall(t, "test-central", "")
			g.org, g.tokens = true, token
			g.cluster.secrets["gitea-token"] = map[string]string{"token": "old"}
			g.setup(t, "--env=test").Succeeded(t)
			if g.minted != 1 {
				t.Errorf("%s: minted %d tokens", name, g.minted)
			}
			g.holds(t, "gitea-api-token-test", "minted-1")
		}
	})
	t.Run("reads a new token printed over several lines", func(t *testing.T) {
		t.Parallel()
		g := newGiteaInstall(t, "test-central", "")
		g.org, g.indented = true, true
		g.setup(t, "--env=test").Succeeded(t)
		g.holds(t, "gitea-api-token-test", "minted-1")
	})
	t.Run("sets up a custom namespace on its exact target", func(t *testing.T) {
		t.Parallel()
		g := newGiteaInstall(t, "test-west", "feature-a")
		g.setup(t, "--env=custom", "--namespace=feature-a", "--deployment-target=test-west", "--yes").Succeeded(t)
		g.holds(t, "gitea-api-token-custom", "minted-1")
	})
	t.Run("leaves the services of a migration stopped", func(t *testing.T) {
		t.Parallel()
		g := newGiteaInstall(t, "test-west", "")
		g.org, g.tokens["old"] = true, giteaAdmin
		g.cluster.secrets["gitea-token"] = map[string]string{"token": "old"}
		args := []string{"--env=test", "--deployment-target=test-west", "--migration-quiesced"}
		g.setup(t, args...).Refused(t, "requires --confirm-platform-migration=test-west").Never(t, "kubectl")
		g.setup(t, append(args, "--confirm-platform-migration=test-west")...).Succeeded(t).Never(t, "rollout restart")
		g.holds(t, "gitea-api-token-test", "minted-1")
		central := newGiteaInstall(t, "test-central", "")
		central.setup(t, "--env=test", "--migration-quiesced", "--confirm-platform-migration=test-central").Refused(t, "restricted to WEST").Never(t, "kubectl")
	})
}

func TestGiteaSetupFailures(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		arrange func(*giteaInstall)
		reason  string
		rotated bool
	}{
		"no admin password":           {func(g *giteaInstall) { g.manager.secrets = map[string][]secretVersion{} }, "Could not find Gitea admin password", false},
		"unreadable admin password":   {func(g *giteaInstall) { g.manager.sealed = "gitea-admin-password-test" }, "Could not read Secret Manager secret", false},
		"unreadable current token":    {func(g *giteaInstall) { g.cluster.sealed = "cluster gitea-token" }, "Could not read Kubernetes secret", false},
		"organization refused":        {func(g *giteaInstall) { g.org, g.orgStatus = false, http.StatusForbidden }, "Failed to create org (HTTP 403)", false},
		"service rejects the token":   {func(g *giteaInstall) { g.tokens, g.broken = map[string]string{}, "octogee-api" }, "validation failed: octogee-api/octogee-api-1", true},
		"token lacks issue access":    {func(g *giteaInstall) { g.issues = false }, "Gitea issue access returned HTTP 403", true},
		"Secret Manager not writable": {func(g *giteaInstall) { g.tokens, g.manager.fail = map[string]string{}, "secrets versions add" }, "does not hold the current token", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := newGiteaInstall(t, "test-west", "")
			g.org, g.tokens["old"] = true, giteaAdmin
			g.cluster.secrets["gitea-token"] = map[string]string{"token": "old"}
			g.manager.secrets[g.target.CloudSQL.ProjectID+"/gitea-api-token-test"] = []secretVersion{{"ENABLED", "old"}}
			tc.arrange(g)
			result := g.setup(t, "--env=test", "--deployment-target=test-west").Refused(t, tc.reason)
			if strings.Contains(result.Stdout, "Gitea setup complete") {
				t.Error("announced a complete setup")
			}
			if rotated := g.minted > 0; rotated != tc.rotated {
				t.Errorf("minted %d tokens", g.minted)
			}
			if want := map[bool]string{true: "minted-1", false: "old"}[tc.rotated]; g.cluster.secrets["gitea-token"]["token"] != want {
				t.Errorf("the namespace holds %q, want %q", g.cluster.secrets["gitea-token"]["token"], want)
			}
		})
	}
}

func TestRepositoryReconcileCommand(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		args, reason string
		stdin        string
		token        string
		ran          []string
	}{
		"dry run by default":     {args: "--env=test --slug=alice,bob", token: "good", ran: []string{"--slug=alice", "--slug=bob"}},
		"applies when asked":     {args: "--env=test --slug=alice --apply", token: "good", ran: []string{"--slug=alice --apply"}},
		"stops at a failure":     {args: "--env=test --slug=broken,bob --apply", token: "good", ran: []string{"--slug=broken --apply"}, reason: "Gitea Reconcile"},
		"production unconfirmed": {args: "--env=prod --slug=alice --apply", stdin: "yes\n", token: "good", reason: "Aborted (no confirmation)"},
		"production confirmed":   {args: "--env=prod --slug=alice --apply", stdin: "reconcile prod\n", token: "good", ran: []string{"--slug=alice --apply"}},
		"rejected token":         {args: "--env=test --slug=alice", token: "old", reason: "gitea-token invalid"},
		"no token":               {args: "--env=test --slug=alice", reason: "gitea-token/token absent"},
		"no workspace":           {args: "--env=test", token: "good", reason: "Usage:"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			targetID := map[bool]string{true: "prod-central", false: "test-central"}[strings.HasPrefix(tc.args, "--env=prod")]
			g := newGiteaInstall(t, targetID, "")
			g.tokens["good"] = giteaAdmin
			if tc.token != "" {
				g.cluster.secrets["gitea-token"] = map[string]string{"token": tc.token}
			}
			g.root = checkout(t, map[string]string{
				"deployment-targets.json":            read(t, filepath.Join(g.root, "deployment-targets.json")),
				"scripts/ops/with-platform-state.sh": "#!/bin/sh\necho \"ran $GITEA_API_URL $GITEA_ADMIN_TOKEN $K8S_NAMESPACE $*\"\ncase \"$*\" in *broken*) exit 3 ;; esac\n",
			})
			script := g.script(t, "ops/reconcile-gitea-org.sh", strings.Fields(tc.args)...)
			script.Stdin = tc.stdin
			result := g.runWith(t, script)
			if tc.reason == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.reason)
			}
			env := strings.Fields(tc.args)[0]
			var want []string
			for _, arguments := range tc.ran {
				want = append(want, fmt.Sprintf("ran %s/api/v1 good %s %s -- go -C ../core/go run ./cmd/reconcile-gitea-org %s %s", g.server.URL, g.target.Namespace, env, env, arguments))
			}
			var ran []string
			for line := range strings.Lines(result.Stdout) {
				if strings.HasPrefix(line, "ran ") {
					ran = append(ran, strings.TrimSpace(line))
				}
			}
			if !slices.Equal(ran, want) {
				t.Errorf("ran\n%q, want\n%q", ran, want)
			}
		})
	}
}

func TestPortForward(t *testing.T) {
	t.Parallel()
	forward := func(t *testing.T, kubectl, body string) (scripttest.Result, string) {
		bin := t.TempDir()
		write(t, filepath.Join(bin, "kubectl"), "#!/bin/sh\necho $$ > "+filepath.Join(bin, "pid")+"\n"+kubectl+"\n")
		if err := os.Chmod(filepath.Join(bin, "kubectl"), 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(bin, "caller.sh")
		write(t, path, "set -euo pipefail\nK8S_NAMESPACE=apps K8S_CONTEXT=main\nsource '"+scripttest.Path("scripts/lib/port-forward.sh")+"'\ntrap stop_port_forward EXIT\n"+body+"\n")
		result := scripttest.Script{Path: path, Env: map[string]string{"PATH": bin + ":" + os.Getenv("PATH")}}.Run(t)
		return result, strings.TrimSpace(read(t, filepath.Join(bin, "pid")))
	}
	const serve = "echo 'Forwarding from 127.0.0.1:40123 -> 3000'\nexec /bin/sleep 60"
	const start = "start_port_forward gitea 3000\necho \"at $PORT_FORWARD_URL\""
	for name, body := range map[string]string{"finished": start, "failed": start + "\nexit 1"} {
		result, pid := forward(t, serve, body)
		if !strings.Contains(result.Stdout, "at http://127.0.0.1:40123\n") {
			t.Errorf("%s: no address in %s", name, result.Output())
		}
		process, err := strconv.Atoi(pid)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(process, 0); !errors.Is(err, syscall.ESRCH) {
			t.Errorf("a caller that %s left its forward running: %v", name, err)
		}
	}
	started := time.Now()
	result, _ := forward(t, "echo 'error: services \"gitea\" not found' >&2; exit 1", start)
	result.Refused(t, `services "gitea" not found`)
	if time.Since(started) > 10*time.Second {
		t.Error("waited for a forward that had ended")
	}
}
