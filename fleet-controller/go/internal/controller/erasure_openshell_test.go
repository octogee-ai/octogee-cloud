package controller

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type fakeOpenShellCleaner struct {
	purged   []string
	verified []string
	present  map[string]bool
	purgeErr error
	verErr   error
}

func (f *fakeOpenShellCleaner) PurgeWorkspace(ctx context.Context, workspace string) error {
	f.purged = append(f.purged, workspace)
	if f.purgeErr != nil {
		return f.purgeErr
	}
	delete(f.present, workspace)
	return nil
}

func (f *fakeOpenShellCleaner) VerifyWorkspaceAbsent(ctx context.Context, workspace string) (bool, error) {
	f.verified = append(f.verified, workspace)
	if f.verErr != nil {
		return false, f.verErr
	}
	return !f.present[workspace], nil
}

func TestOpenShellCleanerSelection(t *testing.T) {
	// Default: nil when no OpenShell canary cleanup configured.
	d := &deploymentReconciler{env: map[string]string{}}
	if cleaner, err := d.openShellCleaner(); err != nil || cleaner != nil {
		t.Fatalf("expected (nil, nil) by default, got (%#v, %v)", cleaner, err)
	}

	// Canary JSON with enabled:true selects the packaged CLI unless explicitly opted out.
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_ID"] = "shared-os6593"
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"] = `{"enabled":true,"gateway":"openshell","gatewayEndpoint":"https://worker.example:8080"}`
	cleaner, err := d.openShellCleaner()
	cli, ok := cleaner.(*migration.CliOpenShellWorkspaceCleaner)
	if err != nil || !ok || cli == nil || cli.Binary != "/usr/local/bin/openshell" || cli.GatewayID != "shared-os6593" || cli.GatewayEndpoint != "https://worker.example:8080" || cli.Gateway != "openshell" {
		t.Fatalf("unexpected default cleaner: (%#v, %v)", cleaner, err)
	}

	// Explicit cleanup enable activates CliOpenShellWorkspaceCleaner with custom CLI bin.
	d.env["OCTOGEE_OPENSHELL_CLEANUP_ENABLED"] = "true"
	d.env["OCTOGEE_OPENSHELL_CLI_BIN"] = "/custom/openshell"
	cleaner, err = d.openShellCleaner()
	cli, ok = cleaner.(*migration.CliOpenShellWorkspaceCleaner)
	if err != nil || !ok || cli == nil || cli.Binary != "/custom/openshell" {
		t.Fatalf("unexpected explicit cleaner: (%#v, %v)", cleaner, err)
	}

	// Kill switch ("false" or "0") disables CLI cleaner even if CLI bin is set.
	for _, off := range []string{"false", "0"} {
		d.env["OCTOGEE_OPENSHELL_CLEANUP_ENABLED"] = off
		if cleaner, err := d.openShellCleaner(); err != nil || cleaner != nil {
			t.Fatalf("expected kill switch %q to disable OpenShell cleaner, got (%#v, %v)", off, cleaner, err)
		}
	}

	// Malformed JSON and missing gatewayEndpoint fail closed on purge and verify.
	delete(d.env, "OCTOGEE_OPENSHELL_CLEANUP_ENABLED")
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"] = `{not-json`
	c := userCleanup{Slug: "alice"}
	if err := d.purgeOpenShellWorkspaces(context.Background(), c); err == nil {
		t.Fatal("expected malformed canary JSON to fail closed on purge")
	}
	if err := d.verifyOpenShellWorkspacesAbsent(context.Background(), c); err == nil {
		t.Fatal("expected malformed canary JSON to fail closed on verify")
	}

	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"] = `{"enabled":true,"gateway":"openshell"}`
	if err := d.purgeOpenShellWorkspaces(context.Background(), c); err == nil {
		t.Fatal("expected missing gatewayEndpoint to fail closed on purge")
	}
	if err := d.verifyOpenShellWorkspacesAbsent(context.Background(), c); err == nil {
		t.Fatal("expected missing gatewayEndpoint to fail closed on verify")
	}

	// Explicitly disabled canary JSON without explicit cleanup flag returns (nil, nil).
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"] = `{"enabled":false}`
	if cleaner, err := d.openShellCleaner(); err != nil || cleaner != nil {
		t.Fatalf("expected disabled canary JSON to return (nil, nil), got (%#v, %v)", cleaner, err)
	}

	// Explicitly enabled cleanup with empty canary JSON and no endpoint fails closed.
	d.env["OCTOGEE_OPENSHELL_CLEANUP_ENABLED"] = "true"
	delete(d.env, "OCTOGEE_SHARED_OPENSHELL_CANARY_JSON")
	delete(d.env, "OCTOGEE_SHARED_OPENSHELL_CANARY_ID")
	if err := d.purgeOpenShellWorkspaces(context.Background(), c); err == nil {
		t.Fatal("expected explicit enable with empty canary JSON and no endpoint to fail closed")
	}

	// Persistent cleanup endpoint remains active even after Shared canary JSON is removed.
	delete(d.env, "OCTOGEE_OPENSHELL_CLEANUP_ENABLED")
	d.env["OCTOGEE_OPENSHELL_CLEANUP_ENDPOINT"] = "https://cleanup.example:8443"
	d.env["OCTOGEE_OPENSHELL_CLIENT_TLS_DIR"] = "/var/run/secrets/openshell-cleanup-tls"
	cleaner, err = d.openShellCleaner()
	cli, ok = cleaner.(*migration.CliOpenShellWorkspaceCleaner)
	if err != nil || !ok || cli == nil || cli.GatewayEndpoint != "https://cleanup.example:8443" || cli.ClientTLSDir != "/var/run/secrets/openshell-cleanup-tls" {
		t.Fatalf("unexpected persistent cleanup cleaner: (%#v, %v)", cleaner, err)
	}
	// Persistent endpoint takes precedence over canary JSON endpoint.
	d.env["OCTOGEE_SHARED_OPENSHELL_CANARY_JSON"] = `{"enabled":true,"gateway":"openshell","gatewayEndpoint":"https://canary.example:8080"}`
	cleaner, err = d.openShellCleaner()
	cli, ok = cleaner.(*migration.CliOpenShellWorkspaceCleaner)
	if err != nil || !ok || cli == nil || cli.GatewayEndpoint != "https://cleanup.example:8443" {
		t.Fatalf("expected persistent cleanup endpoint to take precedence, got (%#v, %v)", cleaner, err)
	}

	// Injected cleaner always wins.
	injected := &fakeOpenShellCleaner{}
	d.openshellCleaner = injected
	if got, err := d.openShellCleaner(); err != nil || got != injected {
		t.Fatalf("expected injected cleaner to take precedence, got (%#v, %v)", got, err)
	}
	// Un-onboarded slug-less user cannot have OpenShell workspaces and must not be blocked from erasure.
	if err := d.purgeOpenShellWorkspaces(context.Background(), userCleanup{}); err != nil {
		t.Fatalf("expected un-onboarded slug-less user purge to succeed as no-op, got %v", err)
	}
	if err := d.verifyOpenShellWorkspacesAbsent(context.Background(), userCleanup{}); err != nil {
		t.Fatalf("expected un-onboarded slug-less user verify to succeed as no-op, got %v", err)
	}
	if len(injected.purged) != 0 || len(injected.verified) != 0 {
		t.Fatalf("expected zero workspace calls for slug-less user, got purged=%v verified=%v", injected.purged, injected.verified)
	}
}

