//go:build darwin || (linux && (amd64 || arm64))

package openshellworker

import (
	"os"
	"path/filepath"
	"testing"
)

func processClient(t testing.TB) *Client { return processClientAt(t, t.TempDir()) }
func processClientAt(t testing.TB, dir string) *Client {
	t.Helper()
	executable, err := filepath.Abs("testdata/fixture.sh")
	if err != nil {
		t.Fatal(err)
	}
	client, err := New(Config{Realm: "test-us", Binary: executable, Gateway: "openshell", Endpoint: "https://worker.invalid:17670", ClientTLSDir: dir,
		AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

func cycle(t testing.TB, c *Client) {
	t.Helper()
	a := target
	id, err := c.Ensure(t.Context(), a)
	if err != nil || id != "opaque-id" {
		t.Fatalf("ensure %q: %v", id, err)
	}
	a.WorkspaceID = id
	if err := c.Remove(t.Context(), a); err != nil {
		t.Fatal(err)
	}
}

func TestCLIProcess(t *testing.T) {
	t.Setenv("PARENT_SECRET_FIXTURE", "must-not-be-forwarded")
	c := processClient(t)
	cycle(t, c)
	for _, file := range []string{"fixture-workspace", "fixture-member"} {
		raw, err := os.ReadFile(filepath.Join(c.config.ClientTLSDir, file))
		if err != nil || len(raw) != 0 {
			t.Fatalf("expected empty %s after removal, got %d bytes and %v", file, len(raw), err)
		}
	}
}

func BenchmarkCLIProcess(b *testing.B) {
	c := processClient(b)
	b.ReportAllocs()
	for b.Loop() {
		cycle(b, c)
	}
}
