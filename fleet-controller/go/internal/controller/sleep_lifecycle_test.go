package controller

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

type spySleepDriver struct {
	name           string
	deletedRefs    []sleepdriver.SnapshotRef
	deletedTargets []sleepdriver.GatewaySleepTarget
	deleteErr      error
}

func (d *spySleepDriver) Name() string { return d.name }
func (d *spySleepDriver) Freeze(context.Context, sleepdriver.GatewaySleepTarget) (sleepdriver.SnapshotRef, error) {
	return sleepdriver.SnapshotRef{}, nil
}
func (d *spySleepDriver) Restore(context.Context, sleepdriver.GatewaySleepTarget, sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
	return sleepdriver.WakeResult{}, nil
}
func (d *spySleepDriver) DeleteSnapshot(_ context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) error {
	d.deletedTargets = append(d.deletedTargets, target)
	d.deletedRefs = append(d.deletedRefs, ref)
	return d.deleteErr
}

func TestFilterHeartbeatGatewayIDsExcludesSleepingAndPrep(t *testing.T) {
	roots := []platformstate.GatewayRoot{
		{GatewayID: "gw-awake", GatewayClass: "isolated", DesiredStatus: "running"},
		{GatewayID: "gw-sleeping", GatewayClass: "isolated", DesiredStatus: "running"},
		{GatewayID: "gw-prep", GatewayClass: "isolated", DesiredStatus: "running"},
		{GatewayID: "gw-waking", GatewayClass: "isolated", DesiredStatus: "running"},
		{GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running"},
	}
	runtimes := []platformstate.FleetRegistryRecord{
		{GatewayID: "gw-awake", Lifecycle: "serving"},
		{GatewayID: "gw-sleeping", Lifecycle: "serving"},
		{GatewayID: "gw-prep", Lifecycle: "serving"},
		{GatewayID: "gw-waking", Lifecycle: "serving"},
		{GatewayID: "shared-a", Lifecycle: "serving"},
	}
	sleepStates := []platformstate.GatewaySleepState{
		{GatewayID: "gw-awake", SleepState: platformstate.SleepStateAwake},
		{GatewayID: "gw-sleeping", SleepState: platformstate.SleepStateSleeping},
		{GatewayID: "gw-prep", SleepState: platformstate.SleepStateSleepingPrep},
		{GatewayID: "gw-waking", SleepState: platformstate.SleepStateWaking},
	}

	ids, _, isolated := filterHeartbeatGatewayIDs(roots, runtimes, sleepStates)
	want := []string{"gw-awake", "gw-waking", "shared-a"}
	if !slices.Equal(ids, want) {
		t.Fatalf("filtered heartbeat IDs = %v, want %v", ids, want)
	}
	if isolated["gw-sleeping"] || isolated["gw-prep"] || !isolated["gw-awake"] || isolated["shared-a"] {
		t.Fatalf("unexpected isolated map: %v", isolated)
	}
}

func TestMoveAutoWakesSleepingSourceBuilder(t *testing.T) {
	var wokeID, wokeReason string
	var wakeCalls int

	d := &deploymentReconciler{
		getSleepState: func(_ context.Context, id string) (*platformstate.GatewaySleepState, error) {
			return &platformstate.GatewaySleepState{
				GatewayID:  id,
				SleepState: platformstate.SleepStateSleeping,
			}, nil
		},
		wakeGateway: func(_ context.Context, id, reason string) error {
			wakeCalls++
			wokeID, wokeReason = id, reason
			return nil
		},
	}

	src := platformstate.GatewayRoot{GatewayID: "gw-src-1", GatewayClass: "isolated", DesiredStatus: "running"}
	if err := d.ensureSourceAwakeForMigration(context.Background(), src); err != nil {
		t.Fatalf("ensureSourceAwakeForMigration err = %v", err)
	}
	if wakeCalls != 1 || wokeID != "gw-src-1" || wokeReason != "migration" {
		t.Fatalf("wake = (%d, %q, %q), want (1, gw-src-1, migration)", wakeCalls, wokeID, wokeReason)
	}

	// SleepingPrep must defer with retryable error (not call wakeGateway).
	d.getSleepState = func(_ context.Context, id string) (*platformstate.GatewaySleepState, error) {
		return &platformstate.GatewaySleepState{
			GatewayID:  id,
			SleepState: platformstate.SleepStateSleepingPrep,
		}, nil
	}
	if err := d.ensureSourceAwakeForMigration(context.Background(), src); err == nil {
		t.Fatal("expected retryable error when source is sleeping_prep")
	}
	if wakeCalls != 1 {
		t.Fatalf("wakeCalls = %d, want still 1", wakeCalls)
	}

	// Shared gateway never triggers sleep wake.
	shared := platformstate.GatewayRoot{GatewayID: "shared-a", GatewayClass: "shared", DesiredStatus: "running"}
	if err := d.ensureSourceAwakeForMigration(context.Background(), shared); err != nil {
		t.Fatalf("shared source err = %v", err)
	}
}

func TestUnmountSkipsLiveCallWhenSleepingAndCleanupDeletesSnapshot(t *testing.T) {
	snapRef := "podsnapshot-gw-1"
	snapRel := int64(7)
	drv := &spySleepDriver{name: "gke-pod-snapshot"}

	d := &deploymentReconciler{
		namespace:   "default",
		sleepDriver: drv,
		// d.surge intentionally nil: if unmountUser tried a live RPC, it would error.
		getSleepState: func(_ context.Context, id string) (*platformstate.GatewaySleepState, error) {
			return &platformstate.GatewaySleepState{
				GatewayID:       id,
				SleepState:      platformstate.SleepStateSleeping,
				SleepDriver:     "gke-pod-snapshot",
				SleepEpoch:      5,
				SnapshotRef:     &snapRef,
				SnapshotRelease: &snapRel,
				WakeMode:        platformstate.WakeModeSnapshot,
			}, nil
		},
	}

	// 1. unmountUser skips live unmount cleanly while sleeping.
	if err := d.unmountUser(context.Background(), "gw-1", "op-1", "alice"); err != nil {
		t.Fatalf("unmountUser on sleeping gateway returned error: %v", err)
	}

	// 2. cleanupSleepSnapshot invokes driver.DeleteSnapshot with exact ref.
	if err := d.cleanupSleepSnapshot(context.Background(), "gw-1"); err != nil {
		t.Fatalf("cleanupSleepSnapshot err = %v", err)
	}
	if len(drv.deletedRefs) != 1 || drv.deletedRefs[0].ID != snapRef || drv.deletedRefs[0].Release != snapRel {
		t.Fatalf("deletedRefs = %+v, want [ID=%s Release=%d]", drv.deletedRefs, snapRef, snapRel)
	}

	// 3. DeleteSnapshot failure fails closed so ClearSnapshotRef / DeleteRow / DeleteRoot cannot proceed.
	drv.deleteErr = errors.New("gcs delete failed")
	if err := d.cleanupSleepSnapshot(context.Background(), "gw-1"); err == nil {
		t.Fatal("expected cleanupSleepSnapshot to fail closed when driver.DeleteSnapshot fails")
	}

	// 4. Missing driver for a non-noop snapshot also fails closed.
	d.sleepDriver = nil
	if err := d.cleanupSleepSnapshot(context.Background(), "gw-1"); err == nil {
		t.Fatal("expected cleanupSleepSnapshot to fail closed when driver is unavailable")
	}
}

func TestReconcilePodSkipsUpsertWhenSleepingOrWaking(t *testing.T) {
	d := &deploymentReconciler{}
	root := platformstate.GatewayRoot{
		GatewayID:      "gw-sleep-1",
		GatewayClass:   "isolated",
		DesiredStatus:  "running",
		DesiredRelease: 1,
	}
	// Passing nil rel/runner proves reconcilePod returns early before touching Helm.
	for _, state := range []string{platformstate.SleepStateSleeping, platformstate.SleepStateWaking} {
		if err := d.reconcilePod(context.Background(), root, nil, nil, nil, false, state); err != nil {
			t.Fatalf("reconcilePod(%s) returned error: %v", state, err)
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func testFleetPrivateKeyPEM(t *testing.T) string {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

func TestSupervisorSleepClientPrepareBusyAndPostWake(t *testing.T) {
	privPEM := testFleetPrivateKeyPEM(t)
	var seenPaths []string
	client := &SupervisorSleepClient{
		PrivateKey: privPEM,
		Port:       "3003",
		Namespace:  "default",
		Now:        func() time.Time { return time.UnixMilli(1798216900000) },
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			seenPaths = append(seenPaths, r.URL.Path)
			if r.Header.Get(heartbeat.SignatureHeader) == "" {
				t.Fatal("missing signed fleet HTTP header")
			}
			switch r.URL.Path {
			case prepareSleepPath:
				return &http.Response{
					StatusCode: http.StatusConflict,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"ready":false,"reason":"busy","active":["terminal_pty"],"detail":"1 active pty"}`)),
				}, nil
			case postWakePath:
				return &http.Response{
					StatusCode: http.StatusOK,
					Header:     http.Header{"Content-Type": []string{"application/json"}},
					Body:       io.NopCloser(bytes.NewBufferString(`{"ready":true,"epoch":43,"podUid":"pod-uid-43","tokensRefreshed":true}`)),
				}, nil
			default:
				return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(bytes.NewBufferString("{}"))}, nil
			}
		}),
	}

	target := sleepdriver.GatewaySleepTarget{GatewayID: "gw-1", PreviousOrigin: "http://10.4.2.19:3001"}
	_, err := client.PrepareSleep(context.Background(), target, sleepdriver.PrepareSleepRequest{
		Epoch: 42, GatewayID: "gw-1", IdleSinceMs: 1798215900000,
	})
	var busyErr *sleepdriver.PrepareSleepBusyError
	if !errors.As(err, &busyErr) || busyErr.Reason != "busy" || !slices.Equal(busyErr.Active, []string{"terminal_pty"}) {
		t.Fatalf("PrepareSleep 409 err = %v, want PrepareSleepBusyError", err)
	}

	resp, err := client.PostWake(context.Background(), "http://10.4.2.19:3001", target, sleepdriver.PostWakeRequest{
		Epoch: 43, GatewayID: "gw-1", WakeMode: "snapshot",
	})
	if err != nil || !resp.Ready || resp.PodUID != "pod-uid-43" {
		t.Fatalf("PostWake = (%+v, %v), want ready pod-uid-43", resp, err)
	}
	if !slices.Equal(seenPaths, []string{prepareSleepPath, postWakePath}) {
		t.Fatalf("seenPaths = %v", seenPaths)
	}
}

func TestCleanupSleepSnapshotUsesGatewayNamespace(t *testing.T) {
	drv := &spySleepDriver{name: "gke-pod-snapshot"}
	snapRef := "ps-iso-1-9"
	d := &deploymentReconciler{
		namespace:        "octogee",
		gatewayNamespace: "octogee-gateways",
		sleepDriver:      drv,
		getSleepState: func(_ context.Context, id string) (*platformstate.GatewaySleepState, error) {
			return &platformstate.GatewaySleepState{
				GatewayID:   id,
				SleepState:  platformstate.SleepStateSleeping,
				SleepDriver: "gke-pod-snapshot",
				SleepEpoch:  9,
				SnapshotRef: &snapRef,
			}, nil
		},
	}

	if err := d.cleanupSleepSnapshot(context.Background(), "gw-iso-1"); err != nil {
		t.Fatalf("cleanupSleepSnapshot err = %v", err)
	}
	if len(drv.deletedTargets) != 1 || drv.deletedTargets[0].Namespace != "octogee-gateways" {
		t.Fatalf("deletedTargets = %+v, want namespace octogee-gateways", drv.deletedTargets)
	}
}

type idleVMHook struct {
	onPrepare, onReplay         func()
	unsupported, unavailable    bool
	unrecordedPreparation       bool
	recoveryFloor               int64
	t                           *testing.T
	id                          string
	vm                          *warmVM
	busy, fail                  bool
	prepared, wokeAt, wakeEpoch int64
	sleptAt                     int64
	cursors                     map[string]string
	replays, suspensions        int
}

func (h *idleVMHook) SupportsIdleSleep(context.Context, string, string) bool { return !h.unsupported }
func (h *idleVMHook) PrepareSleep(_ context.Context, t sleepdriver.GatewaySleepTarget, r sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
	if r.Force || h.vm.state.Status != "RUNNING" || t.GatewayID != h.id || r.GatewayID != h.id || t.PreviousOrigin != "http://"+h.vm.state.InternalIP {
		h.t.Fatal("prepare misdirected", t, r)
	}
	if h.onPrepare != nil {
		h.onPrepare()
	}
	if h.unavailable {
		return sleepdriver.PrepareSleepResponse{}, errors.New("prepare unavailable")
	}
	if h.busy {
		return sleepdriver.PrepareSleepResponse{}, &sleepdriver.PrepareSleepBusyError{Reason: "busy"}
	}
	h.prepared, h.sleptAt, h.wokeAt, h.wakeEpoch = r.Epoch, 0, 0, 0
	return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: r.Epoch, MattermostSuspended: true, DatabaseSuspended: true, LastSeenPostByChannel: map[string]string{"coach": "seen"}}, nil
}
func (h *idleVMHook) PostWake(_ context.Context, origin string, t sleepdriver.GatewaySleepTarget, r sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
	h.replays++
	if h.onReplay != nil {
		h.onReplay()
	}
	if h.vm.state.Status != "RUNNING" || t.GatewayID != h.id || r.GatewayID != h.id || origin != "http://"+h.vm.state.InternalIP || r.Epoch <= 0 || r.Epoch < h.prepared || r.Epoch != t.SleepEpoch || r.SleptAtMs <= 0 || r.WokeAtMs != 0 && r.SleptAtMs > r.WokeAtMs {
		h.t.Fatal("bad replay destination or window", origin, t, r)
	}
	suspensions := 0
	for _, event := range h.vm.events {
		if event == "suspend" {
			suspensions++
		}
	}
	if h.wakeEpoch != 0 && suspensions == h.suspensions && (h.wakeEpoch != r.Epoch || h.wokeAt != r.WokeAtMs || h.sleptAt != r.SleptAtMs || !maps.Equal(h.cursors, r.LastSeenPostByChannel)) {
		h.t.Fatal("retry changed replay epoch or window")
	}
	h.cursors = maps.Clone(r.LastSeenPostByChannel)
	h.sleptAt, h.wokeAt, h.wakeEpoch, h.suspensions = r.SleptAtMs, r.WokeAtMs, r.Epoch, suspensions
	if h.recoveryFloor > 0 {
		if r.SleptAtMs < h.recoveryFloor || r.Epoch <= h.prepared || len(r.LastSeenPostByChannel) != 0 {
			h.t.Fatal("previous owner replay leaked into replacement")
		}
	} else if h.unrecordedPreparation {
		if len(r.LastSeenPostByChannel) != 0 {
			h.t.Fatal("uncommitted cursors leaked into wake")
		}
	} else if h.prepared != 0 && r.LastSeenPostByChannel["coach"] != "seen" {
		h.t.Fatal("lost replay cursor")
	}
	if h.unavailable {
		return sleepdriver.PostWakeResponse{}, errors.New("wake unavailable")
	}
	if h.fail {
		return sleepdriver.PostWakeResponse{}, errors.New("lost replay response")
	}
	return sleepdriver.PostWakeResponse{Ready: true, Epoch: r.Epoch, DatabaseResumed: true, MattermostResumed: true, CronReconciled: true}, nil
}
