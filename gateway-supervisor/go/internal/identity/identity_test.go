package identity

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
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

func TestWriteAndMarkUserClaim(t *testing.T) {
	dir := t.TempDir()
	lease := "lease-1"
	gen := int64(4)
	rec := UserClaimFromIdentity(UserIdentity{
		GatewayID:   "gw-alice",
		State:       "claimed",
		OwnerUID:    "uid-alice",
		BuilderSlug: "alice",
		LeaseID:     &lease,
		Generation:  &gen,
	}, 1000)

	if _, err := MarkUserClaimOverlayApplied(dir, "gw-alice", 5); err == nil || !strings.Contains(err.Error(), "has no user claim") {
		t.Fatalf("expected missing claim error, got %v", err)
	}

	written, err := WriteUserClaim(dir, rec)
	if err != nil {
		t.Fatalf("WriteUserClaim: %v", err)
	}
	if written.ClaimedAt != 1000 || written.OverlayAppliedAt != nil {
		t.Fatalf("unexpected written record: %+v", written)
	}
	info, err := os.Stat(UserClaimPath(dir))
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("unexpected file mode: err=%v mode=%o", err, info.Mode().Perm())
	}

	recLater := rec
	recLater.ClaimedAt = 2000
	kept, err := WriteUserClaim(dir, recLater)
	if err != nil || kept.ClaimedAt != 1000 {
		t.Fatalf("expected existing claim preserved, got %+v err=%v", kept, err)
	}

	recOther := rec
	recOther.OwnerUID = "uid-mallory"
	recOther.BuilderSlug = "mallory"
	_, err = WriteUserClaim(dir, recOther)
	var claimErr *UserClaimError
	if !errors.As(err, &claimErr) || !strings.Contains(err.Error(), "refusing to rebind") {
		t.Fatalf("expected UserClaimError on rebind, got %v", err)
	}

	marked, err := MarkUserClaimOverlayApplied(dir, "gw-alice", 2000)
	if err != nil || marked.OverlayAppliedAt == nil || *marked.OverlayAppliedAt != 2000 {
		t.Fatalf("expected overlayAppliedAt=2000, got %+v err=%v", marked, err)
	}
	marked2, err := MarkUserClaimOverlayApplied(dir, "gw-alice", 3000)
	if err != nil || marked2.OverlayAppliedAt == nil || *marked2.OverlayAppliedAt != 2000 {
		t.Fatalf("expected overlayAppliedAt preserved at 2000, got %+v err=%v", marked2, err)
	}
}

func TestParseUserIdentity(t *testing.T) {
	if id, ok := ParseUserIdentity(map[string]any{
		"gatewayId":   "gw-alice",
		"state":       "claimed",
		"ownerUid":    "uid-alice",
		"builderSlug": "alice",
		"leaseId":     "lease-1",
		"generation":  float64(2),
		"bootMode":    "prelaunch",
	}, "gw-alice"); !ok || id.BootMode != "prelaunch" || id.BuilderSlug != "alice" {
		t.Fatalf("unexpected parse: %+v ok=%v", id, ok)
	}

	if id, ok := ParseUserIdentity(map[string]any{
		"gatewayId": "gw-alice",
		"state":     "unavailable",
		"reason":    "retired",
	}, "gw-alice"); !ok || id.State != "unavailable" || id.Reason != "retired" {
		t.Fatalf("unexpected unavailable parse: %+v ok=%v", id, ok)
	}

	if _, ok := ParseUserIdentity(map[string]any{
		"gatewayId":   "gw-alice",
		"state":       "claimed",
		"ownerUid":    "uid-alice",
		"builderSlug": "alice",
		"leaseId":     nil,
		"generation":  nil,
		"bootMode":    "activating",
	}, "gw-alice"); ok {
		t.Fatal("expected activating without activationMigrationId rejected")
	}

	if _, ok := ParseUserIdentity(map[string]any{
		"gatewayId": "gw-bob",
		"state":     "unavailable",
		"reason":    "retired",
	}, "gw-alice"); ok {
		t.Fatal("expected mismatched gatewayId rejected")
	}
}

func TestBeginWorkspaceIdentityBoot(t *testing.T) {
	dir := t.TempDir()
	ready := filepath.Join(dir, "workspace-identity-ready")
	if err := os.WriteFile(ready, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := BeginWorkspaceIdentityBoot(map[string]string{
		"GATEWAY_CLASS":             "shared",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"OPENCLAW_DIR":              dir,
		"GATEWAY_ID":                "gw-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ready); err != nil {
		t.Fatal("expected shared gateway to leave ready marker untouched")
	}
	if err := BeginWorkspaceIdentityBoot(map[string]string{
		"GATEWAY_CLASS":             "isolated",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
	}); err == nil {
		t.Fatal("expected missing OPENCLAW_DIR/GATEWAY_ID to fail")
	}
	if err := BeginWorkspaceIdentityBoot(map[string]string{
		"GATEWAY_CLASS":             "builder",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"OPENCLAW_DIR":              dir,
		"GATEWAY_ID":                "gw-1",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ready); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected ready marker removed, got %v", err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "workspace-identity-boot"))
	if err != nil || len(raw) != 36 {
		t.Fatalf("unexpected boot marker: %q err=%v", string(raw), err)
	}
}
