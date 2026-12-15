package surgeopenclaw

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.UnixAddr{Name: "pipe", Net: "unix"}
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c, s := net.Pipe()
	select {
	case l.conns <- s:
		return c, nil
	case <-l.closed:
		_ = c.Close()
		_ = s.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c.Close()
		_ = s.Close()
		return nil, ctx.Err()
	}
}

func shortTestSocket(t *testing.T) string {
	t.Helper()
	var b [4]byte
	_, _ = rand.Read(b[:])
	sock := filepath.Join("/tmp", "s5-"+hex.EncodeToString(b[:])+".sock")
	t.Cleanup(func() { _ = os.Remove(sock) })
	return sock
}

func callSupervisorPipe(t *testing.T, pl *pipeListener, body any) (int, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{
		Transport: &http.Transport{DialContext: pl.dial},
	}
	resp, err := client.Post("http://pipe/", "application/json", bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respRaw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(respRaw, &out); err != nil {
		t.Fatalf("bad JSON %q: %v", string(respRaw), err)
	}
	return resp.StatusCode, out
}

type fakeOpenClawChild struct {
	pid        int
	done       chan struct{}
	once       sync.Once
	mu         sync.Mutex
	exit       ChildExit
	killedSigs []syscall.Signal
	onKill     func(sig syscall.Signal)
}

func newFakeOpenClawChild(pid int) *fakeOpenClawChild {
	return &fakeOpenClawChild{
		pid:  pid,
		done: make(chan struct{}),
	}
}

func (f *fakeOpenClawChild) PID() int { return f.pid }

func (f *fakeOpenClawChild) Kill(sig syscall.Signal) bool {
	f.mu.Lock()
	f.killedSigs = append(f.killedSigs, sig)
	onKill := f.onKill
	f.mu.Unlock()
	if onKill != nil {
		onKill(sig)
	}
	return true
}

func (f *fakeOpenClawChild) finish(exit ChildExit) {
	f.once.Do(func() {
		f.mu.Lock()
		f.exit = exit
		f.mu.Unlock()
		close(f.done)
	})
}

func (f *fakeOpenClawChild) Wait() ChildExit {
	<-f.done
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exit
}

func (f *fakeOpenClawChild) signals() []syscall.Signal {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := make([]syscall.Signal, len(f.killedSigs))
	copy(cp, f.killedSigs)
	return cp
}

func TestOpenClawProcessEnv(t *testing.T) {
	shared := OpenClawProcessEnv(map[string]string{
		"OPENCLAW_GATEWAY_TOKEN":    "pod-token",
		"OCTOGEE_POD_RELAY_TOKEN":   "pod-token",
		"OPENCLAW_CONTROL_IDENTITY": "shared-operator",
	})
	if shared["OPENCLAW_GATEWAY_TOKEN"] != "pod-token" || shared["OPENCLAW_DEBUG"] != "1" || shared["NODE_OPTIONS"] != "--stack-trace-limit=50" {
		t.Fatalf("unexpected shared env: %+v", shared)
	}

	perUser := OpenClawProcessEnv(map[string]string{
		"OPENCLAW_GATEWAY_TOKEN":    "pod-token",
		"OCTOGEE_POD_RELAY_TOKEN":   "pod-token",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"GATEWAY_ID":                "walter",
		"NODE_OPTIONS":              "--max-old-space-size=4096",
	})
	if _, hasTok := perUser["OPENCLAW_GATEWAY_TOKEN"]; hasTok {
		t.Fatal("expected OPENCLAW_GATEWAY_TOKEN withheld")
	}
	if _, hasPwd := perUser["OPENCLAW_GATEWAY_PASSWORD"]; hasPwd {
		t.Fatal("expected cluster headless gateway password-free")
	}
	if perUser["OCTOGEE_POD_RELAY_TOKEN"] != "pod-token" || perUser["NODE_OPTIONS"] != "--max-old-space-size=4096 --stack-trace-limit=50" {
		t.Fatalf("unexpected perUser env: %+v", perUser)
	}

	vm := OpenClawProcessEnv(map[string]string{
		"OPENCLAW_GATEWAY_TOKEN":    "pod-token",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"GATEWAY_RUNTIME_KIND":      "gce-vm",
	})
	if vm["OPENCLAW_GATEWAY_PASSWORD"] != "pod-token" {
		t.Fatalf("expected VM password set, got %+v", vm)
	}

	x11 := OpenClawProcessEnv(map[string]string{
		"OPENCLAW_GATEWAY_TOKEN":    "pod-token",
		"OPENCLAW_CONTROL_IDENTITY": "per-user",
		"GATEWAY_CLASS":             "isolated",
		"GATEWAY_RUNTIME_KIND":      "cluster",
		"GATEWAY_COMPUTER_DESKTOP":  "x11",
	})
	if x11["OPENCLAW_GATEWAY_PASSWORD"] != "pod-token" {
		t.Fatalf("expected x11 cluster password set, got %+v", x11)
	}
}

func TestReadinessGate(t *testing.T) {
	dir := t.TempDir()
	r := NewReadinessGate(dir, "pod-1")
	if ok, err := r.Released(); err != nil || ok {
		t.Fatalf("initial Released = %v, %v", ok, err)
	}
	if err := r.Release("pod-2"); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Released(); err != nil || ok {
		t.Fatalf("mismatched pod Released = %v, %v", ok, err)
	}
	if err := r.Release("pod-1"); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Released(); err != nil || !ok {
		t.Fatalf("matching pod Released = %v, %v", ok, err)
	}
	if err := os.WriteFile(filepath.Join(dir, SurgeReadinessMarker), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Released(); err != nil || ok {
		t.Fatalf("malformed Released = %v, %v", ok, err)
	}
	if err := r.Hold(); err != nil {
		t.Fatal(err)
	}
	if ok, err := r.Released(); err != nil || ok {
		t.Fatalf("after Hold Released = %v, %v", ok, err)
	}
}

func TestUserBootModeAndAuthorityReaders(t *testing.T) {
	lease := "operator-bob-1"
	gen := int64(1)
	claimed := func(mode, mig string) *identity.UserIdentity {
		return &identity.UserIdentity{
			GatewayID:             "b-x",
			State:                 "claimed",
			OwnerUID:              "uid-bob",
			BuilderSlug:           "bob",
			LeaseID:               &lease,
			Generation:            &gen,
			BootMode:              mode,
			ActivationMigrationID: mig,
		}
	}

	vmEnv := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "gce-vm"}
	podEnv := map[string]string{"GATEWAY_CLASS": "isolated", "GATEWAY_RUNTIME_KIND": "cluster"}

	bm, err := UserBootMode(context.Background(), vmEnv, func(context.Context) (*identity.UserIdentity, error) {
		return claimed("durable-rebuild-held", ""), nil
	})
	if err != nil || !bm.DurableRebuildHeld || bm.PrelaunchBoot {
		t.Fatalf("unexpected durable-rebuild-held mode: %+v, %v", bm, err)
	}

	bm, err = UserBootMode(context.Background(), podEnv, func(context.Context) (*identity.UserIdentity, error) {
		return claimed("activating", "mig-activate-b-x-1"), nil
	})
	if err != nil || bm.ActivationMigrationID != "mig-activate-b-x-1" || bm.UserAuthorityKey != `["b-x","uid-bob","bob","operator-bob-1",1]` {
		t.Fatalf("unexpected activating mode: %+v, %v", bm, err)
	}

	if _, err := UserBootMode(context.Background(), podEnv, func(context.Context) (*identity.UserIdentity, error) {
		return claimed("", ""), nil
	}); err == nil || !strings.Contains(err.Error(), "Native user boot mode is unavailable") {
		t.Fatalf("expected missing boot mode error, got %v", err)
	}

	readBoot, readAlloc := UserAuthorityReaders(podEnv, func(_ context.Context, nativeBoot bool) (*identity.UserIdentity, error) {
		if nativeBoot {
			return nil, errors.New("Operator isolated gateway prelaunch authority is unavailable")
		}
		return claimed("", ""), nil
	})
	if _, err := readBoot(context.Background()); err == nil {
		t.Fatal("expected readBoot error")
	}
	auth, hasAuth, err := readAlloc(context.Background())
	if err != nil || !hasAuth || auth != `["b-x","uid-bob","bob","operator-bob-1",1]` {
		t.Fatalf("unexpected readAlloc: %q %v %v", auth, hasAuth, err)
	}
}

func TestGateStateMachine(t *testing.T) {
	dir := t.TempDir()
	var logs []string
	g := NewGate(dir, func(m string) { logs = append(logs, m) })

	st, err := g.Ensure("pod-a", false)
	if err != nil || GatePhase(st) != "normal/held/held" {
		t.Fatalf("Ensure unreleased: %+v, %v", st, err)
	}

	mig := MigrationRequest{MigrationID: "mig-1", Slug: "alice", TargetPodUID: "pod-b"}
	st, err = g.HydrateTarget("pod-a", mig)
	if err != nil || st.Role != "target" || st.Mode != "held" || st.Phase != "held" || st.CompletionStarted == nil || *st.CompletionStarted {
		t.Fatalf("HydrateTarget: %+v, %v", st, err)
	}
	if _, err := g.PermitTarget("pod-a", mig); err == nil {
		t.Fatal("expected PermitTarget before claim to fail")
	}
	st, err = g.ClaimTargetCompletion("pod-a", mig)
	if err != nil || st.Phase != "completing" || st.CompletionStarted == nil || !*st.CompletionStarted {
		t.Fatalf("ClaimTargetCompletion: %+v, %v", st, err)
	}
	st, err = g.PermitTarget("pod-a", mig)
	if err != nil || GatePhase(st) != "target/permitted/starting" {
		t.Fatalf("PermitTarget: %+v, %v", st, err)
	}
	st, err = g.MarkRunning("pod-a", "mig-1")
	if err != nil || GatePhase(st) != "target/permitted/running" {
		t.Fatalf("MarkRunning: %+v, %v", st, err)
	}
	st, err = g.SettleTargetCompletion("pod-a", mig)
	if err != nil || st.Role != "normal" || st.TerminalTarget == nil || st.TerminalTarget.MigrationID != "mig-1" {
		t.Fatalf("SettleTargetCompletion: %+v, %v", st, err)
	}

	if _, err := g.Hold("pod-a", mig); err == nil || !strings.Contains(err.Error(), "already released") {
		t.Fatalf("expected Hold on terminal target rejected, got %v", err)
	}
	st, err = g.ReholdReleasedTarget("pod-a", mig)
	if err != nil || GatePhase(st) != "target/held/cancelling" {
		t.Fatalf("ReholdReleasedTarget: %+v, %v", st, err)
	}
	st, err = g.FinalizeTargetCancellation("pod-a", mig)
	if err != nil || GatePhase(st) != "normal/held/held" {
		t.Fatalf("FinalizeTargetCancellation: %+v, %v", st, err)
	}

	st, err = g.Ensure("pod-a", true)
	if err != nil || GatePhase(st) != "normal/permitted/starting" {
		t.Fatalf("Ensure released after normal/held/held: %+v, %v", st, err)
	}
}

func TestMigrationHeldGateStaysHeldWhenTheGuestRestarts(t *testing.T) {
	for _, tc := range []struct {
		role     string
		released bool
		hold     func(*Gate, MigrationRequest) (GateState, error)
	}{
		{"source", true, func(g *Gate, mig MigrationRequest) (GateState, error) {
			mig.TargetPodUID = "pod-b"
			return g.Hold("pod-a", mig)
		}},
		{"target", false, func(g *Gate, mig MigrationRequest) (GateState, error) {
			mig.TargetPodUID = "pod-a"
			return g.HydrateTarget("pod-a", mig)
		}},
	} {
		t.Run(tc.role, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := NewGate(dir, nil).Ensure("pod-a", tc.released); err != nil {
				t.Fatal(err)
			}
			held, err := tc.hold(NewGate(dir, nil), MigrationRequest{MigrationID: "mig-1", Slug: "alice"})
			if err != nil || held.Role != tc.role || held.Mode != "held" {
				t.Fatalf("hold: %+v %v", held, err)
			}
			rebooted, err := NewGate(dir, nil).Ensure("pod-a", true)
			if err != nil || GatePhase(rebooted) != tc.role+"/held/held" || rebooted.MigrationID != "mig-1" || rebooted.Slug != "alice" {
				t.Fatalf("restarted guest released its migration hold: %+v %v", rebooted, err)
			}
		})
	}
}

