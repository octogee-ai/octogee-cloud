package desktop

import (
	"encoding/json"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/nodetest"
	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const shipped = "desktop/rootfs/usr/share/omarchy/octo-desktop/"

func TestBrowserOpensTheDesk(t *testing.T) {
	t.Parallel()
	const page = "http://127.0.0.1:7777/desk"
	policy := parsed(t, scripttest.Path("desktop/image/rootfs/etc/chromium/policies/managed/octogee-desk.json"))
	if policy["HomepageLocation"] != page || policy["NewTabPageLocation"] != page || policy["HomepageIsNewTabPage"] != false {
		t.Errorf("the browser policy is %v", policy)
	}
	open := scripttest.Script{
		Path: installed(t, "bash"), Args: []string{scripttest.Path("desktop/rootfs/usr/local/bin/octo-desktop-browser")},
		Env:   map[string]string{"OCTO_CHROMIUM_EGRESS_PROXY": "1", "OCTO_CHROMIUM_NO_SANDBOX": "1"},
		Tools: fakes{"chromium": func(call) reply { return reply{} }},
	}
	open.Env["HOME"] = t.TempDir()
	nodetest.Write(t, filepath.Join(open.Env["HOME"], ".config/octogee/egress-mode"), "desktop", 0o600)
	started := open.Run(t).Succeeded(t).Calls
	if len(started) != 1 || !started[0].Has("--app="+page, "--remote-debugging-address=127.0.0.1", "--proxy-server=socks5://127.0.0.1:1080") {
		t.Errorf("started %v", started)
	}
}

// Python loads sitecustomize first. It stands in for the browser's debugging port, and its clock moves only while the script waits.
const browser = `
import io, json, os, time, urllib.request
offset, clock, pause = 0, time.monotonic, time.sleep
def sleep(seconds):
    global offset
    if seconds == 0.1: offset += 5
    else: pause(seconds)
def urlopen(url, timeout):
    if url != "http://127.0.0.1:9222/json/version": raise ValueError(url)
    if not os.environ["ENDPOINT"]: raise ConnectionRefusedError("no debugging port")
    return io.StringIO(json.dumps({"webSocketDebuggerUrl": os.environ["ENDPOINT"]}))
time.sleep, time.monotonic, urllib.request.urlopen = sleep, lambda: clock() + offset, urlopen
`

const websocket = `
import os, subprocess
class WebSocketConnectionClosedException(Exception): pass
class Connection:
    def send(self, text): subprocess.run(["browser", "send", text], check=True)
    def recv(self): return os.environ["REPLY"]
    def close(self, timeout): subprocess.run(["browser", "disconnect"], check=True)
def create_connection(endpoint, timeout, suppress_origin):
    subprocess.run(["browser", "connect", endpoint], check=True)
    return Connection()
`

func TestDesktopStopClosesTheBrowser(t *testing.T) {
	t.Parallel()
	const endpoint = "ws://127.0.0.1:9222/devtools/browser/fixture"
	modules := t.TempDir()
	nodetest.Write(t, filepath.Join(modules, "sitecustomize.py"), browser, 0o600)
	nodetest.Write(t, filepath.Join(modules, "websocket.py"), websocket, 0o600)
	for name, tc := range map[string]struct {
		running         int // exit code of the first look for the browser's processes
		stuck           bool
		endpoint, reply string
		refusal         string
		connects        bool
	}{
		"closes":             {0, false, endpoint, `{"id": 1, "result": {}}`, "", true},
		"closed connection":  {0, false, endpoint, "", "", true},
		"not running":        {1, false, "", "", "", false},
		"cannot look":        {2, false, endpoint, "", "could not inspect Chromium processes", false},
		"no debugging port":  {0, false, "", "", "no debugging port", false},
		"another host":       {0, false, "ws://192.0.2.10:9222/devtools/browser/fixture", "", "unexpected Chromium CDP endpoint", false},
		"refuses":            {0, false, endpoint, `{"id": 1, "error": {"message": "no"}}`, "Chromium rejected Browser.close", true},
		"does not terminate": {0, true, endpoint, `{"id": 1, "result": {}}`, "Chromium did not exit", true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			running := tc.running
			result := scripttest.Script{
				Path: python(t), Args: []string{"-B", scripttest.Path("desktop/rootfs/usr/local/bin/octo-desktop-stop")},
				Env: map[string]string{"PYTHONPATH": modules, "ENDPOINT": tc.endpoint, "REPLY": tc.reply},
				Tools: fakes{
					"pgrep": func(call) reply { return reply{Exit: running} },
					"browser": func(c call) reply {
						if c.Has("send") && !tc.stuck {
							running = 1
						}
						return reply{}
					},
				},
			}.Run(t)
			if tc.refusal == "" {
				result.Succeeded(t)
			} else {
				result.Refused(t, tc.refusal)
			}
			if !tc.connects {
				result.Never(t, "browser")
				return
			}
			result.Ordered(t, "browser connect "+endpoint, `browser send {"id": 1, "method": "Browser.close"}`, "browser disconnect")
		})
	}
}

