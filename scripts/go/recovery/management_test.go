// Package recovery tests the driver that the Fleet controller runs inside a gateway pod.
package recovery

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

type object = map[string]any

const (
	nonce   = "nonce-1"
	healthy = `{"version":1,"attemptId":"attempt-1","bootId":"boot-1","health":true}`

	// podPackages lets the driver find the packages that the gateway image installs under /octogee/scripts.
	podPackages = `const module_ = require("node:module"), { createRequire } = module_;
module_.createRequire = (from) => createRequire(from === "/octogee/scripts/package.json" ? __dirname + "/package.json" : from);
module_.syncBuiltinESMExports();`
)

// gateway answers like OpenClaw. A test replaces the parts it breaks.
type gateway struct {
	challenge, hello any
	refuse, hangUp   string
	ready            int
	restart          object

	mu       sync.Mutex
	received map[string]object
	hungUp   time.Time
}

func (g *gateway) request(method string) (params object, asked bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	params, asked = g.received[method]
	return params, asked
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/healthz":
		return
	case "/readyz":
		w.WriteHeader(g.ready)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	send := func(frame any) { _ = wsjson.Write(r.Context(), conn, frame) }
	send(object{"type": "event", "event": "connect.challenge", "payload": object{"nonce": g.challenge}})
	for {
		var request struct {
			Type, ID, Method string
			Params           object
		}
		if wsjson.Read(r.Context(), conn, &request) != nil || request.Type != "req" {
			return
		}
		g.mu.Lock()
		g.received[request.Method] = request.Params
		if request.Method == g.hangUp {
			g.hungUp = time.Now()
		}
		g.mu.Unlock()
		if request.Method == g.hangUp {
			return
		}
		send(object{"type": "event", "event": "tick"})
		send(object{"type": "res", "id": "another request", "ok": false})
		payload := map[string]any{"connect": g.hello, "health": object{}, "gateway.restart.request": g.restart}[request.Method]
		send(object{"type": "res", "id": request.ID, "ok": request.Method != g.refuse, "payload": payload, "error": object{"code": "NO", "message": "no"}})
	}
}

func write(t *testing.T, path string, value any) {
	t.Helper()
	content, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		t.Fatal(err)
	}
}

func drive(t *testing.T, g *gateway, args ...string) scripttest.Result {
	t.Helper()
	server := httptest.NewServer(g)
	defer server.Close()
	port, err := strconv.Atoi(server.URL[strings.LastIndex(server.URL, ":")+1:])
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.MkdirAll(dir+"/node_modules/@octogee", 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"ws": "gateway/bundled-extensions/octogee-identity-tools/node_modules/ws", "@octogee/shared": "shared"} {
		if err := os.Symlink(scripttest.Path(target), filepath.Join(dir, "node_modules", link)); err != nil {
			t.Fatal(err)
		}
	}
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	publicDER, err := x509.MarshalPKIXPublicKey(public)
	if err != nil {
		t.Fatal(err)
	}
	privateDER, err := x509.MarshalPKCS8PrivateKey(private)
	if err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/package.json", object{})
	write(t, dir+"/openclaw.json", object{"gateway": object{"port": port, "auth": object{"token": "gateway-token"}}})
	write(t, dir+"/device.json", object{
		"deviceId":     "provisioner",
		"publicKeyPem": string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: publicDER})), "privateKeyPem": string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privateDER})),
	})
	if err := os.WriteFile(dir+"/packages.cjs", []byte(podPackages), 0o600); err != nil {
		t.Fatal(err)
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	g.received = map[string]object{}
	return scripttest.Script{
		Path: node,
		Args: append([]string{"-r", dir + "/packages.cjs", scripttest.Path("fleet-controller/go/internal/controller/recovery/management.cjs"), "attempt-1"}, args...),
		Env:  map[string]string{"OPENCLAW_CONFIG_PATH": dir + "/openclaw.json", "OCTOGEE_PROVISIONER_IDENTITY_PATH": dir + "/device.json"},
	}.Run(t)
}

func running() *gateway {
	return &gateway{
		challenge: nonce, hello: object{"server": object{"bootId": "boot-1"}}, ready: http.StatusOK,
		restart: object{"ok": true, "status": "scheduled", "restart": object{"ok": true}},
	}
}

func TestManagementDriverProvesHealthOverAnAuthenticatedConnection(t *testing.T) {
	t.Parallel()
	g := running()
	if result := drive(t, g).Succeeded(t); result.Stdout != healthy {
		t.Errorf("printed %s", result.Stdout)
	}
	params, _ := g.request("connect")
	connect, _ := json.Marshal(params)
	for _, want := range []string{`"nonce":"` + nonce + `"`, `"token":"gateway-token"`, `"role":"operator"`, `"scopes":["operator.admin"]`} {
		if !strings.Contains(string(connect), want) {
			t.Errorf("connect lacks %s: %s", want, connect)
		}
	}
	if _, asked := g.request("gateway.restart.request"); asked {
		t.Error("a health check asked for a restart")
	}
}

func TestManagementDriverRestartsOnlyTheBootItObserved(t *testing.T) {
	t.Parallel()
	later, earlier := strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10), "1"
	g := running()
	if result := drive(t, g, "restart", "boot-1", later).Succeeded(t); result.Stdout != `{"version":1,"attemptId":"attempt-1","beforeBootId":"boot-1","requested":true}` {
		t.Errorf("printed %s", result.Stdout)
	}
	if request, _ := g.request("gateway.restart.request"); request["reason"] != "octogee.runtime-restart" || request["skipDeferral"] != true {
		t.Errorf("asked for %v", request)
	}
	for name, args := range map[string][]string{"another boot": {"restart", "boot-2", later}, "after the deadline": {"restart", "boot-1", earlier}, "another command": {"stop", "boot-1", later}} {
		g := running()
		drive(t, g, args...).Refused(t, "management health unconfirmed")
		if _, asked := g.request("gateway.restart.request"); asked {
			t.Errorf("%s: restarted", name)
		}
	}
	g = running()
	g.restart["status"] = "ignored"
	drive(t, g, "restart", "boot-1", later).Refused(t, "management health unconfirmed")
}

func TestManagementDriverRefusesAnUnprovenGateway(t *testing.T) {
	t.Parallel()
	for name, broken := range map[string]func(*gateway){
		"blank challenge":            func(g *gateway) { g.challenge = "" },
		"challenge without a string": func(g *gateway) { g.challenge = 7 },
		"refused connection":         func(g *gateway) { g.refuse = "connect" },
		"closed during connect":      func(g *gateway) { g.hangUp = "connect" },
		"no boot identity":           func(g *gateway) { g.hello = object{} },
		"not ready":                  func(g *gateway) { g.ready = http.StatusServiceUnavailable },
		"refused health":             func(g *gateway) { g.refuse = "health" },
		"closed during health":       func(g *gateway) { g.hangUp = "health" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			g := running()
			broken(g)
			if result := drive(t, g).Refused(t, "management health unconfirmed"); result.Stdout != "" {
				t.Errorf("printed %s", result.Stdout)
			}
			g.mu.Lock()
			defer g.mu.Unlock()
			if g.hangUp != "" && (g.hungUp.IsZero() || time.Since(g.hungUp) > 5*time.Second) {
				t.Error("the driver did not notice that the gateway hung up")
			}
		})
	}
}