func TestSupervisorUnixSocketAndLifecycle(t *testing.T) {
	dir := t.TempDir()
	sock := shortTestSocket(t)
	sockSup, err := Start(Options{
		OpenClawDir:       dir,
		PodUID:            "pod-sock",
		SocketPath:        sock,
		ReadinessReleased: func(context.Context) (bool, error) { return false, nil },
		PrepareTarget:     func(context.Context) error { return nil },
		PrepareDatabases:  func(context.Context) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sock)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("socket mode = %o, err = %v", info.Mode().Perm(), err)
	}
	if err := sockSup.Stop(); err != nil {
		t.Fatalf("sockSup.Stop error: %v", err)
	}

	dir2 := t.TempDir()
	pl := newPipeListener()
	var mu sync.Mutex
	var children []*fakeOpenClawChild
	healthy := false
	enteredStart := make(chan struct{}, 1)
	releaseStart := make(chan struct{})

	sup, err := Start(Options{
		OpenClawDir:       dir2,
		PodUID:            "pod-1",
		SocketPath:        filepath.Join(dir2, "unused.sock"),
		Listen:            func(string) (net.Listener, error) { return pl, nil },
		StopGrace:         500 * time.Millisecond,
		HealthTimeout:     2 * time.Second,
		ReadinessReleased: func(context.Context) (bool, error) { return true, nil },
		PrepareTarget:     func(context.Context) error { return nil },
		PrepareDatabases:  func(context.Context) error { return nil },
		Sleep:             func(ctx context.Context, _ time.Duration) { defaultSleep(ctx, 5*time.Millisecond) },
		BootWatcher: &testBootWatcher{
			before: func(ctx context.Context) error {
				select {
				case enteredStart <- struct{}{}:
				default:
				}
				select {
				case <-releaseStart:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			},
		},
		ProbeHealthz: func(context.Context) bool {
			mu.Lock()
			defer mu.Unlock()
			return healthy
		},
		SpawnOpenClaw: func() (SpawnedOpenClaw, error) {
			c := newFakeOpenClawChild(4242)
			c.onKill = func(syscall.Signal) {
				mu.Lock()
				healthy = false
				mu.Unlock()
				c.finish(ChildExit{Code: 0})
			}
			mu.Lock()
			children = append(children, c)
			healthy = true
			mu.Unlock()
			return c, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.Stop() })

	<-enteredStart
	code, st := callSupervisorPipe(t, pl, map[string]any{"action": "status"})
	if code != 200 || st["phase"] != "starting" {
		t.Fatalf("non-blocking status during start = %d %+v", code, st)
	}

	close(releaseStart)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, st = callSupervisorPipe(t, pl, map[string]any{"action": "status"})
		if st["phase"] == "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if st["phase"] != "running" {
		t.Fatalf("expected running state, got %+v", st)
	}

	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "hold-normal"})
	if code != 200 || st["mode"] != "held" || st["phase"] != "held" {
		t.Fatalf("hold-normal = %d %+v", code, st)
	}

	migrated := false
	sup.opts.MigrateUserStores = func(_ context.Context, assertHeld func() error) error {
		if err := assertHeld(); err != nil {
			return err
		}
		migrated = true
		return nil
	}
	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "migrate-builder-stores", "expectedPodUid": "pod-1"})
	if code != 200 || !migrated || st["mode"] != "held" {
		t.Fatalf("migrate-builder-stores = %d %+v migrated=%v", code, st, migrated)
	}

	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "permit-normal", "awaitReady": true})
	if code != 200 || st["phase"] != "running" {
		t.Fatalf("permit-normal = %d %+v", code, st)
	}

	code, errBody := callSupervisorPipe(t, pl, map[string]any{"action": "bogus"})
	if code != 409 || errBody["error"] == "" {
		t.Fatalf("expected 409 on bogus action, got %d %+v", code, errBody)
	}

	if err := sup.Stop(); err != nil {
		t.Fatalf("Stop error: %v", err)
	}
}