func TestDeskPage(t *testing.T) {
	t.Parallel()
	path := nodetest.File(t, "desk.mjs", `
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import { registerHooks } from "node:module";
registerHooks({ resolve: (name, context, next) => next(name.startsWith("./") ? name.replace(/\.js$/, ".ts") : name, context) });
const [character, clock] = process.argv.slice(2);
const { DEFAULT_AGENT_LOOK, characterSvg } = await import(character);
const window = { console: { warn() {} } };
runInNewContext(readFileSync(clock, "utf8"), window);
const noon = new Date(Date.UTC(2026, 0, 1, 12));
const show = zone => window.octoDeskClock.clockText(noon, zone).replace(/\s/g, " ");
console.log(JSON.stringify({ character: characterSvg(DEFAULT_AGENT_LOOK), clocks: ["Asia/Tokyo", "America/Chicago", null, "Mars/Olympus"].map(show) }));
`)
	result := nodetest.Tool(t, path, scripttest.Script{
		Args: []string{"file://" + scripttest.Path("shared/types/agent-characters.ts"), scripttest.Path(shipped + "desk/desk-clock.js")},
		Env:  map[string]string{"TZ": "Europe/Paris", "LC_ALL": "en_US.UTF-8", "NODE_NO_WARNINGS": "1"},
	}).Succeeded(t)
	var got struct {
		Character string
		Clocks    []string
	}
	if err := json.Unmarshal([]byte(result.Stdout), &got); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(nodetest.Read(t, scripttest.Path(shipped+"desk/character.svg"))) != got.Character {
		t.Error("the Desk page ships another drawing than the app")
	}
	if want := []string{"9:00 PM", "6:00 AM", "1:00 PM", "1:00 PM"}; !slices.Equal(got.Clocks, want) {
		t.Errorf("the clock shows %q, want %q", got.Clocks, want)
	}
}

func TestVendoredShellPluginsHaveProvenance(t *testing.T) {
	t.Parallel()
	root := scripttest.Path(shipped + "plugins")
	recorded := parsed(t, filepath.Join(root, "provenance.json"))["plugins"].(map[string]any)
	var enabled []struct{ ID string }
	if err := json.Unmarshal([]byte(nodetest.Read(t, scripttest.Path(shipped+"shell-plugins.json"))), &enabled); err != nil {
		t.Fatal(err)
	}
	var vendored []string
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type()&fs.ModeSymlink != 0 {
			t.Errorf("%s is a symbolic link", path)
		}
		if entry.IsDir() && filepath.Dir(path) == root {
			vendored = append(vendored, entry.Name())
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]string, 0, len(enabled))
	for _, plugin := range enabled {
		ids = append(ids, plugin.ID)
	}
	if slices.Sort(ids); len(vendored) == 0 || !slices.Equal(vendored, slices.Sorted(maps.Keys(recorded))) || !slices.Equal(vendored, ids) {
		t.Errorf("ships %v, records %v, enables %v", vendored, slices.Sorted(maps.Keys(recorded)), ids)
	}
	commit := regexp.MustCompile(`^[0-9a-f]{40}$`)
	for _, id := range vendored {
		record, _ := recorded[id].(map[string]any)
		revision, _ := record["commit"].(string)
		if !commit.MatchString(revision) || record["license"] != "MIT" || !strings.Contains(nodetest.Read(t, filepath.Join(root, id, "LICENSE")), "MIT License") {
			t.Errorf("%s comes from %v", id, record)
		}
		if manifest := parsed(t, filepath.Join(root, id, "manifest.json")); manifest["id"] != id {
			t.Errorf("%s calls itself %v", id, manifest["id"])
		}
	}
}

func TestRegistryCredentialHelper(t *testing.T) {
	t.Parallel()
	scripttest.Script{Path: python(t), Args: []string{"-B", "-m", "unittest", "test_registry_credentials", "test_pipeline.GatewayPreloadTests"}, Dir: scripttest.Path("desktop/image")}.Run(t).Succeeded(t)
}

