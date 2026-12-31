package adminapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/loops"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/sleepdriver"
)

func sleepAdmissionFixture(t *testing.T) *gatewayReleasePort {
	t.Helper()
	p := newGatewayReleasePort(t)
	p.user("uid-sleeptest", "sleeptest", "", nil)
	p.isolated("builder-sleeptest", "uid-sleeptest", "sleeptest", nil)
	p.assignment("builder-sleeptest", "uid-sleeptest", "sleeptest", "serving", 1)
	p.mirror("uid-sleeptest", "builder-sleeptest")
	p.release("builder-sleeptest", 1, "current")
	return p
}

// Run another controller between the authorized read and the admission write.
type wakeAdmissionRace struct {
	*PlatformSleepWakeStore
	afterRead func()
}

func (r *wakeAdmissionRace) CheckWakePreconditions(ctx context.Context, id, reason string) (*WakePreconditionState, error) {
	pre, err := r.PlatformSleepWakeStore.CheckWakePreconditions(ctx, id, reason)
	if err == nil && r.afterRead != nil {
		run := r.afterRead
		r.afterRead = nil
		run()
	}
	return pre, err
}

func TestPostgresSleepAdmissionEpoch(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	sleep := p.db.SleepState
	_, err := sleep.EnsureAwake(ctx, "builder-sleeptest", platformstate.SleepDriverGKEPodSnapshot, "", 100)
	p.check(err)
	freeze := func(name string, at int64) {
		epoch, err := sleep.BeginSleepPrep(ctx, "builder-sleeptest", "peer", at, at+100)
		p.check(err)
		p.check(sleep.CommitSleeping(ctx, "builder-sleeptest", epoch, name, "hash-current", 1, nil, map[string]string{"channel": name}, at+1))
	}
	freeze("older", 200)
	store := &wakeAdmissionRace{PlatformSleepWakeStore: &PlatformSleepWakeStore{Store: p.db}, afterRead: func() {
		epoch, err := sleep.BeginWake(ctx, "builder-sleeptest", "peer", 300, 400)
		p.check(err)
		p.check(sleep.CommitAwake(ctx, "builder-sleeptest", epoch, "", 310))
		freeze("newer", 400)
	}}
	driver := &fakeSleepDriver{restoreFn: func(_ context.Context, target sleepdriver.GatewaySleepTarget, ref sleepdriver.SnapshotRef) (sleepdriver.WakeResult, error) {
		if ref.ID != "newer" || target.LastSeenPosts["channel"] != "newer" {
			t.Errorf("restored a stale sleep cycle: snapshot=%q cursors=%v", ref.ID, target.LastSeenPosts)
		}
		return sleepdriver.WakeResult{Origin: "http://builder"}, nil
	}}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: store, Driver: driver, ThrashLimit: 1})
	if _, status, err := o.Wake(ctx, "builder-sleeptest", WakeRequest{Reason: "admin"}); err != nil || status != http.StatusOK || driver.restoreCalls.Load() != 1 {
		t.Fatalf("wake status=%d restore calls=%d err=%v", status, driver.restoreCalls.Load(), err)
	}
}

func TestPostgresSleepAdmissionScheduleClock(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	now, err := p.db.SleepState.DatabaseTime(ctx)
	p.check(err)
	p.check(p.db.Access.PutScheduleTicket(ctx, platformstate.GatewayTicket{TicketID: "untimed", UID: "uid-sleeptest", GatewayID: "builder-sleeptest", ExpiresAt: now + 60_000, Grant: map[string]any{"purpose": "owner-automation-schedule"}}))
	for _, skew := range []int64{120_000, -120_000} {
		driver := &fakeSleepDriver{}
		o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: &PlatformSleepWakeStore{Store: p.db}, Driver: driver, Now: func() time.Time { return time.UnixMilli(now + skew) }})
		_, status, err := o.TriggerSleep(ctx, "builder-sleeptest", "admin", false)
		if sleepErr, ok := err.(*SleepHTTPError); !ok || sleepErr.Code != "busy" || status != http.StatusConflict || driver.freezeCalls.Load() != 0 {
			t.Fatalf("skew=%d: live untimed automation must defer sleep: status=%d freeze=%d err=%v", skew, status, driver.freezeCalls.Load(), err)
		}
	}
}

