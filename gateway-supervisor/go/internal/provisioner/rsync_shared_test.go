package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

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
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture"}}`)
		case "/internal/fleet/uid-for-slug":
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/assignment-roster":
			fmt.Fprint(w, `{"assignments":[{"uid":"u1","epoch":1,"state":"quiescing"}]}`)
		case "/internal/fleet/agent-anchors/read":
			var b map[string]any
			if err := json.NewDecoder(r.Body).Decode(&b); err != nil {
				t.Error(err)
				http.Error(w, "bad", 400)
				return
			}
			if b["migrationId"] != "mig-test" || b["slug"] != "alice" {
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
	stage, received, landing := t.TempDir(), t.TempDir(), t.TempDir()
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
}