func TestReadCleanupAgentIDsBackwardCompatibilityAndValidation(t *testing.T) {
	uid := "u1"
	slug := "alice"
	base := map[string]any{
		"uid":                            uid,
		"slug":                           slug,
		"projectAgentMmUserIds":          []any{},
		"projectAgentCredentialDocPaths": []any{},
		"repoNames":                      []any{},
		"chatArtifactIds":                []any{},
	}
	// Legacy cleanup context without agentIds remains valid.
	if _, err := readCleanup(platformstate.UserDeletionJob{UID: &uid, Slug: &slug, CleanupContext: base}); err != nil {
		t.Fatalf("expected legacy cleanup context to decode: %v", err)
	}
	// New cleanup context with agentIds decodes cleanly.
	withAgents := map[string]any{
		"uid":                            uid,
		"slug":                           slug,
		"projectSlugs":                   []any{"web"},
		"agentIds":                       []any{"octogee-alice-coach", "octogee-alice-proj-web-coach"},
		"projectAgentMmUserIds":          []any{},
		"projectAgentCredentialDocPaths": []any{},
		"repoNames":                      []any{},
		"chatArtifactIds":                []any{},
	}
	c, err := readCleanup(platformstate.UserDeletionJob{UID: &uid, Slug: &slug, CleanupContext: withAgents})
	if err != nil {
		t.Fatalf("expected cleanup context with agentIds to decode: %v", err)
	}
	if !reflect.DeepEqual(c.AgentIDs, []string{"octogee-alice-coach", "octogee-alice-proj-web-coach"}) {
		t.Fatalf("unexpected agentIds: %v", c.AgentIDs)
	}
	// Invalid agentId is rejected.
	bad := map[string]any{
		"uid":                            uid,
		"slug":                           slug,
		"agentIds":                       []any{"bad/id"},
		"projectAgentMmUserIds":          []any{},
		"projectAgentCredentialDocPaths": []any{},
		"repoNames":                      []any{},
		"chatArtifactIds":                []any{},
	}
	if _, err := readCleanup(platformstate.UserDeletionJob{UID: &uid, Slug: &slug, CleanupContext: bad}); err == nil {
		t.Fatal("expected invalid agentId to be rejected")
	}
}

