package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

type stagedDetach struct {
	GatewayRPCClient
	detached int
}

func (d *stagedDetach) AgentsDetach(_ context.Context, id string) error {
	if id != "octogee-alice-coach" {
		return errRefuseStage
	}
	d.detached++
	return nil
}

// The source loses database access as soon as Fleet transfers ownership
// after push, before the target finishes publishing the new runtime.
type sourceProbe struct {
	deliveryOps
	queries int
	denied  bool
}

func (p *sourceProbe) QueryPostgresStore(ctx context.Context, anchor runtimerestore.PostgresAnchor, query string) ([]map[string]any, error) {
	p.queries++
	if p.denied {
		return nil, fmt.Errorf("fixture: ownership transferred")
	}
	return p.deliveryOps.QueryPostgresStore(ctx, anchor, query)
}

func TestSourceExportReceiptScope(t *testing.T) {
	epoch, next := int64(1), int64(2)
	proof := sourceExportReceipt{Version: 16, Custody: sourcetransferstage.IdentityCustody{
		MigrationID: "mig-test", UID: "u1", GatewayID: "src", PodUID: "pod-src", Epoch: &epoch,
	}}
	proof.Roster[0], proof.Manifest[0] = 1, 2
	if !proof.matches(proof) || proof.matches(sourceExportReceipt{}) {
		t.Fatal("missing or invalid proof")
	}
	for name, change := range map[string]func(*sourceExportReceipt){
		"epoch":         func(p *sourceExportReceipt) { p.Custody.Epoch = &next },
		"no-epoch":      func(p *sourceExportReceipt) { p.Custody.Epoch = nil },
		"pod":           func(p *sourceExportReceipt) { p.Custody.PodUID = "replacement" },
		"user":          func(p *sourceExportReceipt) { p.Custody.UID = "other" },
		"gateway":       func(p *sourceExportReceipt) { p.Custody.GatewayID = "other" },
		"migration":     func(p *sourceExportReceipt) { p.Custody.MigrationID = "mig-new" },
		"manifest":      func(p *sourceExportReceipt) { p.Manifest[0]++ },
		"zero-manifest": func(p *sourceExportReceipt) { p.Manifest = [32]byte{} },
		"roster":        func(p *sourceExportReceipt) { p.Roster[0]++ },
		"zero-roster":   func(p *sourceExportReceipt) { p.Roster = [32]byte{} },
		"held":          func(p *sourceExportReceipt) { p.HeldFor = "other" },
		"schema":        func(p *sourceExportReceipt) { p.Version++ },
		"zero-schema":   func(p *sourceExportReceipt) { p.Version = 0 },
	} {
		changed := proof
		change(&changed)
		invalid := name == "zero-manifest" || name == "zero-roster" || name == "zero-schema"
		if changed.matches(proof) || invalid && changed.matches(changed) || !invalid && !changed.matches(changed) {
			t.Errorf("unexpected match result for changed %s", name)
		}
	}
	shared := proof
	shared.Custody.Epoch = nil
	shared.Exported = map[string]retiredAgent{"octogee-alice-coach": {Store: "s", Schema: "sc"}}
	if shared.valid() || shared.matches(shared) {
		t.Fatal("accepted shared export receipt without epoch")
	}
}

// The target can be restarting after its config was applied.
type retryingBuilderRPC struct{ *deliveryRPC }

func (r retryingBuilderRPC) ConfigGet(ctx context.Context) (ConfigGetResult, error) {
	if r.patches > 0 {
		return ConfigGetResult{}, errUnconfirmed
	}
	return r.deliveryRPC.ConfigGet(ctx)
}

