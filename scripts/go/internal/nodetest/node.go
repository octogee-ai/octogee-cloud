// Package nodetest runs the repository's Node tools for tests written in Go.
package nodetest

import (
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/scripts/go/internal/scripttest"
)

// Binary is the installed node, which a fake "node" on PATH does not replace.
func Binary(t testing.TB) string {
	t.Helper()
	path, err := exec.LookPath("node")
	if err != nil {
		t.Fatal(err)
	}
	return path
}

// Tool runs one Node script of the repository against fake commands.
func Tool(t testing.TB, path string, run scripttest.Script) scripttest.Result {
	t.Helper()
	if !filepath.IsAbs(path) {
		path = scripttest.Path(path)
	}
	entrypoint, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	// A race build sleeps a second before it exits, and every fake command is one.
	environment := map[string]string{"GORACE": "atexit_sleep_ms=0"}
	maps.Copy(environment, run.Env)
	run.Path, run.Env, run.Args = Binary(t), environment, append([]string{entrypoint}, run.Args...)
	return run.Run(t)
}

// Preload returns the NODE_OPTIONS value that runs source before the tool.
func Preload(t testing.TB, source string) string {
	t.Helper()
	return "--import=" + File(t, "preload.mjs", source)
}

// File writes content to a new temporary directory and returns its path.
func File(t testing.TB, name, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	Write(t, path, content, 0o600)
	return path
}

func Write(t testing.TB, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

func Read(t testing.TB, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func JSON(t testing.TB, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}

func Decode[T any](t testing.TB, text string) T {
	t.Helper()
	var value T
	if err := json.Unmarshal([]byte(text), &value); err != nil {
		t.Fatalf("%v in %s", err, text)
	}
	return value
}
