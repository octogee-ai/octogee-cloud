package adminapi

import (
	"context"
	"encoding/json"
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
	return sleepAdmissionWithRoot(t, nil)
}

func sleepAdmissionWithRoot(t *testing.T, overrides placementRow) *gatewayReleasePort {
	t.Helper()
	p := newGatewayReleasePort(t)
	p.user("uid-sleeptest", "sleeptest", "", nil)
	p.isolated("builder-sleeptest", "uid-sleeptest", "sleeptest", overrides)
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
	t.Run("same release", func(t *testing.T) { testWarmWakeRetry(t, false) })
	t.Run("rollback", func(t *testing.T) { testWarmWakeRetry(t, true) })
}

func testWarmWakeRetry(t *testing.T, upgrade bool) {
	p := sleepAdmissionWithRoot(t, placementRow{"latestRelease": 2})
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
	want := platformstate.WakeModeSnapshot
	if upgrade {
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 2}, nil))
		p.release(id, 2, "next")
		want = platformstate.WakeModeColdUpgrade
	}
	if err := wake(); err == nil || driver.lastRef.ID != ref || driver.lastTarget.WakeMode != want {
		t.Fatalf("first wake ref=%q error=%v", driver.lastRef.ID, err)
	}
	row, err := s.Get(ctx, id)
	p.check(err)
	if row.SleepState != platformstate.SleepStateSleeping || row.WakeMode != want || ptrStringValue(row.SnapshotRef) != ref {
		t.Fatalf("aborted wake lost home: %+v", row)
	}
	if upgrade {
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 1}, nil))
	}
	driver.restoreErr = nil
	driver.restoreResult = sleepdriver.WakeResult{Origin: "http://10.4.0.2:3001", PodName: "octogee-warm-slot2", PodUID: "uid2"}
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"ephemeralWriter": map[string]any{"podName": driver.restoreResult.PodName, "podUid": driver.restoreResult.PodUID}}, nil))
	p.check(wake())
	row, err = s.Get(ctx, id)
	p.check(err)
	if driver.lastTarget.WakeMode != platformstate.WakeModeSnapshot {
		t.Fatalf("retry kept obsolete wake mode %q", driver.lastTarget.WakeMode)
	}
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

type restartOnWarmRead struct {
	loops.SleepReaperStore
	db *platformstate.Store
}

func (s *restartOnWarmRead) GetGatewayRoot(ctx context.Context, id string) (*platformstate.GatewayRoot, error) {
	root, err := s.SleepReaperStore.GetGatewayRoot(ctx, id)
	if err != nil || root == nil || root.DesiredStatus != "paused" {
		return root, err
	}
	return root, s.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil)
}

func TestPostgresWarmReaperRecoversUploadedHome(t *testing.T) {
	for _, scenario := range []string{"late ordinary freeze", "already stopped", "release during verification", "replacement pod", "replacement unrelated", "replacement credentials", "restart during verification", "pause promoted", "restart promoted", "resume confirmation lost", "restart before lease", "missing archive", "restart during prepare", "restart during upload", "stop after failed resume", "exit after failed resume", "retry live preparation"} {
		t.Run(scenario, func(t *testing.T) { testWarmPrepRecovery(t, scenario) })
	}
}

