package gateway

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// The desktop's OpenClaw: every command goes to the test first, and "node run" serves until the identity is published.
const openclaw = `#!/bin/bash
client "$@" || exit $?
[ "$1 $2" = "node run" ] || exit 0
while [ ! -s "$OCTOGEE_DESKTOP_NODE_IDENTITY_PATH" ]; do /bin/sleep 0.01; done
client published "$(cat "$OCTOGEE_DESKTOP_NODE_IDENTITY_PATH")"
[ -n "$STOP" ] || exit 0
exec > /dev/null 2>&1
trap '/bin/sleep 0.3; client stopped; exit 0' TERM
kill -TERM "$PPID"
while :; do /bin/sleep 0.01; done
`

type desktopNode struct {
	home, runtime, identity string
	env                     map[string]string
	tools                   map[string]func(scripttest.Call) scripttest.Reply
}

func newDesktopNode(t *testing.T) *desktopNode {
	base, runtime := t.TempDir(), t.TempDir()
	for _, name := range []string{"bash", "cat", "chmod", "find", "grep", "head", "ls", "mkdir", "node", "rm"} {
		path, err := exec.LookPath(name)
		if err == nil {
			err = os.Symlink(path, filepath.Join(base, name))
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	nodetest.Write(t, filepath.Join(base, "openclaw"), openclaw, 0o700)
	nodetest.Write(t, filepath.Join(runtime, "wayland-1"), "", 0o600)
	n := &desktopNode{home: t.TempDir(), runtime: runtime, identity: nodetest.File(t, "identity.json", `{"deviceId": "stale"}`)}
	key := []byte(strings.Repeat("k", 32))
	fingerprint := sha256.Sum256(key)
	public := encode(t, object{"deviceId": hex.EncodeToString(fingerprint[:]), "publicKey": base64.RawURLEncoding.EncodeToString(key)})
	quiet := func(scripttest.Call) scripttest.Reply { return scripttest.Reply{} }
	n.env = map[string]string{
		"PATH": base, "HOME": n.home, "XDG_RUNTIME_DIR": runtime, "OCTOGEE_DESKTOP_NODE_NAME": "test-desktop",
		"OCTOGEE_DESKTOP_NODE_IDENTITY_PATH": n.identity, "OPENCLAW_GATEWAY_PASSWORD": "fixture",
	}
	n.tools = map[string]func(scripttest.Call) scripttest.Reply{
		"curl": quiet, "sleep": quiet, "wtype": quiet, "xdotool": quiet, "xdpyinfo": quiet, "dbus-send": quiet,
		"client": func(c scripttest.Call) scripttest.Reply {
			if info, err := os.Stat(filepath.Join(n.home, ".openclaw")); err != nil || info.Mode().Perm() != 0o700 {
				t.Errorf("OpenClaw found its state with mode %v, %v", info.Mode(), err)
			}
			if c.Getenv("OPENCLAW_NO_AUTO_UPDATE") != "1" {
				t.Error("OpenClaw may update itself")
			}
			if c.Has("node identity") {
				return scripttest.Out(public)
			}
			if c.Has("published") && c.Args[1] != strings.TrimSpace(public) {
				t.Errorf("published %s", c.Args[1])
			}
			return scripttest.Reply{}
		},
	}
	return n
}

// boot starts the node and checks that no identity outlives it.
func (n *desktopNode) boot(t *testing.T) scripttest.Result {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	result := scripttest.Script{Path: bash, Args: []string{scripttest.Path("gateway/desktop-node.sh")}, Env: n.env, Tools: n.tools}.Run(t)
	if _, err := os.Stat(n.identity); !os.IsNotExist(err) {
		t.Error("an identity remains after the node stopped")
	}
	return result
}

func TestDesktopNodeConnectsToItsSession(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		env    map[string]string
		config string
		bus    string
	}{
		"Wayland": {nil, "", "unix:path=RUNTIME/bus"},
		"X11":     {map[string]string{"GATEWAY_COMPUTER_DESKTOP": "x11", "DBUS_SESSION_BUS_ADDRESS": "unix:path=/tmp/session"}, "", "unix:path=/tmp/session"},
		"earlier configuration": {nil, `{"plugins": {"entries": {"cua-computer": {"enabled": false}}}, "nodeHost": {"browserProxy": {"enabled": true}}}`,
			"unix:path=RUNTIME/bus"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newDesktopNode(t)
			for name, value := range tc.env {
				n.env[name] = value
			}
			path := filepath.Join(n.home, ".openclaw/openclaw.json")
			if tc.config != "" {
				nodetest.Write(t, path, tc.config, 0o600)
				if err := os.Chmod(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			waits := 2
			n.tools["dbus-send"] = func(scripttest.Call) scripttest.Reply {
				waits--
				return scripttest.Reply{Exit: max(0, min(1, waits+1))}
			}
			result := n.boot(t).Succeeded(t)
			result.Ordered(t, "dbus-send", "dbus-send", "dbus-send --session", "client doctor --lint", "client node run --host 127.0.0.1 --port 18789 --display-name test-desktop", "client published")
			bus := strings.ReplaceAll(tc.bus, "RUNTIME", n.runtime)
			for _, c := range result.Matching("org.a11y.Bus") {
				if c.Getenv("DBUS_SESSION_BUS_ADDRESS") != bus {
					t.Errorf("asked %s", c.Getenv("DBUS_SESSION_BUS_ADDRESS"))
				}
			}
			if c := result.Matching("client node run")[0]; c.Getenv("DBUS_SESSION_BUS_ADDRESS") != bus || c.Getenv("DISPLAY") != ":0" {
				t.Errorf("the node uses %s and display %s", c.Getenv("DBUS_SESSION_BUS_ADDRESS"), c.Getenv("DISPLAY"))
			}
			wants(t, decode[any](t, nodetest.Read(t, path)), map[string]string{
				"nodeHost browserProxy enabled": "false", "plugins entries cua-computer enabled": "true",
				"desktop host": `{"enabled": true, "managed": false, "port": 5901, "passwordFile": "` + n.runtime + `/octogee-openclaw-vnc/password"}`,
			})
		})
	}
}

func TestDesktopNodeRefusesToServe(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		missing, fail, reason string
		exit                  int
	}{
		"no keyboard input":    {"wtype", "", "wtype is required", 1},
		"no accessibility bus": {"dbus-send", "", "dbus-send is required", 1},
		"no computer driver":   {"", "doctor", "driver unavailable", 23},
		"no identity":          {"", "node identity", "native public identity was not available", 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			n := newDesktopNode(t)
			delete(n.tools, tc.missing)
			client := n.tools["client"]
			n.tools["client"] = func(c scripttest.Call) scripttest.Reply {
				if tc.fail != "" && c.Has(tc.fail) {
					return scripttest.Reply{Exit: 23, Stderr: "driver unavailable\n"}
				}
				return client(c)
			}
			result := n.boot(t).Refused(t, tc.reason)
			if result.Exit != tc.exit {
				t.Errorf("exit %d, want %d", result.Exit, tc.exit)
			}
			result.Never(t, "client published")
			if tc.fail != "node identity" {
				result.Never(t, "client node run")
			}
		})
	}
}

