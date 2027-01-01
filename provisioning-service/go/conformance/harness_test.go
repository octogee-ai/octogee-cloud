// Package conformance_test exercises the public HTTP API of a separate service process.
package conformance_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type object = map[string]any

const (
	writer   = "fleet"
	api      = "platform"
	list     = "/v1/provisionings"
	reviewer = "test-reviewer"
)

func review(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Spec struct {
			Token     string
			Audiences []string
		}
	}
	if r.Header.Get("Authorization") != "Bearer "+reviewer || r.URL.Path != "/apis/authentication.k8s.io/v1/tokenreviews" || r.Method != "POST" {
		w.WriteHeader(401)
		return
	}
	if json.NewDecoder(r.Body).Decode(&req) != nil {
		w.WriteHeader(400)
		return
	}
	name := map[string]string{writer: "conformance:glm-controller", api: "conformance:octogee-api", "stranger": "conformance:octogee-gateway", "outside": "elsewhere:glm-controller", "wrong": "conformance:glm-controller"}[req.Spec.Token]
	audience := "provisioning-service"
	if req.Spec.Token == "wrong" {
		audience = "wrong-audience"
	}
	status := object{"authenticated": false}
	if name != "" && slices.Contains(req.Spec.Audiences, audience) {
		status = object{"authenticated": true, "user": object{"username": "system:serviceaccount:" + name}, "audiences": []string{audience}}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(201)
	json.NewEncoder(w).Encode(object{"kind": "TokenReview", "apiVersion": "authentication.k8s.io/v1", "status": status})
}

type service struct {
	url    string
	stop   func(syscall.Signal) error
	client *http.Client
	db     *pgx.Conn
}

// Replicas may be launched through a package-manager wrapper. End the
// process group so the actual service and its database sessions disappear.
func (s *service) crash() error {
	return s.stop(syscall.SIGKILL)
}

func shutdown(cmd *exec.Cmd, done <-chan struct{}, signal syscall.Signal) error {
	group := -cmd.Process.Pid
	err := syscall.Kill(group, signal)
	if err != nil && err != syscall.ESRCH {
		return err
	}
	deadline := time.Now().Add(25 * time.Second)
	for syscall.Kill(group, 0) == nil {
		if time.Now().After(deadline) {
			_ = syscall.Kill(group, syscall.SIGKILL)
			<-done
			return fmt.Errorf("shutdown timed out")
		}
		time.Sleep(25 * time.Millisecond)
	}
	<-done
	return nil
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T, count int, extra ...string) []*service {
	return startReplicas(t, count, func(int) []string { return extra })
}

func transportEnv(dsn string) ([]string, error) {
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return nil, fmt.Errorf("expected a PostgreSQL URL")
	}
	q := u.Query()
	mode := q.Get("sslmode")
	if mode == "" {
		mode = os.Getenv("PGSSLMODE")
	}
	if mode == "" && strings.HasPrefix(q.Get("host"), "/") {
		mode = "disable"
	}
	switch mode {
	case "verify-full", "verify-ca", "require", "disable":
	default:
		return nil, fmt.Errorf("set an explicit supported sslmode for the disposable database")
	}
	root := q.Get("sslrootcert")
	if root == "" {
		root = os.Getenv("PGSSLROOTCERT")
	}
	if q.Has("sslcert") || q.Has("sslkey") || os.Getenv("PGSSLCERT") != "" || os.Getenv("PGSSLKEY") != "" {
		return nil, fmt.Errorf("replica client certificates are unsupported")
	}
	var env []string
	if root != "" && mode != "disable" {
		if mode == "require" {
			mode = "verify-ca"
		}
		if root != "system" {
			cert, err := os.ReadFile(root)
			if err != nil {
				return nil, err
			}
			env = append(env, "PROVISIONING_DB_CA_CERT="+string(cert))
		}
	}
	return append(env, "PROVISIONING_DB_SSLMODE="+mode), nil
}

func TestReplicaTransport(t *testing.T) {
	for _, k := range []string{"PGSSLROOTCERT", "PGSSLMODE", "PGSSLCERT", "PGSSLKEY"} {
		t.Setenv(k, "")
	}
	const base = "postgresql://test@localhost/conformance?"
	for query, want := range map[string]string{"host=/tmp/socket": "disable", "sslmode=require": "require", "sslmode=verify-full": "verify-full", "sslmode=disable": "disable"} {
		got, err := transportEnv(base + query)
		if err != nil || !slices.Contains(got, "PROVISIONING_DB_SSLMODE="+want) {
			t.Error(query, got, err)
		}
	}
	if _, err := transportEnv(base + "sslmode=prefer"); err == nil {
		t.Fatal("replicas cannot negotiate prefer")
	}
}

