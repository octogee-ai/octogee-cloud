package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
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

func TestNativeRsyncSharedStaging(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	plan, src, _ := anchorTransferFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	var reports atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}}`)
		case "/internal/fleet/uid-for-slug":
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":1,"state":"quiescing"}]}`)
		case "/internal/fleet/agent-anchors/report":
			var input fleetbroker.ReportAgentAnchorsInput
			if json.NewDecoder(r.Body).Decode(&input) != nil || input.Migration == nil || input.Migration.MigrationID != "mig-test" || input.AssignmentState != "quiescing" || input.AssignmentEpoch == nil || *input.AssignmentEpoch != 1 || input.UID != "u1" || input.Slug != "alice" || !reflect.DeepEqual(input.Anchors, plan.Anchors) || !reflect.DeepEqual(input.ConfiguredAgentIDs, []string{"octogee-alice-coach"}) {
				t.Error("incorrect anchor report")
				http.Error(w, "bad report", 400)
				return
			}
			if reports.Add(1) == 1 {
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
			_ = json.NewEncoder(w).Encode(map[string]any{"anchors": plan.Anchors, "assignment": map[string]any{"uid": "u1", "state": "quiescing", "epoch": 1},
				"migration": map[string]any{"migrationId": "mig-test", "sourceGatewayId": "src", "sourceEpoch": 1, "claimStartedAt": 100}, "sharedToShared": b["gatewayId"] == "dst"})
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
			case "FLEET_BROKER_URL", "OCTOGEE_API_URL":
				return broker.URL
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
	write(src, identityPath, "original")
	const home = "agents/octogee-alice-coach/agent/codex-home/"
	write(src, home+"state.sqlite", "")
	write(src, home+"tmp/ignored", "ignored")
	write(src, "customers/alice/.system/.mounted", "ignored")
	write(src, "git-metadata/alice/workspace.git/HEAD", "ref: refs/heads/main")
	if out, err := exec.CommandContext(ctx, "node", "-e", "const {DatabaseSync} =require('node:sqlite'); const db=new DatabaseSync(process.argv[1]); db.exec('CREATE TABLE data(i); INSERT INTO data VALUES(42)');db.close()", filepath.Join(src, home, "state.sqlite")).CombinedOutput(); err != nil {
		t.Fatalf("seed Codex database: %v %s", err, out)
	}
	write(src, "applied-fingerprints.json", `{"alice":"abcdefabcdef0123"}`)
	write(src, "secrets/mattermost-accounts.json", `{"alice-coach":"fixture"}`)
	write(src, "openclaw.json", fmt.Sprintf(`{"agents":{"entries":{"octogee-alice-coach":{"workspace":%q}}},"channels":{"mattermost":{"accounts":{"alice-coach":{}}}},"bindings":[{"agentId":"octogee-alice-coach","match":{"channel":"mattermost","accountId":"alice-coach"}}]}`, filepath.Join(src, "customers/alice")))
	dst := t.TempDir()
	from, to := gateway("src", src), gateway("dst", dst)
	scope := transferScope{"mig-test", "alice", "final"}
	stage, received := t.TempDir(), t.TempDir()
	landing, err := os.MkdirTemp(dst, ".migration-landing-")
	check(err)
	source, sources, err := from.stageSharedSource(ctx, scope, stage)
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
	if out, err := exec.CommandContext(ctx, "node", "-e", "const {DatabaseSync}=require('node:sqlite');const db=new DatabaseSync(process.argv[1],{readOnly:true});if(db.prepare('SELECT i FROM data').get().i!==42) process.exit(1);db.close()", filepath.Join(landing, home, "state.sqlite")).CombinedOutput(); err != nil {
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
	from.finalCandidate = &finalTransferCandidate{ops: deliveryOps{plan.Ops}}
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
	call(to, prepare, body(prepare), 409)
	to.finalCandidate = &finalTransferCandidate{ops: deliveryOps{plan.Ops}}
	prepared := call(to, prepare, body(prepare), 200)
	send := body(push)
	send["targetHost"], send["targetPort"], send["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
	send["includeActivationManifest"] = true
	call(from, push, send, 200)
	call(to, finish, body(finish), 409)
	if live.patches != 1 || live.detached != 1 || len(to.Runtime.MountedUsers()) != 0 {
		t.Fatal("unconfirmed runtime published or rolled back")
	}
	live.ready = true
	call(to, "activate-import", control(), 200)
	raw, err = os.ReadFile(filepath.Join(dst, identityPath))
	check(err)
	if string(raw) != "original" || live.patches != 1 || live.restored != 2 || reports.Load() != 3 || !HasMountedMarker(filepath.Join(dst, "customers"), "alice") || !reflect.DeepEqual(to.Runtime.MountedUsers(), []string{"alice"}) {
		t.Fatal("interrupted activation lost identity or repeated publication", live.patches, live.restored, reports.Load(), string(raw))
	}
}
