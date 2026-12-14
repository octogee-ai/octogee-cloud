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
		req.Header.Set(SignatureHeader, SignFleetHTTPRequest(priv, FleetHTTPRequest{Method: "POST", Path: path, JobID: GatewayScopedJobID("mig-test", "gw"), RawBody: string(raw)}, time.Now().UnixMilli()))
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
	call("resume", "other", nil, 200, true)
	call("hold", "pod", nil, 200, false)
	call("hold", "pod", map[string]any{"inspectTarget": true}, 200, false)
	call("hold", "pod", map[string]any{"reserveTarget": true}, 200, false)
	call("unreserve", "pod", nil, 200, false)
	call("hold", "pod", map[string]any{"inspectTarget": true}, 409, false)
}