func TestNativeRsyncSharedStaging(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 40*time.Second)
	defer cancel()
	plan, src, _ := anchorTransferFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	archived := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-harbor-coach", StoreID: "a0556906-dcae-4809-9f22-9ee01d658379", Schema: "alice_harbor"}
	active := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-tide-coach", StoreID: "a0556906-dcae-4809-9f22-9ee01d658380", Schema: "alice_tide"}
	carried := []fleetbroker.AgentAnchor{plan.Anchors[0], archived, active}
	var isolated, cutOver, reassigned, preparing atomic.Bool
	var reports, preparedReads atomic.Int32
	var started atomic.Int64
	started.Store(100)
	var rejectNextReport atomic.Bool
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/openclaw/voice/v1/migration":
			fmt.Fprint(w, `{"activeCalls":0}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","customerMmUserId":"abcdefghijklmnopqrstuvwxyz"}}`)
		case "/internal/fleet/uid-for-slug":
			var req map[string]string
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				w.WriteHeader(400)
				return
			}
			if req["gatewayId"] == "discard" && !reassigned.Load() {
				w.WriteHeader(404)
				return
			}
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/assignment-roster":
			var req map[string]string
			if json.NewDecoder(r.Body).Decode(&req) != nil {
				w.WriteHeader(400)
				return
			}
			if req["gatewayId"] == "builder" && !reassigned.Load() || cutOver.Load() {
				fmt.Fprint(w, `{"assignments":[]}`)
				return
			}
			if preparing.Load() {
				fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":1,"state":"serving"}]}`)
				return
			}
			fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":1,"state":"quiescing"}]}`)
		case "/internal/fleet/agent-anchors/report":
			want, ids := plan.Anchors, []string{"octogee-alice-coach"}
			if isolated.Load() {
				want = []fleetbroker.AgentAnchor{plan.Anchors[0], active}
				ids = append(ids, active.AgentID)
			}
			var input fleetbroker.ReportAgentAnchorsInput
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Migration == nil || input.Migration.MigrationID != "mig-test" || input.AssignmentState != "quiescing" || input.AssignmentEpoch == nil || *input.AssignmentEpoch != 1 || input.UID != "u1" || input.Slug != "alice" || !reflect.DeepEqual(input.Anchors, want) || !reflect.DeepEqual(input.ConfiguredAgentIDs, ids) {
				t.Error("incorrect anchor report")
				http.Error(w, "bad report", 400)
				return
			}
			if reports.Add(1) == 1 || rejectNextReport.Swap(false) {
				http.Error(w, "refused", 409)
				return
			}
			w.WriteHeader(204)
		case "/internal/fleet/agent-anchors/read":
			var b map[string]any
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
				http.Error(w, "bad", 400)
				return
			}
			if (b["migrationId"] != "mig-test" && !(b["gatewayId"] == "src" && b["migrationId"] == nil && b["uid"] == "u1")) || b["slug"] != "alice" {
				http.Error(w, "bad", 400)
				return
			}
			if isolated.Load() {
				if b["gatewayId"] == "src" {
					if preparing.Load() {
						if b["uid"] != "u1" || b["migrationId"] != "mig-test" {
							w.WriteHeader(403)
							return
						}
						preparedReads.Add(1)
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"anchors": carried, "archivedAgentIds": []string{archived.AgentID}})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{"anchors": carried, "archivedAgentIds": []string{archived.AgentID}, "assignment": map[string]any{"uid": "u1", "state": "quiescing", "epoch": 1}, "migration": map[string]any{"migrationId": "mig-test", "sourceGatewayId": "src", "sourceEpoch": 1, "claimStartedAt": 100}, "builderToShared": true})
				}
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"anchors": plan.Anchors, "assignment": map[string]any{"uid": "u1", "state": "quiescing", "epoch": 1},
				"migration": map[string]any{"migrationId": "mig-test", "sourceGatewayId": "src", "sourceEpoch": 1, "claimStartedAt": started.Load()}, "sharedToShared": b["gatewayId"] == "dst"})
		default:
			http.NotFound(w, r)
		}
	}))
	defer broker.Close()
	fixture := filepath.Join(t.TempDir(), "fixture")
	check(os.WriteFile(fixture, []byte("fixture"), 0600))
	rpc := &stagedDetach{}
	gateway := func(id, root string) *MigrationHTTPState {
		env := func(k string) string {
			switch k {
			case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
				return fixture
			case "OPENCLAW_GATEWAY_TOKEN":
				return "fixture"
			case "GATEWAY_EDGE_INTERNAL_URL", "FLEET_BROKER_URL", "OCTOGEE_API_URL":
				return broker.URL
			case "GATEWAY_ID":
				return id
			case "GATEWAY_CLASS":
				if id == "builder" {
					return "isolated"
				}
			case "OPENCLAW_DIR":
				return root
			case "OPENCLAW_CONFIG_PATH":
				if id == "src" && isolated.Load() {
					return filepath.Join(root, "system_config", "openclaw.json")
				}
			case "GITEA_URL":
				return "http://gitea.local:3000"
			case "POD_UID":
				return "pod-" + id
			}
			return ""
		}
		return &MigrationHTTPState{GatewayID: id, OpenClawDir: root, LookupEnv: env, RPC: rpc, Runtime: NewRuntimeTracker(), Lifecycle: &LifecycleService{Broker: NewProvisionerBroker(id, id, env, broker.Client())},
			ReadImportPermit: func(context.Context, string) (string, error) { return "permitted", nil }}
	}
	write := func(root, rel, val string) {
		file := filepath.Join(root, rel)
		check(os.MkdirAll(filepath.Dir(file), 0700))
		check(os.WriteFile(file, []byte(val), 0600))
	}
	const identityPath = "customers/alice/IDENTITY.md"
	const home = "agents/octogee-alice-coach/agent/codex-home/"
	seed := func(t *testing.T, src string) {
		t.Helper()
		write(src, identityPath, "original")
		write(src, "customer-keys/alice/fixture", "fixture")
		write(src, home+"state.sqlite", "")
		write(src, home+"tmp/ignored", "ignored")
		write(src, "customers/alice/.system/.mounted", "ignored")
		write(src, "git-metadata/alice/workspace.git/HEAD", "ref: refs/heads/main")
		if out, err := exec.CommandContext(ctx, "sqlite3", "-bail", "-batch", "-init", "/dev/null", filepath.Join(src, home, "state.sqlite"), "CREATE TABLE data(i); INSERT INTO data VALUES(42);").CombinedOutput(); err != nil {
			t.Fatalf("seed Codex database: %v %s", err, out)
		}
		write(src, "applied-fingerprints.json", `{"alice":"abcdefabcdef0123"}`)
		write(src, "secrets/mattermost-accounts.json", `{"alice-coach":"fixture"}`)
		write(src, "openclaw.json", fmt.Sprintf(`{"agents":{"entries":{"octogee-alice-coach":{"workspace":%q}}},"channels":{"mattermost":{"accounts":{"alice-coach":{"allowFrom":["abcdefghijklmnopqrstuvwxyz"],"groupAllowFrom":["abcdefghijklmnopqrstuvwxyz"]}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`, filepath.Join(src, "customers/alice")))
	}
	seed(t, src)
	dst := t.TempDir()
	from, to := gateway("src", src), gateway("dst", dst)
	scope := transferScope{"mig-test", "alice", "final"}
	stage, received := t.TempDir(), t.TempDir()
	landing, err := os.MkdirTemp(dst, ".migration-landing-")
	check(err)
	source, sources, err := from.stageSharedSource(ctx, scope, stage, nil)
	check(err)
	if rpc.detached != 1 {
		t.Fatal("detach not confirmed")
	}
	cred := transferCredentials{"fixture", "fixture"}
	bind := netip.MustParseAddrPort("127.0.0.1:0")
	listener, err := openTransfer(t.TempDir(), received, bind, bind.Addr(), cred)
	check(err)
	defer listener.stop()
	destination := transferDestination{bind.Addr().String(), int(listener.addr.Port()), listener.cert, cred}
	check(destination.push(ctx, "final", sources))
	select {
	case <-listener.done:
		check(listener.err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	epoch := int64(1)
	custody := sourcetransferstage.IdentityCustody{MigrationID: scope.migration, UID: "u1", GatewayID: "src", PodUID: "pod-src", Epoch: &epoch}
	target, err := to.stageSharedTarget(ctx, scope, received, landing, custody)
	check(err)
	for name, want := range map[string]string{identityPath: "original", "git-metadata/alice/workspace.git/HEAD": "ref: refs/heads/main"} {
		if raw, err := os.ReadFile(filepath.Join(landing, name)); err != nil || string(raw) != want {
			t.Fatalf("landed %s: %v %q", name, err, raw)
		}
	}
	if out, err := exec.CommandContext(ctx, "sqlite3", "-bail", "-batch", "-noheader", "-init", "/dev/null", filepath.Join(landing, home, "state.sqlite"), "SELECT i FROM data;").CombinedOutput(); err != nil || strings.TrimSpace(string(out)) != "42" {
		t.Fatalf("Codex database: %v %s", err, out)
	}
	for _, name := range []string{"customers/alice/.system/.mounted", home + "tmp", home + ".octogee-codex-snapshots", "agents/octogee-alice-coach/agent/.octogee-snapshot"} {
		if _, err := os.Lstat(filepath.Join(landing, name)); !os.IsNotExist(err) {
			t.Fatal("unexpected private artifact", name, err)
		}
	}
	store := runtimerestore.AgentStorePath(landing, plan.Anchors[0].AgentID)
	got, err := plan.Ops.ReadPostgresAgentAnchor(ctx, store)
	check(err)
	if got == nil || got.StoreID != plan.Anchors[0].StoreID {
		t.Fatal(got)
	}
	if dirExists(filepath.Join(dst, "agents")) || len(to.Runtime.MountedUsers()) != 0 {
		t.Fatal("staging published an unverified target")
	}
	if _, err := from.prepareSharedPatch(ctx, target, nil); err == nil {
		t.Fatal("accepted a different gateway target")
	}
	write(dst, "secrets/mattermost-accounts.json", `{"alice-proj-old":"obsolete","other-coach":"keep"}`)
	targetPatch, err := to.prepareSharedPatch(ctx, target, map[string]any{"agents": map[string]any{"entries": map[string]any{}}})
	check(err)
	values, err := mmsecrets.ReadSecrets(dst)
	check(err)
	if len(values) != 2 || values["alice-coach"] != "fixture" || values["other-coach"] != "keep" || !targetPatch.SecretsChanged {
		t.Fatal("wrong account rotation")
	}
	entry := asMap(asMap(asMap(targetPatch.Patch["agents"])["entries"])["octogee-alice-coach"])
	if entry["workspace"] != filepath.Join(dst, "customers", "alice") {
		t.Fatal("source workspace leaked into target")
	}
	current := map[string]any{
		"agents":   map[string]any{"entries": map[string]any{"octogee-alice-coach": map[string]any{"model": "local", "default": true}, "octogee-other-coach": map[string]any{"model": "other"}}},
		"channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": map[string]any{}, "alice-proj-old": map[string]any{}, "other-coach": map[string]any{}}}},
		"bindings": []any{map[string]any{"agentId": "octogee-alice-coach", "match": map[string]any{"channel": "discord", "accountId": "custom"}}},
	}
	change, err := from.prepareSharedPatch(ctx, source, current)
	check(err)
	rawPatch, err := json.Marshal(change.Patch)
	check(err)
	if bytes.Contains(rawPatch, []byte("fixture")) {
		t.Fatalf("raw account token in the config patch: %s", rawPatch)
	}
	coachPatch := asMap(asMap(asMap(change.Patch["agents"])["entries"])["octogee-alice-coach"])
	accounts := mattermostAccounts(change.Patch)
	stale, listed := accounts["alice-proj-old"]
	if coachPatch["model"] != "local" || coachPatch["default"] != true || !listed || stale != nil || accounts["alice-coach"] == nil || bytes.Contains(rawPatch, []byte("other-coach")) || !change.SecretContractChanged {
		t.Fatalf("patch lost a local setting, kept a removed account or reached another user: %s", rawPatch)
	}
	if want := []string{"alice-coach"}; !reflect.DeepEqual(change.Routing, want) || !reflect.DeepEqual(change.RestartExisting, want) {
		t.Fatal("wrong routing activation", change.Routing, change.RestartExisting)
	}
	if peer := os.Getenv("OCTOGEE_RSYNC_TS_PEER"); peer != "" {
		tmp := t.TempDir()
		const raw = `{"agents":{"entries":{"octogee-alice-coach":{"model":"local","default":true,"tools":{"profile":"minimal","alsoAllow":["known"]}},"octogee-other-coach":{"model":"other"}}},"channels":{"mattermost":{"accounts":{"alice-coach":{},"alice-proj-old":{},"other-coach":{}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"discord","accountId":"custom"}}]}`
		var current map[string]any
		check(json.Unmarshal([]byte(raw), &current))
		check(os.WriteFile(filepath.Join(tmp, "current.json"), []byte(raw), 0600))
		if out, err := exec.CommandContext(ctx, "node", peer, "patch-manifest", tmp, src).CombinedOutput(); err != nil {
			t.Fatalf("TS patch: %v %s", err, out)
		}
		expected, err := os.ReadFile(filepath.Join(tmp, "expected.json"))
		check(err)
		var want struct {
			Patch  map[string]any
			Result struct {
				RoutingActivationRequired, SecretContractChanged bool
				RestartExistingAccountIds                        []string
			}
		}
		check(json.Unmarshal(expected, &want))
		change, err := from.prepareSharedPatch(ctx, source, current)
		check(err)
		rawPatch, err := json.Marshal(change.Patch)
		check(err)
		if bytes.Contains(rawPatch, []byte("fixture")) {
			t.Fatal("raw fixture token in config patch")
		}
		var patch map[string]any
		check(json.Unmarshal(rawPatch, &patch))
		if !reflect.DeepEqual(patch, want.Patch) || len(change.Routing) == 0 || !want.Result.RoutingActivationRequired || !reflect.DeepEqual(change.RestartExisting, want.Result.RestartExistingAccountIds) || change.SecretContractChanged != want.Result.SecretContractChanged {
			t.Fatalf("shared patch mismatch: %s vs %s", rawPatch, expected)
		}
	}
	for _, root := range []string{src, dst} {
		write(root, identityPath, "temporary")
		if root == src {
			check(source.Restore(ctx))
		} else {
			check(target.Restore(ctx))
		}
		data, err := os.ReadFile(filepath.Join(root, identityPath))
		if err != nil || string(data) != "original" {
			t.Fatal(root, err)
		}
		if peer := os.Getenv("OCTOGEE_RSYNC_TS_PEER"); peer != "" {
			if out, err := exec.CommandContext(ctx, "node", peer, "verify-manifest", root, root).CombinedOutput(); err != nil {
				t.Fatalf("TS manifest: %v %s", err, out)
			}
		}
	}

	// Use a real pre-copy owner record and fail the first anchor ACK. The
	// rollback must detach the new roster and recover the previous tree.
	write(dst, identityPath, "pre-copy")
	proof, err := to.preCopyReceipt(ctx, dst, scope)
	check(err)
	receipt, err := publicationFile(dst, scope.slug, "pre.json")
	check(err)
	check(writeReceipt(receipt, proof))
	live := &deliveryRPC{root: dst}
	to.RPC = live
	to.Lifecycle = NewLifecycleService("dst", "shared", dst, false, "", to.Lifecycle.Broker, live, to.Runtime, to.LookupEnv, nil)
	schemaVersion := func() (int, error) { return 16, nil }
	to.finalCandidate = &finalTransferCandidate{schemaVersion: schemaVersion}
	open := func() *sharedDelivery {
		d, err := to.openSharedDelivery(ctx, scope, deliveryOps{plan.Ops})
		check(err)
		return d
	}
	if err := open().publish(ctx, landing, false); err == nil {
		t.Fatal("failed anchor ACK accepted")
	}
	raw, err := os.ReadFile(filepath.Join(dst, identityPath))
	check(err)
	if string(raw) != "pre-copy" || live.detached != 1 || HasMountedMarker(filepath.Join(dst, "customers"), "alice") {
		t.Fatal("unrolled admission", string(raw), live.detached)
	}
	pub, key := testEd25519Pair(t)
	from.PublicKey, to.PublicKey = pub, pub
	call := signedTransferCall(t, key)
	sourceRPC := &deliveryRPC{root: src, ready: true}
	from.RPC = sourceRPC
	probe := &sourceProbe{deliveryOps: deliveryOps{plan.Ops}}
	from.finalCandidate = &finalTransferCandidate{schemaVersion: schemaVersion, ops: probe}
	control := func() map[string]any { return map[string]any{"slug": scope.slug, "migrationId": scope.migration} }
	resume := control()
	resume["role"] = "source"
	call(from, "resume", resume, 200)
	if sourceRPC.restored != 1 || sourceRPC.patches != 1 {
		t.Fatal("source did not resume")
	}
	prepare, finish, push := "prepare-rsync-import", "finish-rsync-import", "push-rsync-state"
	body := func(phase string) map[string]any {
		b := control()
		b["rpcPhase"], b["mode"], b["configTransferMode"] = phase, "final", ActivationManifestTransfer
		if phase != push {
			b["transferAttemptId"] = "last"
		}
		if phase != finish {
			b["transferUser"], b["transferKey"] = "fixture", "fixture"
		}
		if phase == prepare {
			b["transferAttempt"], b["sourcePodIp"] = 1, "127.0.0.1"
		}
		return b
	}
	transferPhase := func(t *testing.T, target *MigrationHTTPState, mode string) {
		t.Helper()
		call := signedTransferCall(t, key)
		phase := func(op string) map[string]any {
			b := body(op)
			b["mode"] = mode
			delete(b, "configTransferMode")
			return b
		}
		// An isolated boot can leave an empty agent directory. The keys and
		// pre-copy phases must neither create nor change the agent tree.
		agentTree := func() (directoryKey, string) {
			dir := filepath.Join(target.OpenClawDir, "agents")
			key, err := dirKey(target.OpenClawDir, dir)
			if err != nil {
				t.Fatal(err)
			}
			if key.Inode == 0 {
				return key, ""
			}
			digest, err := treeDigest(ctx, target.OpenClawDir, dir)
			if err != nil {
				t.Fatal(err)
			}
			return key, digest
		}
		before, digest := agentTree()
		prepared := call(target, prepare, phase(prepare), 200)
		send := phase(push)
		send["targetHost"], send["targetPort"], send["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
		send["includeActivationManifest"] = mode == "final"
		call(from, push, send, 200)
		if mode != "final" {
			call(target, finish, phase(finish), 200)
			if after, got := agentTree(); after != before || got != digest || HasMountedMarker(filepath.Join(target.OpenClawDir, "customers"), "alice") {
				t.Fatal("pre-copy published agent or mount")
			}
		}
	}
	to.finalCandidate = nil
	call(to, prepare, body(prepare), 409)
	to.finalCandidate = &finalTransferCandidate{schemaVersion: schemaVersion, ops: deliveryOps{plan.Ops}}
	prepared := call(to, prepare, body(prepare), 200)
	send := body(push)
	send["targetHost"], send["targetPort"], send["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
	send["includeActivationManifest"] = true
	probe.queries = 0
	from.finalCandidate.schemaVersion = func() (int, error) { return 17, nil }
	call(from, push, send, 409)
	if sourceRPC.detached != 0 {
		t.Fatal("detached source with incompatible schema")
	}
	from.finalCandidate.schemaVersion = schemaVersion
	probe.denied = true
	call(from, push, send, 409)
	if sourceRPC.detached != 0 || probe.queries != 2 {
		t.Fatal("failed first export authorized a retry")
	}
	probe.denied = false
	// A completed detach and successful schema check cannot stand in for
	// the final send. Close a private listener before sending to it.
	closed, err := openTransfer(t.TempDir(), t.TempDir(), bind, bind.Addr(), cred)
	check(err)
	closed.stop()
	failed := body(push)
	failed["targetHost"], failed["targetPort"], failed["targetCertificatePem"] = bind.Addr().String(), int(closed.addr.Port()), closed.cert
	failed["includeActivationManifest"] = true
	call(from, push, failed, 409)
	if sourceRPC.detached != 1 || probe.queries != 3 || len(from.verifiedExports) != 0 {
		t.Fatal("failed push established a receipt")
	}
	call(from, push, send, 200)
	if sourceRPC.detached != 2 || probe.queries != 4 {
		t.Fatal("missing first verification")
	}
	probe.denied = true
	live.delayRestart = true
	call(to, finish, body(finish), 409)
	if live.patches != 1 || live.detached != 1 || len(to.Runtime.MountedUsers()) != 0 {
		t.Fatal("unconfirmed runtime published or rolled back")
	}
	t.Run("detached-export-retry", func(t *testing.T) {
		call := signedTransferCall(t, key)
		// A new receiver can be used only under the identical source proof.
		listener, err := openTransfer(t.TempDir(), t.TempDir(), bind, bind.Addr(), cred)
		if err != nil {
			t.Fatal(err)
		}
		defer listener.stop()
		retry := body(push)
		retry["targetHost"], retry["targetPort"], retry["targetCertificatePem"] = bind.Addr().String(), int(listener.addr.Port()), listener.cert
		retry["includeActivationManifest"] = true
		cutOver.Store(true)
		call(from, push, retry, 409)
		cutOver.Store(false)
		if sourceRPC.detached != 2 || probe.queries != 4 {
			t.Fatal("stale custody reached detach")
		}
		call(from, push, retry, 200)
		if sourceRPC.detached != 3 || probe.queries != 4 {
			t.Fatal("retry probed transferred stores or skipped detach")
		}
		// A restarted source supervisor on the same pod loses in-memory
		// verifiedExports and must still reuse its persisted export proof.
		restarted := gateway("src", src)
		restarted.PublicKey = pub
		restarted.RPC = sourceRPC
		restarted.finalCandidate = &finalTransferCandidate{schemaVersion: schemaVersion, ops: probe}
		listener2, err := openTransfer(t.TempDir(), t.TempDir(), bind, bind.Addr(), cred)
		if err != nil {
			t.Fatal(err)
		}
		defer listener2.stop()
		retry["targetHost"], retry["targetPort"], retry["targetCertificatePem"] = bind.Addr().String(), int(listener2.addr.Port()), listener2.cert
		call(restarted, push, retry, 200)
		if sourceRPC.detached != 4 || probe.queries != 4 {
			t.Fatal("restarted source probed transferred stores or skipped detach")
		}
		started.Store(101)
		call(from, push, retry, 409)
		started.Store(100)
		if sourceRPC.detached != 4 || probe.queries != 5 {
			t.Fatal("new claim reused prior export")
		}
	})
	probe.denied = false
	live.ready = true
	// A healthy account can still be on the old binding. Wait for a
	// fresh start without restarting it a second time on verification.
	call(to, "activate-import", control(), 409)
	if live.stops != 1 || live.started != 1 || live.patches != 1 {
		t.Fatal("retried an already applied routing change")
	}
	live.delayRestart = false
	call(to, "activate-import", control(), 200)
	raw, err = os.ReadFile(filepath.Join(dst, identityPath))
	check(err)
	if string(raw) != "original" || live.patches != 1 || live.restored != 2 || reports.Load() != 3 || !HasMountedMarker(filepath.Join(dst, "customers"), "alice") || !reflect.DeepEqual(to.Runtime.MountedUsers(), []string{"alice"}) {
		t.Fatal("interrupted activation lost identity or repeated publication", live.patches, live.restored, reports.Load(), string(raw))
	}
	if fp, pending := accountVerifyPendingFingerprint(to.Lifecycle.appliedFP["alice"]); !pending || fp == "" {
		t.Fatal("shared activation did not leave its account allowlists for the first reconcile to verify", to.Lifecycle.appliedFP["alice"])
	}

	for _, tc := range []struct {
		name                 string
		held, cancel, shared bool
	}{
		{name: "builder-live"},
		{name: "builder-held", held: true},
		{name: "cancel-live", cancel: true},
		{name: "cancel-held", cancel: true, held: true},
		{name: "cancel-shared", cancel: true, shared: true},
	} {
		held := tc.held
		t.Run(tc.name, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			call := signedTransferCall(t, key)
			root := t.TempDir()
			target := gateway("builder", root)
			target.PublicKey = pub
			rev := strings.Repeat("a", 40)
			accepted := false
			claimAt := int64(1700000000000)
			target.finalCandidate = &finalTransferCandidate{schemaVersion: schemaVersion, ops: deliveryOps{plan.Ops}, git: func(cwd string, args []string, key string) (string, bool) {
				switch args[0] {
				case "ls-remote":
					if !accepted {
						return "", false
					}
					return rev + "\trefs/heads/main", true
				case "rev-parse":
					return rev, true
				}
				return "", false
			}}
			_, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "builder", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: claimAt, OverlayAppliedAt: &claimAt})
			check(err)
			_, err = sysconfiglease.DisableSystemConfigWatch(ctx, root, "alice", sysconfiglease.WatchFenceOptions{RuntimeProjection: true})
			check(err)
			const pod = "pod-builder"
			entries := map[string]any{SafeDefaultAgentID: map[string]any{}}
			config := map[string]any{"agents": map[string]any{"entries": entries}, "cron": map[string]any{"enabled": false}, "channels": map[string]any{"mattermost": map[string]any{"enabled": false}}}
			data, err := json.Marshal(config)
			check(err)
			write(root, "openclaw.json", string(data))
			runtime := &deliveryRPC{cfg: config, root: root}
			target.RPC = runtime
			target.Lifecycle = NewLifecycleService("builder", "isolated", root, true, "alice", target.Lifecycle.Broker, runtime, target.Runtime, target.LookupEnv, nil)
			alive := transferSupervisor(t, target, !held)
			if !held && !tc.cancel {
				check(os.MkdirAll(filepath.Join(root, "agents", "octogee-alice-coach", "agent"), 0700))
			}
			if held {
				target.finalCandidate.cli = func(ctx context.Context, args ...string) ([]byte, error) {
					if reflect.DeepEqual(args, []string{"agents", "list", "--json"}) {
						return []byte("[]"), nil
					}
					const id = "octogee-alice-coach"
					workspace, dir := filepath.Join(root, "customers", "alice"), filepath.Join(root, "agents", id, "agent")
					if !reflect.DeepEqual(args, []string{"agents", "add", id, "--workspace", workspace, "--agent-dir", dir, "--non-interactive", "--json"}) {
						return nil, errRefuseStage
					}
					entries[id] = map[string]any{"workspace": workspace, "agentDir": dir}
					return json.Marshal(map[string]string{"agentId": id, "workspace": workspace, "agentDir": dir})
				}
			}
			if tc.shared {
				target = gateway("discard", t.TempDir())
				root = target.OpenClawDir
				target.PublicKey = pub
				target.finalCandidate = &finalTransferCandidate{}
				target.Lifecycle = NewLifecycleService(target.GatewayID, "shared", root, false, "", target.Lifecycle.Broker, runtime, target.Runtime, target.LookupEnv, nil)
			}
			for _, mode := range []string{"keys", "pre", "final"} {
				if mode == "final" && tc.cancel {
					write(root, "customers/other/data", "witness")
					call(target, "unmount", map[string]any{"slug": "alice", "migrationId": "stale"}, 409)
					reassigned.Store(true)
					call(target, "unmount", control(), 409)
					reassigned.Store(false)
					write(root, identityPath, "changed")
					call(target, "unmount", control(), 409)
					for _, path := range []string{"customer-keys/alice/fixture", identityPath, "git-metadata/alice/workspace.git/HEAD"} {
						_, err := os.Stat(filepath.Join(root, path))
						check(err)
					}
					write(root, identityPath, "original")
					for i := 0; i < 2; i++ {
						if call(target, "unmount", control(), 200)["unmounted"] != false {
							t.Fatal("reported an uncommitted workspace as mounted")
						}
					}
					for _, parent := range []string{"customer-keys", "customers", "git-metadata"} {
						if dirExists(filepath.Join(root, parent, "alice")) {
							t.Fatal("staged directory remained", parent)
						}
					}
					if raw, err := os.ReadFile(filepath.Join(root, "customers/other/data")); err != nil || string(raw) != "witness" {
						t.Fatal("changed another tenant")
					}
					if !tc.shared {
						gate, err := target.ProcessGate.Read()
						check(err)
						if gate.Role != "normal" || (gate.Mode == "held") != held || alive.Load() == held {
							t.Fatal("wrong post-rollback state")
						}
					}
					return
				}
				transferPhase(t, target, mode)
			}
			finalize := body(finish)
			delete(finalize, "configTransferMode")
			finalize["preserveSource"], finalize["acknowledgeBuilderHandoff"] = true, true
			finalize["loadStrategy"] = "expedited"
			if held {
				call(target, finish, finalize, 409)
				if runtime.patches != 0 || alive.Load() || dirExists(filepath.Join(root, "agents")) {
					t.Fatal("held import accepted preserveSource")
				}
				delete(finalize, "preserveSource")
				delete(finalize, "loadStrategy")
			}
			if !held {
				target.RPC = retryingBuilderRPC{runtime}
				if response := call(target, finish, finalize, 409); response["error"] != "builder handoff pending" || runtime.patches != 1 || HasMountedMarker(filepath.Join(root, "customers"), "alice") {
					t.Fatal("unconfirmed verification was not resumable", response)
				}
				finalize["readBuilderHandoffOnly"] = true
				call(target, finish, finalize, 404)
				delete(finalize, "readBuilderHandoffOnly")
				reassigned.Store(true)
				if response := call(target, finish, finalize, 409); response["error"] == "builder handoff pending" {
					t.Fatal("reassigned target resumable")
				}
				reassigned.Store(false)
				previous := target.rsyncAttempts[scope]
				target.rsyncAttempts[scope] = rsyncAttempt{Attempt: 2, ID: "new"}
				finalize["readBuilderHandoffOnly"] = true
				if response := call(target, finish, finalize, 404); response["error"] != "superseded transfer attempt" {
					t.Fatal("superseded ACK read treated as pending")
				}
				delete(finalize, "readBuilderHandoffOnly")
				if response := call(target, finish, finalize, 409); response["error"] == "builder handoff pending" {
					t.Fatal("superseded attempt resumable")
				}
				target.rsyncAttempts[scope] = previous
				target.RPC = runtime
			}
			if response := call(target, finish, finalize, 409); !held && response["error"] != "builder handoff pending" {
				t.Fatal("missing Git acknowledgment was not resumable", response)
			}
			if !reflect.DeepEqual(runtime.profiled, []string{"octogee-alice-coach"}) || runtime.patches != 1 {
				t.Fatal("runtime patch not committed before Git failure")
			}
			finalize["readBuilderHandoffOnly"] = true
			call(target, finish, finalize, 404)
			delete(finalize, "readBuilderHandoffOnly")
			finalize["transferAttemptId"] = "stale"
			call(target, finish, finalize, 409)
			finalize["transferAttemptId"] = "last"
			accepted = true
			result := call(target, finish, finalize, 200)
			if ready, err := target.ReadinessGate.Released(); err != nil || !ready || !alive.Load() {
				t.Fatal("standby readiness not released")
			}
			receipt := asMap(result["builderHandoff"])
			if receipt["systemConfigCommit"] != rev || receipt["targetPodUid"] != pod || receipt["transferAttemptId"] != "last" || receipt["uid"] != "u1" || receipt["migrationId"] != "mig-test" || receipt["sourceGatewayId"] != "src" {
				t.Fatal("unexpected handoff")
			}
			finalize["readBuilderHandoffOnly"] = true
			if !reflect.DeepEqual(result, call(target, finish, finalize, 200)) {
				t.Fatal("replay changed receipt")
			}
			finalize["transferAttemptId"] = "stale"
			call(target, finish, finalize, 404)
			if runtime.patches != 1 || reports.Load() != 3 || held && runtime.restored != 0 || !held && runtime.restored != 1 {
				t.Fatal("duplicate application or anchor report")
			}
			mm := asMap(asMap(asMap(runtime.cfg)["channels"])["mattermost"])
			if asMap(asMap(mm["accounts"])["alice-coach"])["enabled"] != false || asMap(asMap(runtime.cfg)["cron"])["enabled"] != false {
				t.Fatal("channels or cron live before cutover")
			}
		})
	}

	// A pre-copy cannot publish, a cancelled final copy leaves it in place, and the
	// last copy is all the target needs: the source home is gone when it finishes.
	t.Run("source-offline-after-final", func(t *testing.T) {
		plan, src, _ := anchorTransferFixture(t)
		seed(t, src)
		dst := t.TempDir()
		source, target := gateway("src", src), gateway("dst", dst)
		for _, g := range []*MigrationHTTPState{source, target} {
			g.PublicKey = pub
			g.RPC = &deliveryRPC{root: g.OpenClawDir, ready: true}
			g.Lifecycle = NewLifecycleService(g.GatewayID, "shared", g.OpenClawDir, false, "", g.Lifecycle.Broker, g.RPC, g.Runtime, g.LookupEnv, nil)
			g.finalCandidate = &finalTransferCandidate{schemaVersion: schemaVersion, ops: deliveryOps{plan.Ops}}
		}
		defer target.closeAllReceiving()
		const work, obsolete = "customers/alice/work.txt", "customers/alice/obsolete.txt"
		write(src, work, "draft")
		write(src, obsolete, "dropped before the final copy")
		write(src, "customers/bob/proof", "foreign")
		write(dst, "customers/bob/proof", "keep")
		call := signedTransferCall(t, key)
		phase := func(op, mode string, attempt int) map[string]any {
			b := control()
			b["rpcPhase"], b["mode"] = op, mode
			if op != push {
				b["transferAttemptId"] = fmt.Sprintf("transfer-%d", attempt)
			}
			if op == prepare || op == push {
				b["transferUser"], b["transferKey"] = "migration", strings.Repeat(fmt.Sprint(attempt), 64)
			}
			if op == prepare {
				b["transferAttempt"], b["sourcePodIp"] = attempt, "127.0.0.1"
			}
			return b
		}
		transfer := func(mode string, attempt int) {
			t.Helper()
			prepared := call(target, prepare, phase(prepare, mode, attempt), 200)
			send := phase(push, mode, attempt)
			send["targetHost"], send["targetPort"], send["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
			send["includeActivationManifest"] = mode == "final"
			call(source, push, send, 200)
		}
		wantFiles := func(want map[string]string) {
			t.Helper()
			for rel, content := range want {
				raw, err := os.ReadFile(filepath.Join(dst, rel))
				if content == "" && os.IsNotExist(err) {
					continue
				}
				if err != nil || string(raw) != content {
					t.Fatalf("%s holds %q, want %q: %v", rel, raw, content, err)
				}
			}
		}
		unpublished := func() {
			t.Helper()
			if HasMountedMarker(filepath.Join(dst, "customers"), "alice") || dirExists(filepath.Join(dst, "agents")) {
				t.Fatal("published before the final copy was finished")
			}
		}
		for _, mode := range []string{"keys", "pre"} {
			transfer(mode, 1)
			call(target, finish, phase(finish, mode, 1), 200)
			unpublished()
		}
		// The same size and time as the draft, so only its content tells it apart.
		stamp, err := os.Stat(filepath.Join(src, work))
		check(err)
		write(src, work, "final")
		check(os.Chtimes(filepath.Join(src, work), stamp.ModTime(), stamp.ModTime()))
		check(os.Remove(filepath.Join(src, obsolete)))

		transfer("final", 1)
		const abort = "abort-rsync-import"
		call(target, abort, phase(abort, "final", 1), 200)
		wantFiles(map[string]string{work: "draft", obsolete: "dropped before the final copy"})
		unpublished()

		transfer("final", 2)
		unpublished()
		call(target, finish, phase(finish, "final", 1), 409)
		check(os.Rename(src, filepath.Join(t.TempDir(), "offline")))
		call(target, finish, phase(finish, "final", 2), 200)
		wantFiles(map[string]string{work: "final", obsolete: "", identityPath: "original", "customers/bob/proof": "keep", "customer-keys/alice/fixture": "fixture"})
		a := plan.Anchors[0]
		installed, err := plan.Ops.ReadPostgresAgentAnchor(ctx, runtimerestore.AgentStorePath(dst, a.AgentID))
		if err != nil || installed == nil || installed.StoreID != a.StoreID || installed.Schema != a.Schema {
			t.Fatal("anchor changed", installed, err)
		}
		if !HasMountedMarker(filepath.Join(dst, "customers"), "alice") || source.RPC.(*deliveryRPC).detached != 2 {
			t.Fatal("the final copy was not published, or the source did not detach once per attempt")
		}
		call(target, finish, phase(finish, "final", 2), 404)
	})

	// Retire the preceding source receipt before simulating the new assignment.
	from.Log = func(string) {}
	from.Lifecycle.GatewayClass = "shared"
	from.Lifecycle.CustomersDir = filepath.Join(src, "customers")
	check(WriteMountedMarker(from.Lifecycle.CustomersDir, scope.slug))
	check(from.drainUserChat(ctx, scope.slug, scope.migration))
	sourceRPC.connecting = true
	call(from, "resume", resume, 409)
	stops := sourceRPC.stops
	wait, err := from.checkDrainedChat(ctx, time.Second)
	check(err)
	wait()
	if sourceRPC.started == 0 || sourceRPC.stops != stops {
		t.Fatal("a resume waiting for its accounts to connect was undone")
	}
	sourceRPC.connecting = false
	check(from.drainUserChat(ctx, scope.slug, "mig-next"))
	starts := sourceRPC.started
	call(from, "resume", resume, 409)
	if sourceRPC.started != starts {
		t.Fatal("a late resume started chat during the drain of the next move")
	}
	check(from.drainUserChat(ctx, scope.slug, scope.migration))
	call(from, "resume", resume, 200)
	sourceRPC.stops = 0
	if len(from.verifiedExports) != 0 {
		t.Fatal("resumed owner retained export proof")
	}
	// Returning from Builder after Harbor was archived. Its store still
	// travels to Shared, but neither runtime may re-register it.
	for _, anchor := range carried[1:] {
		path := runtimerestore.AgentStorePath(src, anchor.AgentID)
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(plan.Ops.WriteAnchorTempFile(ctx, path, runtimerestore.PostgresAnchor{StoreID: anchor.StoreID, Schema: anchor.Schema}))
	}
	const tide = "customers/alice/projects/tide"
	write(src, tide+"/IDENTITY.md", "Tide")
	write(src, "secrets/mattermost-accounts.json", `{"alice-coach":"fixture","alice-proj-tide":"fixture-tide"}`)
	// The chart keeps the isolated runtime under system_config. The stale
	// Shared config at the state root must never override the live roster.
	write(src, "system_config/openclaw.json", fmt.Sprintf(`{
		"agents":{"entries":{"octogee-alice-coach":{"workspace":%q},"octogee-alice-proj-tide-coach":{"workspace":%q}}},
		"channels":{"mattermost":{"accounts":{"alice-coach":{"allowFrom":["abcdefghijklmnopqrstuvwxyz"],"groupAllowFrom":["abcdefghijklmnopqrstuvwxyz"]},"alice-proj-tide":{"allowFrom":["abcdefghijklmnopqrstuvwxyz"],"groupAllowFrom":["abcdefghijklmnopqrstuvwxyz"]}}}},
		"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}},
		{"agentId":"octogee-alice-proj-tide-coach","match":{"channel":"mattermost","accountId":"alice-proj-tide"}}]
	}`, filepath.Join(src, "customers/alice"), filepath.Join(src, tide)))
	sourceRPC.tide = true
	isolated.Store(true)
	when := int64(1700000000000)
	_, err = identity.WriteUserClaim(src, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "src", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: when, OverlayAppliedAt: &when})
	check(err)
	from.Lifecycle.OpenClawConfig = from.LookupEnv("OPENCLAW_CONFIG_PATH")
	from.Lifecycle.Isolated = true
	from.Lifecycle.BuilderSlug = "alice"
	from.Lifecycle.OpenClawDir = src
	from.Lifecycle.GatewayID = "src"
	running := transferSupervisor(t, from, true)
	for _, held := range []bool{false, true} {
		t.Run(fmt.Sprintf("isolated-source-held-%v", held), func(t *testing.T) {
			call := signedTransferCall(t, key)
			targetRoot := t.TempDir()
			target := gateway("dst", targetRoot)
			targetRPC := &deliveryRPC{root: targetRoot, ready: true, tide: true}
			target.PublicKey = pub
			target.RPC = targetRPC
			target.finalCandidate = &finalTransferCandidate{ops: deliveryOps{plan.Ops}, schemaVersion: schemaVersion}
			target.Lifecycle = NewLifecycleService("dst", "shared", targetRoot, false, "", target.Lifecycle.Broker, targetRPC, target.Runtime, target.LookupEnv, nil)
			beforeDetach, beforeReport := sourceRPC.detached, reports.Load()
			if !held {
				// The first copy runs while the assignment is still serving.
				// The broker binds this read to the active migration.
				preparing.Store(true)
				transferPhase(t, target, "keys")
				transferPhase(t, target, "pre")
				preparing.Store(false)
				if preparedReads.Load() == 0 || sourceRPC.detached != beforeDetach || !running.Load() {
					t.Fatal("pre-sync lacked migration custody or interrupted the serving source")
				}
			}
			req := surgeopenclaw.MigrationRequest{MigrationID: scope.migration, Slug: scope.slug, TargetPodUID: "pod-dst"}
			if held {
				if _, err := from.surgeControl(ctx, req, "hold", false, false); err != nil || running.Load() {
					t.Fatal("source failed to hold", err)
				}
			}
			prepared := call(target, prepare, body(prepare), 200)
			request := body(push)
			request["targetHost"], request["targetPort"], request["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
			request["includeActivationManifest"] = true
			call(from, push, request, 200)
			if held {
				if running.Load() || sourceRPC.detached != beforeDetach {
					t.Fatal("held source was restarted or detached")
				}
			} else if sourceRPC.detached != beforeDetach+1 {
				t.Fatal("live source was not detached")
			}
			// A lost response can require a second send after SQL authority moved.
			listener, err := openTransfer(t.TempDir(), t.TempDir(), bind, bind.Addr(), cred)
			if err != nil {
				t.Fatal(err)
			}
			defer listener.stop()
			request["targetHost"], request["targetPort"], request["targetCertificatePem"] = bind.Addr().String(), int(listener.addr.Port()), listener.cert
			queries := probe.queries
			probe.denied = true
			call(from, push, request, 200)
			probe.denied = false
			if probe.queries != queries {
				t.Fatal("Builder retry queried transferred store")
			}
			call(target, finish, body(finish), 200)
			if reports.Load() != beforeReport+1 || !HasMountedMarker(filepath.Join(targetRoot, "customers"), scope.slug) {
				t.Fatal("missing shared anchor receipt")
			}
			if raw, err := os.ReadFile(filepath.Join(targetRoot, tide, "IDENTITY.md")); err != nil || string(raw) != "Tide" {
				t.Fatal("active project identity changed", err)
			}
			retained, err := plan.Ops.ReadPostgresAgentAnchor(ctx, runtimerestore.AgentStorePath(targetRoot, archived.AgentID))
			if err != nil || retained == nil || retained.StoreID != archived.StoreID || retained.Schema != archived.Schema {
				t.Fatal("archived store was not carried intact", err)
			}
			if held {
				call(from, "resume", resume, 409)
				if _, err := from.surgeControl(ctx, req, "resume", false, false); err != nil || !running.Load() {
					t.Fatal("source failed to resume", err)
				}
			}
			call(from, "resume", resume, 200)
			if reports.Load() != beforeReport+1 {
				t.Fatal("isolated source reported as shared")
			}
			if _, err := sourcetransferstage.SourceReceipt(src, scope.slug); !os.IsNotExist(err) {
				t.Fatal("source receipt not retired", err)
			}
		})
	}
	t.Run("retire-isolated-source", func(t *testing.T) {
		call := signedTransferCall(t, key)
		from.Lifecycle = NewLifecycleService("src", "isolated", src, true, "alice", from.Lifecycle.Broker, sourceRPC, from.Runtime, from.LookupEnv, func(string) {})
		from.Runtime.MarkMounted(scope.slug)
		check(WriteMountedMarker(from.Lifecycle.CustomersDir, scope.slug))
		_, _, err := from.stageSharedSource(ctx, scope, t.TempDir(), nil)
		check(err)
		call(from, "unmount", control(), 409)
		cutOver.Store(true)
		call(from, "unmount", map[string]any{"slug": scope.slug, "migrationId": "mig-other"}, 409)
		call(from, "unmount", map[string]any{"slug": scope.slug, "migrationId": scope.migration, "agentStoreErasure": map[string]any{}}, 400)
		sourceRPC.cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{}}, "channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{"alice-coach": map[string]any{}, "alice-proj-tide": map[string]any{}}}}}
		sourceRPC.stopBlocked = true
		call(from, "unmount", control(), 409)
		if !HasMountedMarker(from.Lifecycle.CustomersDir, scope.slug) {
			t.Fatal("premature mount removal")
		}
		sourceRPC.stopBlocked = false
		if call(from, "unmount", control(), 200)["unmounted"] != true || sourceRPC.stops != 2 || len(from.Runtime.MountedUsers()) != 0 || HasMountedMarker(from.Lifecycle.CustomersDir, scope.slug) {
			t.Fatal("retirement did not stop channels and clear mount")
		}
		if call(from, "unmount", control(), 200)["unmounted"] != false || sourceRPC.stops != 2 {
			t.Fatal("replayed cleanup ran twice")
		}
		call(from, "unmount", map[string]any{"slug": scope.slug, "migrationId": "mig-other"}, 409)
		if _, err := sourcetransferstage.SourceReceipt(src, scope.slug); !os.IsNotExist(err) {
			t.Fatal("stale source receipt", err)
		}
		if !from.Lifecycle.ConfiguredUserOverlayPresent("alice") || !dirExists(filepath.Join(src, tide)) {
			t.Fatal("retirement damaged retained Builder home")
		}
	})

}