func testWarmPrepRecovery(t *testing.T, scenario string) {
	p := sleepAdmissionWithRoot(t, placementRow{"latestRelease": 2, "liveRelease": nil})
	ctx := t.Context()
	const id = "builder-sleeptest"
	s := p.db.SleepState
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"ephemeralWriter": map[string]any{"podName": "octogee-warm-slot1", "podUid": "uid-1", "warmServiceAccountUid": "slot-credential", "warmTurnSecretUid": "slot-credential"}}, nil))
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "http://10.1.0.3:3001", 100)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "dead-leader", 200, 300)
	p.check(err)
	ref := fmt.Sprintf("gs://bucket/homes/%s/sleep-e%d.tar.zst", id, epoch)
	promoted := scenario == "pause promoted" || scenario == "restart promoted"
	oldRef := ref
	if promoted {
		p.check(s.CommitSleeping(ctx, id, epoch, ref, "", 1, nil, nil, 210))
		wake, err := s.BeginWake(ctx, id, "peer", 400, 500)
		p.check(err)
		epoch = wake + 1
		ref = fmt.Sprintf("gs://bucket/homes/%s/sleep-e%d.tar.zst", id, epoch)
	}
	if promoted || scenario == "restart during verification" || scenario == "restart before lease" {
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	}
	stopped := scenario == "restart during verification" || scenario == "release during verification" || strings.HasPrefix(scenario, "replacement")
	live := scenario != "already stopped" && scenario != "missing archive" && !stopped
	uploaded := scenario == "exit after failed resume" || stopped
	failConfirm := false
	replays := map[int64]int{}
	deletes := 0
	archives := 0
	unbound, removedSA, removedKey := false, false, false
	var firstPUT string
	rt := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		switch {
		case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/pods"):
			if failConfirm {
				failConfirm = false
				rec.WriteHeader(503)
				break
			}
			if live {
				_, _ = rec.WriteString(`{"items":[{"metadata":{"name":"octogee-warm-slot1","uid":"uid-1","labels":{"app":"octogee-gateway","gateway-id":"builder-sleeptest","gateway-instance":"builder-sleeptest","octogee.ai/pool-state":"claimed","octogee.ai/warm-pool":"s","octogee.ai/warm-slot":"slot1"}},"status":{"phase":"Running","podIP":"10.1.0.3","conditions":[{"type":"Ready","status":"True"}]}}]}`)
			} else {
				_, _ = rec.WriteString(`{"items":[]}`)
			}
		case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/pods/octogee-warm-slot1"):
			if scenario == "replacement unrelated" {
				_, _ = rec.WriteString(`{"metadata":{"name":"octogee-warm-slot1","uid":"replacement","labels":{"app":"octogee-gateway","gateway-id":"other","gateway-instance":"other","octogee.ai/pool-state":"claimed","octogee.ai/warm-pool":"s","octogee.ai/warm-slot":"slot1"}}}`)
				break
			}
			if scenario == "replacement pod" {
				_, _ = rec.WriteString(`{"metadata":{"name":"octogee-warm-slot1","uid":"replacement"}}`)
				break
			}
			if !live {
				rec.WriteHeader(404)
				break
			}
			_, _ = rec.WriteString(`{"metadata":{"name":"octogee-warm-slot1","uid":"uid-1","labels":{"octogee.ai/warm-slot":"slot1"}}}`)
		case req.Method == "POST" && req.URL.Path == "/internal/lifecycle/archive-home":
			archives++
			if scenario == "restart during upload" || scenario == "restart promoted" {
				p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
			}
			var body struct {
				PutURL string
				Epoch  int64
			}
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Fatal(err)
			}
			if scenario == "late ordinary freeze" {
				p.check(p.db.ResumePreparation(ctx, id, epoch, "resumed after expiry", func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error { return nil }))
				uploaded = true
				_, _ = rec.WriteString(`{"ok":true,"sizeBytes":640}`)
				break
			}
			if !promoted {
				if firstPUT != "" && firstPUT == body.PutURL {
					t.Fatal("late first PUT can overwrite the retried archive")
				}
				firstPUT = body.PutURL
				if body.Epoch != epoch+int64(archives) {
					t.Fatalf("upload epoch=%d, want fresh attempt", body.Epoch)
				}
				ref = fmt.Sprintf("gs://bucket/homes/%s/sleep-e%d.tar.zst", id, body.Epoch)
			}
			if (promoted && body.Epoch != epoch) || body.PutURL != strings.Replace(ref, "gs://", "https://storage.test/", 1) {
				t.Fatalf("wrong archive target: %+v err=%v", body, err)
			}
			if archives == 1 && scenario != "restart during upload" && !promoted {
				rec.WriteHeader(503)
				break
			}
			uploaded = true
			_, _ = rec.WriteString(`{"ok":true,"sizeBytes":640}`)
		case req.Method == "DELETE" && strings.HasSuffix(req.URL.Path, "/pods/octogee-warm-slot1"):
			if !uploaded {
				t.Error("deleted before archive")
			}
			live = false
			deletes++
			rec.WriteHeader(200)
		case strings.Contains(req.URL.Path, "/serviceaccounts/") || strings.Contains(req.URL.Path, "/secrets/"):
			if scenario == "replacement credentials" {
				if req.Method == "GET" {
					_, _ = rec.WriteString(`{"metadata":{"uid":"new-owner"}}`)
					break
				}
				var opts struct{ Preconditions map[string]string }
				if json.NewDecoder(req.Body).Decode(&opts) != nil || opts.Preconditions["uid"] != "slot-credential" {
					t.Errorf("would remove replacement: %v", opts)
				} else {
					rec.WriteHeader(409)
				}
				break
			}
			if scenario != "exit after failed resume" && !strings.HasPrefix(scenario, "restart") {
				rec.WriteHeader(404)
				break
			}
			if req.Method == "GET" {
				_, _ = rec.WriteString(`{"metadata":{"uid":"slot-credential"}}`)
				break
			}
			var opts struct{ Preconditions map[string]string }
			if req.Method != "DELETE" || !strings.HasSuffix(req.URL.Path, "slot1") || json.NewDecoder(req.Body).Decode(&opts) != nil || opts.Preconditions["uid"] != "slot-credential" {
				t.Fatalf("unfenced cleanup %s", req.URL.Path)
			}
			if strings.Contains(req.URL.Path, "/serviceaccounts/") {
				removedSA = true
			} else {
				removedKey = true
			}
			rec.WriteHeader(200)
		case req.Method == "GET" && strings.Contains(req.URL.Path, "/deployments/"):
			rec.WriteHeader(404)
		case promoted && req.Method == "HEAD" && req.URL.String() == strings.Replace(oldRef, "gs://", "https://storage.test/", 1):
			rec.Header().Set("Content-Length", "500")
		case req.Method == "HEAD" && req.URL.String() == strings.Replace(ref, "gs://", "https://storage.test/", 1):
			if scenario == "release during verification" {
				p.release(id, 2, "next")
				p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 2}, nil))
			}
			if scenario == "restart during verification" {
				p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
			}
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
	priv, _ := generateTestOperatorKeys(t)
	driver, err := sleepdriver.NewWarmPoolGCSDriver(sleepdriver.WarmPoolGCSConfig{FleetControllerPrivateKey: priv, Client: client, Bucket: "bucket", PostFreezeHook: func(_ context.Context, gatewayID, slotID, podUID string) error {
		if gatewayID != id || slotID != "slot1" || podUID != "uid-1" {
			t.Fatalf("unexpected binding %s/%s", gatewayID, slotID)
		}
		unbound = true
		return nil
	}, URLMinter: warmHomeSigner{}, HTTPClient: &http.Client{Transport: rt}})
	p.check(err)
	if scenario == "late ordinary freeze" {
		target := sleepdriver.GatewaySleepTarget{GatewayID: id, Namespace: "test", SleepEpoch: epoch, PodName: "octogee-warm-slot1", PodUID: "uid-1"}
		_, err := sleepdriver.FreezePrepared(ctx, driver, p.db, target)
		row, readErr := s.Get(ctx, id)
		p.check(readErr)
		if err == nil || !uploaded || !live || deletes != 0 || unbound || removedSA || removedKey || row.SleepState != platformstate.SleepStateAwake {
			t.Fatalf("delayed freeze after resume: err=%v state=%+v deletes=%d", err, row, deletes)
		}
		return
	}
	now := time.Now()
	if scenario == "already stopped" {
		now = time.UnixMilli(301)
	}
	fail := true
	sup := &fakeSupervisorClient{postWakeFn: func(_ context.Context, _ string, target sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		if scenario == "resume confirmation lost" {
			if replays[req.Epoch] == 0 {
				replays[req.Epoch]++
				failConfirm = true
			}
			return sleepdriver.PostWakeResponse{Ready: true, PodUID: target.PodUID, Epoch: req.Epoch}, nil
		}
		if fail {
			return sleepdriver.PostWakeResponse{}, errors.New("transient post-wake failure")
		}
		return sleepdriver.PostWakeResponse{Ready: true, PodUID: target.PodUID, Epoch: req.Epoch}, nil
	}}
	sup.prepareSleepFn = func(_ context.Context, target sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
		if ((!promoted && req.Epoch <= epoch) || (promoted && req.Epoch != epoch)) || target.SleepEpoch != req.Epoch || target.PreviousOrigin != "http://10.1.0.3:3001" || target.PodUID != "uid-1" {
			t.Fatalf("invalid preparation retry: %+v", target)
		}
		if scenario == "restart during prepare" {
			p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "running"}, nil))
		}
		return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: req.Epoch}, nil
	}
	newReaper := func() *loops.SleepReaper {
		var store loops.SleepReaperStore = &loops.PlatformSleepReaperStore{Store: p.db}
		if scenario == "restart before lease" {
			store = &restartOnWarmRead{SleepReaperStore: store, db: p.db}
		}
		return loops.NewSleepReaper(loops.SleepReaperDeps{Driver: driver, Store: store, KubeClient: client, Namespace: "test", Supervisor: sup, Now: func() time.Time { return now }})
	}
	_, err = newReaper().RunExpiredTransitionReaperTick(ctx)
	p.check(err)
	row, err := s.Get(ctx, id)
	p.check(err)
	switch scenario {
	case "release during verification":
		if row.SleepState != platformstate.SleepStateSleeping || row.SnapshotRelease == nil || *row.SnapshotRelease != 1 {
			t.Fatalf("lost producing release after update: %v", row.SnapshotRelease)
		}
		return
	case "replacement pod":
		if row.SleepState != platformstate.SleepStateSleepingPrep || unbound || removedSA || removedKey {
			t.Fatalf("recreated pod must block unbind and sleep commit: %+v", row)
		}
		return
	case "replacement credentials", "replacement unrelated":
		if !unbound || row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || removedSA || removedKey {
			t.Fatalf("replacement blocked original sleep or lost its credentials: %+v", row)
		}
		return
	case "restart before lease":
		if row.SleepEpoch != epoch || row.TransitionDeadlineAt == nil || *row.TransitionDeadlineAt != 300 || sup.prepareSleepCalls.Load() != 0 {
			t.Fatalf("extended lease after restart: %+v", row)
		}
		return
	case "restart during verification":
		if row.SleepState != platformstate.SleepStateSleeping || row.NextScheduledWakeAt == nil || *row.NextScheduledWakeAt > now.UnixMilli() {
			t.Fatalf("missed restart during verification: %+v", row)
		}
		return
	case "restart promoted":
		if deletes != 0 || !live || archives != 1 || unbound || removedSA || removedKey {
			t.Fatalf("promoted restart: deletes=%d archives=%d", deletes, archives)
		}
		// Expire the lease against the database clock too.
		_, err = p.db.Pool().Exec(ctx, platformstate.Qualify("UPDATE $schema.gateway_sleep_state SET transition_deadline_at=transition_started_at WHERE gateway_id=$1", p.db.Schema()), id)
		p.check(err)
		now = now.Add(2 * time.Minute)
		fail = false
		_, err = newReaper().RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		row, err = s.Get(ctx, id)
		p.check(err)
		root, err := p.db.Gateways.GetRoot(ctx, id)
		p.check(err)
		if row.SleepState != platformstate.SleepStateAwake || ptrStringValue(row.ActiveEndpointOrigin) != "http://10.1.0.3:3001" || root.EphemeralWriter["podUid"] != "uid-1" || deletes != 0 || unbound || removedSA || removedKey || sup.postWakeCalls.Load() != 1 {
			t.Fatalf("promoted restart did not republish the live writer: %+v", row)
		}
		return
	case "pause promoted":
		if deletes != 1 || archives != 1 || live {
			t.Fatalf("promoted home lost: deletes=%d archives=%d", deletes, archives)
		}
		now = now.Add(2 * time.Minute)
		_, err = newReaper().RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		row, err = s.Get(ctx, id)
		p.check(err)
		if row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || row.NextScheduledWakeAt != nil {
			t.Fatalf("did not persist fresh promoted home: %+v", row)
		}
		return
	case "resume confirmation lost":
		if row.SleepState != platformstate.SleepStateSleepingPrep || row.SleepEpoch != epoch || sup.postWakeCalls.Load() != 1 {
			t.Fatalf("unexpected first resume: %+v", row)
		}
		now = now.Add(2 * time.Minute)
		_, err = newReaper().RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		row, err = s.Get(ctx, id)
		p.check(err)
		if row.SleepState != platformstate.SleepStateAwake || sup.postWakeCalls.Load() != 2 || replays[epoch] != 1 || len(replays) != 1 {
			t.Fatalf("resume replay: %v row=%+v", replays, row)
		}
		return
	}
	if live && sup.postWakeCalls.Load() != 1 {
		t.Fatalf("expected one failed resume, row=%+v", row)
	}
	now = now.Add(2 * time.Minute)
	r := newReaper()
	switch scenario {
	case "missing archive":
		if row.SleepState != platformstate.SleepStateSleepingPrep || row.LastSleepError == nil || !strings.Contains(*row.LastSleepError, "missing") || row.TransitionDeadlineAt == nil || *row.TransitionDeadlineAt <= now.Add(-2*time.Minute).UnixMilli() || row.SnapshotRef != nil || row.SleepEpoch != epoch {
			t.Fatalf("missing archive not flagged for recovery: %+v", row)
		}
		return
	case "already stopped":
		if row.SleepState != platformstate.SleepStateSleepingPrep || row.SleepEpoch != epoch || row.LastSleepError != nil {
			t.Fatalf("missing archive must preserve recovery epoch: %+v", row)
		}
		uploaded = true
	case "restart during prepare", "restart during upload":
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
		_, err = r.RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		want := 0
		if scenario == "restart during upload" {
			want = 1
		}
		if sup.prepareSleepCalls.Load() != 1 || archives != want || deletes != 0 || !live || unbound || removedSA || removedKey {
			t.Fatalf("ignored restart: archives=%d deletes=%d", archives, deletes)
		}
		return
	case "stop after failed resume":
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
		_, err = r.RunExpiredTransitionReaperTick(ctx)
		p.check(err)
		row, err = s.Get(ctx, id)
		p.check(err)
		if deletes != 0 || row.SleepState == platformstate.SleepStateSleeping || sup.postWakeCalls.Load() != 1 || archives != 1 || row.SleepEpoch <= epoch || sup.prepareSleepCalls.Load() != 1 {
			t.Fatalf("stopped recovery lost live home: deletes=%d row=%+v", deletes, row)
		}
		for range 2 {
			now = now.Add(2 * time.Minute)
			_, err = newReaper().RunExpiredTransitionReaperTick(ctx)
			p.check(err)
		}
		row, err = s.Get(ctx, id)
		p.check(err)
		if deletes != 1 || archives != 2 || row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || row.NextScheduledWakeAt != nil || row.LastSleepError != nil {
			t.Fatalf("paused retry: deletes=%d archives=%d row=%+v", deletes, archives, row)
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
	if scenario == "exit after failed resume" && (!unbound || !removedSA || !removedKey) {
		t.Fatalf("recovered sleep without slot cleanup: unbound=%t account=%t key=%t", unbound, removedSA, removedKey)
	}
	if res.ReapedPrep != 1 || row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || row.WakeMode != platformstate.WakeModeSnapshot || row.NextScheduledWakeAt == nil || *row.NextScheduledWakeAt > time.Now().UnixMilli() {
		t.Fatalf("lost recovered archive or scheduled retry: %+v", row)
	}
}

func TestPostgresWarmPreparationProducerAndDelayedFreeze(t *testing.T) {
	p := sleepAdmissionWithRoot(t, placementRow{"latestRelease": 2, "liveRelease": nil})
	ctx := t.Context()
	const id = "builder-sleeptest"
	s := p.db.SleepState
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 2, "ephemeralWriter": map[string]any{"podName": "pod", "podUid": "uid", "warmRelease": 1}}, nil))
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "http://live", 100)
	p.check(err)
	now, err := s.DatabaseTime(ctx)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "leader", now, now+60000)
	p.check(err)
	row, err := s.Get(ctx, id)
	p.check(err)
	if row.SnapshotRelease == nil || *row.SnapshotRelease != 1 {
		t.Fatalf("wrong producing release: %+v", row)
	}
	guard := func(stop func(context.Context) error) error {
		return p.db.GuardWarmFreeze(ctx, id, epoch, "pod", "uid", "running", stop)
	}
	p.check(guard(nil))
	p.check(p.db.ResumePreparation(ctx, id, epoch, "resume", func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error { return nil }))
	deleted := false
	if err := guard(func(context.Context) error { deleted = true; return nil }); err == nil || deleted {
		t.Fatal("late freeze stopped a resumed writer")
	}
	row, err = s.Get(ctx, id)
	p.check(err)
	if row.SleepState != platformstate.SleepStateAwake || ptrStringValue(row.ActiveEndpointOrigin) != "http://live" {
		t.Fatalf("lost resumed writer: %+v", row)
	}

	// Same Pod and a valid lease again. Only the epoch distinguishes the
	// delayed freeze from the current attempt.
	now, err = s.DatabaseTime(ctx)
	p.check(err)
	next, err := s.BeginSleepPrep(ctx, id, "leader", now, now+60000)
	p.check(err)
	var fence *platformstate.FenceMismatchError
	stop := func(context.Context) error { deleted = true; return nil }
	if err := guard(stop); !errors.As(err, &fence) || deleted {
		t.Fatalf("stale freeze during epoch %d: err=%v deleted=%t", next, err, deleted)
	}
	p.check(p.db.GuardWarmFreeze(ctx, id, next, "pod", "uid", "running", stop))
	if !deleted {
		t.Fatal("current freeze did not stop the writer")
	}
	ref := fmt.Sprintf("gs://bucket/homes/%s/sleep-e%d.tar.zst", id, next)
	p.check(s.CommitSleeping(ctx, id, next, ref, "", 2, nil, nil, now+1))
	row, err = s.Get(ctx, id)
	p.check(err)
	if row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref || row.SnapshotRelease == nil || *row.SnapshotRelease != 1 {
		t.Fatalf("sleep commit lost the producing release: %+v", row)
	}
}

