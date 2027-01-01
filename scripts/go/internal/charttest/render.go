// Package charttest renders the platform's Helm charts and reads the resulting objects.
package charttest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

type Object map[string]any

type Objects []Object

// Render describes one helm template call. Later entries of Values win, and Set wins over Values.
type Render struct {
	Chart     string
	Release   string
	Namespace string
	Values    []string
	Set       map[string]string
	SetString map[string]string
	Upgrade   bool
}

func Root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "../../../..")
}

type result struct {
	stdout, stderr string
	err            error
	objects        func() (Objects, error)
}

var renders sync.Map

func (r Render) run(t testing.TB) result {
	t.Helper()
	args := []string{"template", r.Release, r.Chart, "--namespace", r.Namespace}
	if r.Upgrade {
		args = append(args, "--is-upgrade")
	}
	for _, flag := range []struct {
		name   string
		values map[string]string
	}{{"--set", r.Set}, {"--set-string", r.SetString}} {
		keys := make([]string, 0, len(flag.values))
		for key := range flag.values {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		for _, key := range keys {
			args = append(args, flag.name, key+"="+flag.values[key])
		}
	}
	once, _ := renders.LoadOrStore(strings.Join(append(args, r.Values...), "\x00"), sync.OnceValue(func() result {
		dir, err := os.MkdirTemp("", "chart-values-")
		if err != nil {
			return result{err: err}
		}
		defer os.RemoveAll(dir)
		for i, values := range r.Values {
			file := filepath.Join(dir, strconv.Itoa(i)+".yaml")
			if err := os.WriteFile(file, []byte(values), 0o600); err != nil {
				return result{err: err}
			}
			args = append(args, "--values", file)
		}
		var stdout, stderr bytes.Buffer
		cmd := exec.Command("helm", args...)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err = cmd.Run()
		return result{stdout.String(), stderr.String(), err, sync.OnceValues(func() (Objects, error) { return parse(stdout.String()) })}
	}))
	out := once.(func() result)()
	var exit *exec.ExitError
	if out.err != nil && !errors.As(out.err, &exit) {
		t.Fatalf("run helm: %v", out.err)
	}
	return out
}

// Text returns the rendered manifests as Helm printed them.
func (r Render) Text(t testing.TB) string {
	t.Helper()
	out := r.run(t)
	if out.err != nil {
		t.Fatalf("helm template failed:\n%s", out.stderr)
	}
	return out.stdout
}

// Objects returns the rendered objects, which the caller may change.
func (r Render) Objects(t testing.TB) Objects {
	t.Helper()
	r.Text(t)
	parsed, err := r.run(t).objects()
	if err != nil {
		t.Fatal(err)
	}
	objects := make(Objects, len(parsed))
	for i, object := range parsed {
		objects[i] = plain(object).(map[string]any)
	}
	return objects
}

// Refused checks that the chart does not render and that the reason names every given text.
func (r Render) Refused(t testing.TB, reasons ...string) {
	t.Helper()
	out := r.run(t)
	if out.err == nil {
		t.Errorf("the chart rendered, want a refusal naming %q", reasons)
		return
	}
	for _, reason := range reasons {
		if !strings.Contains(out.stderr, reason) {
			t.Errorf("refusal does not name %q:\n%s", reason, out.stderr)
		}
	}
}

func Parse(t testing.TB, manifests string) Objects {
	t.Helper()
	objects, err := parse(manifests)
	if err != nil {
		t.Fatal(err)
	}
	return objects
}

func parse(manifests string) (Objects, error) {
	var objects Objects
	decoder := yaml.NewDecoder(strings.NewReader(manifests))
	for {
		var document yaml.Node
		err := decoder.Decode(&document)
		if errors.Is(err, io.EOF) {
			return objects, nil
		}
		if err != nil {
			return nil, fmt.Errorf("parse manifests: %w", err)
		}
		value, err := decode(&document)
		if err != nil {
			return nil, fmt.Errorf("parse manifests: %w", err)
		}
		if object, ok := value.(map[string]any); ok {
			objects = append(objects, object)
		}
	}
}

// decode keeps the last value of a repeated key, as Helm does when it installs a manifest.
func decode(node *yaml.Node) (any, error) {
	switch node.Kind {
	case yaml.DocumentNode:
		return decode(node.Content[0])
	case yaml.MappingNode:
		object := make(map[string]any, len(node.Content)/2)
		for i := 0; i < len(node.Content); i += 2 {
			value, err := decode(node.Content[i+1])
			if err != nil {
				return nil, err
			}
			object[node.Content[i].Value] = value
		}
		return object, nil
	case yaml.SequenceNode:
		items := make([]any, len(node.Content))
		for i, item := range node.Content {
			value, err := decode(item)
			if err != nil {
				return nil, err
			}
			items[i] = value
		}
		return items, nil
	}
	var value any
	err := node.Decode(&value)
	return value, err
}

func (o Object) Kind() string { return Text(o, "kind") }
func (o Object) Name() string { return Text(o, "metadata.name") }

func (o Objects) Kind(kind string) Objects {
	var found Objects
	for _, object := range o {
		if object.Kind() == kind {
			found = append(found, object)
		}
	}
	return found
}

// Find returns the named object, or nil. The name may be qualified as namespace/name.
func (o Objects) Find(kind, name string) Object {
	namespace, bare, qualified := strings.Cut(name, "/")
	if !qualified {
		bare = name
	}
	for _, object := range o.Kind(kind) {
		if object.Name() == bare && (!qualified || Text(object, "metadata.namespace") == namespace) {
			return object
		}
	}
	return nil
}

func (o Objects) Get(t testing.TB, kind, name string) Object {
	t.Helper()
	object := o.Find(kind, name)
	if object == nil {
		t.Fatalf("no %s %s rendered", kind, name)
	}
	return object
}

// At follows a dotted path of map keys and list indexes. A missing step yields nil.
// A key that contains dots is written in brackets: metadata.annotations[example.com/key].
func At(value any, path string) any {
	for path != "" {
		var key string
		if strings.HasPrefix(path, "[") {
			key, path, _ = strings.Cut(path[1:], "]")
		} else if end := strings.IndexAny(path, ".["); end >= 0 {
			key, path = path[:end], path[end:]
		} else {
			key, path = path, ""
		}
		path = strings.TrimPrefix(path, ".")
		switch node := value.(type) {
		case Object:
			value = node[key]
		case map[string]any:
			value = node[key]
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil || index >= len(node) {
				return nil
			}
			value = node[index]
		default:
			return nil
		}
	}
	return value
}

func Text(value any, path string) string {
	found := At(value, path)
	if found == nil {
		return ""
	}
	return fmt.Sprint(found)
}

func List(value any, path string) []Object {
	items, _ := At(value, path).([]any)
	objects := make([]Object, 0, len(items))
	for _, item := range items {
		switch object := item.(type) {
		case Object:
			objects = append(objects, object)
		case map[string]any:
			objects = append(objects, object)
		}
	}
	return objects
}

func YAML(t testing.TB, text string) any {
	t.Helper()
	var value any
	if err := yaml.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("parse %q: %v", text, err)
	}
	return value
}

