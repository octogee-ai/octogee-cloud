package operator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeploymentBinding(t *testing.T) {
	file := filepath.Join(t.TempDir(), "targets.json")
	t.Setenv("OCTOGEE_DEPLOYMENT_TARGETS", file)
	t.Setenv("DEPLOYMENT_TARGET_ID", "test-central")
	const manifest = `{"schemaVersion":1,"activeTargets":{"test":"test-central","prod":"prod-central"},"targets":{
 "test-central":{"environment":"test","lifecycle":"active","clusterProjectId":"example","firebaseProjectId":"test-firebase","namespace":"sandbox"},
 "prod-central":{"environment":"prod","lifecycle":"active","clusterProjectId":"example","firebaseProjectId":"prod-firebase","namespace":"published"}}}`
	write := func(data string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(manifest)
	d, err := SelectDeployment("test")
	if err != nil || d.ID != "test-central" || d.Project != "example" {
		t.Fatal(d, err)
	}
	if _, err := SelectDeployment("prod"); err == nil {
		t.Fatal("ignored selected target")
	}
	t.Setenv("PLATFORM_DB_HOST", "")
	t.Setenv("OCTOGEE_TEST_POSTGRES_DSN", "invalid")
	if _, err := d.Open(t.Context()); err == nil || !strings.Contains(err.Error(), "with-platform-state") {
		t.Fatal("expected operator database settings only", err)
	}
	write(strings.Replace(manifest, "published", "sandbox", 1))
	if _, err := SelectDeployment("test"); err == nil {
		t.Fatal("accepted overlapping active deployments")
	}
}

func TestDeploymentRejectsPartialTunnelSettings(t *testing.T) {
	t.Setenv("PLATFORM_DB_HOST", "127.0.0.1")
	t.Setenv("PLATFORM_DB_SSLMODE", "")
	_, err := (Deployment{ID: "test-central"}).Open(t.Context())
	if err == nil || !strings.Contains(err.Error(), "PLATFORM_DB_SSLMODE is required") {
		t.Fatalf("expected a configuration error before connecting, got %v", err)
	}
}