func TestPostgresWarmPreparationLease(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	const id = "builder-sleeptest"
	s := p.db.SleepState
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "", 100)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "peer", 200, 300)
	p.check(err)
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused", "ephemeralWriter": map[string]any{"podName": "pod", "podUid": "uid"}}, nil))
	old, err := s.Get(ctx, id)
	p.check(err)
	var fence *platformstate.FenceMismatchError
	if err := p.db.RecoverWarmPreparation(ctx, *old, 299, 400, "pod", "uid"); !errors.As(err, &fence) {
		t.Fatalf("claimed unexpired preparation: %v", err)
	}
	p.check(p.db.RecoverWarmPreparation(ctx, *old, 301, 400, "", ""))
	if err := p.db.RecoverWarmPreparation(ctx, *old, 401, 500, "pod", "uid"); !errors.As(err, &fence) {
		t.Fatalf("claimed stale deadline: %v", err)
	}
	live, err := s.Get(ctx, id)
	p.check(err)
	p.check(p.db.RecoverWarmPreparation(ctx, *live, 401, 500, "pod", "uid"))
	if err := s.CommitSleeping(ctx, id, epoch, "obsolete", "", 1, nil, nil, 402); !errors.As(err, &fence) {
		t.Fatalf("old leader committed: %v", err)
	}
	retry, err := s.Get(ctx, id)
	p.check(err)
	if retry.SleepEpoch != epoch+1 || retry.ReplayFrom() != old.ReplayFrom() {
		t.Fatalf("lost preparation identity: %+v", retry)
	}
}