func plain(value any) any {
	switch node := value.(type) {
	case Object:
		return plain(map[string]any(node))
	case map[string]any:
		out := make(map[string]any, len(node))
		for key, item := range node {
			out[key] = plain(item)
		}
		return out
	case []any:
		out := make([]any, len(node))
		for i, item := range node {
			out[i] = plain(item)
		}
		return out
	}
	return value
}

// Equal compares a rendered value with the YAML text the test expects. Empty text means absent.
func Equal(t testing.TB, label string, got any, want string) {
	t.Helper()
	if expected := YAML(t, want); !reflect.DeepEqual(plain(got), expected) {
		t.Errorf("%s = %s\nwant %s", label, dump(got), dump(expected))
	}
}

// Includes checks that a rendered list holds each item the test names in YAML.
func Includes(t testing.TB, label string, list any, wants ...string) {
	t.Helper()
	items, _ := plain(list).([]any)
	for _, want := range wants {
		expected := YAML(t, want)
		if !slices.ContainsFunc(items, func(item any) bool { return reflect.DeepEqual(item, expected) }) {
			t.Errorf("%s lacks %s\ngot %s", label, dump(expected), dump(list))
		}
	}
}

func dump(value any) string {
	text, err := yaml.Marshal(plain(value))
	if err != nil {
		return fmt.Sprint(value)
	}
	return strings.TrimSpace(string(text))
}