func TestAcceptanceWaitsForTheCompositorConfig(t *testing.T) {
	t.Parallel()
	const broken = "workspace-modes.lua:543: unknown field"
	script := function(t, "desktop/acceptance/familiar-desktop.sh", "config_errors", `config_errors "a switch"`)
	nodetest.Write(t, script, "fail() { echo \"$*\" >&2; exit 1; }\n"+nodetest.Read(t, script), 0o600)
	for name, tc := range map[string]struct {
		report string
		reads  int // reads that still report
		want   int
	}{"clean": {"", 0, 1}, "clean in words": {"no errors", 99, 1}, "settles": {broken, 3, 4}, "broken": {broken, 99, 20}} {
		reads := 0
		result := scripttest.Script{Path: script, Tools: fakes{
			"sleep": func(call) reply { return reply{} },
			"hyprctl": func(call) reply {
				if reads++; reads > tc.reads {
					return reply{}
				}
				return scripttest.Out(tc.report + "\n")
			},
		}}.Run(t)
		if name == "broken" {
			result.Refused(t, "after a switch: "+broken)
		} else {
			result.Succeeded(t)
		}
		if reads != tc.want {
			t.Errorf("%s: read %d times, want %d", name, reads, tc.want)
		}
	}
}

func TestComputerAcceptance(t *testing.T) {
	t.Parallel()
	const window = `{"windowRef": "w1", "title": "Example Domain - Chromium"}`
	for name, tc := range map[string]struct {
		tree, state, fail string
		exit              int
		report            string
		points            bool
	}{
		"accepts":           {`[` + window + `]`, `{"details": {}, "observation": {"elements": [{"role": "link"}]}}`, "", 0, "accessibility elements=1", true},
		"input fails":       {`[` + window + `]`, `{}`, `"key"`, 42, "", false},
		"window not listed": {`[]`, `{}`, "", 1, "does not list the Chromium window", false},
		"no elements":       {`[` + window + `]`, `{"details": {"degraded": true}, "observation": {}}`, "", 1, "has no accessibility elements", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			executions := map[string]bool{}
			var actions []string
			payload := func(value string) reply { return scripttest.Out(`{"payload": ` + value + `}`) }
			result := scripttest.Script{
				Path: "desktop/acceptance/native-computer.sh", Env: map[string]string{"OPENCLAW_GATEWAY_TOKEN": "gateway secret"},
				Tools: fakes{
					"cat":  func(call) reply { return scripttest.Out("execution-1\n") },
					"curl": func(call) reply { return scripttest.Out(`[{"class": "chromium", "title": "Example Domain"}]`) },
					"openclaw": func(c call) reply {
						if strings.Contains(c.String(), "gateway secret") || c.Getenv("OPENCLAW_GATEWAY_PASSWORD") != "gateway secret" {
							t.Errorf("wrong credentials: %s", c)
						}
						if c.Has("nodes status") {
							return scripttest.Out(`{"nodes": [{"nodeId": "node", "displayName": "octogee-desktop", "paired": true, "commands": ["computer.act", "screen.snapshot"]}]}`)
						}
						var params struct{ ExecutionID, Action, WindowRef string }
						if err := json.Unmarshal([]byte(c.Flag("--params")), &params); err != nil {
							t.Error(err)
						}
						executions[params.ExecutionID] = true
						if c.Has("screen.snapshot") {
							return payload(`{"displayFrameId": "frame", "width": 1440, "height": 900}`)
						}
						actions = append(actions, params.Action)
						switch {
						case tc.fail != "" && strings.Contains(c.Flag("--params"), tc.fail):
							return reply{Exit: tc.exit}
						case params.Action == "get_accessibility_tree":
							return payload(`{"details": {"windows": ` + tc.tree + `}}`)
						case params.Action == "list_windows":
							return payload(`{"details": {"windows": [` + window + `]}}`)
						case params.Action == "get_window_state" && params.WindowRef == "w1":
							return payload(tc.state)
						}
						return payload(`{}`)
					},
				},
			}.Run(t)
			if result.Exit != tc.exit || !strings.Contains(result.Stdout, tc.report) {
				t.Errorf("exit %d without %q:\n%s", result.Exit, tc.report, result.Output())
			}
			if len(executions) != 1 || actions[len(actions)-1] != "__close_execution" {
				t.Errorf("used the executions %v and ended with %v", executions, actions)
			}
			if points := slices.Contains(actions, "left_click"); points != tc.points {
				t.Errorf("clicked: %t, after %v", points, actions)
			}
		})
	}
}