func TestPurgeAndVerifyOpenShellWorkspaces(t *testing.T) {
	wsMain, err := migration.ExpectedSharedOpenShellWorkspace("octogee-alice-coach")
	if err != nil {
		t.Fatal(err)
	}
	wsProj, err := migration.ExpectedSharedOpenShellWorkspace("octogee-alice-proj-web-coach")
	if err != nil {
		t.Fatal(err)
	}
	cleaner := &fakeOpenShellCleaner{
		present: map[string]bool{
			wsMain: true,
			wsProj: true,
		},
	}
	d := &deploymentReconciler{openshellCleaner: cleaner}

	// Fallback derivation from Slug + Projects when AgentIDs was not captured.
	c := userCleanup{Slug: "alice", Projects: []string{"web"}}
	if err := d.verifyOpenShellWorkspacesAbsent(context.Background(), c); err == nil || !strings.Contains(err.Error(), "remains after erasure") {
		t.Fatalf("expected verify error while workspaces remain, got %v", err)
	}
	if err := d.purgeOpenShellWorkspaces(context.Background(), c); err != nil {
		t.Fatalf("purgeOpenShellWorkspaces: %v", err)
	}
	want := []string{wsMain, wsProj}
	if !reflect.DeepEqual(cleaner.purged, want) {
		t.Fatalf("purged = %v, want %v", cleaner.purged, want)
	}
	if err := d.verifyOpenShellWorkspacesAbsent(context.Background(), c); err != nil {
		t.Fatalf("verifyOpenShellWorkspacesAbsent after purge: %v", err)
	}

	// Explicit AgentIDs path + error propagation.
	cleaner.purgeErr = errors.New("gateway unreachable")
	if err := d.purgeOpenShellWorkspaces(context.Background(), userCleanup{Slug: "alice", AgentIDs: []string{"octogee-alice-coach"}}); !errors.Is(err, cleaner.purgeErr) {
		t.Fatal("expected purge error to propagate")
	}
}

func TestOpenShellRejectsMismatchedCapturedAgents(t *testing.T) {
	cleaner := &fakeOpenShellCleaner{}
	d := &deploymentReconciler{openshellCleaner: cleaner}
	for _, c := range []userCleanup{
		{Slug: "alice", AgentIDs: []string{"octogee-bob-coach"}},
		{Slug: "alice", Projects: []string{"web"}, AgentIDs: []string{"octogee-alice-coach"}},
		{Slug: "alice", AgentIDs: []string{"octogee-alice-coach", "octogee-alice-proj-unowned-coach"}},
		{AgentIDs: []string{"octogee-bob-coach"}},
	} {
		if err := d.purgeOpenShellWorkspaces(t.Context(), c); err == nil {
			t.Errorf("unexpected purge for %+v", c)
		}
		if err := d.verifyOpenShellWorkspacesAbsent(t.Context(), c); err == nil {
			t.Errorf("unexpected verification for %+v", c)
		}
	}
	if len(cleaner.purged) != 0 || len(cleaner.verified) != 0 {
		t.Fatal("mismatched agent scope reached the worker")
	}
}
