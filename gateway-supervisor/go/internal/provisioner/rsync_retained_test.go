package provisioner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

func TestRetainedBuilderPreCopy(t *testing.T) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	check(err)
	write := func(base, rel, body string) {
		t.Helper()
		path := filepath.Join(base, rel)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}
	var assigned atomic.Bool
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/builder-identity":
			fmt.Fprint(w, `{"identity":{"gatewayId":"builder","state":"claimed","ownerUid":"u1","builderSlug":"alice","leaseId":"lease","generation":18}}`)
		case "/internal/fleet/assignment-roster":
			if assigned.Load() {
				fmt.Fprint(w, `{"assignments":[{"uid":"other","epoch":0,"state":"serving"}]}`)
				return
			}
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"shared-a","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}}`)
		default:
			t.Error("unexpected broker call")
			w.WriteHeader(404)
		}
	}))
	defer broker.Close()
	write(root, "fixture", "test")
	env := map[string]string{"POD_UID": "pod", "GATEWAY_RUNTIME_KIND": "gce-vm", "OCTOGEE_API_URL": broker.URL, "FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_SA_TOKEN_PATH": filepath.Join(root, "fixture"), "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": filepath.Join(root, "fixture")}
	lookup := func(k string) string { return env[k] }
	var diag string
	m := &MigrationHTTPState{OpenClawDir: root, GatewayID: "builder", LookupEnv: lookup, Runtime: NewRuntimeTracker(), finalCandidate: &finalTransferCandidate{}, Log: func(line string) { diag = line }, ProcessGate: surgeopenclaw.NewGate(root, nil), ReadinessGate: surgeopenclaw.NewReadinessGate(root, "pod")}
	m.Lifecycle = NewLifecycleService("builder", "isolated", root, true, "alice", NewProvisionerBroker("builder", "builder", lookup, broker.Client()), nil, m.Runtime, lookup, nil)
	check(m.ReadinessGate.Release("pod"))
	_, err = m.ProcessGate.Ensure("pod", true)
	check(err)
	_, err = m.ProcessGate.MarkRunning("pod", "")
	check(err)
	at, gen, lease := int64(1700000000000), int64(18), "lease"
	owner := identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "builder", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: at, OverlayAppliedAt: &at, Generation: &gen, LeaseID: &lease}
	_, err = identity.WriteUserClaim(root, owner)
	check(err)
	_, err = sysconfiglease.DisableSystemConfigWatch(ctx, root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true})
	check(err)
	scope := transferScope{"mig-builder-activate-builder-g18", "alice", "pre"}
	claim, err := m.transferClaim(ctx, scope, false)
	check(err)
	s := &rsyncImportSession{transferScope: scope, stage: t.TempDir(), finalClaim: &claim}
	check(m.noteIncoming(ctx, s, "", nil, nil))
	const note = "customers/alice/local"
	const git = "git-metadata/alice/head"
	for _, path := range []string{note, git} {
		write(root, path, "original")
		write(s.stage, path, "incoming")
	}
	assigned.Store(true)
	if err := m.installReceived(ctx, s); err == nil || diag != "[native-sync] precopy-owner failed" {
		t.Fatalf("occupied guest: %v %q", err, diag)
	}
	assigned.Store(false)
	check(m.installReceived(ctx, s))
	verify := func(base, body string) {
		t.Helper()
		for _, p := range []string{note, git} {
			data, err := os.ReadFile(filepath.Join(base, p))
			if err != nil || string(data) != body {
				t.Fatalf("unexpected %s: %q %v", p, data, err)
			}
		}
	}
	verify(root, "original")
	var receipt incomingReceipt
	file, err := publicationFile(root, "alice", "incoming.json")
	check(err)
	check(readReceipt(file, &receipt))
	if receipt.Retained == nil || len(receipt.Trees) != 0 {
		t.Fatal("cancellation owns retained files")
	}
	write(root, note, "changed")
	if err := m.installReceived(ctx, s); err == nil {
		t.Fatal("adopted changed checkout")
	}
	write(root, note, "original")
	scope.mode = "final"
	claim.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach"}}
	claim.roster.Migration = &fleetbroker.AgentAnchorMigration{MigrationID: scope.migration, SourceGatewayID: "shared-a", ClaimStartedAt: 123}
	current := func(ctx context.Context) error { return ctx.Err() }
	for _, rollback := range []bool{true, false} {
		landing, err := os.MkdirTemp(root, ".migration-landing-")
		check(err)
		write(landing, note, "final")
		write(landing, git, "final")
		write(landing, "agents/octogee-alice-coach/agent/incoming", "final")
		claim.roster.Migration.SourceGatewayID = "shared-other"
		if _, err := m.newPublication(ctx, scope, claim, landing, current); err == nil {
			t.Fatal("allowed changed source")
		}
		claim.roster.Migration.SourceGatewayID = "shared-a"
		tx, err := m.newPublication(ctx, scope, claim, landing, current)
		check(err)
		check(tx.install(ctx))
		verify(root, "final")
		if rollback {
			check(tx.rollback(ctx))
			verify(root, "original")
			continue
		}
		check(tx.mark("mounted"))
		tx, err = m.pendingPublication(ctx, scope, claim, current)
		check(err)
		check(tx.finishFiles(ctx))
		verify(root, "final")
		if _, err := os.Lstat(tx.dir); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("pending import remained")
		}
		backups, err := filepath.Glob(filepath.Join(filepath.Dir(file), "retained-*"))
		check(err)
		if len(backups) != 1 {
			t.Fatalf("backups: %d", len(backups))
		}
		verify(filepath.Join(backups[0], "previous"), "original")
	}
}