type drainRPC struct {
	GatewayRPCClient
	first      error
	calls      int
	persistent bool
}

func (r *drainRPC) AgentsDetach(_ context.Context, id string) error {
	r.calls++
	if r.persistent || r.calls == 1 {
		return r.first
	}
	return nil
}
func (r *drainRPC) AgentsDetachMany(ctx context.Context, ids []string) error {
	return r.AgentsDetach(ctx, ids[0])
}

func TestTransferDetachRetry(t *testing.T) {
	const id = "octogee-alice-coach"
	draining := &OpenclawWireError{Code: "rpc-error", ServerCode: "UNAVAILABLE", Message: `timed out waiting for agent "octogee-alice-coach" to drain`}
	missing := func(id string) error {
		return &OpenclawWireError{Code: "rpc-error", Message: fmt.Sprintf("agent %q not found", id)}
	}
	one := []string{id}
	t.Run("bounded", func(t *testing.T) {
		r := &drainRPC{first: draining, persistent: true}
		m := MigrationHTTPState{RPC: r}
		err := m.detachTransferAgents(t.Context(), one, func(context.Context) error { return nil }, 0)
		if err != draining || r.calls != 4 {
			t.Fatalf("calls=%d, err=%v", r.calls, err)
		}
	})
	for _, tc := range []struct {
		name  string
		ids   []string
		first error
		lost  bool
		want  int
		ok    bool
	}{
		{"peer already detached", one, missing(id), false, 1, true},
		{"unrelated agent", one, missing("other"), false, 1, false},
		{"draining", one, draining, false, 2, true},
		{"draining batch", []string{id, "octogee-alice-proj-test-coach"}, draining, false, 2, true},
		{"authority changed", one, draining, true, 1, false},
		{"not retryable", one, errRefuseStage, false, 1, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &drainRPC{first: tc.first}
			m := MigrationHTTPState{RPC: r}
			err := m.detachTransferAgents(t.Context(), tc.ids, func(context.Context) error {
				if tc.lost && r.calls > 0 {
					return errRefuseStage
				}
				return nil
			}, 0)
			if r.calls != tc.want || (err == nil) != tc.ok {
				t.Fatalf("calls=%d, err=%v", r.calls, err)
			}
		})
	}
}