func TestPostgresWarmWakePublication(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	const id = "builder-sleeptest"
	const ref = "gs://bucket/homes/builder-sleeptest/sleep-e1.tar.zst"
	s := p.db.SleepState
	patch := func(key string, value any) {
		p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{key: value}, nil))
	}
	pod := sleepdriver.WakeResult{PodName: "octogee-warm-slot2", PodUID: "uid2", Origin: "http://10.0.0.2:3001"}
	patch("ephemeralWriter", map[string]any{"podName": pod.PodName, "podUid": pod.PodUID})
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "http://previous", 100)
	p.check(err)
	prep, err := s.BeginSleepPrep(ctx, id, "leader", 200, 300)
	p.check(err)
	p.check(s.CommitSleeping(ctx, id, prep, ref, "", 1, nil, nil, 210))
	sup := &fakeSupervisorClient{postWakeFn: func(_ context.Context, _ string, _ sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
		patch("desiredStatus", "paused")
		return sleepdriver.PostWakeResponse{Ready: true, Epoch: req.Epoch, PodUID: pod.PodUID}, nil
	}}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: &PlatformSleepWakeStore{Store: p.db}, Driver: &stubWarmPoolDriver{restoreResult: pod}, Supervisor: sup})
	_, _, err = o.Wake(ctx, id, WakeRequest{Reason: "admin"})
	if err == nil || sup.postWakeCalls.Load() != 1 {
		t.Fatalf("pause during PostWake did not block publication: %v", err)
	}
	checkPending := func() int64 {
		r, err := s.Get(ctx, id)
		p.check(err)
		if r.SleepState != platformstate.SleepStateWaking || r.ActiveEndpointOrigin != nil || ptrStringValue(r.SnapshotRef) != ref {
			t.Fatalf("unexpected publication: %+v", r)
		}
		return r.SleepEpoch
	}
	epoch := checkPending()
	patch("desiredStatus", "running")
	commit := func() error { return p.db.CommitWarmAwake(ctx, id, epoch, pod.PodName, pod.PodUID, pod.Origin) }
	reject := func() {
		var fence *platformstate.FenceMismatchError
		if err := commit(); !errors.As(err, &fence) {
			t.Fatalf("missing publication fence: %v", err)
		}
		checkPending()
	}
	patch("runtimeRestartFence", placementRow{"attemptId": "restart-1"})
	reject()
	patch("runtimeRestartFence", nil)
	patch("retirementClaim", placementRow{"operationId": "retire", "version": 1, "phase": "claimed", "claimedAt": 5})
	reject()
	patch("retirementClaim", nil)
	setDriver := func(driver string) {
		_, err := p.db.Pool().Exec(ctx, platformstate.Qualify("UPDATE $schema.gateway_sleep_state SET sleep_driver=$2 WHERE gateway_id=$1", p.db.Schema()), id, driver)
		p.check(err)
	}
	setDriver(platformstate.SleepDriverGKEPodSnapshot)
	reject()
	setDriver(platformstate.SleepDriverWarmPoolGCS)
	p.check(commit())
	row, err := s.Get(ctx, id)
	p.check(err)
	if row.SleepState != platformstate.SleepStateAwake || ptrStringValue(row.ActiveEndpointOrigin) != pod.Origin {
		t.Fatalf("failed recovery: %+v", row)
	}
}