func TestSupervisorOrphanReapPreHealthRetryAndShutdownError(t *testing.T) {
	dir := t.TempDir()
	sock := shortTestSocket(t)

	if err := os.WriteFile(filepath.Join(dir, SurgeOpenClawPIDFile), []byte("99999\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	orphanAlive := true
	orphanHealth := true
	reapedTerm := false
	spawnAttempt := 0

	sup, err := Start(Options{
		OpenClawDir:       dir,
		PodUID:            "pod-orphan",
		SocketPath:        sock,
		StopGrace:         200 * time.Millisecond,
		HealthTimeout:     2 * time.Second,
		ReadinessReleased: func(context.Context) (bool, error) { return true, nil },
		PrepareTarget:     func(context.Context) error { return nil },
		PrepareDatabases:  func(context.Context) error { return nil },
		Sleep:             func(ctx context.Context, _ time.Duration) { defaultSleep(ctx, 5*time.Millisecond) },
		ProcessAlive: func(pid int) bool {
			return pid == 99999 && orphanAlive
		},
		SignalProcessGroup: func(pid int, sig syscall.Signal) bool {
			if pid == 99999 && sig == syscall.SIGTERM {
				reapedTerm = true
				orphanAlive = false
				orphanHealth = false
			}
			return true
		},
		ProbeHealthz: func(context.Context) bool {
			if orphanHealth {
				return true
			}
			return spawnAttempt >= 2
		},
		SpawnOpenClaw: func() (SpawnedOpenClaw, error) {
			spawnAttempt++
			c := newFakeOpenClawChild(5000 + spawnAttempt)
			if spawnAttempt == 1 {
				c.finish(ChildExit{Code: 1})
			} else {
				c.onKill = func(syscall.Signal) { c.finish(ChildExit{Code: 23}) }
			}
			return c, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		st, err := sup.State()
		if err == nil && st.Phase == "running" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	st, err := sup.State()
	if err != nil || st.Phase != "running" || !reapedTerm || spawnAttempt != 2 {
		t.Fatalf("unexpected state=%+v err=%v reaped=%v attempts=%d", st, err, reapedTerm, spawnAttempt)
	}

	stopErr := sup.Stop()
	if stopErr == nil || !strings.Contains(stopErr.Error(), "23") {
		t.Fatalf("expected exit 23 shutdown error, got %v", stopErr)
	}
	if _, err := os.Stat(filepath.Join(dir, SurgeOpenClawPIDFile)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected PID file removed, got %v", err)
	}
}

type testBootWatcher struct {
	before  func(context.Context) error
	healthy func(context.Context) error
}

func (t *testBootWatcher) BeforeStart(ctx context.Context) error {
	if t.before != nil {
		return t.before(ctx)
	}
	return nil
}

func (t *testBootWatcher) Healthy(ctx context.Context) error {
	if t.healthy != nil {
		return t.healthy(ctx)
	}
	return nil
}

func TestSupervisorMigrationActionsAndPreemptedStop(t *testing.T) {
	dir := t.TempDir()
	pl := newPipeListener()
	var mu sync.Mutex
	healthy := false

	sup, err := Start(Options{
		OpenClawDir:       dir,
		PodUID:            "pod-target",
		SocketPath:        filepath.Join(dir, "unused.sock"),
		Listen:            func(string) (net.Listener, error) { return pl, nil },
		StopGrace:         200 * time.Millisecond,
		HealthTimeout:     2 * time.Second,
		ReadinessReleased: func(context.Context) (bool, error) { return false, nil },
		PrepareTarget:     func(context.Context) error { return nil },
		PrepareDatabases:  func(context.Context) error { return nil },
		Sleep:             func(ctx context.Context, _ time.Duration) { defaultSleep(ctx, 5*time.Millisecond) },
		ProbeHealthz: func(context.Context) bool {
			mu.Lock()
			defer mu.Unlock()
			return healthy
		},
		SpawnOpenClaw: func() (SpawnedOpenClaw, error) {
			c := newFakeOpenClawChild(7777)
			c.onKill = func(syscall.Signal) {
				mu.Lock()
				healthy = false
				mu.Unlock()
				c.finish(ChildExit{Code: 0})
			}
			mu.Lock()
			healthy = true
			mu.Unlock()
			return c, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.Stop() })

	mig := map[string]any{"migrationId": "mig-t1", "slug": "bob", "targetPodUid": "pod-target"}
	code, st := callSupervisorPipe(t, pl, map[string]any{"action": "hydrate", "migrationId": "mig-t1", "slug": "bob", "targetPodUid": "pod-target"})
	if code != 200 || st["role"] != "target" || st["phase"] != "held" {
		t.Fatalf("hydrate = %d %+v", code, st)
	}
	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "claim", "migrationId": "mig-t1", "slug": "bob", "targetPodUid": "pod-target"})
	if code != 200 || st["phase"] != "completing" {
		t.Fatalf("claim = %d %+v", code, st)
	}
	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "permit", "migrationId": "mig-t1", "slug": "bob", "targetPodUid": "pod-target"})
	if code != 200 || st["phase"] != "running" {
		t.Fatalf("permit = %d %+v", code, st)
	}
	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "release-target", "migrationId": "mig-t1", "slug": "bob", "targetPodUid": "pod-target"})
	if code != 200 || st["role"] != "normal" {
		t.Fatalf("release-target = %d %+v", code, st)
	}
	if ok, err := NewReadinessGate(dir, "pod-target").Released(); err != nil || !ok {
		t.Fatalf("expected readiness released, got %v %v", ok, err)
	}

	_ = mig
	srcHold := map[string]any{"action": "hold", "migrationId": "mig-s1", "slug": "bob", "targetPodUid": "pod-other"}
	code, st = callSupervisorPipe(t, pl, srcHold)
	if code != 200 || st["role"] != "source" || st["mode"] != "held" {
		t.Fatalf("source hold = %d %+v", code, st)
	}
	code, st = callSupervisorPipe(t, pl, map[string]any{"action": "resume", "migrationId": "mig-s1", "slug": "bob", "targetPodUid": "pod-other"})
	if code != 200 || st["role"] != "normal" || st["phase"] != "running" {
		t.Fatalf("resume = %d %+v", code, st)
	}

	dir2 := t.TempDir()
	pl2 := newPipeListener()
	enteredHealth := make(chan struct{}, 1)
	sup2, err := Start(Options{
		OpenClawDir:       dir2,
		PodUID:            "pod-h",
		SocketPath:        filepath.Join(dir2, "unused.sock"),
		Listen:            func(string) (net.Listener, error) { return pl2, nil },
		StopGrace:         500 * time.Millisecond,
		HealthTimeout:     5 * time.Second,
		ReadinessReleased: func(context.Context) (bool, error) { return true, nil },
		PrepareTarget:     func(context.Context) error { return nil },
		PrepareDatabases:  func(context.Context) error { return nil },
		ProbeHealthz: func(ctx context.Context) bool {
			select {
			case enteredHealth <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return false
		},
		SpawnOpenClaw: func() (SpawnedOpenClaw, error) {
			c := newFakeOpenClawChild(8888)
			c.onKill = func(syscall.Signal) { c.finish(ChildExit{Code: 0}) }
			return c, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	<-enteredHealth
	if err := sup2.Stop(); err != nil {
		t.Fatalf("preempted Stop error: %v", err)
	}
}