func TestRestartedSourceReusesPersistedVerifiedExport(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	plan, src, _ := anchorTransferFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var cutOver atomic.Bool
	var started atomic.Int64
	started.Store(100)
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/openclaw/voice/v1/migration":
			fmt.Fprint(w, `{"activeCalls":0}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","customerMmUserId":"abcdefghijklmnopqrstuvwxyz"}}`)
		case "/internal/fleet/uid-for-slug":
			if cutOver.Load() {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/assignment-roster":
			if cutOver.Load() {
				fmt.Fprint(w, `{"assignments":[]}`)
				return
			}
			fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":1,"state":"quiescing"}]}`)
		case "/internal/fleet/agent-anchors/report":
			w.WriteHeader(http.StatusNoContent)
		case "/internal/fleet/agent-anchors/read":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"anchors":    plan.Anchors,
				"assignment": map[string]any{"uid": "u1", "state": "quiescing", "epoch": 1},
				"migration":  map[string]any{"migrationId": "mig-test", "sourceGatewayId": "src", "sourceEpoch": 1, "claimStartedAt": started.Load()},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer broker.Close()
	fixture := filepath.Join(t.TempDir(), "fixture")
	check(os.WriteFile(fixture, []byte("fixture"), 0600))
	write := func(rel, val string) {
		file := filepath.Join(src, rel)
		check(os.MkdirAll(filepath.Dir(file), 0700))
		check(os.WriteFile(file, []byte(val), 0600))
	}
	write("customers/alice/IDENTITY.md", "original")
	write("applied-fingerprints.json", `{"alice":"abcdefabcdef0123"}`)
	write("secrets/mattermost-accounts.json", `{"alice-coach":"fixture"}`)
	write("openclaw.json", fmt.Sprintf(`{"agents":{"entries":{"octogee-alice-coach":{"workspace":%q}}},"channels":{"mattermost":{"accounts":{"alice-coach":{"allowFrom":["abcdefghijklmnopqrstuvwxyz"],"groupAllowFrom":["abcdefghijklmnopqrstuvwxyz"]}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`, filepath.Join(src, "customers/alice")))

	pub, key := testEd25519Pair(t)
	call := signedTransferCall(t, key)
	probe := &sourceProbe{deliveryOps: deliveryOps{plan.Ops}}
	sourceRPC := &deliveryRPC{root: src, ready: true}
	var lastPhase string
	newSource := func(podUID string, schemaFn func() (int, error)) *MigrationHTTPState {
		env := func(k string) string {
			switch k {
			case "OCTOGEE_API_SA_TOKEN_PATH", "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH":
				return fixture
			case "OPENCLAW_GATEWAY_TOKEN":
				return "fixture"
			case "GATEWAY_EDGE_INTERNAL_URL", "FLEET_BROKER_URL", "OCTOGEE_API_URL":
				return broker.URL
			case "GATEWAY_ID":
				return "src"
			case "OPENCLAW_DIR":
				return src
			case "POD_UID":
				return podUID
			}
			return ""
		}
		rt := NewRuntimeTracker()
		br := NewProvisionerBroker("src", "src", env, broker.Client())
		life := NewLifecycleService("src", "shared", src, false, "", br, sourceRPC, rt, env, nil)
		life.Gitea = nil
		return &MigrationHTTPState{
			PublicKey:      pub,
			GatewayID:      "src",
			OpenClawDir:    src,
			LookupEnv:      env,
			RPC:            sourceRPC,
			Runtime:        rt,
			Lifecycle:      life,
			finalCandidate: &finalTransferCandidate{schemaVersion: schemaFn, ops: probe},
			Log: func(msg string) {
				if strings.HasPrefix(msg, "[native-sync] ") {
					lastPhase = msg
				}
			},
		}
	}
	schema16 := func() (int, error) { return 16, nil }
	schema17 := func() (int, error) { return 17, nil }
	scope := transferScope{"mig-test", "alice", "final"}
	receiptFile, err := publicationFile(src, scope.slug, verifiedExportFile)
	check(err)

	from := newSource("pod-src", schema16)
	stage1 := t.TempDir()
	var receipt sourceExportReceipt
	lastPhase = ""
	_, _, err = from.stageSharedSource(ctx, scope, stage1, &receipt)
	if runtime.GOOS == "linux" {
		check(err)
	} else if err != nil && lastPhase != "[native-sync] copy failed" {
		t.Fatalf("first stage failed before copy: err=%v phase=%s", err, lastPhase)
	}
	if probe.queries != 1 || sourceRPC.detached != 1 {
		t.Fatalf("first stage unexpected queries=%d detached=%d", probe.queries, sourceRPC.detached)
	}
	// A staged export that has not finished pushing must not persist a receipt.
	if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
		t.Fatalf("staged export wrote verified receipt prematurely: %v", err)
	}
	check(from.setVerifiedExport(scope.slug, receipt))
	if _, err := os.Stat(receiptFile); err != nil {
		t.Fatalf("verified export receipt not persisted: %v", err)
	}

	// Fleet transfers SQL ownership to the target; source loses DB access and restarts.
	probe.denied = true
	restarted := newSource("pod-src", schema16)
	stage2 := t.TempDir()
	var retryReceipt sourceExportReceipt
	lastPhase = ""
	_, _, err = restarted.stageSharedSource(ctx, scope, stage2, &retryReceipt)
	if runtime.GOOS == "linux" {
		check(err)
	} else if err != nil && lastPhase != "[native-sync] copy failed" {
		t.Fatalf("restarted source retry failed before copy: err=%v phase=%s", err, lastPhase)
	}
	if probe.queries != 1 || sourceRPC.detached != 2 {
		t.Fatalf("restarted source queried transferred store or skipped detach: queries=%d detached=%d", probe.queries, sourceRPC.detached)
	}
	snapshotFile := filepath.Join(stage2, "agents", plan.Anchors[0].AgentID, "agent", ".octogee-snapshot", "postgres-anchor", "database.sqlite")
	if _, err := os.Stat(snapshotFile); err != nil {
		t.Fatalf("restarted source did not export anchor snapshot: %v", err)
	}

	// Skewed image on restarted source must refuse and clear the stale receipt.
	skewed := newSource("pod-src", schema17)
	lastPhase = ""
	if _, _, err := skewed.stageSharedSource(ctx, scope, t.TempDir(), &retryReceipt); err == nil {
		t.Fatal("skewed restarted source accepted prior export proof")
	}
	if lastPhase != "[native-sync] source-schema failed" || probe.queries != 2 || sourceRPC.detached != 2 {
		t.Fatalf("skewed source did not fail at source-schema: phase=%s queries=%d detached=%d", lastPhase, probe.queries, sourceRPC.detached)
	}
	if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
		t.Fatalf("stale receipt remained after skewed schema check: %v", err)
	}

	// New migration claim (changed ClaimStartedAt) must not reuse persisted receipt.
	check(from.setVerifiedExport(scope.slug, receipt))
	started.Store(101)
	newClaim := newSource("pod-src", schema16)
	lastPhase = ""
	if _, _, err := newClaim.stageSharedSource(ctx, scope, t.TempDir(), &retryReceipt); err == nil {
		t.Fatal("new claim reused persisted export proof")
	}
	started.Store(100)
	if lastPhase != "[native-sync] source-schema failed" || probe.queries != 3 || sourceRPC.detached != 2 {
		t.Fatalf("new claim did not re-verify schema: phase=%s queries=%d detached=%d", lastPhase, probe.queries, sourceRPC.detached)
	}
	if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
		t.Fatalf("stale receipt remained after claim change: %v", err)
	}

	// A replaced pod (different POD_UID) must not load the prior pod's persisted receipt.
	check(from.setVerifiedExport(scope.slug, receipt))
	replaced := newSource("pod-src-replacement", schema16)
	if _, ok, err := replaced.getVerifiedExport(scope.slug); ok || err != nil {
		t.Fatalf("replaced pod getVerifiedExport = (%v, %v), want (false, nil)", ok, err)
	}
	if _, _, err := replaced.stageSharedSource(ctx, scope, t.TempDir(), &retryReceipt); err == nil || sourceRPC.detached != 2 {
		t.Fatalf("replaced pod staged or detached source: err=%v detached=%d", err, sourceRPC.detached)
	}

	// Transient read failure on a restarted source must abort without deleting
	// the persisted receipt or querying Postgres, so the next retry succeeds.
	t.Run("transient-read-error-retry", func(t *testing.T) {
		check(from.setVerifiedExport(scope.slug, receipt))
		check(os.Chmod(receiptFile, 0))
		defer func() { _ = os.Chmod(receiptFile, 0600) }()
		if _, err := os.ReadFile(receiptFile); err == nil {
			t.Skip("this user can read every file")
		}
		failing := newSource("pod-src", schema16)
		lastPhase = ""
		_, _, err := failing.stageSharedSource(ctx, scope, t.TempDir(), &retryReceipt)
		if !errors.Is(err, os.ErrPermission) || lastPhase != "[native-sync] source-schema failed" || probe.queries != 3 || sourceRPC.detached != 2 {
			t.Fatalf("transient read failure did not abort cleanly: err=%v phase=%s queries=%d detached=%d", err, lastPhase, probe.queries, sourceRPC.detached)
		}
		if _, err := os.Stat(receiptFile); err != nil {
			t.Fatalf("transient read failure deleted persisted export receipt: %v", err)
		}
		check(os.Chmod(receiptFile, 0600))
		recovered := newSource("pod-src", schema16)
		stage3 := t.TempDir()
		lastPhase = ""
		_, _, err = recovered.stageSharedSource(ctx, scope, stage3, &retryReceipt)
		if runtime.GOOS == "linux" {
			check(err)
		} else if err != nil && lastPhase != "[native-sync] copy failed" {
			t.Fatalf("retry after transient read failure failed before copy: err=%v phase=%s", err, lastPhase)
		}
		if probe.queries != 3 || sourceRPC.detached != 3 {
			t.Fatalf("retry after transient read failure queried DB or skipped detach: queries=%d detached=%d", probe.queries, sourceRPC.detached)
		}
		snapshot3 := filepath.Join(stage3, "agents", plan.Anchors[0].AgentID, "agent", ".octogee-snapshot", "postgres-anchor", "database.sqlite")
		if _, err := os.Stat(snapshot3); err != nil {
			t.Fatalf("retry after transient read failure did not export anchor snapshot: %v", err)
		}
	})

	// Corrupt persisted receipt (both invalid JSON syntax and valid-JSON invalid fields)
	// must be ignored, cleared, and fall back to DB verification.
	beforeCorruptDetached := sourceRPC.detached
	beforeCorruptQueries := probe.queries
	for i, payload := range []string{`{"Version":16}`, `{not-json`} {
		check(os.WriteFile(receiptFile, []byte(payload), 0600))
		corrupt := newSource("pod-src", schema16)
		lastPhase = ""
		if _, _, err := corrupt.stageSharedSource(ctx, scope, t.TempDir(), &retryReceipt); err == nil {
			t.Fatalf("corrupt receipt %d bypassed schema verification", i)
		}
		if lastPhase != "[native-sync] source-schema failed" || probe.queries != beforeCorruptQueries+i+1 || sourceRPC.detached != beforeCorruptDetached {
			t.Fatalf("corrupt receipt %d did not fail at source-schema: phase=%s queries=%d detached=%d", i, lastPhase, probe.queries, sourceRPC.detached)
		}
		if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
			t.Fatalf("corrupt receipt %d was not removed: %v", i, err)
		}
	}

	// HandleResume on a restarted source clears the persisted receipt.
	t.Run("failed-delete-preserves-memory", func(t *testing.T) {
		check(from.setVerifiedExport(scope.slug, receipt))
		pubDir := filepath.Dir(receiptFile)
		check(os.Chmod(pubDir, 0500))
		defer func() { _ = os.Chmod(pubDir, 0700) }()
		if probeFile, err := os.CreateTemp(pubDir, "perm-check-"); err == nil {
			_ = probeFile.Close()
			_ = os.Remove(probeFile.Name())
			t.Skip("this user can modify read-only directories")
		}
		if err := from.deleteVerifiedExport(scope.slug); err == nil {
			t.Fatal("deleteVerifiedExport succeeded on read-only directory")
		}
		from.transferMu.Lock()
		_, inMem := from.verifiedExports[scope.slug]
		from.transferMu.Unlock()
		if !inMem {
			t.Fatal("failed deleteVerifiedExport cleared in-memory receipt")
		}
		if _, err := os.Stat(receiptFile); err != nil {
			t.Fatalf("persisted receipt disappeared after failed delete: %v", err)
		}
		check(os.Chmod(pubDir, 0700))
		check(from.deleteVerifiedExport(scope.slug))
		from.transferMu.Lock()
		_, inMem = from.verifiedExports[scope.slug]
		from.transferMu.Unlock()
		if inMem {
			t.Fatal("successful deleteVerifiedExport left in-memory receipt")
		}
		if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
			t.Fatalf("successful deleteVerifiedExport left disk receipt: %v", err)
		}
	})

	check(from.setVerifiedExport(scope.slug, receipt))
	probe.denied = false
	resumer := newSource("pod-src", schema16)
	call(resumer, "resume", map[string]any{"slug": scope.slug, "migrationId": scope.migration, "role": "source"}, 200)
	if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
		t.Fatalf("resume did not remove persisted export receipt: %v", err)
	}

	// Re-stage and persist, then verify HandleUnmount on a restarted source recovers
	// retired.Agents from disk and removes verified-export.json so suspension stays clean.
	_, _, err = newSource("pod-src", schema16).stageSharedSource(ctx, scope, t.TempDir(), &receipt)
	if runtime.GOOS == "linux" {
		check(err)
	} else if err != nil && lastPhase != "[native-sync] copy failed" {
		t.Fatalf("restage before unmount failed: err=%v phase=%s", err, lastPhase)
	}
	check(from.setVerifiedExport(scope.slug, receipt))
	cutOver.Store(true)
	retiredFile, err := publicationFile(src, scope.slug, "retired.json")
	check(err)

	// A transient read failure during unmount on a restarted source must abort
	// without writing retired.json or deleting verified-export.json, so the next
	// unmount retry retains retired.Agents.
	t.Run("transient-read-error-unmount", func(t *testing.T) {
		check(os.Chmod(receiptFile, 0))
		defer func() { _ = os.Chmod(receiptFile, 0600) }()
		if _, err := os.ReadFile(receiptFile); err == nil {
			t.Skip("this user can read every file")
		}
		failingUnmount := newSource("pod-src", schema16)
		check(WriteMountedMarker(failingUnmount.Lifecycle.CustomersDir, scope.slug))
		failingUnmount.Runtime.MarkMounted(scope.slug)
		call(failingUnmount, "unmount", map[string]any{"slug": scope.slug, "migrationId": scope.migration}, 409)
		if _, err := os.Stat(receiptFile); err != nil {
			t.Fatalf("unmount deleted unreadable verified export receipt: %v", err)
		}
		if _, err := os.Stat(retiredFile); !os.IsNotExist(err) {
			t.Fatalf("unmount wrote retired.json without readable export receipt: %v", err)
		}
		check(os.Chmod(receiptFile, 0600))
	})

	unmounter := newSource("pod-src", schema16)
	check(WriteMountedMarker(unmounter.Lifecycle.CustomersDir, scope.slug))
	unmounter.Runtime.MarkMounted(scope.slug)
	resp := call(unmounter, "unmount", map[string]any{"slug": scope.slug, "migrationId": scope.migration}, 200)
	if resp["unmounted"] != true {
		t.Fatalf("unexpected unmount response: %v", resp)
	}
	if _, err := os.Stat(receiptFile); !os.IsNotExist(err) {
		t.Fatalf("unmount did not remove persisted export receipt: %v", err)
	}
	var retired retirement
	check(readReceipt(retiredFile, &retired))
	agent, ok := retired.Agents[plan.Anchors[0].AgentID]
	if !ok || agent.Store != plan.Anchors[0].StoreID || agent.Schema != plan.Anchors[0].Schema || agent.Key.Inode == 0 || agent.Digest == "" {
		t.Fatalf("restarted source unmount lost retired agent record: %+v", retired)
	}
}