func TestPostgresWarmDiscardFence(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	const id = "builder-sleeptest"
	const ref = "gs://bucket/homes/builder-sleeptest/sleep-e1.tar.zst"
	s := p.db.SleepState
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"ephemeralWriter": map[string]any{"podName": "pod", "podUid": "uid"}}, nil))
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "", 100)
	p.check(err)
	prep, err := s.BeginSleepPrep(ctx, id, "peer", 200, 300)
	p.check(err)
	p.check(s.CommitSleeping(ctx, id, prep, ref, "", 1, nil, nil, 210))
	epoch, err := s.BeginWake(ctx, id, platformstate.WarmRestoring, 300, 400)
	p.check(err)
	// The reaper inspected an unready writer, but the leader won the race.
	p.check(s.MarkWarmPostWake(ctx, id, epoch))
	var fence *platformstate.FenceMismatchError
	if err := p.db.CommitWarmAwake(ctx, id, epoch, "pod", "stale-uid", "http://10.0.0.1:3001"); !errors.As(err, &fence) {
		t.Fatalf("committed a replaced writer: %v", err)
	}
	if _, err = s.ClaimExpiredWaking(ctx, id, epoch, platformstate.WarmDiscarding, 410, 500); !errors.As(err, &fence) {
		t.Fatalf("discarded after PostWake: %v", err)
	}
	p.check(s.AbortWake(ctx, id, epoch, 420, platformstate.WakeModeSnapshot, "test reset"))
	epoch, err = s.BeginWake(ctx, id, platformstate.WarmRestoring, 500, 600)
	p.check(err)
	now, err := s.DatabaseTime(ctx)
	p.check(err)
	discard, err := s.ClaimExpiredWaking(ctx, id, epoch, platformstate.WarmDiscarding, now, now+90000)
	p.check(err)
	if err = s.MarkWarmPostWake(ctx, id, epoch); !errors.As(err, &fence) {
		t.Fatalf("stale leader sent PostWake: %v", err)
	}
	p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredStatus": "paused"}, nil))
	called := false
	err = p.db.GuardWarmDiscard(ctx, id, discard, "pod", "uid", ref, func(context.Context) error { called = true; return nil })
	if called || !errors.As(err, &fence) {
		t.Fatalf("pause failed to fence discard: called=%t err=%v", called, err)
	}
}