func TestPostgresWarmWakeRetryPreservesHome(t *testing.T) {
	p := sleepAdmissionFixture(t)
	const id = "builder-sleeptest"
	ctx := t.Context()
	s := p.db.SleepState
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "http://10.4.0.1:3001", 100)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "leader", 200, 300)
	p.check(err)
	ref := fmt.Sprintf("gs://test-homes/homes/%s/sleep-e%d.tar.zst", id, epoch)
	p.check(s.CommitSleeping(ctx, id, epoch, ref, "hash-current", 1, nil, map[string]string{"ch": "last"}, 210))
	driver := &stubWarmPoolDriver{restoreErr: errors.New("no matching standby")}
	wake := func() error {
		o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: &PlatformSleepWakeStore{Store: p.db}, Driver: driver})
		_, _, err := o.Wake(ctx, id, WakeRequest{Reason: "admin"})
		return err
	}
	if err := wake(); err == nil || driver.lastRef.ID != ref {
		t.Fatalf("first wake ref=%q error=%v", driver.lastRef.ID, err)
	}
	row, err := s.Get(ctx, id)
	p.check(err)
	if row.SleepState != platformstate.SleepStateSleeping || row.WakeMode != platformstate.WakeModeSnapshot || ptrStringValue(row.SnapshotRef) != ref {
		t.Fatalf("aborted wake lost home: %+v", row)
	}
	driver.restoreErr = nil
	driver.restoreResult = sleepdriver.WakeResult{Origin: "http://10.4.0.2:3001", PodName: "octogee-warm-slot2", PodUID: "uid2"}
	p.check(wake())
	row, err = s.Get(ctx, id)
	p.check(err)
	if driver.lastRef.ID != ref || driver.lastTarget.LastSeenPosts["ch"] != "last" || row.SleepState != platformstate.SleepStateAwake || ptrStringValue(row.ActiveEndpointOrigin) != driver.restoreResult.Origin || row.SnapshotRef != nil {
		t.Fatalf("retry ref=%+v state=%+v", driver.lastRef, row)
	}
}

func TestPostgresWarmReleaseChangeRetainsArchive(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	const id = "builder-sleeptest"
	s := p.db.SleepState
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "", 100)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "leader", 200, 300)
	p.check(err)
	ref := fmt.Sprintf("gs://test-homes/homes/%s/sleep-e%d.tar.zst", id, epoch)
	p.check(s.CommitSleeping(ctx, id, epoch, ref, "hash-current", 1, nil, nil, 210))
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/deploy", `{"sourceSha":"` + strings.Repeat("b", 40) + `"}`},
		{"POST", "/releases/1/rollback", "{}"},
		{"PATCH", "", `{"desiredRelease":2}`},
	} {
		if status, body := p.call(tc.method, "/gateways/"+id+tc.path, tc.body); status != 202 {
			t.Fatalf("%s %s status=%d body=%v", tc.method, tc.path, status, body)
		}
		row, err := s.Get(ctx, id)
		p.check(err)
		if row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || ptrStringValue(row.SnapshotPayloadHash) != "hash-current" || row.SnapshotRelease == nil || *row.SnapshotRelease != 1 {
			t.Fatalf("after %s %s: %+v", tc.method, tc.path, row)
		}
	}
}

type warmHomeSigner struct{}

func (warmHomeSigner) SignURL(_ context.Context, method, bucket, object string, _ time.Duration) (string, error) {
	return "https://storage.test/" + bucket + "/" + object, nil
}

func TestPostgresWarmReaperRecoversUploadedHome(t *testing.T) {
	for _, scenario := range []string{"already stopped", "stop after failed resume", "exit after failed resume", "retry live preparation"} {
		t.Run(scenario, func(t *testing.T) { testWarmPrepRecovery(t, scenario) })
	}
}

