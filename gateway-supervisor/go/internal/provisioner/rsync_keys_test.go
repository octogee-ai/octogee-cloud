package provisioner

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
)

// deadlineNow is a request whose deadline passes when the test says so.
type deadlineNow struct {
	context.Context
	passed chan struct{}
}

func (c *deadlineNow) Done() <-chan struct{} { return c.passed }

func (c *deadlineNow) Err() error {
	select {
	case <-c.passed:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

// The updated project list becomes visible before channel verification and
// the final mount publication finish. A return can legitimately start here.
func TestBuilderKeysAfterResume(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "return-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	root, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	fixture := filepath.Join(root, "fixture")
	if err := os.WriteFile(fixture, []byte("test"), 0600); err != nil {
		t.Fatal(err)
	}
	var epoch atomic.Int64
	var reads atomic.Int32
	broker := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/internal/fleet/uid-for-slug":
			fmt.Fprint(w, `{"uid":"u1"}`)
		case "/internal/fleet/user-snapshot":
			fmt.Fprint(w, `{"user":{"uid":"u1","slug":"alice","gatewayId":"src","status":"complete","persona":null,"planInputs":{},"contextTemplateKey":"fixture","archivedProjectIds":["harbor"]}}`)
		case "/internal/fleet/assignment-roster":
			reads.Add(1)
			fmt.Fprintf(w, `{"assignments":[{"uid":"u1","epoch":%d,"state":"serving"}]}`, epoch.Load())
		default:
			t.Error("unexpected broker read")
			w.WriteHeader(404)
		}
	}))
	defer broker.Close()
	// A connection kept open to the broker would hold a fake clock still.
	broker.Config.SetKeepAlivesEnabled(false)
	env := map[string]string{"POD_UID": "pod-src", "OCTOGEE_API_URL": broker.URL, "FLEET_BROKER_URL": broker.URL, "OCTOGEE_API_SA_TOKEN_PATH": fixture, "OCTOGEE_GATEWAY_CREDENTIAL_TOKEN_PATH": fixture}
	lookup := func(k string) string { return env[k] }
	pub, key := testEd25519Pair(t)
	m := &MigrationHTTPState{GatewayID: "src", PublicKey: pub, OpenClawDir: root, Runtime: NewRuntimeTracker(), LookupEnv: lookup}
	m.Lifecycle = NewLifecycleService("src", "isolated", root, true, "alice", NewProvisionerBroker("src", "src", lookup, broker.Client()), nil, m.Runtime, lookup, nil)
	alive := transferSupervisor(t, m, true)
	_, cert, err := migrationCertificate()
	if err != nil {
		t.Fatal(err)
	}
	const op = "push-rsync-state"
	for _, tc := range []struct {
		kind, mode string
		want       int
		refusal    string
	}{
		{"idle", "keys", 200, ""}, {"finishing", "keys", 200, ""},
		{"timeout", "keys", 409, "busy"}, {"timeout after more polls", "keys", 409, "busy"}, {"cancel", "keys", 409, "busy"},
		{"reassigned", "keys", 409, "refused"}, {"replaced", "keys", 409, "refused"}, {"pre", "pre", 409, "refused"},
	} {
		run := func(t *testing.T) {
			writeClaim := func(at int64) {
				_, err := identity.WriteUserClaim(root, identity.UserClaimRecord{SchemaVersion: 1, GatewayID: "src", OwnerUID: "u1", BuilderSlug: "alice", ClaimedAt: at, OverlayAppliedAt: &at})
				if err != nil {
					t.Fatal(err)
				}
			}
			writeClaim(1700000000000)
			epoch.Store(1)
			reads.Store(0)
			deadline := 30 * time.Second
			if tc.kind == "timeout after more polls" {
				deadline = 2 * time.Second
			}
			started := time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), deadline)
			defer cancel()
			expiry := &deadlineNow{Context: ctx, passed: make(chan struct{})}
			if tc.kind == "timeout" {
				ctx = expiry
			}
			waited, refusal := false, ""
			if tc.kind != "idle" {
				m.Runtime.BeginProvisioning()
				defer m.Runtime.FinishProvisioning()
			}
			m.Log = func(msg string) {
				if code, ok := strings.CutPrefix(msg, "[native-sync] source-authority-"); ok {
					refusal = strings.TrimSuffix(code, " failed")
				}
				if msg != "[native-sync] waiting for source provisioning" {
					return
				}
				if waited {
					t.Fatal("wait repeated")
				}
				waited = true
				switch tc.kind {
				case "replaced":
					if err := os.Remove(identity.UserClaimPath(root)); err != nil {
						t.Fatal(err)
					}
					writeClaim(1700000000001)
				case "reassigned":
					epoch.Store(2)
				case "timeout":
					close(expiry.passed)
					return
				case "timeout after more polls":
					return // The request's deadline ends the wait, two seconds of polls later.
				case "cancel":
					cancel()
					return
				}
				m.Runtime.FinishProvisioning()
			}
			body := map[string]any{"migrationId": "mig-test", "slug": "alice", "mode": tc.mode, "rpcPhase": op, "transferUser": "migration", "transferKey": "fixture", "targetHost": "127.0.0.1", "targetPort": 12345, "targetCertificatePem": cert}
			raw, path, sig := signedTransferRequest(t, key, m.GatewayID, op, body)
			req := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(raw))
			req.Header.Set(SignatureHeader, sig)
			w := httptest.NewRecorder()
			m.HandlePushRsyncState(w, req, m.GatewayID)
			if w.Code != tc.want || !alive.Load() || waited != (tc.kind != "idle" && tc.mode == "keys") || tc.want == 200 && reads.Load() < 2 || tc.kind == "finishing" && reads.Load() != 3 || refusal != tc.refusal {
				t.Fatalf("status=%d reads=%d waited=%v refusal=%q", w.Code, reads.Load(), waited, refusal)
			}
			if tc.kind == "timeout after more polls" && time.Since(started) != deadline {
				t.Fatalf("the wait ended %v in, want it to poll until the deadline %v in", time.Since(started), deadline)
			}
		}
		// On a fake clock the deadline cannot pass while a poll is still due.
		if tc.kind == "timeout after more polls" {
			run = inBubble(run)
		}
		t.Run(tc.kind, run)
	}
}

