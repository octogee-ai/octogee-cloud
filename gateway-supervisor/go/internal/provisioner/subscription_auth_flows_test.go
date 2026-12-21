package provisioner

import (
	"os"
	"path/filepath"
	"testing"
)

func TestGooglePlanResolveOAuthClientLayouts(t *testing.T) {
	t.Run("aot runtimeRoot layout and relative import inside runtimeRoot", func(t *testing.T) {
		installRoot := t.TempDir()
		extDir := filepath.Join(installRoot, "runtime", "dist", "extensions", "google")
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "plan-oauth.js"), []byte(`import { creds } from "./creds.js";`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "creds.js"), []byte(`export const CLIENT_ID = "aot-id"; export const CLIENT_SECRET = "aot-secret";`), 0o644); err != nil {
			t.Fatal(err)
		}
		mgr := newGooglePlanManager(t.TempDir(), "k", func(key string) string {
			if key == "OPENCLAW_INSTALL_DIR" {
				return installRoot
			}
			return ""
		}, nil)
		got, err := mgr.resolveOAuthClientLocked()
		if err != nil {
			t.Fatalf("resolveOAuthClientLocked failed: %v", err)
		}
		if got.ClientID != "aot-id" || got.ClientSecret != "aot-secret" {
			t.Fatalf("unexpected client: %+v", got)
		}
	})

	t.Run("node install layout", func(t *testing.T) {
		installRoot := t.TempDir()
		extDir := filepath.Join(installRoot, "dist", "extensions", "google")
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "plan-oauth.js"), []byte(`const CLIENT_ID = "node-id"; const CLIENT_SECRET = "node-secret";`), 0o644); err != nil {
			t.Fatal(err)
		}
		mgr := newGooglePlanManager(t.TempDir(), "k", func(string) string { return "" }, nil)
		mgr.openclawInstall = installRoot
		got, err := mgr.resolveOAuthClientLocked()
		if err != nil {
			t.Fatalf("resolveOAuthClientLocked failed: %v", err)
		}
		if got.ClientID != "node-id" || got.ClientSecret != "node-secret" {
			t.Fatalf("unexpected client: %+v", got)
		}
	})

	t.Run("relative import escaping installRoot is rejected", func(t *testing.T) {
		parent := t.TempDir()
		installRoot := filepath.Join(parent, "install")
		extDir := filepath.Join(installRoot, "runtime", "dist", "extensions", "google")
		if err := os.MkdirAll(extDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(parent, "outside.js"), []byte(`export const CLIENT_ID = "bad-id"; export const CLIENT_SECRET = "bad-secret";`), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(extDir, "plan-oauth.js"), []byte(`import { creds } from "../../../../../outside.js";`), 0o644); err != nil {
			t.Fatal(err)
		}
		mgr := newGooglePlanManager(t.TempDir(), "k", func(string) string { return "" }, nil)
		mgr.openclawInstall = installRoot
		if _, err := mgr.resolveOAuthClientLocked(); err == nil {
			t.Fatal("expected escape import to be rejected")
		}
	})
}
