package userclaim

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

func TestUserClaimExecute(t *testing.T) {
	dir := t.TempDir()
	env := map[string]string{
		"OPENCLAW_DIR": dir,
		"GATEWAY_ID":   "b-alice",
	}
	lookup := func(k string) string { return env[k] }

	var stdout, stderr bytes.Buffer
	logger := servicelogger.NewWithWriters("builder-claim", &stdout, &stderr)

	if code := Execute(nil, lookup, func() int64 { return 5 }, logger); code != 1 {
		t.Fatalf("missing arg code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "usage: user-claim.ts mark-overlay-applied") {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}

	stderr.Reset()
	if code := Execute([]string{"mark-overlay-applied"}, lookup, func() int64 { return 5 }, logger); code != 1 {
		t.Fatalf("missing claim code = %d, want 1", code)
	}
	if !strings.Contains(stderr.String(), "has no user claim") {
		t.Fatalf("unexpected stderr: %s", stderr.String())
	}

	lease := "lease-1"
	gen := int64(4)
	if _, err := identity.WriteUserClaim(dir, identity.UserClaimRecord{
		SchemaVersion: 1,
		GatewayID:     "b-alice",
		OwnerUID:      "uid-alice",
		BuilderSlug:   "alice",
		LeaseID:       &lease,
		Generation:    &gen,
		ClaimedAt:     1000,
	}); err != nil {
		t.Fatal(err)
	}

	stdout.Reset()
	stderr.Reset()
	if code := Execute([]string{"mark-overlay-applied"}, lookup, func() int64 { return 5 }, logger); code != 0 {
		t.Fatalf("mark code = %d, stderr=%s", code, stderr.String())
	}
	var rec map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(stdout.Bytes()), &rec); err != nil {
		t.Fatalf("invalid json log: %v (%s)", err, stdout.String())
	}
	if rec["service"] != "builder-claim" || !strings.Contains(rec["message"].(string), "overlay applied for alice before OpenClaw starts") {
		t.Fatalf("unexpected log record: %+v", rec)
	}

	claim, err := identity.ReadUserClaim(dir, "b-alice")
	if err != nil || claim == nil || claim.OverlayAppliedAt == nil || *claim.OverlayAppliedAt != 5 {
		t.Fatalf("unexpected claim: %+v err=%v", claim, err)
	}

	delete(env, "GATEWAY_ID")
	if _, err := MarkOwnedBootOverlayApplied(lookup, func() int64 { return 5 }); err == nil || !strings.Contains(err.Error(), "GATEWAY_ID is required") {
		t.Fatalf("expected GATEWAY_ID error, got %v", err)
	}
	_ = os.Remove(identity.UserClaimPath(dir))
}
