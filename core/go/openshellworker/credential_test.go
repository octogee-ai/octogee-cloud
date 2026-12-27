//go:build darwin || (linux && (amd64 || arm64))

package openshellworker

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCredentialSnapshotBeforeLaunch(t *testing.T) {
	cfg := processClient(t).config
	cfg.Binary = filepath.Join(cfg.ClientTLSDir, "fixture")
	marker := filepath.Join(cfg.ClientTLSDir, "invoked")
	requireOK(t, os.WriteFile(cfg.Binary, []byte("#!/bin/sh\n: > \"$XDG_CONFIG_HOME/invoked\"\n"), 0700))
	var check func(time.Time) error
	cfg.CredentialCheck = &check
	unset, err := New(cfg)
	requireOK(t, err)
	check = func(time.Time) error { return errCLI }
	reject, err := New(cfg)
	requireOK(t, err)
	check = func(time.Time) error { return nil }
	for _, c := range []*Client{reject, unset} {
		if _, err := c.command(t.Context(), "whoami"); err != errCLI {
			t.Fatal(err)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatal("launched without a valid snapshot", err)
		}
	}
	allow, err := New(cfg)
	requireOK(t, err)
	check = nil
	_, err = allow.command(t.Context(), "whoami")
	requireOK(t, err)
	_, err = os.Stat(marker)
	requireOK(t, err)
}
