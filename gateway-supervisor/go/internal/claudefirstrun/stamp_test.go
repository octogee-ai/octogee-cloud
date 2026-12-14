package claudefirstrun

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStamp(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude.json")
	executable := filepath.Join(home, "fixture")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	stamp := func(dir, bin, want string) {
		t.Helper()
		got, err := Stamp(t.Context(), home, dir, bin)
		check(err)
		if got != want {
			t.Fatalf("got %s, want %s", got, want)
		}
	}
	read := func() map[string]json.RawMessage {
		t.Helper()
		raw, err := os.ReadFile(path)
		check(err)
		var prefs map[string]json.RawMessage
		check(json.Unmarshal(raw, &prefs))
		return prefs
	}

	stamp("", executable, "skipped: no-credentials")
	dir := filepath.Join(home, ".claude")
	check(os.Mkdir(dir, 0700))
	check(os.WriteFile(filepath.Join(dir, ".credentials.json"), nil, 0600))
	stamp(t.TempDir(), executable, "skipped: no-credentials")
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created preferences without the configured marker")
	}

	check(os.WriteFile(path, []byte(`{"theme":"light","large":9007199254740993}`), 0644))
	stamp("", executable, "stamped")
	prefs := read()
	if string(prefs["theme"]) != `"light"` || string(prefs["large"]) != "9007199254740993" || string(prefs["hasCompletedOnboarding"]) != "true" || string(prefs["_hasCompletedAuthFlow"]) != "true" || prefs["lastOnboardingVersion"] != nil {
		t.Fatal("unexpected preferences with an unavailable CLI")
	}
	check(os.WriteFile(executable, []byte("#!/bin/sh\n[ \"$1\" = --version ] && echo '2.1.145 (fixture)'\n"), 0700))
	stamp("", executable, "stamped")
	if string(read()["lastOnboardingVersion"]) != `"2.1.145"` {
		t.Fatal("missing version")
	}
	before, err := os.Stat(path)
	check(err)
	stamp("", executable, "skipped: already-stamped")
	stamp("", filepath.Join(home, "absent"), "skipped: already-stamped")
	after, err := os.Stat(path)
	check(err)
	if after.Mode().Perm() != 0600 || !os.SameFile(before, after) {
		t.Fatal("stamp was rewritten or permissions changed")
	}
	check(os.WriteFile(executable, []byte("#!/bin/sh\necho '2.2.0'\n"), 0700))
	stamp("", executable, "stamped")
	if string(read()["lastOnboardingVersion"]) != `"2.2.0"` {
		t.Fatal("version did not advance")
	}
}

func TestStampBrokenAndUnsupportedFiles(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude.json")
	absent := filepath.Join(home, "absent")
	if err := os.WriteFile(filepath.Join(home, ".credentials.json"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("{broken"), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Stamp(ctx, home, home, absent); !errors.Is(err, context.Canceled) {
		t.Fatal("shutdown interrupted stamp must not write")
	}
	if _, err := Stamp(t.Context(), home, home, absent); err != nil {
		t.Fatal(err)
	}
	backups, err := filepath.Glob(path + ".broken.*")
	if err != nil || len(backups) != 1 {
		t.Fatal("expected one backup")
	}
	raw, err := os.ReadFile(backups[0])
	if err != nil || string(raw) != "{broken" {
		t.Fatal("invalid preferences not preserved")
	}
	raw, err = os.ReadFile(path)
	if err != nil || !json.Valid(raw) {
		t.Fatal("missing repaired preferences")
	}
	for _, invalid := range []string{"null", "[]", "true"} {
		if err := os.WriteFile(path, []byte(invalid), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Stamp(t.Context(), home, home, absent); err == nil {
			t.Fatal("unexpected preferences replacement")
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != invalid {
			t.Fatal("valid non-object config lost")
		}
	}
}