func testWarmPrepRecovery(t *testing.T, scenario string) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	const id = "builder-sleeptest"
	s := p.db.SleepState
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"ephemeralWriter": map[string]any{"podName": "octogee-warm-slot1", "podUid": "uid-1"}}, nil))
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "http://10.1.0.3:3001", 100)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "dead-leader", 200, 300)
	p.check(err)
	ref := fmt.Sprintf("gs://bucket/homes/%s/sleep-e%d.tar.zst", id, epoch)
	live := scenario != "already stopped"
	uploaded := scenario == "exit after failed resume"
	deletes := 0
	rt := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/pods"):
			if live {
				_, _ = rec.WriteString(`{"items":[{"metadata":{"name":"octogee-warm-slot1","uid":"uid-1","labels":{"app":"octogee-gateway","gateway-id":"builder-sleeptest","gateway-instance":"builder-sleeptest","octogee.ai/pool-state":"claimed","octogee.ai/warm-pool":"s","octogee.ai/warm-slot":"slot1"}},"status":{"phase":"Running","podIP":"10.1.0.3","conditions":[{"type":"Ready","status":"True"}]}}]}`)
			} else {
				_, _ = rec.WriteString(`{"items":[]}`)
			}
		case req.Method == "DELETE":
			deletes++
			rec.WriteHeader(200)
		case req.Method == "GET" && strings.Contains(req.URL.Path, "/deployments/"):
			rec.WriteHeader(404)
		case req.Method == "HEAD" && req.URL.String() == strings.Replace(ref, "gs://", "https://storage.test/", 1):
			if !uploaded {
				rec.WriteHeader(404)
			} else {
				rec.Header().Set("Content-Length", "640")
				rec.WriteHeader(200)
			}
		default:
			t.Errorf("unexpected recovery request %s %s", req.Method, req.URL)
			rec.WriteHeader(400)
		}
		return rec.Result(), nil
	})
	tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", rt, nil)
	p.check(err)
	client := kube.NewClient("test", tr)
	driver, err := sleepdriver.NewWarmPoolGCSDriver(sleepdriver.WarmPoolGCSConfig{Client: client, Bucket: "bucket", URLMinter: warmHomeSigner{}, HTTPClient: &http.Client{Transport: rt}})
	p.check(err)
	now := time.Now()
	fail := true
	sup := &fakeSupervisorClient{postWakeFn: func(_ context.Context, _ string, target sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		if fail {
			return sleepdriver.PostWakeResponse{}, errors.New("transient post-wake failure")
		}
		return sleepdriver.PostWakeResponse{Ready: true, PodUID: target.PodUID, Epoch: req.Epoch}, nil
	}}
	newReaper := func() *loops.SleepReaper {
		return loops.NewSleepReaper(loops.SleepReaperDeps{Driver: driver, Store: &loops.PlatformSleepReaperStore{Store: p.db}, KubeClient: client, Namespace: "test", Supervisor: sup, Now: func() time.Time { return now }})
	}
	_, err = newReaper().RunExpiredTransitionReaperTick(ctx)
	p.check(err)
	row, err := s.Get(ctx, id)
	p.check(err)
	if live && sup.postWakeCalls.Load() != 1 {
		t.Fatalf("expected one failed resume, row=%+v", row)
	}
	now = now.Add(2 * time.Minute)
	r := newReaper()
	switch scenario {
	case "already stopped":
		if row.SleepState != platformstate.SleepStateSleepingPrep || row.SleepEpoch != epoch {
			t.Fatalf("missing archive must preserve recovery epoch: %+v", row)
		}
		uploaded = true
	case "stop after failed resume":
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
		_, err = r.RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		row, err = s.Get(ctx, id)
		p.check(err)
		if deletes != 0 || row.SleepState == platformstate.SleepStateSleeping || sup.postWakeCalls.Load() != 1 {
			t.Fatalf("stopped recovery lost live home: deletes=%d row=%+v", deletes, row)
		}
		return
	case "exit after failed resume":
		live = false
	case "retry live preparation":
		fail = false
		_, err = r.RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		row, err = s.Get(ctx, id)
		p.check(err)
		if row.SleepState != platformstate.SleepStateAwake || sup.postWakeCalls.Load() != 2 || deletes != 0 {
			t.Fatalf("resume retry failed: %+v", row)
		}
		return
	}
	res, err := r.RunExpiredTransitionReaperTick(ctx)
	p.check(err)
	row, err = s.Get(ctx, id)
	p.check(err)
	if res.ReapedPrep != 1 || row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || row.WakeMode != platformstate.WakeModeSnapshot || row.NextScheduledWakeAt == nil || *row.NextScheduledWakeAt > time.Now().UnixMilli() {
		t.Fatalf("lost recovered archive or scheduled retry: %+v", row)
	}
}