func TestIsolatedSourceNilEpochVerifiedExportRetry(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	plan, src, _ := anchorTransferFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(os.MkdirAll(filepath.Join(src, "customers", "alice"), 0700))
	check(os.WriteFile(filepath.Join(src, "customers", "alice", "IDENTITY.md"), []byte("isolated"), 0600))

	probe := &sourceProbe{deliveryOps: deliveryOps{plan.Ops}}
	sourceRPC := &deliveryRPC{root: src, ready: true}
	var lastPhase string
	newIsolated := func() *MigrationHTTPState {
		env := func(k string) string {
			switch k {
			case "GATEWAY_ID":
				return "builder-src"
			case "OPENCLAW_DIR":
				return src
			case "POD_UID":
				return "pod-builder"
			}
			return ""
		}
		rt := NewRuntimeTracker()
		life := NewLifecycleService("builder-src", "isolated", src, true, "alice", nil, sourceRPC, rt, env, nil)
		return &MigrationHTTPState{
			GatewayID:      "builder-src",
			OpenClawDir:    src,
			LookupEnv:      env,
			RPC:            sourceRPC,
			Runtime:        rt,
			Lifecycle:      life,
			finalCandidate: &finalTransferCandidate{schemaVersion: func() (int, error) { return 16, nil }, ops: probe},
			Log: func(msg string) {
				if strings.HasPrefix(msg, "[native-sync] ") {
					lastPhase = msg
				}
			},
		}
	}
	claim := transferClaim{
		builderClaimedAt: 1700000000000,
		assignmentState:  "quiescing",
		custody: sourcetransferstage.IdentityCustody{
			MigrationID: "mig-isolated",
			UID:         "u1",
			GatewayID:   "builder-src",
			PodUID:      "pod-builder",
		},
		roster: fleetbroker.AgentAnchorsResponse{Anchors: plan.Anchors},
	}
	sources := []sourcetransferstage.TransferSource{
		{Cwd: src, Path: filepath.Join("agents", plan.Anchors[0].AgentID)},
		{Cwd: src, Path: filepath.Join("customers", "alice")},
	}
	handoff := sourcetransferstage.PostgresHandoff{
		Slug:    "alice",
		Anchors: plan.Anchors,
		Current: func(context.Context) error { return nil },
		Ops:     plan.Ops,
	}
	manifest := [32]byte{1, 2, 3}
	makeReceipt := func() sourceExportReceipt {
		return sourceExportReceipt{
			Custody:  claim.custody,
			Roster:   rosterDigest(claim),
			Manifest: manifest,
		}
	}

	// First export from an isolated source with a builder claim and nil epoch.
	from := newIsolated()
	receipt := makeReceipt()
	lastPhase = ""
	err := from.stageSourceFiles(ctx, claim, t.TempDir(), append([]sourcetransferstage.TransferSource(nil), sources...), handoff, &receipt)
	if runtime.GOOS == "linux" {
		check(err)
	} else if err != nil && lastPhase != "[native-sync] copy failed" {
		t.Fatalf("first isolated export failed before copy: err=%v phase=%s", err, lastPhase)
	}
	if probe.queries != 1 || sourceRPC.detached != 1 || receipt.Version != 16 {
		t.Fatalf("unexpected first export state: queries=%d detached=%d version=%d", probe.queries, sourceRPC.detached, receipt.Version)
	}
	check(from.setVerifiedExport("alice", receipt))

	// SQL ownership moves to target; same-process and restarted retries must both succeed.
	probe.denied = true
	for i, srcNode := range []*MigrationHTTPState{from, newIsolated()} {
		stage := t.TempDir()
		retry := makeReceipt()
		lastPhase = ""
		err := srcNode.stageSourceFiles(ctx, claim, stage, append([]sourcetransferstage.TransferSource(nil), sources...), handoff, &retry)
		if runtime.GOOS == "linux" {
			check(err)
		} else if err != nil && lastPhase != "[native-sync] copy failed" {
			t.Fatalf("isolated retry %d failed before copy: err=%v phase=%s", i, err, lastPhase)
		}
		if probe.queries != 1 || sourceRPC.detached != i+2 {
			t.Fatalf("isolated retry %d queried transferred store or skipped detach: queries=%d detached=%d", i, probe.queries, sourceRPC.detached)
		}
		snapshot := filepath.Join(stage, "agents", plan.Anchors[0].AgentID, "agent", ".octogee-snapshot", "postgres-anchor", "database.sqlite")
		if _, err := os.Stat(snapshot); err != nil {
			t.Fatalf("isolated retry %d did not export anchor snapshot: %v", i, err)
		}
		check(srcNode.setVerifiedExport("alice", retry))
	}

	// A shared receipt (with Exported agents) still requires a non-nil epoch.
	sharedNoEpoch := receipt
	sharedNoEpoch.Exported = map[string]retiredAgent{plan.Anchors[0].AgentID: {Store: plan.Anchors[0].StoreID, Schema: plan.Anchors[0].Schema}}
	if err := from.setVerifiedExport("alice", sharedNoEpoch); !errors.Is(err, errRefuseStage) {
		t.Fatalf("shared receipt without epoch = %v, want errRefuseStage", err)
	}
}