func startReplicas(t *testing.T, count int, extra func(int) []string) []*service {
	launch := replicaLauncher(t)
	var replicas []*service
	for i := range count {
		replicas = append(replicas, launch(i, extra(i)...))
	}
	return replicas
}

func replicaLauncher(t *testing.T) func(int, ...string) *service {
	t.Helper()
	dsn := os.Getenv("PROVISIONING_CONFORMANCE_DSN")
	if dsn == "" {
		t.Skip("PROVISIONING_CONFORMANCE_DSN is unset")
	}
	ctx := t.Context()
	transport, err := transportEnv(dsn)
	check(t, err)
	db, err := pgx.Connect(ctx, dsn)
	check(t, err)
	t.Cleanup(func() { db.Close(context.Background()) })
	cfg := db.Config()
	schema := "conformance_" + strings.ToLower(rand.Text())
	quoted := pgx.Identifier{schema}.Sanitize()
	_, err = db.Exec(ctx, "CREATE SCHEMA "+quoted)
	check(t, err)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if _, err := db.Exec(ctx, "DROP SCHEMA "+quoted+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	_, err = db.Exec(ctx, "SET search_path TO "+quoted)
	check(t, err)
	server := httptest.NewServer(http.HandlerFunc(review))
	t.Cleanup(server.Close)
	token := filepath.Join(t.TempDir(), "reviewer")
	check(t, os.WriteFile(token, []byte(reviewer), 0600))
	key := make([]byte, 32)
	_, err = rand.Read(key)
	check(t, err)
	password := cfg.Password
	if password == "" {
		password = "unused"
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"PROVISIONING_DB_HOST=" + cfg.Host, "PROVISIONING_DB_PORT=" + strconv.Itoa(int(cfg.Port)),
		"PROVISIONING_DB_NAME=" + cfg.Database, "PROVISIONING_DB_USER=" + cfg.User,
		"PROVISIONING_DB_PASSWORD=" + password,
		"PROVISIONING_DATABASE_SCHEMA=" + schema, "PROVISIONING_CALLER_NAMESPACE=conformance",
		"PROVISIONING_FLEET_CONTROLLER_SERVICE_ACCOUNT=glm-controller", "PROVISIONING_PLATFORM_API_SERVICE_ACCOUNT=octogee-api",
		"PROVISIONING_CREDENTIAL_KEY=" + base64.StdEncoding.EncodeToString(key),
		"PROVISIONING_TOKEN_REVIEW_URL=" + server.URL + "/apis/authentication.k8s.io/v1/tokenreviews",
		"PROVISIONING_TOKEN_REVIEW_TOKEN_FILE=" + token, "PROVISIONING_HOST_ADAPTERS=fake", "PROVISIONING_ALLOW_FAKE_HOST_ADAPTERS=for-tests-only",
	}
	env = append(env, transport...)
	return func(i int, extra ...string) *service {
		socket, err := net.Listen("tcp", "127.0.0.1:0")
		check(t, err)
		addr := socket.Addr().(*net.TCPAddr)
		check(t, socket.Close())
		command := os.Getenv("PROVISIONING_CONFORMANCE_COMMAND")
		if command == "" {
			command = "./dist/provisioning-service"
		}
		cmd := exec.Command("sh", "-c", "exec "+command)
		cmd.Dir = "../.."
		// Wrappers can leave descendants holding the log pipes after the parent exits.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		cmd.WaitDelay = 2 * time.Second
		cmd.Env = append(append(slices.Clone(env), extra...), fmt.Sprintf("PROVISIONING_PORT=%d", addr.Port), fmt.Sprintf("HOSTNAME=replica-%d", i))
		var output bytes.Buffer
		cmd.Stdout = &output
		cmd.Stderr = &output
		check(t, cmd.Start())
		done := make(chan struct{})
		go func() { cmd.Wait(); close(done) }()
		// A crashed replica may have been reaped long before cleanup. Never
		// signal a saved process group again after the first shutdown.
		var once sync.Once
		stop := func(signal syscall.Signal) error {
			var err error
			once.Do(func() { err = shutdown(cmd, done, signal) })
			return err
		}
		t.Cleanup(func() {
			if err := stop(syscall.SIGTERM); err != nil {
				t.Error(err)
			}
			if t.Failed() {
				logs := output.String()
				if len(logs) > 4096 {
					logs = logs[len(logs)-4096:]
				}
				t.Log(logs)
			}
		})
		s := &service{url: "http://" + addr.String(), stop: stop, client: &http.Client{Timeout: 160 * time.Second}, db: db}
		startup, cancel := context.WithTimeout(ctx, time.Minute)
		defer cancel()
		for {
			r, err := s.send(startup, "GET", "/readyz", "", nil)
			if err == nil && r.status == 200 {
				break
			}
			select {
			case <-done:
				t.Fatalf("service exited: %s", output.String())
			case <-startup.Done():
				t.Fatal("service did not become ready")
			case <-time.After(100 * time.Millisecond):
			}
		}
		return s
	}
}

type reply struct {
	status int
	header http.Header
	data   []byte
}

func (s *service) send(ctx context.Context, method, path, token string, body object) (reply, error) {
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			return reply{}, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, s.url+path, &buf)
	if err != nil {
		return reply{}, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := s.client.Do(req)
	if err != nil {
		return reply{}, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	return reply{res.StatusCode, res.Header, b}, err
}

func (s *service) request(t *testing.T, method, path, token string, body object, status int) reply {
	t.Helper()
	r, err := s.send(t.Context(), method, path, token, body)
	check(t, err)
	if r.status != status {
		t.Fatalf("%s %s: expected %d, got %d: %s", method, path, status, r.status, r.data)
	}
	return r
}

func (r reply) body(t *testing.T) object {
	t.Helper()
	var b object
	check(t, json.Unmarshal(r.data, &b))
	return b
}

func (r reply) problem(t *testing.T, code string) {
	t.Helper()
	b := r.body(t)
	msg, _ := b["error"].(string)
	if len(b) != 2 || b["code"] != code || msg == "" {
		t.Fatalf("expected error %q, got %s", code, r.data)
	}
}

func spec(uid string) object {
	return object{"sourceRevision": "1", "spec": object{
		"slug": uid, "displayName": object{"first": "Lin", "last": "Wu"}, "email": uid + "@example.com", "avatarUrl": nil,
		"chat": object{"teamDisplayName": "Lin", "defaultAgent": object{"enabled": true}},
		"git":  object{"repositories": []string{"workspace"}, "systemConfigRepository": true}, "agentIds": []string{"main"},
	}}
}

// Describe the public wire fields independently of the server's Go structs.
// Independent, case-sensitive wire types keep the conformance suite from
// accepting a rename merely because the service changed its own structs.
type observedCondition struct {
	Type               string `json:"type"`
	Status             string `json:"status"`
	Reason             string `json:"reason"`
	ObservedGeneration int    `json:"observedGeneration"`
}

type resource struct {
	UID             string `json:"uid"`
	ResourceVersion string `json:"resourceVersion"`
	NextPageToken   string `json:"nextPageToken"`
	Generation      int    `json:"generation"`
	Spec            struct {
		Slug string `json:"slug"`
	} `json:"spec"`
	Status struct {
		ObservedGeneration int                 `json:"observedGeneration"`
		Conditions         []observedCondition `json:"conditions"`
		Work               struct {
			State string `json:"state"`
		} `json:"work"`
		Outputs struct {
			Chat struct {
				UserID   string `json:"userId"`
				TeamID   string `json:"teamId"`
				Channels struct {
					General string `json:"general"`
				} `json:"channels"`
			} `json:"chat"`
			Git struct {
				Repositories map[string]struct {
					CloneURL string `json:"cloneUrl"`
					SSHURL   string `json:"sshUrl"`
				} `json:"repositories"`
			} `json:"git"`
			Credentials []string `json:"credentials"`
		} `json:"outputs"`
	} `json:"status"`
	Items   []resource `json:"items"`
	Deleted []resource `json:"deleted"`
}

func (r reply) resource(t *testing.T) resource {
	t.Helper()
	var b resource
	check(t, jsonv2.Unmarshal(r.data, &b))
	return b
}

func user(uid string) string { return "/v1/users/" + url.PathEscape(uid) + "/provisioning" }

func (s *service) get(t *testing.T, path string) resource {
	t.Helper()
	return s.request(t, "GET", path, writer, nil, 200).resource(t)
}

func (s *service) put(t *testing.T, uid string, body object, status int) resource {
	t.Helper()
	return s.request(t, "PUT", user(uid), writer, body, status).resource(t)
}

func (b resource) condition(t *testing.T, name string) observedCondition {
	t.Helper()
	for _, c := range b.Status.Conditions {
		if c.Type == name {
			return c
		}
	}
	t.Fatalf("missing %s condition for %s", name, b.UID)
	return observedCondition{}
}

func (s *service) ready(t *testing.T, uid string, generation int) resource {
	t.Helper()
	b := s.get(t, user(uid)+fmt.Sprintf("?waitForGeneration=%d&timeoutSeconds=150", generation))
	if b.Status.ObservedGeneration != generation || b.condition(t, "Ready").Status != "True" {
		t.Fatalf("%s generation %d not ready: %+v", uid, generation, b.Status.Conditions)
	}
	return b
}

func version(t *testing.T, b resource) uint64 {
	t.Helper()
	n, err := strconv.ParseUint(b.ResourceVersion, 10, 64)
	check(t, err)
	return n
}
