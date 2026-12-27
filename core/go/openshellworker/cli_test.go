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
	requireOK(t, err)
	client, err := New(Config{Realm: "test-us", Binary: executable, Gateway: "openshell", Endpoint: "https://worker.invalid:17670", ClientTLSDir: dir,
		AdminSubject: "admin", AdminRole: "admin", IdentityProvider: "mtls", SentinelName: "inventory-sentinel", SentinelID: "marker"})
	requireOK(t, err)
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
	requireOK(t, c.Remove(t.Context(), a))
}

func TestCLIProcess(t *testing.T) {
	t.Setenv("PARENT_SECRET_FIXTURE", "must-not-be-forwarded")
	c := processClient(t)
	path := filepath.Join(c.config.ClientTLSDir, "fixture-workspace")
	const original = `{"name":"ocw-000000000000000","id":"one"}`
	requireOK(t, os.WriteFile(path, []byte(original+"\n"), 0600))
	if _, err := c.command(t.Context(), "workspace", "delete", target.Workspace); err == nil {
		t.Fatal("wrong target")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != original+"\n" {
		t.Fatal("wrong deletion", err)
	}
	member := filepath.Join(c.config.ClientTLSDir, "fixture-member")
	subject := MemberSubject(target)
	record := `{"subject":"` + subject + `","role":"user"}` + "\n"
	requireOK(t, os.WriteFile(member, []byte(record), 0600))
	if _, err := c.command(t.Context(), "workspace", "member", "remove", "--workspace", target.Workspace, "--subject", subject); err == nil {
		t.Fatal("wrong workspace")
	}
	if raw, err := os.ReadFile(member); err != nil || string(raw) != record {
		t.Fatal("membership changed", err)
	}
	requireOK(t, os.Remove(member))
	requireOK(t, os.Remove(path))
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