type retainedLegacyHome struct {
	stubWarmPoolDriver
	object string
}

func (d *retainedLegacyHome) UploadedHome(_ context.Context, id string, epoch int64) (string, error) {
	if id != "builder-sleeptest" || epoch != 1 {
		return "", errors.New("wrong legacy object")
	}
	return d.object, nil
}
func TestPostgresWarmLegacyReleaseInvalidation(t *testing.T) {
	p := sleepAdmissionFixture(t)
	ctx := t.Context()
	const id = "builder-sleeptest"
	s := p.db.SleepState
	_, err := s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "", 100)
	p.check(err)
	epoch, err := s.BeginSleepPrep(ctx, id, "old", 200, 300)
	p.check(err)
	const ref = "gs://bucket/homes/builder-sleeptest/sleep-e1.tar.zst"
	p.check(s.CommitSleeping(ctx, id, epoch, ref, "", 1, nil, nil, 210))
	p.check(s.InvalidateSnapshot(ctx, id, platformstate.WakeModeColdUpgrade, 250))
	invalidated, err := s.Get(ctx, id)
	p.check(err)
	// While relinking is uncommitted a retirement claim cannot pass the gateway lock.
	rollback := errors.New("roll back relink probe")
	err = p.db.Transaction(ctx, platformstate.TransactionOptions{Label: "relink-probe"}, func(tx *platformstate.Store) error {
		if err := tx.SleepState.RelinkWarmHome(ctx, *invalidated, ref); err != nil {
			return err
		}
		var one int
		q := platformstate.Qualify("SELECT 1 FROM $schema.gateways WHERE gateway_id=$1 FOR NO KEY UPDATE NOWAIT", p.db.Schema())
		if err := p.db.Pool().QueryRow(ctx, q, id).Scan(&one); platformstate.SQLState(err) != "55P03" {
			return fmt.Errorf("relink left retirement unlocked: %v", err)
		}
		return rollback
	})
	if !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	drv := &retainedLegacyHome{stubWarmPoolDriver: stubWarmPoolDriver{restoreErr: errors.New("standby unavailable")}}
	o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: &PlatformSleepWakeStore{Store: p.db}, Driver: drv})
	if _, status, _ := o.Wake(ctx, id, WakeRequest{Reason: "admin"}); status != 409 || drv.restoreCalls != 0 {
		t.Fatalf("missing home admitted: %d", status)
	}
	drv.object = ref
	_, _, err = o.Wake(ctx, id, WakeRequest{Reason: "admin"})
	row, readErr := s.Get(ctx, id)
	p.check(readErr)
	if err == nil || drv.lastRef.ID != ref || row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref {
		t.Fatalf("verified home not relinked for retry: %+v err=%v", row, err)
	}
}

