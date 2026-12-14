package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

// The request bodies intentionally follow surge-user-handoff-runtime.ts:
// no cross-gateway attempt, no activation envelope, no Builder ACK.
func TestNativeRsyncConfiguredSurge(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("requires Linux rsync 3")
	}
	if _, err := os.Stat(rsyncBin); err != nil {
		t.Skip("requires rsync")
	}
	for _, mismatch := range []bool{false, true} {
		t.Run(fmt.Sprintf("runtime-mismatch-%t", mismatch), func(t *testing.T) { runConfiguredSurge(t, mismatch, false) })
	}
}

// A retained home needs neither rsync nor a source pod.
func TestSourcelessResume(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp")
	runConfiguredSurge(t, false, true)
}

// OpenClaw merges keyed entries. Only agents.detach can remove a coach
// while preserving its store for the subsequent transfer back to Shared.
type retainedArchiveRPC struct {
	*deliveryRPC
	stopped, detached []string
	onStop            func()
}

func (r *retainedArchiveRPC) ConfigPatch(_ context.Context, patch any, _ string, _ []string) (ConfigPatchResult, error) {
	entries := asMap(asMap(asMap(r.cfg)["agents"])["entries"])
	for key, value := range asMap(asMap(asMap(patch)["agents"])["entries"]) {
		if value == nil {
			return ConfigPatchResult{}, errRefuseStage
		}
		entries[key] = value
	}
	r.patches++
	return ConfigPatchResult{OK: true, Config: r.cfg, Hash: "new"}, nil
}

func (r *retainedArchiveRPC) ChannelsStop(_ context.Context, channel, account string) error {
	if channel != "mattermost" || r.patches == 0 {
		return errRefuseStage
	}
	r.stopped = append(r.stopped, account)
	if r.onStop != nil {
		r.onStop()
	}
	return nil
}

func (r *retainedArchiveRPC) AgentsDetach(_ context.Context, id string) error {
	if len(r.stopped) == 0 {
		return errRefuseStage
	}
	r.detached = append(r.detached, id)
	delete(asMap(asMap(asMap(r.cfg)["agents"])["entries"]), id)
	return nil
}

