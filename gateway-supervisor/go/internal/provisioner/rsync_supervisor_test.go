package provisioner

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

// Keep the production supervisor, gate, socket and readiness marker. Only
// the child and external OpenClaw setup are substituted in this fixture.
type transferChild struct {
	alive  *atomic.Bool
	exited chan struct{}
	once   sync.Once
}

func (c *transferChild) PID() int { return 4242 }
func (c *transferChild) Kill(syscall.Signal) bool {
	c.once.Do(func() { c.alive.Store(false); close(c.exited) })
	return true
}
func (c *transferChild) Wait() surgeopenclaw.ChildExit { <-c.exited; return surgeopenclaw.ChildExit{} }

func transferSupervisor(t *testing.T, m *MigrationHTTPState, running bool) *atomic.Bool {
	t.Helper()
	root, pod := m.OpenClawDir, m.LookupEnv("POD_UID")
	m.ProcessGate = surgeopenclaw.NewGate(root, nil)
	m.ReadinessGate = surgeopenclaw.NewReadinessGate(root, pod)
	if running {
		if err := m.ReadinessGate.Release(pod); err != nil {
			t.Fatal(err)
		}
	}
	var alive atomic.Bool
	noOp := func(context.Context) error { return nil }
	sup, err := surgeopenclaw.Start(surgeopenclaw.Options{
		OpenClawDir: root, PodUID: pod, HealthTimeout: time.Second, StopGrace: time.Second,
		PrepareTarget: noOp, PrepareDatabases: noOp,
		ProbeHealthz: func(context.Context) bool { return alive.Load() },
		SpawnOpenClaw: func() (surgeopenclaw.SpawnedOpenClaw, error) {
			if !alive.CompareAndSwap(false, true) {
				return nil, errRefuseStage
			}
			return &transferChild{alive: &alive, exited: make(chan struct{})}, nil
		},
		ProcessAlive:       func(int) bool { return false },
		SignalProcessGroup: func(int, syscall.Signal) bool { return false },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := sup.Stop(); err != nil {
			t.Error(err)
		}
	})
	deadline := time.Now().Add(2 * time.Second)
	for running {
		gate, e := m.ProcessGate.Read()
		if e == nil && gate != nil && gate.Phase == "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("fixture supervisor failed to start", e)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return &alive
}

func TestRsyncSupervisorTransition(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "srv-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	when := int64(1700000000000)
	_, err = identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: when, OverlayAppliedAt: &when})
	if err != nil {
		t.Fatal(err)
	}
	pub, priv := testEd25519Pair(t)
	m := &MigrationHTTPState{GatewayID: "gw", PublicKey: pub, OpenClawDir: root, Runtime: NewRuntimeTracker(), Lifecycle: &LifecycleService{GatewayID: "gw", OpenClawDir: root, Isolated: true, BuilderSlug: "alice"}, LookupEnv: func(string) string { return "pod" }}
	alive := transferSupervisor(t, m, true)
	call := func(op, target string, flags map[string]any, code int, running bool) {
		t.Helper()
		b := map[string]any{"slug": "alice", "migrationId": "mig-test", "receivingPodUid": "pod", "targetPodUid": target}
		for k, v := range flags {
			b[k] = v
		}
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		path := "/" + op + "-surge-openclaw/gw"
		req := httptest.NewRequest("POST", path, strings.NewReader(string(raw)))
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID(b["migrationId"].(string), "gw"), RawBody: string(raw)}, time.Now().UnixMilli()))
		rec := httptest.NewRecorder()
		m.HandleSurgeProcessControl(op, rec, req, "gw")
		if rec.Code != code || alive.Load() != running {
			t.Fatalf("%s %s status %d child %t: %s", op, target, rec.Code, alive.Load(), rec.Body.String())
		}
	}
	call("hold", "other", map[string]any{"receivingPodUid": "wrong"}, 409, true)
	call("hold", "other", map[string]any{"slug": "other"}, 409, true)
	call("hold", "other", map[string]any{"inspectTarget": true}, 409, true)
	call("hold", "pod", map[string]any{"inspectTarget": true, "reserveTarget": true}, 400, true)
	call("hold", "other", nil, 200, false)
	call("hold", "other", nil, 200, false)
	// Only the migration that stopped the source may start it again.
	call("resume", "other", map[string]any{"migrationId": "mig-later"}, 409, false)
	call("resume", "third", nil, 409, false)
	call("resume", "other", nil, 200, true)
	call("hold", "pod", nil, 200, false)
	call("hold", "pod", map[string]any{"inspectTarget": true}, 200, false)
	call("hold", "pod", map[string]any{"reserveTarget": true}, 200, false)
	call("unreserve", "pod", nil, 200, false)
	call("hold", "pod", map[string]any{"inspectTarget": true}, 409, false)
}

func TestNativeRsyncInheritedMount(t *testing.T) {
	root, err := os.MkdirTemp("/tmp", "held-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	users := root + "/customers"
	when := int64(1700000000000)
	if _, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "gw", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: when, OverlayAppliedAt: &when}); err != nil {
		t.Fatal(err)
	}
	pod := "pod"
	lookup := func(k string) string {
		if k == "POD_UID" {
			return pod
		}
		return ""
	}
	l := &LifecycleService{GatewayID: "gw", OpenClawDir: root, CustomersDir: users, Isolated: true, BuilderSlug: "alice", LookupEnv: lookup}
	m := &MigrationHTTPState{GatewayID: "gw", OpenClawDir: root, Runtime: NewRuntimeTracker(), Lifecycle: l, LookupEnv: lookup}
	alive := transferSupervisor(t, m, false)
	l.ProcessGate = m.ProcessGate
	if err := WriteMountedMarker(users, "alice"); err != nil {
		t.Fatal(err)
	}
	m.Runtime.MarkMounted("alice")
	m.Runtime.SetStatus("ready")
	handler := NewHTTPHandler(ServerOptions{Lifecycle: l, Runtime: m.Runtime, LookupEnv: lookup, GatewayID: "gw", OpenClawDir: root, ProbeHealthz: func(context.Context) bool { return true }})
	expect := func(path string, code int) {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != code {
			t.Fatalf("%s status %d: %s", path, w.Code, w.Body)
		}
	}
	pod = "other"
	expect("/startup-ready", 503)
	expect("/toolchain-ready", 503)
	if m.clearInheritedMount(t.Context()) == nil || !HasMountedMarker(users, "alice") {
		t.Fatal("stale process removed a marker")
	}
	if OpenClawProcessReport(l)["state"] != "unavailable" {
		t.Fatal("reported a stale process")
	}
	pod = "pod"
	expect("/startup-ready", 200)
	expect("/toolchain-ready", 503)
	if err := m.clearInheritedMount(t.Context()); err != nil || HasMountedMarker(users, "alice") || len(m.Runtime.MountedUsers()) != 0 {
		t.Fatal("kept inherited marker", err)
	}
	if err := WriteMountedMarker(users, "alice"); err != nil {
		t.Fatal(err)
	}
	req := surgeopenclaw.MigrationRequest{Slug: "alice", TargetPodUID: pod, MigrationID: "move"}
	if _, err := m.freshCommand(t.Context(), req, "hydrate"); err != nil {
		t.Fatal(err)
	}
	if err := m.clearInheritedMount(t.Context()); err != nil || !HasMountedMarker(users, "alice") || alive.Load() {
		t.Fatal("disturbed a reserved transfer", err)
	}
	if OpenClawProcessReport(l)["state"] != "held" {
		t.Fatal("reported a marker without a verified workspace as hydrated")
	}
}