// Kind smoke run 50663612266 exposed a contract mismatch: PrelaunchBoot holds
// normal/held/held transiently during PreparePrelaunch without binding the
// supervisor socket, then self-releases to normal/permitted/starting before
// starting OpenClaw. Provisioner must report "starting" (never hydrate-ready
// "held") during PrelaunchBoot, log specific refusal causes on early prepare
// calls, and leave DurableRebuildHeld reporting "held".
func TestPrelaunchBootReportsStartingAndRefusesKeysImport(t *testing.T) {
	newTarget := func(t *testing.T) (string, *MigrationHTTPState, ed25519.PrivateKey, *[]string, *sync.Mutex) {
		t.Helper()
		dir, err := os.MkdirTemp("/tmp", "prelaunch-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.RemoveAll(dir) })
		root, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		const migration = "mig-prelaunch"
		m, _ := retainedBuilderTarget(t, root, 1, "lease-1", migration, nil)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
		_ = ln.Close()
		baseLookup := m.LookupEnv
		m.LookupEnv = func(k string) string {
			if k == "MIGRATION_RSYNC_PORT" {
				return port
			}
			return baseLookup(k)
		}
		pub, key := testEd25519Pair(t)
		m.PublicKey = pub
		var mu sync.Mutex
		var logs []string
		m.Log = func(msg string) {
			mu.Lock()
			logs = append(logs, msg)
			mu.Unlock()
		}
		m.Lifecycle.ProcessGate = m.ProcessGate
		m.Lifecycle.ReadinessGate = m.ReadinessGate
		return root, m, key, &logs, &mu
	}

	callPrepare := func(t *testing.T, m *MigrationHTTPState, key ed25519.PrivateKey, attempt int) (*httptest.ResponseRecorder, string) {
		t.Helper()
		body := map[string]any{
			"migrationId":       "mig-prelaunch",
			"slug":              "alice",
			"mode":              "keys",
			"rpcPhase":          "prepare-rsync-import",
			"transferUser":      "migration",
			"transferKey":       "fixture",
			"transferAttempt":   attempt,
			"transferAttemptId": fmt.Sprintf("attempt-%d", attempt),
		}
		raw, path, sig := signedTransferRequest(t, key, m.GatewayID, "prepare-rsync-import", body)
		req := httptest.NewRequest("POST", path, strings.NewReader(raw))
		req = req.WithContext(context.WithValue(req.Context(), http.LocalAddrContextKey, &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 3003}))
		req.Header.Set(SignatureHeader, sig)
		w := httptest.NewRecorder()
		m.HandlePrepareRsyncImport(w, req, m.GatewayID)
		return w, w.Body.String()
	}

	t.Run("prelaunch-boot-preparing-and-starting", func(t *testing.T) {
		root, m, key, logs, mu := newTarget(t)
		entered := make(chan struct{})
		release := make(chan struct{})
		allowSpawn := make(chan struct{})
		var alive atomic.Bool
		noOp := func(context.Context) error { return nil }
		type startRes struct {
			sup *surgeopenclaw.Supervisor
			err error
		}
		started := make(chan startRes, 1)
		go func() {
			sup, err := surgeopenclaw.Start(surgeopenclaw.Options{
				OpenClawDir:   root,
				PodUID:        "pod",
				HealthTimeout: time.Second,
				StopGrace:     time.Second,
				PrelaunchBoot: true,
				PreparePrelaunch: func(_ context.Context, assertHeld func() error) error {
					if err := assertHeld(); err != nil {
						return err
					}
					close(entered)
					<-release
					return assertHeld()
				},
				PrepareTarget:    noOp,
				PrepareDatabases: noOp,
				ProbeHealthz:     func(context.Context) bool { return alive.Load() },
				SpawnOpenClaw: func() (surgeopenclaw.SpawnedOpenClaw, error) {
					<-allowSpawn
					if !alive.CompareAndSwap(false, true) {
						return nil, errRefuseStage
					}
					return &transferChild{alive: &alive, exited: make(chan struct{})}, nil
				},
				ProcessAlive:       func(int) bool { return false },
				SignalProcessGroup: func(int, syscall.Signal) bool { return false },
			})
			started <- startRes{sup: sup, err: err}
		}()

		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			t.Fatal("PreparePrelaunch was not entered")
		}

		// During PreparePrelaunch, PrelaunchBoot holds normal/held/held transiently
		// without a listening supervisor socket. It must report "starting", not "held".
		state, err := IsolatedPrelaunchState(m.Lifecycle, nil)
		if err != nil {
			t.Fatalf("IsolatedPrelaunchState failed: %v", err)
		}
		if state != "starting" {
			t.Errorf("during PreparePrelaunch: IsolatedPrelaunchState = %q, want %q", state, "starting")
		}
		if rep := OpenClawProcessReport(m.Lifecycle); rep["state"] != "starting" {
			t.Errorf("during PreparePrelaunch: OpenClawProcessReport state = %v, want %q", rep["state"], "starting")
		}

		w, body := callPrepare(t, m, key, 1)
		if w.Code != http.StatusConflict || !strings.Contains(body, "migration import busy or held") {
			t.Fatalf("during PreparePrelaunch: prepare = %d %s, want 409 opaque busy", w.Code, body)
		}
		mu.Lock()
		gotPre := slices.Clone(*logs)
		*logs = nil
		mu.Unlock()
		if !slices.Contains(gotPre, "[native-sync] prepare-prelaunch-preparing failed") {
			t.Errorf("during PreparePrelaunch: logs = %v, want prepare-prelaunch-preparing failure", gotPre)
		}

		close(release)
		var res startRes
		select {
		case res = <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("supervisor did not finish Start after PreparePrelaunch released")
		}
		if res.err != nil {
			t.Fatalf("supervisor Start failed: %v", res.err)
		}
		t.Cleanup(func() {
			if err := res.sup.Stop(); err != nil {
				t.Error(err)
			}
		})

		// After permitPrelaunch and before OpenClaw is running, gate is normal/permitted/starting.
		state, err = IsolatedPrelaunchState(m.Lifecycle, nil)
		if err != nil {
			t.Fatalf("IsolatedPrelaunchState while starting failed: %v", err)
		}
		if state != "starting" {
			t.Errorf("while starting: IsolatedPrelaunchState = %q, want %q", state, "starting")
		}
		w, body = callPrepare(t, m, key, 2)
		if w.Code != http.StatusConflict || !strings.Contains(body, "migration import busy or held") {
			t.Fatalf("while starting: prepare = %d %s, want 409 opaque busy", w.Code, body)
		}
		mu.Lock()
		gotStart := slices.Clone(*logs)
		*logs = nil
		mu.Unlock()
		if !slices.Contains(gotStart, "[native-sync] prepare-gate-starting failed") {
			t.Errorf("while starting: logs = %v, want prepare-gate-starting failure", gotStart)
		}

		close(allowSpawn)
		deadline := time.Now().Add(2 * time.Second)
		for {
			gate, e := m.ProcessGate.Read()
			if e == nil && gate != nil && gate.Phase == "running" {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("supervisor failed to reach running: %v %+v", e, gate)
			}
			time.Sleep(5 * time.Millisecond)
		}
		state, err = IsolatedPrelaunchState(m.Lifecycle, nil)
		if err != nil || state != "serving" {
			t.Fatalf("after running: IsolatedPrelaunchState = %q, %v; want serving", state, err)
		}
		scope := transferScope{migration: "mig-prelaunch", slug: "alice", mode: "keys"}
		claim, err := m.transferClaim(t.Context(), scope, false)
		if err != nil {
			t.Fatalf("after running: transferClaim failed: %v", err)
		}
		if admission, err := m.checkBuilder(t.Context(), scope, claim, true); err != nil || admission == nil || admission.held {
			t.Fatalf("after running: checkBuilder = %+v, %v; want admitted non-held builder", admission, err)
		}
		if runtime.GOOS == "linux" {
			w, body = callPrepare(t, m, key, 3)
			if w.Code != http.StatusOK {
				t.Fatalf("after running: prepare = %d %s, want 200", w.Code, body)
			}
			if s := m.getReceiving("alice"); s != nil {
				m.clearReceivingIf("alice", s)
				s.close()
			}
		}
	})

	t.Run("durable-rebuild-held-remains-held", func(t *testing.T) {
		root, m, _, logs, mu := newTarget(t)
		var alive atomic.Bool
		noOp := func(context.Context) error { return nil }
		sup, err := surgeopenclaw.Start(surgeopenclaw.Options{
			OpenClawDir:        root,
			PodUID:             "pod",
			HealthTimeout:      time.Second,
			StopGrace:          time.Second,
			DurableRebuildHeld: true,
			PrepareTarget:      noOp,
			PrepareDatabases:   noOp,
			ProbeHealthz:       func(context.Context) bool { return alive.Load() },
			SpawnOpenClaw: func() (surgeopenclaw.SpawnedOpenClaw, error) {
				t.Fatal("DurableRebuildHeld must not spawn OpenClaw")
				return nil, errRefuseStage
			},
			ProcessAlive:       func(int) bool { return false },
			SignalProcessGroup: func(int, syscall.Signal) bool { return false },
		})
		if err != nil {
			t.Fatalf("DurableRebuildHeld Start failed: %v", err)
		}
		t.Cleanup(func() {
			if err := sup.Stop(); err != nil {
				t.Error(err)
			}
		})
		state, err := IsolatedPrelaunchState(m.Lifecycle, nil)
		if err != nil || state != "held" {
			t.Fatalf("DurableRebuildHeld: IsolatedPrelaunchState = %q, %v; want held", state, err)
		}
		if rep := OpenClawProcessReport(m.Lifecycle); rep["state"] != "held" {
			t.Fatalf("DurableRebuildHeld: OpenClawProcessReport state = %v, want held", rep["state"])
		}
		// Ensure hydrate refusal stage is distinct if socket is removed.
		if err := os.Remove(surgeopenclaw.SocketPath(root)); err != nil {
			t.Fatal(err)
		}
		pub, key := testEd25519Pair(t)
		m.PublicKey = pub
		w, body := callPrepare(t, m, key, 1)
		if w.Code != http.StatusConflict || !strings.Contains(body, "migration import busy or held") {
			t.Fatalf("hydrate unavailable: prepare = %d %s, want 409 opaque busy", w.Code, body)
		}
		mu.Lock()
		got := slices.Clone(*logs)
		mu.Unlock()
		if !slices.Contains(got, "[native-sync] prepare-hydrate-unavailable failed") {
			t.Errorf("hydrate unavailable: logs = %v, want prepare-hydrate-unavailable failure", got)
		}
	})
}
