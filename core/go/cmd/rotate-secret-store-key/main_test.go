package main

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"os"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

func TestRequiresExplicitRotation(t *testing.T) {
	for _, args := range [][]string{nil, {"--dry-run"}, {"--apply", "extra"}} {
		if err := run(t.Context(), args, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "--apply") {
			t.Fatalf("%q: %v", args, err)
		}
	}
	t.Setenv("SECRET_STORE_BACKEND", "secret-manager")
	if err := run(t.Context(), []string{"--apply"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("backend check: %v", err)
	}
	t.Setenv("SECRET_STORE_BACKEND", "postgres")
	t.Setenv("DEPLOYMENT_TARGET_ID", "")
	t.Setenv("SECRET_STORE_ROOT_KEY", "")
	t.Setenv("SECRET_STORE_PREVIOUS_ROOT_KEY", "")
	for _, name := range []string{"DEPLOYMENT_TARGET_ID", "SECRET_STORE_ROOT_KEY", "SECRET_STORE_PREVIOUS_ROOT_KEY"} {
		if err := run(t.Context(), []string{"--apply"}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), name) {
			t.Fatalf("missing %s: %v", name, err)
		}
		t.Setenv(name, "fixture")
	}
}

func TestPostgresRotation(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("OCTOGEE_TEST_POSTGRES_DSN"))
	if dsn == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	must(err)
	pool, err := platformstate.NewPool(ctx, settings, "rotation-test")
	must(err)
	defer pool.Close()
	schema := "rotation_" + strings.ToLower(rand.Text())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "test"})
	must(err)
	defer pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE")
	key := func() string {
		b := make([]byte, 32)
		_, err := rand.Read(b)
		must(err)
		return base64.StdEncoding.EncodeToString(b)
	}
	old, next := key(), key()
	previous, err := secretstore.NewKeyRing(old)
	must(err)
	both, err := secretstore.NewKeyRing(next, old)
	must(err)
	current, err := secretstore.NewKeyRing(next)
	must(err)
	before := secretstore.NewPostgresSecretStore(pool, previous, schema)
	after := secretstore.NewPostgresSecretStore(pool, current, schema)
	_, err = before.WriteSecret(ctx, secretstore.SecretWrite{Name: "sample", Value: "first"})
	must(err)
	var output bytes.Buffer
	if err := rotate(ctx, pool, schema, "wrong", both, &output); err == nil || output.Len() != 0 {
		t.Fatal("wrong target reported success")
	}
	// Force a failed transaction and verify the previous key is still active.
	_, err = before.WriteSecret(ctx, secretstore.SecretWrite{Name: "example", Value: "original"})
	must(err)
	_, err = pool.Exec(ctx, "UPDATE "+schema+".runtime_secret_versions SET ciphertext='invalid' WHERE name='sample'")
	must(err)
	if err := rotate(ctx, pool, schema, "test", both, &output); err == nil || output.Len() != 0 {
		t.Fatal("invalid data reported success")
	}
	_, err = before.DeleteSecret(ctx, "sample")
	must(err)
	if value, err := before.ReadSecret(ctx, "example", "latest"); err != nil || value != "original" {
		t.Fatalf("previous version lost on rollback: %v", err)
	}
	transition := secretstore.NewPostgresSecretStore(pool, both, schema)
	result, err := transition.AddSecretVersionIfExists(ctx, "example", "during rollout")
	must(err)
	if !result.OK {
		t.Fatal("could not write during rollout")
	}
	for _, want := range []string{`{"targetId":"test","rotated":2}`, `{"targetId":"test","rotated":0}`} {
		output.Reset()
		must(rotate(ctx, pool, schema, "test", both, &output))
		if output.String() != want+"\n" {
			t.Fatalf("rotation report: %q", output.String())
		}
	}
	for version, want := range map[string]string{"1": "original", "latest": "during rollout"} {
		got, err := after.ReadSecret(ctx, "example", version)
		must(err)
		if got != want {
			t.Errorf("changed value at version %s", version)
		}
	}
	if _, err := before.WriteSecret(ctx, secretstore.SecretWrite{Name: "stale", Value: "unavailable"}); err == nil || !strings.Contains(err.Error(), "secret store references unavailable key "+current.TargetKeyID()) {
		t.Fatalf("expected unavailable key, got %v", err)
	}
	if _, err := after.ReadSecret(ctx, "stale", "latest"); !secretstore.IsSecretNotFound(err) {
		t.Fatalf("stale write persisted: %v", err)
	}
	_, err = after.WriteSecret(ctx, secretstore.SecretWrite{Name: "stale", Value: "available"})
	must(err)
}
