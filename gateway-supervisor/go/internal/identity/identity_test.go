package identity

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsValidUsernameAndParseAgentID(t *testing.T) {
	validUsers := []string{"alice", "bob-1", "ab", "a-b-c"}
	for _, u := range validUsers {
		if !IsValidUsername(u) {
			t.Fatalf("expected valid username: %s", u)
		}
	}
	invalidUsers := []string{"", "a", "admin", "api-user", "alice-proj", "Alice", "a--b", "-a", "a-"}
	for _, u := range invalidUsers {
		if IsValidUsername(u) {
			t.Fatalf("expected invalid username: %s", u)
		}
	}

	p1 := ParseAgentID("octogee-alice-coach")
	if p1.Kind != AgentKindCoach || p1.Username != "alice" {
		t.Fatalf("unexpected parse: %+v", p1)
	}
	p2 := ParseAgentID("octogee-alice-proj-garden-coach")
	if p2.Kind != AgentKindProject || p2.Username != "alice" || p2.Project != "garden" {
		t.Fatalf("unexpected parse: %+v", p2)
	}
	for _, bad := range []string{"main", "octogee-ops-gw-test", "octogee-alice-proj-gar-den-coach", "octogee-proj-garden-coach"} {
		if got := ParseAgentID(bad); got.Kind != AgentKindUnknown {
			t.Fatalf("expected unknown for %s, got %+v", bad, got)
		}
	}
}

func TestReadUserClaimFromEnv(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{"OPENCLAW_DIR": dir, "GATEWAY_ID": "gw-alice"}
	lookup := func(k string) string { return env[k] }

	rec, err := ReadUserClaimFromEnv(lookup)
	if err != nil || rec != nil {
		t.Fatalf("missing claim: got %v, %v", rec, err)
	}

	claimPath := UserClaimPath(dir)
	if err := os.WriteFile(claimPath, []byte(`{"schemaVersion":1,"gatewayId":"gw-alice","ownerUid":"uid-1","builderSlug":"alice","leaseId":null,"generation":null,"claimedAt":1,"overlayAppliedAt":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	slug, err := UserClaimSlug(lookup)
	if err != nil || slug != "alice" {
		t.Fatalf("slug = %q, err = %v", slug, err)
	}

	env["GATEWAY_ID"] = "gw-other"
	if _, err := ReadUserClaimFromEnv(lookup); err == nil {
		t.Fatal("expected mismatch error")
	}

	if err := os.WriteFile(filepath.Join(dir, UserClaimFile), []byte(`{"schemaVersion":1,"gatewayId":"gw-alice","ownerUid":"uid-1","builderSlug":"alice","leaseId":"l1","generation":null,"claimedAt":1,"overlayAppliedAt":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	env["GATEWAY_ID"] = "gw-alice"
	if _, err := ReadUserClaimFromEnv(lookup); err == nil {
		t.Fatal("expected malformed claim error for leaseId/generation mismatch")
	}
}
