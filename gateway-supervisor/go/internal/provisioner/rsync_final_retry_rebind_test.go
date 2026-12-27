package provisioner

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type retryFixture struct {
	t          *testing.T
	root       string
	srcRoot    string
	key        ed25519.PrivateKey
	target     *MigrationHTTPState
	rpc        *deliveryRPC
	scope      transferScope
	claim      transferClaim
	activation *sourcetransferstage.SharedActivation
	tx         *publication
	rev        string
	claimAt    int64
	pod        string
	owner      string
	agentID    string
	port       string
	isolated   bool
	call       func(*MigrationHTTPState, string, map[string]any, int) map[string]any
}

func freeLocalPort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	return strconv.Itoa(port)
}

func writeFixtureFile(t *testing.T, root, rel string, data []byte) {
	t.Helper()
	p := filepath.Join(root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func newRetryFixture(t *testing.T, isolated bool, phase, attempt string, preserve, expedited, mounted bool) *retryFixture {
	t.Helper()
	origProbe := rsyncGreetingProbe
	rsyncGreetingProbe = func() (string, int, []string, error) {
		return "@RSYNCD: 31.0 sha256\n", 31, []string{"sha256"}, nil
	}
	t.Cleanup(func() { rsyncGreetingProbe = origProbe })
	ctx := t.Context()
	dir := func() string {
		d, err := os.MkdirTemp("/tmp", "rr-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(d) })
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			t.Fatal(err)
		}
		return real
	}
	srcRoot, incomingRoot, root := dir(), dir(), dir()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	spki, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: spki}))
	const (
		migID   = "mig-retry"
		slug    = "alice"
		uid     = "u1"
		agentID = "octogee-alice-coach"
		storeID = "a0556906-dcae-4809-9f22-9ee01d658379"
		schema  = "alice_coach"
		pod     = "pod-dst"
		owner   = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	)
	gwID := "shared-dst"
	if isolated {
		gwID = "builder-dst"
	}
	rev := strings.Repeat("a", 40)
	claimAt := int64(1700000000000)
	port := freeLocalPort(t)

	ownerID := owner
	built, err := BuildMattermostAccountsMap(slug, &ownerID, "coach-pat", nil)
	if err != nil {
		t.Fatal(err)
	}
	rawAccounts, err := json.Marshal(built)
	if err != nil {
		t.Fatal(err)
	}
	var activeAccounts map[string]any
	if err := json.Unmarshal(rawAccounts, &activeAccounts); err != nil {
		t.Fatal(err)
	}
	srcAccounts := map[string]any{}
	dormantAccounts := map[string]any{}
	for name, raw := range activeAccounts {
		m := raw.(map[string]any)
		cp := map[string]any{}
		for k, v := range m {
			cp[k] = v
		}
		delete(cp, "groups")
		cp["botToken"] = map[string]any{"source": "file", "provider": "octogee-mattermost", "id": "__OPENCLAW_REDACTED__"}
		srcAccounts[name] = cp

		dm := map[string]any{}
		for k, v := range m {
			dm[k] = v
		}
		dm["enabled"] = false
		dormantAccounts[name] = dm
	}
	srcAccountsRaw, err := json.Marshal(srcAccounts)
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, srcRoot, "customers/"+slug+"/IDENTITY.md", []byte("alice-identity"))
	writeFixtureFile(t, srcRoot, "applied-fingerprints.json", []byte(`{"alice":"0123456789abcdef"}`))
	writeFixtureFile(t, srcRoot, "secrets/mattermost-accounts.json", []byte(`{"alice-coach":"fixture"}`))
	srcWS, err := json.Marshal(filepath.Join(srcRoot, "customers", slug))
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, srcRoot, "openclaw.json", []byte(`{"agents":{"entries":{"`+agentID+`":{"workspace":`+string(srcWS)+`}}},"channels":{"mattermost":{"accounts":`+string(srcAccountsRaw)+`}},"bindings":[{"agentId":"`+agentID+`","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`))

	current := func(ctx context.Context) error { return ctx.Err() }
	srcEpoch := int64(1)
	srcPlan := sourcetransferstage.WorkspacePlan{
		Root: srcRoot, Slug: slug, Agents: []string{agentID}, Current: current,
		Custody: sourcetransferstage.IdentityCustody{UID: uid, GatewayID: "src", PodUID: "pod-src", MigrationID: migID, Epoch: &srcEpoch},
	}
	if _, err := sourcetransferstage.CaptureSharedSource(ctx, srcPlan, incomingRoot, filepath.Join(srcRoot, "openclaw.json")); err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, incomingRoot, "customers/"+slug+"/IDENTITY.md", []byte("alice-identity"))
	dstPlan := sourcetransferstage.WorkspacePlan{
		Root: incomingRoot, Slug: slug, Agents: []string{agentID}, Current: current,
		Custody: sourcetransferstage.IdentityCustody{UID: uid, GatewayID: gwID, PodUID: pod, MigrationID: migID},
	}
	activation, err := sourcetransferstage.CaptureSharedTarget(ctx, dstPlan, root, srcPlan.Custody)
	if err != nil {
		t.Fatal(err)
	}

	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/user-snapshot":
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{
				"uid": uid, "slug": slug, "gatewayId": "src", "status": "complete",
				"planInputs": map[string]any{}, "contextTemplateKey": "fixture", "persona": nil,
				"customerMmUserId": owner, "coachToken": "coach-pat", "channels": []any{},
			}})
		case "/internal/fleet/uid-for-slug":
			w.WriteHeader(http.StatusNotFound)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[]}`)
		case "/internal/fleet/assigned-users":
			fmt.Fprint(w, `{"users":[]}`)
		case "/internal/fleet/agent-anchors/read":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			reqMig, _ := body["migrationId"].(string)
			reqSlug, _ := body["slug"].(string)
			if reqMig == "" {
				reqMig = migID
			}
			if reqSlug == "" {
				reqSlug = slug
			}
			reqAgent := "octogee-" + reqSlug + "-coach"
			resp := map[string]any{
				"assignment": map[string]any{"uid": uid, "epoch": 1, "state": "quiescing"},
				"migration":  map[string]any{"migrationId": reqMig, "sourceGatewayId": "src", "sourceEpoch": 1, "claimStartedAt": 100},
				"anchors":    []any{map[string]any{"agentId": reqAgent, "storeId": storeID, "schema": schema}},
			}
			if !isolated {
				resp["sharedToShared"] = true
			}
			_ = json.NewEncoder(w).Encode(resp)
		case "/internal/fleet/reconcile-error":
			fmt.Fprint(w, `{"ok":true}`)
		default:
			t.Errorf("unexpected broker call: %s", r.URL.Path)
			w.WriteHeader(http.StatusForbidden)
		}
	}))
	t.Cleanup(broker.Close)

	tokenFile := filepath.Join(root, "fixture-token")
	if err := os.WriteFile(tokenFile, []byte("fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	gwClass := "shared"
	if isolated {
		gwClass = "isolated"
	}
	env := func(key string) string {
		return map[string]string{
			"GATEWAY_ID":                            gwID,
			"GATEWAY_CLASS":                         gwClass,
			"GITEA_URL":                             "http://gitea.local:3000",
			"POD_UID":                               pod,
			"MIGRATION_RSYNC_PORT":                  port,
			"OPENCLAW_DIR":                          root,
			"OCTOGEE_API_URL":                       broker.URL,
			"FLEET_BROKER_URL":                      broker.URL,
			"OCTOGEE_API_SA_TOKEN_PATH":             tokenFile,
			"OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": tokenFile,
		}[key]
	}

	ws := filepath.Join(root, "customers", slug)
	cfg := map[string]any{
		"agents": map[string]any{
			"entries": map[string]any{
				agentID: map[string]any{"workspace": ws},
			},
			"defaults": map[string]any{
				"systemAgent":     map[string]any{"agentId": agentID},
				"authInheritance": map[string]any{"agentId": SafeDefaultAgentID},
			},
		},
		"commands": map[string]any{"ownerAllowFrom": []any{owner}},
		"bindings": []any{map[string]any{"agentId": agentID, "match": map[string]any{"channel": "mattermost", "accountId": "alice-coach"}}},
		"channels": map[string]any{"mattermost": map[string]any{"enabled": !isolated, "accounts": activeAccounts}},
		"cron":     map[string]any{"enabled": !isolated},
	}
	if isolated {
		cfg["channels"] = map[string]any{"mattermost": map[string]any{"enabled": false, "accounts": dormantAccounts}}
	}
	rpc := &deliveryRPC{root: root, cfg: cfg, ready: true}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(root, "openclaw.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	class := "shared"
	builderSlug := ""
	if isolated {
		class = "isolated"
		builderSlug = slug
	}
	life := NewLifecycleService(gwID, class, root, isolated, builderSlug, NewProvisionerBroker(gwID, gwID, env, broker.Client()), rpc, NewRuntimeTracker(), env, func(line string) { t.Log(line) })
	anchorPath := runtimerestore.AgentStorePath(root, agentID)
	ops := &countingVerifyAnchorOps{anchors: map[string]runtimerestore.PostgresAnchor{
		anchorPath: {StoreID: storeID, Schema: schema},
	}}
	target := &MigrationHTTPState{
		GatewayID:   gwID,
		OpenClawDir: root,
		PublicKey:   pubPEM,
		LookupEnv:   env,
		Lifecycle:   life,
		Runtime:     life.Runtime,
		RPC:         rpc,
		finalCandidate: &finalTransferCandidate{
			schemaVersion: func() (int, error) { return 16, nil },
			ops:           ops,
			git: func(_ string, args []string, _ string) (string, bool) {
				switch args[0] {
				case "ls-remote":
					return rev + "\trefs/heads/main", true
				case "rev-parse":
					return rev, true
				}
				return "", false
			},
		},
		ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil },
		Log:              func(line string) { t.Log(line) },
	}
	if isolated {
		if _, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: gwID, OwnerUID: uid, BuilderSlug: slug, ClaimedAt: claimAt, OverlayAppliedAt: &claimAt}); err != nil {
			t.Fatal(err)
		}
		if _, err := sysconfiglease.DisableSystemConfigWatch(ctx, root, slug, sysconfiglease.WatchFenceOptions{RuntimeProjection: true}); err != nil {
			t.Fatal(err)
		}
		transferSupervisor(t, target, true)
	}

	scope := transferScope{migration: migID, slug: slug, mode: "final"}
	claim, err := target.transferClaim(ctx, scope, false)
	if err != nil {
		t.Fatal(err)
	}
	landing, err := os.MkdirTemp(root, ".migration-landing-")
	if err != nil {
		t.Fatal(err)
	}
	writeFixtureFile(t, landing, "customers/"+slug+"/IDENTITY.md", []byte("alice-identity"))
	writeFixtureFile(t, landing, "agents/"+agentID+"/agent/openclaw-agent.sqlite", []byte("anchor"))
	tx, err := target.newPublication(ctx, scope, claim, landing, current)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.install(ctx); err != nil {
		t.Fatal(err)
	}
	tx.Manifest = activation.Digest()
	tx.Preserve = preserve
	tx.Expedited = expedited
	if isolated {
		tx.Attempt = attempt
		target.rsyncAttempts = map[transferScope]rsyncAttempt{scope: {Attempt: 1, ID: attempt}}
	}
	if err := tx.mark(phase); err != nil {
		t.Fatal(err)
	}
	if mounted {
		if err := WriteMountedMarker(filepath.Join(root, "customers"), slug); err != nil {
			t.Fatal(err)
		}
		target.Runtime.MarkMounted(slug)
	}

	t.Cleanup(func() {
		if s := target.getReceiving(scope.slug); s != nil {
			target.clearReceivingIf(scope.slug, s)
			s.close()
		}
	})
	return &retryFixture{
		t:          t,
		root:       root,
		srcRoot:    srcRoot,
		key:        priv,
		target:     target,
		rpc:        rpc,
		scope:      scope,
		claim:      claim,
		activation: activation,
		tx:         tx,
		rev:        rev,
		claimAt:    claimAt,
		pod:        pod,
		owner:      owner,
		agentID:    agentID,
		port:       port,
		isolated:   isolated,
		call:       signedTransferCall(t, priv),
	}
}

func (f *retryFixture) stageSourceReceiptIntoSession(slug string) {
	f.t.Helper()
	s := f.target.getReceiving(slug)
	if s == nil {
		f.t.Fatal("missing active receiving session")
	}
	raw, err := os.ReadFile(filepath.Join(f.root, ".octogee-migration-activation", slug, "activation.json"))
	if err != nil {
		f.t.Fatal(err)
	}
	writeFixtureFile(f.t, s.stage, filepath.Join(".octogee-migration-activation", slug, "activation.json"), raw)
	s.listener.finish(nil)
}

func (f *retryFixture) prepareBody(migration, slug string, attempt int64, attemptID string) map[string]any {
	return map[string]any{
		"migrationId":       migration,
		"slug":              slug,
		"mode":              "final",
		"rpcPhase":          "prepare-rsync-import",
		"transferUser":      "migration",
		"transferKey":       hex.EncodeToString([]byte(strings.Repeat("k", 32))),
		"sourcePodIp":       "127.0.0.1",
		"transferAttempt":   attempt,
		"transferAttemptId": attemptID,
	}
}

func (f *retryFixture) finishBody(attemptID string, preserve, expedited bool) map[string]any {
	body := map[string]any{
		"migrationId":       f.scope.migration,
		"slug":              f.scope.slug,
		"mode":              "final",
		"rpcPhase":          "finish-rsync-import",
		"transferAttemptId": attemptID,
	}
	if f.isolated {
		body["acknowledgeBuilderHandoff"] = true
	}
	if preserve {
		body["preserveSource"] = true
	}
	if expedited {
		body["loadStrategy"] = "expedited"
	} else if !f.isolated {
		body["loadStrategy"] = "standard"
	}
	return body
}

func (f *retryFixture) assertFinished(attemptID string) {
	f.t.Helper()
	if f.rpc.patches != 0 {
		f.t.Fatalf("expected 0 config patches on retry, got %d", f.rpc.patches)
	}
	if !HasMountedMarker(filepath.Join(f.root, "customers"), f.scope.slug) {
		f.t.Fatal("expected .mounted marker present after retry")
	}
	if _, err := os.Lstat(f.tx.dir); !errors.Is(err, os.ErrNotExist) {
		f.t.Fatalf("expected publishing slot removed after retry, got %v", err)
	}
	if f.isolated {
		var ack builderHandoff
		ackFile, err := f.target.ackPath()
		if err != nil {
			f.t.Fatal(err)
		}
		if err := readReceipt(ackFile, &ack); err != nil {
			f.t.Fatal(err)
		}
		if ack.AttemptID != attemptID || ack.SystemConfigCommit != f.rev || ack.MigrationID != f.scope.migration {
			f.t.Fatalf("unexpected persisted builder handoff ACK: %+v", ack)
		}
	}
}

func TestFinalRetryRebindAppliedPhaseBuilder(t *testing.T) {
	t.Run("live-builder-new-attempt", func(t *testing.T) {
		f := newRetryFixture(t, true, "applied", "attempt-1", true, true, false)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		res := f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", true, true), 200)
		ack := asMap(res["builderHandoff"])
		if ack["transferAttemptId"] != "attempt-2" || ack["migrationId"] != f.scope.migration {
			t.Fatalf("unexpected builder handoff response: %+v", res)
		}
		f.assertFinished("attempt-2")
	})

	t.Run("held-released-builder-new-attempt", func(t *testing.T) {
		// Attempt 1 started while target was held (preserve=false, expedited=false),
		// released the held gate to running, and reached applied before failing.
		// Attempt 2 sees TargetHeld=false and sends preserveSource=true, loadStrategy=expedited.
		f := newRetryFixture(t, true, "applied", "attempt-1", false, false, false)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		res := f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", true, true), 200)
		ack := asMap(res["builderHandoff"])
		if ack["transferAttemptId"] != "attempt-2" || ack["migrationId"] != f.scope.migration {
			t.Fatalf("unexpected builder handoff response: %+v", res)
		}
		f.assertFinished("attempt-2")
	})

	t.Run("target-held-in-attempt-emits-builder-pending", func(t *testing.T) {
		f := newRetryFixture(t, true, "applied", "attempt-1", false, false, false)
		// Force verifyProjection to return errUnconfirmed via retryingBuilderRPC.
		f.rpc.patches = 1
		f.target.RPC = retryingBuilderRPC{f.rpc}
		d, err := f.target.openSharedDelivery(t.Context(), f.scope, f.target.finalCandidate.ops)
		if err != nil {
			t.Fatal(err)
		}
		d.builder.attempt = "attempt-1"
		d.builder.preserve = false
		err = d.publishImport(t.Context(), "", false)
		if !errors.Is(err, errBuilderPending) {
			t.Fatalf("expected errBuilderPending for held Builder target in applied phase, got %v", err)
		}
	})
}

func TestFinalRetryRebindMountedPhaseBuilderAndShared(t *testing.T) {
	t.Run("builder-live-mounted", func(t *testing.T) {
		f := newRetryFixture(t, true, "mounted", "attempt-1", true, true, true)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		res := f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", true, true), 200)
		ack := asMap(res["builderHandoff"])
		if ack["transferAttemptId"] != "attempt-2" {
			t.Fatalf("unexpected builder handoff response: %+v", res)
		}
		f.assertFinished("attempt-2")
	})

	t.Run("builder-held-released-mounted", func(t *testing.T) {
		f := newRetryFixture(t, true, "mounted", "attempt-1", false, false, true)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		res := f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", true, true), 200)
		ack := asMap(res["builderHandoff"])
		if ack["transferAttemptId"] != "attempt-2" {
			t.Fatalf("unexpected builder handoff response: %+v", res)
		}
		f.assertFinished("attempt-2")
	})

	t.Run("shared-mounted-preserves-migrating-in-pin", func(t *testing.T) {
		f := newRetryFixture(t, false, "mounted", "attempt-1", false, false, true)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		res := f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", false, false), 200)
		if res["imported"] != true || res["migrationId"] != f.scope.migration {
			t.Fatalf("unexpected shared finish response: %+v", res)
		}
		f.assertFinished("attempt-2")
		if !IsMigratingInPinned(filepath.Join(f.root, "customers"), f.scope.slug, MigratingInPinTTLMs, time.Now().UnixMilli()) {
			t.Fatal("expected migrating-in pin preserved on Shared target until post-cutover reconcile")
		}
	})

	t.Run("shared-applied-with-mounted-marker", func(t *testing.T) {
		f := newRetryFixture(t, false, "applied", "attempt-1", false, false, true)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		res := f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", false, false), 200)
		if res["imported"] != true {
			t.Fatalf("unexpected shared finish response: %+v", res)
		}
		f.assertFinished("attempt-2")
	})
}

func TestFinalRetryRebindNegativeSecurity(t *testing.T) {
	t.Run("rejects-different-migration-id", func(t *testing.T) {
		f := newRetryFixture(t, false, "mounted", "attempt-1", false, false, true)
		f.call(f.target, "prepare-rsync-import", f.prepareBody("mig-foreign", f.scope.slug, 2, "attempt-2"), 409)
	})

	t.Run("rejects-different-slug", func(t *testing.T) {
		f := newRetryFixture(t, false, "mounted", "attempt-1", false, false, true)
		// Copy alice's intent.json into bob's publishing dir and mark bob mounted:
		// cross-user fencing must still reject bob with 409.
		bobSlot, err := publicationFile(f.root, "bob", "publishing")
		if err != nil {
			t.Fatal(err)
		}
		raw, err := os.ReadFile(filepath.Join(f.tx.dir, "intent.json"))
		if err != nil {
			t.Fatal(err)
		}
		writeFixtureFile(t, bobSlot, "intent.json", raw)
		if err := WriteMountedMarker(filepath.Join(f.root, "customers"), "bob"); err != nil {
			t.Fatal(err)
		}
		f.target.Runtime.MarkMounted("bob")
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, "bob", 2, "attempt-2"), 409)
	})

	t.Run("rejects-tampered-intent-receipt", func(t *testing.T) {
		for name, mutate := range map[string]func(*stageReceipt){
			"manifest-digest": func(r *stageReceipt) { r.Manifest[0] ^= 0xff },
			"authority-hash":  func(r *stageReceipt) { r.Authority[0] ^= 0xff },
			"pod-uid":         func(r *stageReceipt) { r.Custody.PodUID = "other-pod" },
			"move-inode":      func(r *stageReceipt) { r.Moves[1].After.Inode++ },
			"phase-files":     func(r *stageReceipt) { r.Phase = "files" },
			"phase-unknown":   func(r *stageReceipt) { r.Phase = "unknown" },
		} {
			t.Run(name, func(t *testing.T) {
				f := newRetryFixture(t, true, "mounted", "attempt-1", true, true, true)
				tampered := f.tx.stageReceipt
				tampered.Moves = append([]publishMove(nil), tampered.Moves...)
				mutate(&tampered)
				if err := writeReceipt(filepath.Join(f.tx.dir, "intent.json"), tampered); err != nil {
					t.Fatal(err)
				}
				f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 409)
			})
		}
	})

	t.Run("rejects-tampered-source-receipt", func(t *testing.T) {
		f := newRetryFixture(t, false, "mounted", "attempt-1", false, false, true)
		actFile := filepath.Join(f.root, ".octogee-migration-activation", f.scope.slug, "activation.json")
		raw, err := os.ReadFile(actFile)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		src := asMap(doc["sourceWorkspaceIdentities"])
		src["migrationId"] = "mig-tampered"
		updated, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(actFile, updated, 0o600); err != nil {
			t.Fatal(err)
		}
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 409)
	})

	t.Run("rejects-tampered-activation-manifest", func(t *testing.T) {
		f := newRetryFixture(t, true, "mounted", "attempt-1", true, true, true)
		actFile := filepath.Join(f.root, ".octogee-migration-activation", f.scope.slug, "activation.json")
		raw, err := os.ReadFile(actFile)
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatal(err)
		}
		doc["appliedFingerprint"] = "tampered-fingerprint"
		updated, err := json.Marshal(doc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(actFile, updated, 0o600); err != nil {
			t.Fatal(err)
		}
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 409)
	})

	t.Run("rejects-finalized-slot-absent", func(t *testing.T) {
		f := newRetryFixture(t, false, "mounted", "attempt-1", false, false, true)
		if err := os.RemoveAll(f.tx.dir); err != nil {
			t.Fatal(err)
		}
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 409)
	})

	t.Run("rejects-downgrading-live-builder-attempt", func(t *testing.T) {
		f := newRetryFixture(t, true, "applied", "attempt-1", true, true, false)
		f.call(f.target, "prepare-rsync-import", f.prepareBody(f.scope.migration, f.scope.slug, 2, "attempt-2"), 200)
		f.stageSourceReceiptIntoSession(f.scope.slug)
		f.call(f.target, "finish-rsync-import", f.finishBody("attempt-2", false, false), 409)
		var persisted stageReceipt
		if err := readReceipt(filepath.Join(f.tx.dir, "intent.json"), &persisted); err != nil {
			t.Fatal(err)
		}
		if persisted.Attempt != "attempt-1" || !persisted.Preserve || !persisted.Expedited {
			t.Fatalf("refused downgrade mutated intent: %+v", persisted)
		}
	})

	t.Run("rejects-unadmitted-attempt-in-publish", func(t *testing.T) {
		f := newRetryFixture(t, true, "applied", "attempt-1", true, true, false)
		d, err := f.target.openSharedDelivery(t.Context(), f.scope, f.target.finalCandidate.ops)
		if err != nil {
			t.Fatal(err)
		}
		d.builder.attempt = "attempt-unadmitted"
		d.builder.preserve = true
		if err := d.publish(t.Context(), "", true); !errors.Is(err, errRefuseStage) {
			t.Fatalf("expected errRefuseStage for unadmitted attempt, got %v", err)
		}
		if !reflect.DeepEqual(d.tx.Attempt, "attempt-1") {
			t.Fatalf("unadmitted attempt mutated tx.Attempt to %q", d.tx.Attempt)
		}
	})
}
