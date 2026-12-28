// Package gateway tests the scripts that decide what a gateway may do before OpenClaw starts.
package gateway

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

const (
	coach     = "octogee-alice-coach"
	project   = "octogee-alice-proj-app-coach"
	neighbor  = "octogee-bob-coach"
	unmatched = "octogee-unmatched-route"
)

type object = map[string]any

// home is one gateway's persisted OpenClaw directory.
type home struct {
	t   *testing.T
	dir string
	env []string
}

func newHome(t *testing.T, class, config string, env ...string) home {
	t.Helper()
	h := home{t, t.TempDir(), append([]string{"GATEWAY_CLASS=" + class}, env...)}
	h.write("openclaw.json", config)
	return h
}

func (h home) path(name string) string { return filepath.Join(h.dir, name) }

func (h home) write(name, content string) {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(name)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if err := os.WriteFile(h.path(name), []byte(content), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h home) read(name string) string {
	h.t.Helper()
	content, err := os.ReadFile(h.path(name))
	if err != nil {
		h.t.Fatal(err)
	}
	return string(content)
}

func (h home) missing(names ...string) {
	h.t.Helper()
	for _, name := range names {
		if _, err := os.Lstat(h.path(name)); !os.IsNotExist(err) {
			h.t.Errorf("%s exists (%v)", name, err)
		}
	}
}

func (h home) run(script string, env ...string) scripttest.Result {
	h.t.Helper()
	return h.runAt(scripttest.Path("gateway", script), env...)
}

func (h home) runAt(script string, env ...string) scripttest.Result {
	h.t.Helper()
	node, err := exec.LookPath("node")
	if err != nil {
		h.t.Fatal(err)
	}
	given := map[string]string{"OPENCLAW_DIR": h.dir, "HOME": h.path("home")}
	for _, setting := range slices.Concat(h.env, env) {
		name, value, _ := strings.Cut(setting, "=")
		given[name] = value
	}
	return scripttest.Script{Path: node, Args: []string{script}, Env: given}.Run(h.t)
}

// boot applies the class policy and returns the configuration OpenClaw would start with.
func (h home) boot(env ...string) object {
	h.t.Helper()
	h.run("apply-gateway-class-policy.mjs", env...).Succeeded(h.t)
	return decode[object](h.t, h.read("openclaw.json"))
}

// mode requires a file or directory with exactly these permissions.
func (h home) mode(name string, want fs.FileMode) {
	h.t.Helper()
	info, err := os.Stat(h.path(name))
	if err != nil {
		h.t.Error(err)
	} else if info.Mode().Perm() != want {
		h.t.Errorf("%s has mode %v, want %v", name, info.Mode(), want)
	}
}

// settled boots again and requires that nothing is left to change.
func (h home) settled(env ...string) {
	h.t.Helper()
	if result := h.run("apply-gateway-class-policy.mjs", env...).Succeeded(h.t); !strings.Contains(result.Stdout, "skipped: already-set") {
		h.t.Errorf("a second boot changed the configuration again: %s", result.Output())
	}
}

// refuses requires a failed boot that leaves the configuration as it was.
func (h home) refuses(reason string, env ...string) {
	h.t.Helper()
	before := h.read("openclaw.json")
	h.run("apply-gateway-class-policy.mjs", env...).Refused(h.t, reason)
	if h.read("openclaw.json") != before {
		h.t.Error("a refused boot changed the configuration")
	}
}

// sql runs statements against a SQLite file with the driver the scripts use and returns the last result.
func (h home) sql(name string, statements ...string) []object {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(name)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	command := exec.Command("node", append([]string{"-e", `
const db = new (require("node:sqlite").DatabaseSync)(process.argv[1]);
let rows = [];
for (const statement of process.argv.slice(2)) rows = db.prepare(statement).all();
db.close();
console.log(JSON.stringify(rows));`, h.path(name)}, statements...)...)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		h.t.Fatalf("%v: %s", err, stderr.String())
	}
	return decode[[]object](h.t, string(output))
}

func quote(text string) string { return "'" + strings.ReplaceAll(text, "'", "''") + "'" }

func encode(t *testing.T, value any) string {
	t.Helper()
	document, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(document)
}

func decode[T any](t *testing.T, document string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(document), &value); err != nil {
		t.Fatalf("%v: %s", err, document)
	}
	return value
}

// at follows space-separated keys and list positions. Anything missing is nil.
func at(value any, path string) any {
	found, _ := lookup(value, path)
	return found
}

func lookup(value any, path string) (found any, present bool) {
	for _, key := range strings.Fields(path) {
		switch parent := value.(type) {
		case object:
			if value, present = parent[key]; !present {
				return nil, false
			}
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil || index >= len(parent) {
				return nil, false
			}
			value = parent[index]
		default:
			return nil, false
		}
	}
	return value, true
}

func texts(value any) []string {
	var all []string
	items, _ := value.([]any)
	for _, item := range items {
		text, _ := item.(string)
		all = append(all, text)
	}
	return all
}

// wants compares the value at each path with JSON text. Empty text means absent.
func wants(t *testing.T, value any, want map[string]string) {
	t.Helper()
	for path, document := range want {
		got, present := lookup(value, path)
		if document == "" {
			if present {
				t.Errorf("%s is %s, want it absent", path, encode(t, got))
			}
			continue
		}
		if !reflect.DeepEqual(got, decode[any](t, document)) {
			t.Errorf("%s is %s, want %s", path, encode(t, got), document)
		}
	}
}

func contains(t *testing.T, value any, path string, members ...string) {
	t.Helper()
	for _, member := range members {
		if !slices.Contains(texts(at(value, path)), member) {
			t.Errorf("%s lacks %s", path, member)
		}
	}
}

func excludes(t *testing.T, value any, path string, members ...string) {
	t.Helper()
	for _, member := range members {
		if slices.Contains(texts(at(value, path)), member) {
			t.Errorf("%s has %s", path, member)
		}
	}
}

func template(t *testing.T, name string) object {
	t.Helper()
	content, err := os.ReadFile(scripttest.Path("gateway", name))
	if err != nil {
		t.Fatal(err)
	}
	return decode[object](t, string(content))
}