func TestDesktopNodeStopsWithItsContainer(t *testing.T) {
	t.Parallel()
	n := newDesktopNode(t)
	n.env["STOP"] = "1"
	result := n.boot(t)
	if result.Exit != 143 || len(result.Matching("client stopped")) != 1 {
		t.Errorf("exit %d after %v", result.Exit, result.Calls)
	}
}

func TestDesktopNodeRunsTheVersionOfItsImage(t *testing.T) {
	t.Parallel()
	saved := func(n *desktopNode) string { return filepath.Join(n.home, ".openclaw/node-runtime") }
	n := newDesktopNode(t)
	nodetest.Write(t, filepath.Join(saved(n), "releases/9999.1.1/lib/openclaw"), "", 0o600)
	if err := os.Symlink(filepath.Join(saved(n), "releases/9999.1.1"), filepath.Join(saved(n), "current")); err != nil {
		t.Fatal(err)
	}
	for _, state := range []string{"saved by an update", "empty mount"} {
		n.boot(t).Succeeded(t)
		if entries, err := os.ReadDir(saved(n)); err != nil || len(entries) != 0 {
			t.Errorf("%s: left %v, %v", state, entries, err)
		}
	}

	if os.Getuid() == 0 {
		t.Skip("root can remove every file")
	}
	nodetest.Write(t, filepath.Join(saved(n), "current"), "", 0o600)
	if err := os.Chmod(saved(n), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(saved(n), 0o700) })
	result := n.boot(t).Refused(t, "failed to remove the saved OpenClaw runtime")
	if slices.ContainsFunc(result.Calls, func(c scripttest.Call) bool { return c.Tool == "client" }) {
		t.Errorf("started %v", result.Calls)
	}
}
