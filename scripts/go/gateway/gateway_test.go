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
	"sync"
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

var (
	supervisorBuildDir  string
	buildSupervisorOnce = sync.OnceValues(func() (string, error) {
		dir, err := os.MkdirTemp("", "octogee-supervisor-test-")
		if err != nil {
			return "", err
		}
		bin := filepath.Join(dir, "octogee-supervisor")
		cmd := exec.Command("go", "build", "-o", bin, ".")
		cmd.Dir = scripttest.Path("gateway-supervisor", "go")
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := cmd.CombinedOutput(); err != nil {
			_ = os.RemoveAll(dir)
			return "", &buildError{msg: string(out), err: err}
		}
		supervisorBuildDir = dir
		return bin, nil
	})
)

func TestMain(m *testing.M) {
	code := m.Run()
	if supervisorBuildDir != "" {
		_ = os.RemoveAll(supervisorBuildDir)
	}
	os.Exit(code)
}

type buildError struct {
	msg string
	err error
}

func (e *buildError) Error() string { return e.err.Error() + ": " + e.msg }

func supervisorBinary(t *testing.T) string {
	t.Helper()
	bin, err := buildSupervisorOnce()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func (h home) run(subcommand string, env ...string) scripttest.Result {
	h.t.Helper()
	return h.runBinary(supervisorBinary(h.t), []string{subcommand}, env...)
}

func (h home) runBinary(binary string, args []string, env ...string) scripttest.Result {
	h.t.Helper()
	given := map[string]string{
		"OPENCLAW_DIR": h.dir,
		"HOME":         h.path("home"),
		"PATH":         "/usr/bin:/bin",
	}
	for _, setting := range slices.Concat(h.env, env) {
		name, value, _ := strings.Cut(setting, "=")
		given[name] = value
	}
	return scripttest.Script{Path: binary, Args: args, Env: given}.Run(h.t)
}

// boot applies the class policy and returns the configuration OpenClaw would start with.
func (h home) boot(env ...string) object {
	h.t.Helper()
	h.run("apply-gateway-class-policy", env...).Succeeded(h.t)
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
	if result := h.run("apply-gateway-class-policy", env...).Succeeded(h.t); !strings.Contains(result.Stdout, "skipped: already-set") {
		h.t.Errorf("a second boot changed the configuration again: %s", result.Output())
	}
}

// refuses requires a failed boot that leaves the configuration as it was.
func (h home) refuses(reason string, env ...string) {
	h.t.Helper()
	before := h.read("openclaw.json")
	h.run("apply-gateway-class-policy", env...).Refused(h.t, reason)
	if h.read("openclaw.json") != before {
		h.t.Error("a refused boot changed the configuration")
	}
}

// sql runs statements against a SQLite file and returns the last statement's rows.
func (h home) sql(name string, statements ...string) []object {
	h.t.Helper()
	if err := os.MkdirAll(filepath.Dir(h.path(name)), 0o755); err != nil {
		h.t.Fatal(err)
	}
	if len(statements) == 0 {
		return []object{}
	}
	const sentinel = `[{"__s":"__OCTOGEE_TEST_RESULT__"}]`
	var script strings.Builder
	for _, stmt := range statements[:len(statements)-1] {
		script.WriteString(stmt)
		if !strings.HasSuffix(strings.TrimSpace(stmt), ";") {
			script.WriteString(";")
		}
		script.WriteString("\n")
	}
	script.WriteString("SELECT '__OCTOGEE_TEST_RESULT__' AS __s;\n")
	last := statements[len(statements)-1]
	script.WriteString(last)
	if !strings.HasSuffix(strings.TrimSpace(last), ";") {
		script.WriteString(";")
	}
	script.WriteString("\n")

	command := exec.Command("/usr/bin/sqlite3", "-bail", "-batch", "-json", "-init", "/dev/null", h.path(name))
	command.Stdin = strings.NewReader(script.String())
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		h.t.Fatalf("%v: %s", err, stderr.String())
	}
	text := string(output)
	idx := strings.Index(text, sentinel)
	if idx < 0 {
		h.t.Fatalf("missing sqlite3 sentinel in %q", text)
	}
	after := strings.TrimSpace(text[idx+len(sentinel):])
	if after == "" {
		return []object{}
	}
	return decode[[]object](h.t, after)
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