func runConfiguredSurge(t *testing.T, mismatch, sourceless bool) {
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(path, body string) {
		t.Helper()
		check(os.MkdirAll(filepath.Dir(path), 0700))
		check(os.WriteFile(path, []byte(body), 0600))
	}
	git := func(dir string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatal(err, string(out))
		}
		return strings.TrimSpace(string(out))
	}
	plan, src, _ := anchorTransferFixture(t)
	_, dst, _ := anchorTransferFixture(t)
	archive := fleetbroker.AgentAnchor{AgentID: "octogee-alice-proj-harbor-coach", StoreID: "a0556906-dcae-4809-9f22-9ee01d658379", Schema: "alice_harbor"}
	archivePath := runtimerestore.AgentStorePath(src, archive.AgentID)
	check(os.MkdirAll(filepath.Dir(archivePath), 0700))
	check(plan.Ops.WriteAnchorTempFile(ctx, archivePath, runtimerestore.PostgresAnchor{StoreID: archive.StoreID, Schema: archive.Schema}))
	plan.Anchors = append(plan.Anchors, archive)
	var paused, unarchived atomic.Bool
	var changed atomic.Bool
	var staleGeneration, noLease, extraOwner, fenced, drift atomic.Bool
	host := fleetbroker.GatewayStateAnchor{StoreID: "11833c6c-dcae-4809-9f22-9ee01d658378", Schema: "alice_state"}
	aux := fleetbroker.AuxiliaryAnchor{Family: "workboard", StoreID: "11833c6c-dcae-4809-9f22-9ee01d658379", Schema: "alice_board"}
	var reports atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/builder-identity":
			if noLease.Load() {
				fmt.Fprint(w, `{"identity":{"state":"claimed","gatewayId":"gw","builderSlug":"alice","ownerUid":"u1","generation":null,"leaseId":null,"bootMode":"normal"}}`)
				return
			}
			generation := 1
			if staleGeneration.Load() {
				generation++
			}
			fmt.Fprintf(w, `{"identity":{"state":"claimed","gatewayId":"gw","builderSlug":"alice","ownerUid":"u1","generation":%d,"leaseId":"l1","bootMode":"normal"}}`, generation)
		case "/internal/fleet/user-snapshot":
			var projects []string
			if !unarchived.Load() {
				projects = []string{"harbor"}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"user": map[string]any{"uid": "u1", "slug": "alice", "gatewayId": "gw", "status": "complete", "persona": nil, "planInputs": map[string]any{}, "contextTemplateKey": "fixture", "archivedProjectIds": projects, "runtimeMutationFenced": fenced.Load()}})
		case "/internal/fleet/uid-for-slug":
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/assignment-roster":
			if extraOwner.Load() {
				fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":0,"state":"serving"},{"uid":"u2","epoch":0,"state":"serving"}]}`)
				return
			}
			epoch := 0
			if changed.Load() {
				epoch++
			}
			state := "serving"
			if paused.Load() {
				state = "quiescing"
			}
			fmt.Fprintf(w, `{"assignments":[{"uid":"u1","epoch":%d,"state":%q}]}`, epoch, state)
		case "/internal/fleet/assigned-users":
			archived := `["harbor"]`
			if unarchived.Load() {
				archived = "[]"
			}
			fmt.Fprintf(w, `{"users":[{"uid":"u1","slug":"alice","gatewayId":"gw","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","archivedProjectIds":%s,"runtimeMutationFenced":%t}]}`, archived, fenced.Load())
		case "/internal/fleet/agent-anchors/report":
			var data fleetbroker.ReportAgentAnchorsInput
			if json.NewDecoder(r.Body).Decode(&data) != nil || data.Slug != "alice" || data.UID != "u1" ||
				data.AssignmentEpoch == nil || *data.AssignmentEpoch != 0 || data.AssignmentState != "serving" ||
				data.State == nil || *data.State != host || !slices.Equal(data.Auxiliary, []fleetbroker.AuxiliaryAnchor{aux}) ||
				!slices.Equal(data.Anchors, plan.Anchors[:1]) || !slices.Equal(data.ConfiguredAgentIDs, []string{plan.Anchors[0].AgentID}) {
				t.Error("unexpected isolated anchor report")
				w.WriteHeader(409)
				return
			}
			if reports.Add(1) == 1 {
				w.WriteHeader(503)
				return
			}
			w.WriteHeader(204)
		case "/internal/fleet/agent-anchors/read":
			if drift.Load() {
				changed.Store(true)
			}
			var input map[string]any
			if json.NewDecoder(r.Body).Decode(&input) != nil || input["uid"] != "u1" || input["gatewayId"] != "gw" || input["slug"] != "alice" || input["migrationId"] != nil {
				w.WriteHeader(409)
				return
			}
			response := fleetbroker.AgentAnchorsResponse{Anchors: plan.Anchors}
			if !sourceless || reports.Load() >= 2 {
				response.State = &host
				if sourceless {
					response.Auxiliary = []fleetbroker.AuxiliaryAnchor{aux}
				}
			}
			_ = json.NewEncoder(w).Encode(response)
		default:
			http.NotFound(w, r)
		}
	}))
	defer broker.Close()
	pub, key := testEd25519Pair(t)
	call := signedTransferCall(t, key)
	fixture := filepath.Join(t.TempDir(), "fixture")
	write(fixture, "fixture")
	gateway := func(t *testing.T, root, pod string) (*MigrationHTTPState, *atomic.Bool) {
		when := int64(1700000000000)
		claim := identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: when, OverlayAppliedAt: &when}
		if sourceless {
			lease, gen := "l1", int64(1)
			claim.LeaseID, claim.Generation = &lease, &gen
		}
		_, err := identity.WriteUserClaim(root, claim)
		check(err)
		env := map[string]string{"GITEA_URL": "https://fixture.invalid", "OPENCLAW_DIR": root, "GATEWAY_CLASS": "isolated", "GATEWAY_ID": "gw", "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture, "FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_URL": broker.URL, "POD_UID": pod}
		lookup := func(k string) string { return env[k] }
		cfg := ResolveFleetControllerEntrypointConfig(lookup)
		if cfg.BuilderSlug != "alice" || cfg.GatewayID != "gw" {
			t.Fatal("did not use the boot claim")
		}
		raw := fmt.Sprintf(`{"agents":{"entries":{"octogee-alice-coach":{"workspace":%q}}}}`, filepath.Join(root, "customers", "alice"))
		write(filepath.Join(root, "openclaw.json"), raw)
		var config map[string]any
		check(json.Unmarshal([]byte(raw), &config))
		file := runtimerestore.LocalStateStorePath(root)
		check(os.MkdirAll(filepath.Dir(file), 0700))
		if _, err := os.Stat(file); os.IsNotExist(err) {
			check(plan.Ops.WriteAnchorTempFile(ctx, file, runtimerestore.PostgresAnchor{StoreID: host.StoreID, Schema: host.Schema}))
		}
		rpc := &deliveryRPC{cfg: config, root: root}
		m := &MigrationHTTPState{GatewayID: cfg.GatewayID, OpenClawDir: root, Runtime: NewRuntimeTracker(), LookupEnv: lookup, PublicKey: pub, RPC: rpc, Log: func(string) {}, finalCandidate: &finalTransferCandidate{schemaVersion: func() (int, error) { return 16, nil }, ops: deliveryOps{plan.Ops}}}
		m.Lifecycle = NewLifecycleService(cfg.GatewayID, "isolated", root, true, cfg.BuilderSlug, NewProvisionerBroker("gw", "rev", lookup, broker.Client()), rpc, m.Runtime, lookup, m.Log)
		m.Lifecycle.mountAnchorOps = m.finalCandidate.ops
		return m, transferSupervisor(t, m, pod == "src")
	}
	if sourceless {
		// Fleet transfers agent anchors only. The serving owner must record
		// the gateway and auxiliary stores before parking on the retained PVC.
		workspace := filepath.Join(src, "customers/alice")
		t.Run("serving owner", func(t *testing.T) {
			prior, _ := gateway(t, src, "src")
			write(filepath.Join(workspace, "IDENTITY.md"), "retained")
			meta := prior.Lifecycle.metadataPath("alice", "")
			check(os.MkdirAll(filepath.Dir(meta), 0700))
			git(workspace, "init", "-q", "--separate-git-dir", meta)
			git(workspace, "remote", "add", "origin", "https://fixture.invalid/alice/workspace.git")
			write(meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngitea:workspace\n")

			board, err := runtimerestore.AuxiliaryStorePath(src, aux.Family)
			check(err)
			check(os.MkdirAll(filepath.Dir(board), 0700))
			check(plan.Ops.WriteAnchorTempFile(ctx, board, runtimerestore.PostgresAnchor{StoreID: aux.StoreID, Schema: aux.Schema}))
			check(WriteMountedMarker(prior.Lifecycle.CustomersDir, "alice"))
			for _, block := range []*atomic.Bool{&paused, &fenced, &extraOwner, &staleGeneration, &unarchived} {
				block.Store(true)
				check(prior.Lifecycle.ReconcileOnce(ctx))
				block.Store(false)
			}
			if reports.Load() != 0 {
				t.Fatal("reported before active ownership")
			}
			for range 3 {
				check(prior.Lifecycle.ReconcileOnce(ctx))
			}
			if reports.Load() != 2 {
				t.Errorf("expected first report, retry and deduplication, got %d reports", reports.Load())
			}
		})
		to, target := gateway(t, src, "dst")
		check(to.clearInheritedMount(ctx))
		const bodyState = `{"requestId":"state","gatewayId":"gw"}`
		r := httptest.NewRequest("POST", "/fleet-state/gw", strings.NewReader(bodyState))
		r.Header.Set(SignatureHeader, SignFleetHTTPRequest(key, FleetHTTPRequest{Method: r.Method, Path: r.URL.Path, JobID: "state", RawBody: bodyState}, time.Now().UnixMilli()))
		out := httptest.NewRecorder()
		NewHTTPHandler(ServerOptions{GatewayID: "gw", PublicKey: pub, Runtime: to.Runtime, Lifecycle: to.Lifecycle, LookupEnv: to.LookupEnv, OpenClawDir: src}).ServeHTTP(out, r)
		var state map[string]any
		check(json.Unmarshal(out.Body.Bytes(), &state))
		builder, process := asMap(state["configuredBuilder"]), asMap(state["openclawProcess"])
		if out.Code != 200 || state["podUid"] != "dst" || builder["state"] != "claimed" || builder["generation"] != float64(1) || len(builder) != 2 || process["state"] != "held" || process["migrationId"] != nil || state["status"] != "booting" {
			t.Fatalf("wrong retained home report %s", out.Body)
		}
		const op = "surge-gw-dst"
		release := map[string]any{"migrationId": op, "targetPodUid": "dst"}
		call(to, "complete-surge-handoff", release, 409)
		resp := call(to, "hold-surge-openclaw", map[string]any{"migrationId": op, "slug": "alice", "targetPodUid": "dst", "receivingPodUid": "dst", "reserveTarget": true}, 200)
		if resp["mode"] != "held" || resp["role"] != "target" || resp["phase"] != "held" || resp["completionStarted"] == true {
			t.Fatal("unexpected hold receipt", resp)
		}
		for _, reject := range []*atomic.Bool{&extraOwner, &fenced, &noLease, &staleGeneration, &paused, &unarchived, &drift} {
			reject.Store(true)
			call(to, "complete-surge-handoff", release, 409)
			reject.Store(false)
			changed.Store(false)
			if target.Load() {
				t.Fatal("invalid release started the child")
			}
		}
		call(to, "complete-surge-handoff", map[string]any{"migrationId": "surge-gw-other", "targetPodUid": "dst"}, 409)
		// Kind archives Harbor immediately before parking. The retained
		// runtime can still include the project until reconciliation.
		to.Lifecycle.recordApplied("alice", "prepark")
		cfg := asMap(to.RPC.(*deliveryRPC).cfg)
		entries := asMap(asMap(cfg["agents"])["entries"])
		entries[archive.AgentID] = map[string]any{"workspace": filepath.Join(workspace, "projects", "harbor")}
		safe := filepath.Join(src, "workspace-"+SafeDefaultAgentID)
		check(os.MkdirAll(safe, 0700))
		entries[SafeDefaultAgentID] = map[string]any{"workspace": safe}
		const unknown = "octogee-alice-proj-unknown-coach"
		entries[unknown] = map[string]any{"workspace": filepath.Join(workspace, "projects", "unknown")}
		bad, err := json.Marshal(cfg)
		check(err)
		write(filepath.Join(src, "openclaw.json"), string(bad))
		call(to, "complete-surge-handoff", release, 409)
		delete(entries, unknown)
		raw, err := json.Marshal(cfg)
		check(err)
		write(filepath.Join(src, "openclaw.json"), string(raw))
		for range 2 {
			got := call(to, "complete-surge-handoff", release, 200)
			if got["targetPodUid"] != "dst" || got["released"] != true || !target.Load() || !HasMountedMarker(to.Lifecycle.CustomersDir, "alice") {
				t.Fatal("release unconfirmed", got)
			}
		}
		body, err := os.ReadFile(filepath.Join(workspace, "IDENTITY.md"))
		check(err)
		if string(body) != "retained" || to.Lifecycle.appliedFP["alice"] != "" {
			t.Fatal("retained workspace changed or runtime reconciliation not scheduled")
		}
		rpc := &retainedArchiveRPC{deliveryRPC: to.RPC.(*deliveryRPC)}
		l := to.Lifecycle
		l.RPC = rpc
		snap, err := l.Broker.UserSnapshot(ctx, "u1")
		check(err)
		customer := "aaaaaaaaaaaaaaaaaaaaaaaaaa"
		snap.CustomerMMUserID, snap.CoachToken = &customer, "fixture"
		snap.ProjectAgents = []BrokerProjectAgent{{ProjectID: "harbor", Enabled: false}}
		for _, block := range []*atomic.Bool{&extraOwner, &fenced, &noLease, &staleGeneration, &paused, &unarchived} {
			block.Store(true)
			if err := l.applyUserMountConfigPatch(ctx, snap); err != staleSource {
				t.Fatalf("accepted stale archive authority: %v", err)
			}
			block.Store(false)
		}
		if len(rpc.stopped) != 0 || len(rpc.detached) != 0 {
			t.Fatal("changed roster under stale authority")
		}
		rpc.onStop = func() { changed.Store(true) }
		if err := l.applyUserMountConfigPatch(ctx, snap); err != staleSource || len(rpc.detached) != 0 {
			t.Fatal("detached under a different assignment epoch", err)
		}
		changed.Store(false)
		rpc.stopped, rpc.onStop = nil, nil
		entries["octogee-alice-proj-tide-coach"] = map[string]any{}
		entries["octogee-bob-proj-harbor-coach"] = map[string]any{}
		for range 2 {
			check(l.applyUserMountConfigPatch(ctx, snap))
		}
		if !slices.Equal(rpc.detached, []string{archive.AgentID}) || !slices.Equal(rpc.stopped, []string{"alice-proj-harbor"}) ||
			entries[archive.AgentID] != nil || entries[SafeDefaultAgentID] == nil || entries["octogee-alice-coach"] == nil {
			t.Fatalf("wrong retained roster after reconcile: detached %v stopped %v", rpc.detached, rpc.stopped)
		}
		_, err = os.Stat(archivePath)
		check(err)
		return
	}
	from, source := gateway(t, src, "src")
	to, target := gateway(t, dst, "dst")
	defer func() {
		if to.receiving != nil {
			to.receiving.close()
		}
	}()
	workspace := filepath.Join(src, "customers/alice")
	write(filepath.Join(workspace, "IDENTITY.md"), "original")
	meta := from.Lifecycle.metadataPath("alice", "")
	check(os.MkdirAll(filepath.Dir(meta), 0700))
	git(workspace, "init", "-q", "--separate-git-dir", meta)
	git(workspace, "remote", "add", "origin", "https://fixture.invalid/alice/workspace.git")
	write(meta+".octogee-trusted-v3", "octogee-customer-git-v3\ngitea:workspace\n")
	// Production mounts both homes at the same absolute path. This
	// fixture uses two distinct temp dirs and encodes the destination.
	write(filepath.Join(workspace, ".git"), "gitdir: "+to.Lifecycle.metadataPath("alice", "")+"\n")
	repo := sysconfig.SystemConfigDir(dst)
	write(filepath.Join(repo, sysconfig.OpenClawConfigFilename), `{"agents":{"entries":{"octogee-alice-coach":{}}}}`)
	git(repo, "init", "-q")
	git(repo, "add", sysconfig.OpenClawConfigFilename)
	git(repo, "-c", "user.name=Fixture", "-c", "user.email=fixture@example.invalid", "commit", "--no-gpg-sign", "-qm", "settings")
	commit := git(repo, "rev-parse", "HEAD")
	flushFunc := func(_ context.Context, slug, reason, expected string) (map[string]any, error) {
		if slug != "alice" || reason != "migration-converge" {
			return nil, errRefuseStage
		}
		return map[string]any{"ok": true, "systemConfigCommit": expected}, nil
	}
	to.FlushLocalState = flushFunc
	podID := "dst"
	id := "surge-gw-" + podID
	hold := func(pod string) map[string]any {
		return map[string]any{"migrationId": id, "slug": "alice", "targetPodUid": podID, "receivingPodUid": pod}
	}
	reserve := hold("dst")
	reserve["reserveTarget"] = true
	call(to, "hold-surge-openclaw", reserve, 200)
	call(from, "hold-surge-openclaw", hold("src"), 200)
	if source.Load() || target.Load() {
		t.Fatal("writer survived hold")
	}
	release := map[string]any{"migrationId": id, "targetPodUid": "dst"}
	call(to, "complete-surge-handoff", release, 409)
	const prepare, finish, push = "prepare-rsync-import", "finish-rsync-import", "push-rsync-state"
	body := func(op, mode string) map[string]any {
		b := map[string]any{"migrationId": id, "slug": "alice", "rpcPhase": op, "mode": mode}
		if mode == "final" {
			b["configTransferMode"] = UserSystemConfigTransfer
		}
		if op != finish {
			b["transferUser"], b["transferKey"] = "migration", "fixture"
		}
		if op == prepare {
			b["sourcePodIp"] = "127.0.0.1"
		}
		if op == finish && mode == "final" {
			b["loadStrategy"] = "standard"
		}
		return b
	}
	transfer := func(mode string, status int) {
		t.Helper()
		prepared := call(to, prepare, body(prepare, mode), 200)
		send := body(push, mode)
		send["targetHost"], send["targetPort"], send["targetCertificatePem"] = prepared["host"], prepared["port"], prepared["certificatePem"]
		call(from, push, send, 200)
		call(to, finish, body(finish, mode), status)
	}
	call(to, prepare, body(prepare, "keys"), 200)
	interruptTransfer(t, to.receiving.listener)
	call(to, finish, body(finish, "keys"), 409)
	transfer("keys", 200)
	call(to, prepare, body(prepare, "final"), 409)
	flush := map[string]any{"migrationId": id, "slug": "alice", "reason": "migration-converge", "expectedSystemConfigCommit": strings.Repeat("b", 40)}
	call(to, "flush", flush, 409)
	flush["expectedSystemConfigCommit"] = commit
	call(to, "flush", flush, 200)
	mixed := body(prepare, "final")
	mixed["transferAttemptId"] = "mix"
	call(to, prepare, mixed, 409)
	if !mismatch {
		foreign := filepath.Join(dst, "agents", plan.Anchors[0].AgentID, "unowned")
		write(foreign, "preserve")
		transfer("final", 409)
		if data, err := os.ReadFile(foreign); err != nil || string(data) != "preserve" {
			t.Fatal("foreign data overwritten")
		}
		check(os.Remove(foreign))
		anchor := runtimerestore.AgentStorePath(dst, plan.Anchors[0].AgentID)
		before, err := os.Stat(anchor)
		check(err)
		transfer("final", 200)
		call(to, "unreserve-surge-openclaw", hold("dst"), 200)
		after, err := os.Stat(anchor)
		check(err)
		if !os.SameFile(before, after) || dirExists(filepath.Join(dst, "customers/alice")) {
			t.Fatal("unreserve did not restore the boot anchor")
		}
		call(to, "hold-surge-openclaw", reserve, 409)
		call(from, "resume-surge-openclaw", hold("src"), 200)
		if !source.Load() || target.Load() {
			t.Fatal("rollback did not resume the sole writer")
		}
		podID = "retry"
		id = "surge-gw-" + podID
		_, dst, _ = anchorTransferFixture(t)
		to, target = gateway(t, dst, podID)
		git(dst, "clone", "-q", repo, sysconfig.SystemConfigDir(dst))
		write(filepath.Join(workspace, ".git"), "gitdir: "+to.Lifecycle.metadataPath("alice", "")+"\n")
		to.FlushLocalState = flushFunc
		reserve = hold(podID)
		reserve["reserveTarget"] = true
		flush["migrationId"], release["migrationId"], release["targetPodUid"] = id, id, podID
		call(from, "hold-surge-openclaw", hold("src"), 200)
		call(to, "hold-surge-openclaw", reserve, 200)
		call(to, "flush", flush, 200)
	}
	transfer("final", 200)
	call(to, "complete-surge-handoff", release, 409)
	paused.Store(true)
	changed.Store(true)
	call(to, "complete-surge-handoff", release, 409)
	changed.Store(false)
	unarchived.Store(true)
	call(to, "complete-surge-handoff", release, 409)
	unarchived.Store(false)
	if source.Load() || target.Load() || HasMountedMarker(filepath.Join(dst, "customers"), "alice") {
		t.Fatal("target opened before valid cutover")
	}
	if mismatch {
		to.RPC.(*deliveryRPC).cfg = map[string]any{"agents": map[string]any{"entries": map[string]any{}}}
		call(to, "complete-surge-handoff", release, 409)
		if target.Load() || source.Load() || HasMountedMarker(filepath.Join(dst, "customers"), "alice") || len(ListMigratingInSlugs(to.Lifecycle.CustomersDir, time.Now().UnixMilli())) != 0 {
			t.Fatal("runtime mismatch left a writer or migration marker")
		}
		inspect := hold(podID)
		inspect["inspectTarget"] = true
		call(to, "hold-surge-openclaw", inspect, 409)
		call(to, "unreserve-surge-openclaw", hold(podID), 409)
		call(to, "complete-surge-handoff", release, 409)
		out := httptest.NewRecorder()
		NewHTTPHandler(ServerOptions{GatewayID: "gw", Lifecycle: to.Lifecycle, Runtime: to.Runtime, LookupEnv: to.LookupEnv, OpenClawDir: dst, ProbeHealthz: func(context.Context) bool { return false }}).ServeHTTP(out, httptest.NewRequest("GET", "/surge-ready", nil))
		var ready map[string]any
		check(json.Unmarshal(out.Body.Bytes(), &ready))
		terminal := asMap(ready["terminalTarget"])
		if out.Code != 503 || ready["handoffReleased"] != false || ready["prelaunchState"] != "held" || terminal["migrationId"] != id || terminal["slug"] != "alice" || terminal["targetPodUid"] != podID || terminal["processHeld"] != true || terminal["completionStarted"] != true {
			t.Fatalf("missing terminal recovery status: %v", ready)
		}
		return
	}
	call(to, "complete-surge-handoff", release, 200)
	call(to, "complete-surge-handoff", release, 200)
	if source.Load() || !target.Load() || !HasMountedMarker(filepath.Join(dst, "customers"), "alice") {
		t.Fatal("cutover did not produce one running target")
	}
	if data, err := os.ReadFile(filepath.Join(dst, "customers/alice/IDENTITY.md")); err != nil || string(data) != "original" {
		t.Fatal("lost workspace")
	}
	retained, err := plan.Ops.ReadPostgresAgentAnchor(ctx, runtimerestore.AgentStorePath(dst, archive.AgentID))
	if err != nil || retained == nil || retained.StoreID != archive.StoreID || retained.Schema != archive.Schema {
		t.Fatal("lost archived project store", err)
	}
	verify := map[string]any{"migrationId": id, "slug": "alice", "configTransferMode": UserSystemConfigTransfer}
	if !slices.Equal(to.Lifecycle.GetMountObservedSlugs(), []string{"alice"}) || call(to, "verify", verify, 200)["ready"] != true {
		t.Fatal("expected mounted workspace after handoff")
	}
	// Preserve the external Git pointer and change only the origin.
	git(filepath.Join(dst, "customers/alice"), "remote", "set-url", "origin", "https://fixture.invalid/other/workspace.git")
	report := call(to, "verify", verify, 409)
	checks := asMap(report["checks"])
	if checks["workspaceGit"] != true || checks["gitRemote"] != false || report["ready"] != false || len(to.Lifecycle.GetMountObservedSlugs()) != 0 {
		t.Fatalf("wrong workspace origin passed verification: %v", report)
	}

}