func TestPostgresFirstDeploymentSleep(t *testing.T) {
	for _, change := range []string{"none", "pod", "deployment", "writer", "resume", "delete conflict", "expired", "expired changed IP", "expired unready replacement", "expired new deployment", "expired release", "release", "leader", "inspection", "foreign replicaset", "last pod check", "expired after delete"} {
		t.Run(change, func(t *testing.T) {
			p := sleepAdmissionWithRoot(t, placementRow{"latestRelease": 2})
			ctx := t.Context()
			const id = "builder-sleeptest"
			s := p.db.SleepState
			now, err := s.DatabaseTime(ctx)
			p.check(err)
			_, err = s.EnsureAwake(ctx, id, platformstate.SleepDriverWarmPoolGCS, "http://10.1.0.3:3001", now)
			p.check(err)
			deadline := now + 60000
			if strings.HasPrefix(change, "expired") {
				deadline = now
			}
			var epoch int64
			version, ip := "8", "10.1.0.3"
			if change == "delete conflict" {
				ip = "10.1.0.5"
			}
			quiesced := false
			drainReads := 0
			podUID, depUID := "pod1", "dep1"
			uploaded, drained, deleted := false, false, false
			rt := sleepTestRoundTripperFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				pod := fmt.Sprintf(`{"metadata":{"name":"gateway-pod","uid":"%s","labels":{"gateway-id":"builder-sleeptest","app":"octogee-gateway"},"ownerReferences":[{"controller":true,"kind":"ReplicaSet","name":"rs","uid":"rs1"}]},"status":{"phase":"Running","podIP":"10.1.0.3","conditions":[{"type":"Ready","status":"True"}]}}`, podUID)
				pod = strings.Replace(pod, "10.1.0.3", ip, 1)
				if quiesced {
					pod = strings.Replace(pod, `"status":"True"`, `"status":"False"`, 1)
				}
				switch {
				case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/pods"):
					if deleted {
						drained = drainReads > 3
						rec.WriteString(`{"items":[]}`)
						break
					}
					fmt.Fprintf(rec, `{"items":[%s]}`, pod)
				case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/pods/gateway-pod"):
					if uploaded && change == "last pod check" {
						pod = strings.Replace(pod, "pod1", "replacement", 1)
					}
					rec.WriteString(pod)
				case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/replicasets/rs"):
					owner := depUID
					if uploaded && change == "foreign replicaset" {
						owner = "other"
					}
					fmt.Fprintf(rec, `{"metadata":{"uid":"rs1","ownerReferences":[{"controller":true,"kind":"Deployment","name":"octogee-gateway-builder-sleeptest","uid":"%s"}]}}`, owner)
				case req.Method == "GET" && strings.HasSuffix(req.URL.Path, "/deployments/octogee-gateway-builder-sleeptest"):
					if change == "inspection" {
						rec.WriteHeader(503)
						break
					}
					if deleted {
						drainReads++
						switch drainReads {
						case 1:
							rec.WriteHeader(503)
						case 2, 3:
							rec.WriteString(`{"metadata":{"uid":"dep1","resourceVersion":"10","deletionTimestamp":"2027-01-01T00:00:00Z"},"spec":{"replicas":1}}`)
						default:
							rec.WriteHeader(404)
						}
						break
					}
					fmt.Fprintf(rec, `{"metadata":{"uid":"%s","resourceVersion":"%s"},"spec":{"replicas":1}}`, depUID, version)
				case req.Method == "HEAD" && change == "expired after delete":
					rec.Header().Set("Content-Length", "640")
				case req.Method == "POST" && req.URL.Path == "/internal/lifecycle/archive-home":
					uploaded = true
					version += "a"
					switch change {
					case "pod":
						podUID = "replacement"
					case "deployment":
						depUID = "replacement"
					case "writer":
						p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"ephemeralWriter": map[string]any{"podName": "new", "podUid": "new-uid"}}, nil))
					case "resume":
						p.check(p.db.ResumePreparation(ctx, id, epoch, "resumed", func(*platformstate.GatewayRoot, *platformstate.GatewaySleepState, int64) error { return nil }))
					}
					rec.WriteString(`{"ok":true,"sizeBytes":640}`)
				case req.Method == "DELETE" && strings.HasSuffix(req.URL.Path, "/deployments/octogee-gateway-builder-sleeptest"):
					var opts struct {
						Preconditions     map[string]string
						PropagationPolicy string
					}
					if !uploaded || json.NewDecoder(req.Body).Decode(&opts) != nil || opts.Preconditions["uid"] != "dep1" || opts.Preconditions["resourceVersion"] != version || opts.PropagationPolicy != "Foreground" {
						t.Fatal("unfenced delete")
					}
					if change == "delete conflict" {
						version += "b"
						rec.WriteHeader(409)
						break
					}
					deleted = true
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
				}
				return rec.Result(), nil
			})
			tr, err := kube.NewRoundTripperTransport("https://kube.test.local", "test-token", rt, nil)
			p.check(err)
			priv, _ := generateTestOperatorKeys(t)
			driver, err := sleepdriver.NewWarmPoolGCSDriver(sleepdriver.WarmPoolGCSConfig{FleetControllerPrivateKey: priv, Client: kube.NewClient("test", tr), PollInterval: time.Millisecond, Bucket: "bucket", URLMinter: warmHomeSigner{}, HTTPClient: &http.Client{Transport: rt}})
			p.check(err)
			target := sleepdriver.GatewaySleepTarget{GatewayID: id, Namespace: "test", SleepEpoch: epoch, Release: 1}
			root, err := p.db.Gateways.GetRoot(ctx, id)
			p.check(err)
			resumes := 0
			sup := &fakeSupervisorClient{postWakeFn: func(_ context.Context, origin string, pinned sleepdriver.GatewaySleepTarget, req sleepdriver.PostWakeRequest) (sleepdriver.PostWakeResponse, error) {
				if origin != "http://"+ip+":3001" || pinned.PodUID != podUID || pinned.Preparation.DeploymentUID != "dep1" || req.Epoch != epoch {
					t.Fatalf("unexpected resume %+v", pinned)
				}
				resumes++
				quiesced = false
				return sleepdriver.PostWakeResponse{Ready: true, PodUID: pinned.PodUID, Epoch: req.Epoch}, nil
			}}
			if change == "inspection" || change == "delete conflict" {
				sup.prepareSleepFn = func(_ context.Context, pinned sleepdriver.GatewaySleepTarget, req sleepdriver.PrepareSleepRequest) (sleepdriver.PrepareSleepResponse, error) {
					epoch = req.Epoch
					quiesced = true
					return sleepdriver.PrepareSleepResponse{Ready: true, Epoch: epoch}, nil
				}
				o := NewSleepWakeOrchestrator(SleepWakeOrchestratorDeps{Store: &PlatformSleepWakeStore{Store: p.db}, Driver: driver, Namespace: "test", OwnerIdentity: "owner", Supervisor: sup})
				_, status, triggerErr := o.TriggerSleep(ctx, id, "test", true)
				if change == "inspection" {
					if status != 503 || triggerErr == nil || uploaded || quiesced {
						t.Fatalf("inspection status=%d err=%v", status, triggerErr)
					}
					return
				}
				if status != 502 || triggerErr == nil || !uploaded || deleted {
					t.Fatalf("conflict status=%d err=%v", status, triggerErr)
				}
			} else {
				p.check(sleepdriver.PinSleepDeployment(ctx, driver, &target, root))
				if target.PodUID != "pod1" || target.PreviousOrigin != "http://"+ip+":3001" {
					t.Fatalf("prepare target: %+v", target)
				}
				target.Preparation.Leader = "owner"
				epoch, err = s.BeginSleepPrep(ctx, id, target.Preparation.Identity(), now, deadline)
				p.check(err)
				target.SleepEpoch = epoch
				if change == "release" || change == "expired release" {
					p.release(id, 2, "next")
					p.check(p.db.Gateways.PatchRoot(ctx, id, map[string]any{"desiredRelease": 2}, nil))
				}
				if change == "leader" {
					stale := target
					stale.Preparation.Leader = "different"
					if _, err := sleepdriver.FreezePrepared(ctx, driver, p.db, stale); err == nil || deleted {
						t.Fatal("accepted stale leader")
					}
					change = "none"
				}
				quiesced = true
				if strings.HasPrefix(change, "expired") {
					switch change {
					case "expired after delete":
						deleted = true
						drainReads = 1
					case "expired changed IP":
						podUID, ip, quiesced = "replacement", "10.1.0.4", false
					case "expired unready replacement":
						podUID = "replacement"
					case "expired new deployment":
						depUID = "replacement"
					}
					reaper := loops.NewSleepReaper(loops.SleepReaperDeps{Driver: driver, Store: &loops.PlatformSleepReaperStore{Store: p.db}, KubeClient: kube.NewClient("test", tr), Namespace: "test", Supervisor: sup})
					_, err = reaper.RunExpiredTransitionReaperTick(ctx)
					if change == "expired after delete" {
						p.check(err)
						row, readErr := s.Get(ctx, id)
						p.check(readErr)
						if row.SleepState != platformstate.SleepStateSleepingPrep {
							t.Fatal("committed while terminating")
						}
						_, err = reaper.RunExpiredTransitionReaperTick(ctx)
						p.check(err)
						row, readErr = s.Get(ctx, id)
						p.check(readErr)
						if row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != fmt.Sprintf("gs://bucket/homes/%s/sleep-e%d.tar.zst", id, epoch) {
							t.Fatalf("lost interrupted upload %+v", row)
						}
						return
					}
					if change == "expired unready replacement" || change == "expired new deployment" {
						row, readErr := s.Get(ctx, id)
						p.check(readErr)
						if resumes != 0 || deleted || row.SleepState != platformstate.SleepStateSleepingPrep {
							t.Fatal("resumed unverified replacement")
						}
						return
					}
					p.check(err)
				} else {
					_, err = sleepdriver.FreezePrepared(ctx, driver, p.db, target)
					want := change == "none"
					if !uploaded || drained != want || deleted != want || (err == nil) != want {
						t.Fatalf("upload=%v drain=%v delete=%v err=%v", uploaded, drained, deleted, err)
					}
					return
				}
			}
			row, err := s.Get(ctx, id)
			p.check(err)
			if row.SleepState != platformstate.SleepStateAwake || resumes != 1 || deleted || ptrStringValue(row.ActiveEndpointOrigin) != "http://"+ip+":3001" {
				t.Fatalf("failed resume: %+v", row)
			}
			if change == "expired release" {
				return
			}
			change = "none"
			uploaded = false
			target.Preparation = platformstate.DeploymentPreparation{}
			p.check(sleepdriver.PinSleepDeployment(ctx, driver, &target, root))
			target.Preparation.Leader = "owner"
			target.SleepEpoch, err = s.BeginSleepPrep(ctx, id, target.Preparation.Identity(), now+1, now+60001)
			p.check(err)
			if target.SleepEpoch <= epoch {
				t.Fatal("reused epoch")
			}
			quiesced = true
			ref, err := sleepdriver.FreezePrepared(ctx, driver, p.db, target)
			p.check(err)
			p.check(s.CommitSleeping(ctx, id, target.SleepEpoch, ref.ID, "hash", 1, nil, nil, now+2))
			row, err = s.Get(ctx, id)
			p.check(err)
			if !drained || row.SleepState != platformstate.SleepStateSleeping || ptrStringValue(row.SnapshotRef) != ref.ID {
				t.Fatalf("retry failed: %+v", row)
			}
		})
	}
}
