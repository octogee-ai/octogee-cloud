package controller

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type podScopedSchedulerFake struct {
	base           func(*http.Request) (*http.Response, error)
	stagedByPod    map[string]map[string]any
	stageCalls     map[string][]map[string]any
	activateCalls  map[string]int
	exportSnapshot map[string]any
	activateErr    func(podIP, opID string) (int, string, string)
}

func newPodScopedSchedulerFake(base func(*http.Request) (*http.Response, error), exportSnapshot map[string]any) *podScopedSchedulerFake {
	return &podScopedSchedulerFake{
		base:           base,
		stagedByPod:    map[string]map[string]any{},
		stageCalls:     map[string][]map[string]any{},
		activateCalls:  map[string]int{},
		exportSnapshot: exportSnapshot,
	}
}

func (f *podScopedSchedulerFake) roundTrip(req *http.Request) (*http.Response, error) {
	if !strings.HasPrefix(req.URL.Path, "/scheduler/") {
		return f.base(req)
	}
	raw, err := io.ReadAll(req.Body)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	podIP := req.URL.Hostname()
	phase, _ := body["phase"].(string)
	opID, _ := body["migrationId"].(string)
	key := podIP + ":" + opID
	rec := httptest.NewRecorder()

	switch phase {
	case "export":
		snap := map[string]any{}
		for k, v := range f.exportSnapshot {
			snap[k] = v
		}
		snap["operationId"] = opID
		rsp := map[string]any{
			"operationId": opID,
			"phase":       phase,
			"drained":     true,
			"agentIds":    snap["agentIds"],
			"snapshot":    snap,
		}
		_ = json.NewEncoder(rec).Encode(rsp)
		return rec.Result(), nil
	case "stage":
		snap, _ := body["snapshot"].(map[string]any)
		f.stagedByPod[key] = snap
		f.stageCalls[podIP] = append(f.stageCalls[podIP], body)
		rsp := map[string]any{
			"operationId": opID,
			"phase":       phase,
			"drained":     true,
			"agentIds":    body["agentIds"],
		}
		_ = json.NewEncoder(rec).Encode(rsp)
		return rec.Result(), nil
	case "activate":
		f.activateCalls[podIP]++
		if f.activateErr != nil {
			if status, code, msg := f.activateErr(podIP, opID); status != 0 {
				rec.WriteHeader(status)
				_ = json.NewEncoder(rec).Encode(map[string]any{"error": code, "message": msg})
				return rec.Result(), nil
			}
		}
		if _, ok := f.stagedByPod[key]; !ok {
			rec.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"error":   "scheduler migration failed",
				"message": "Cron migration requires an exact nonempty agentIds scope",
			})
			return rec.Result(), nil
		}
		snap := f.stagedByPod[key]
		rsp := map[string]any{
			"operationId": opID,
			"phase":       phase,
			"drained":     true,
			"agentIds":    snap["agentIds"],
		}
		_ = json.NewEncoder(rec).Encode(rsp)
		return rec.Result(), nil
	default:
		clone := req.Clone(req.Context())
		clone.Body = io.NopCloser(strings.NewReader(string(raw)))
		return f.base(clone)
	}
}

func testNativeExportSnapshot(agent string) map[string]any {
	return map[string]any{
		"version":  1,
		"agentIds": []any{agent},
		"jobs": []any{
			map[string]any{
				"id":             "job-portable-1",
				"agentId":        agent,
				"name":           "Daily summary",
				"declarationKey": "octogee:coach-monitor:" + agent,
				"enabled":        true,
			},
		},
		"scratch": []any{
			map[string]any{
				"jobId":        "job-portable-1",
				"content":      "notes",
				"revision":     1,
				"updatedAtMs":  1000,
				"sourceSha256": nil,
			},
		},
		"extraMeta": "preserve-me",
	}
}

func (c *committedGuestMove) driveToRestore(t *testing.T, sm migration.SharedMove, fake *podScopedSchedulerFake) {
	t.Helper()
	stopAtRestore := sm
	stopAtRestore.CheckPair = func(ctx context.Context, s migration.MoveState) error {
		if lastStep(s.Operation) == "restore-schedules" {
			return errStopMove
		}
		return sm.CheckPair(ctx, s)
	}
	stopAtRestore.Worker.Client = &surge.SurgeRuntimeClient{
		PrivateKey: testFleetKey(t),
		Now:        func() time.Time { return *c.clock },
		Transport:  registryTransport(fake.roundTrip),
	}
	deadline := c.clock.Add(time.Hour)
	for c.clock.Before(deadline) {
		op := c.load()
		if lastStep(op) == "restore-schedules" {
			return
		}
		if op.Status == "succeeded" || op.Status == "failed" {
			t.Fatalf("expected move to reach restore-schedules, got status=%s step=%s err=%v", op.Status, lastStep(op), op.Error)
		}
		if err := stopAtRestore.Run(c.ctx, op); err != nil && err != errStopMove && !strings.Contains(err.Error(), "stopped") {
			t.Fatalf("unexpected error driving to restore-schedules (step=%s): %v", lastStep(c.load()), err)
		}
		c.guestAgent()
		*c.clock = c.clock.Add(time.Second)
	}
	t.Fatalf("timed out waiting for restore-schedules, step=%s", lastStep(c.load()))
}

func (c *committedGuestMove) wireFakeClient(t *testing.T, sm *migration.SharedMove, fake *podScopedSchedulerFake) {
	t.Helper()
	sm.Worker.Client = &surge.SurgeRuntimeClient{
		PrivateKey: testFleetKey(t),
		Now:        func() time.Time { return *c.clock },
		Transport:  registryTransport(fake.roundTrip),
	}
}

func TestPostgresNativeReturnRestagesReboundTargetWithPersistedSnapshot(t *testing.T) {
	t.Parallel()
	c, vmPod, oldShared, newShared := newNativeReturnMoveFixture(t)
	agent := "octogee-ann-coach"
	exportSnap := testNativeExportSnapshot(agent)
	fake := newPodScopedSchedulerFake(c.serve, exportSnap)

	sm := c.move()
	sm.Source = vmPod
	sm.Target = oldShared
	sm.Park = c.d.parkReturnedVM
	sm.Worker.Client = &surge.SurgeRuntimeClient{
		PrivateKey: testFleetKey(t),
		Now:        func() time.Time { return *c.clock },
		Transport:  registryTransport(fake.roundTrip),
	}
	sm.CheckPair = func(ctx context.Context, s migration.MoveState) error {
		if s.Operation.CutoverCommittedAt == nil {
			return nil
		}
		rt, err := c.db.FleetRegistry.Get(ctx, c.iso)
		if err != nil {
			return err
		}
		if rt.VM["instanceId"] != s.Request.ReturnInstance || rt.VM["internalIp"] != c.guestIP() {
			return errStopMove
		}
		return nil
	}
	sm.ProveReplacement = func(_ context.Context, state migration.MoveState, prior surge.SurgePod) error {
		if prior.UID != oldShared.UID || state.Assignment.State != "quiescing" || state.Operation.CutoverCommittedAt != nil || state.Transfer == nil || state.Transfer.RestoredTo != "" || state.Target.GatewayClass != "shared" {
			return errOldDestinationPodPresent
		}
		return nil
	}
	stopAtFinal := sm
	stopAtFinal.CheckPair = func(ctx context.Context, s migration.MoveState) error {
		if lastStep(s.Operation) == "final-sync-state" && s.Operation.CutoverCommittedAt == nil {
			return errStopMove
		}
		return sm.CheckPair(ctx, s)
	}
	if err := stopAtFinal.Run(c.ctx, c.load()); err == nil {
		t.Fatal("expected native return to pause during final-sync-state")
	}

	// Verify NativeStage persisted snapshot in ScheduleTransfer.NativeExport.
	tr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	if tr == nil || tr.NativeExport["snapshot"] == nil {
		t.Fatalf("expected NativeExport to persist snapshot after NativeStage, got %+v", tr)
	}
	// Replace the Shared destination pod with a fresh pod that was never staged.
	sm.Target = newShared
	c.driveToRestore(t, sm, fake)

	// Confirm the new pod has not been staged yet.
	if len(fake.stageCalls[newShared.PodIP]) != 0 {
		t.Fatalf("expected replacement pod not staged before restore-schedules, got %v", fake.stageCalls[newShared.PodIP])
	}

	c.wireFakeClient(t, &sm, fake)
	if err := sm.Run(c.ctx, c.load()); err != nil {
		t.Fatalf("expected restore-schedules to re-stage and activate rebound target: %v", err)
	}
	if c.load().Status == "running" {
		end := c.drive(sm, time.Hour)
		if end.op.Status != "succeeded" {
			t.Fatalf("expected succeeded native return, got status=%s step=%s err=%v", end.op.Status, lastStep(end.op), end.lastErr)
		}
	}
	if len(fake.stageCalls[newShared.PodIP]) != 1 {
		t.Fatalf("expected exactly 1 stage call on replacement pod %s, got %d", newShared.PodIP, len(fake.stageCalls[newShared.PodIP]))
	}
	stagedSnap, _ := fake.stageCalls[newShared.PodIP][0]["snapshot"].(map[string]any)
	if stagedSnap["extraMeta"] != "preserve-me" {
		t.Fatalf("expected raw snapshot fields preserved when restaging, got %+v", stagedSnap)
	}
	if fake.activateCalls[newShared.PodIP] != 2 {
		t.Fatalf("expected activate probe + post-stage activate (2 calls), got %d", fake.activateCalls[newShared.PodIP])
	}
	trAfter, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	if trAfter.RestoredTo != c.shared {
		t.Fatalf("expected RestoredTo=%s, got %s", c.shared, trAfter.RestoredTo)
	}
}

func TestPostgresNativeReturnPreFixInFlightRecoversFromScheduleCheckpoint(t *testing.T) {
	t.Parallel()
	c, vmPod, oldShared, newShared := newNativeReturnMoveFixture(t)
	agent := "octogee-ann-coach"
	exportSnap := testNativeExportSnapshot(agent)
	fake := newPodScopedSchedulerFake(c.serve, exportSnap)

	sm, _ := c.nativeReturnAtFinalSync(t, oldShared, vmPod, false)
	// Simulate pre-fix NativeExport (no "snapshot" key, only operationId, agentIds, retainedJobIds).
	tr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	op := c.load()
	schedID, _ := op.SchedulerHandoff["migrationId"].(string)
	c.check(c.db.ScheduleTransfers.Patch(c.ctx, c.uid, "mig-"+c.opID, map[string]any{
		"nativeExport": map[string]any{
			"operationId":    schedID,
			"agentIds":       []any{agent},
			"retainedJobIds": []any{"job-retained-1"},
		},
	}, tr.Revision))

	// Seed source VM ScheduleCheckpoint containing both portable and retained jobs + scratch.
	c.check(c.db.Users.Patch(c.ctx, c.uid, map[string]any{
		"scheduleCheckpoint": map[string]any{
			"gatewayId":       c.iso,
			"assignmentEpoch": 1,
			"observedAt":      c.clock.UnixMilli() - 5000,
			"snapshot": map[string]any{
				"version":     1,
				"operationId": "checkpoint-old-id",
				"agentIds":    []any{agent},
				"jobs": []any{
					map[string]any{"id": "job-portable-1", "agentId": agent, "name": "Daily"},
					map[string]any{"id": "job-retained-1", "agentId": agent, "name": "Retained"},
				},
				"scratch": []any{
					map[string]any{"jobId": "job-portable-1", "content": "keep", "revision": 1, "updatedAtMs": 1000, "sourceSha256": nil},
					map[string]any{"jobId": "job-retained-1", "content": "drop", "revision": 1, "updatedAtMs": 1000, "sourceSha256": nil},
				},
				"retainedJobIds": []any{"job-retained-1"},
			},
		},
	}, nil))

	sm.Target = newShared
	c.driveToRestore(t, sm, fake)

	c.wireFakeClient(t, &sm, fake)
	if err := sm.Run(c.ctx, c.load()); err != nil {
		t.Fatalf("expected pre-fix in-flight native return to recover from ScheduleCheckpoint: %v", err)
	}
	if c.load().Status == "running" {
		end := c.drive(sm, time.Hour)
		if end.op.Status != "succeeded" {
			t.Fatalf("expected succeeded pre-fix return, got status=%s step=%s err=%v", end.op.Status, lastStep(end.op), end.lastErr)
		}
	}
	if len(fake.stageCalls[newShared.PodIP]) != 1 {
		t.Fatalf("expected 1 stage call on replacement pod %s, got %d", newShared.PodIP, len(fake.stageCalls[newShared.PodIP]))
	}
	staged := fake.stageCalls[newShared.PodIP][0]
	stagedSnap, _ := staged["snapshot"].(map[string]any)
	if stagedSnap["operationId"] != schedID {
		t.Fatalf("expected staged snapshot operationId=%q, got %v", schedID, stagedSnap["operationId"])
	}
	if _, hasRetained := stagedSnap["retainedJobIds"]; hasRetained {
		t.Fatalf("expected retainedJobIds stripped from staged snapshot, got %+v", stagedSnap)
	}
	jobs, _ := stagedSnap["jobs"].([]any)
	if len(jobs) != 1 || jobs[0].(map[string]any)["id"] != "job-portable-1" {
		t.Fatalf("expected only portable job staged, got %+v", jobs)
	}
	scratch, _ := stagedSnap["scratch"].([]any)
	if len(scratch) != 1 || scratch[0].(map[string]any)["jobId"] != "job-portable-1" {
		t.Fatalf("expected only portable scratch staged, got %+v", scratch)
	}
}

func TestPostgresNativeReturnRestageFailClosedCases(t *testing.T) {
	t.Parallel()
	agent := "octogee-ann-coach"
	validCP := func(gw string, epoch int, agentIDs []any, jobs []any) map[string]any {
		return map[string]any{
			"gatewayId":       gw,
			"assignmentEpoch": epoch,
			"observedAt":      1000,
			"snapshot": map[string]any{
				"version":     1,
				"operationId": "checkpoint-1",
				"agentIds":    agentIDs,
				"jobs":        jobs,
				"scratch":     []any{},
			},
		}
	}
	cases := []struct {
		name       string
		rebind     bool
		checkpoint func(c *committedGuestMove) map[string]any
		actErr     func(podIP, opID string) (int, string, string)
		preStaged  bool
		wantOK     bool
		wantStages int
		wantErr    string
	}{
		{
			name:   "missing scheduleCheckpoint fails closed",
			rebind: true,
			checkpoint: func(*committedGuestMove) map[string]any {
				return nil
			},
			wantErr: "native scheduler snapshot unavailable for replaced target",
		},
		{
			name:   "post-cutover target gatewayId empty checkpoint fails closed",
			rebind: true,
			checkpoint: func(c *committedGuestMove) map[string]any {
				return validCP(c.shared, 2, []any{agent}, []any{})
			},
			wantErr: "native scheduler snapshot unavailable for replaced target",
		},
		{
			name:   "wrong source assignmentEpoch fails closed",
			rebind: true,
			checkpoint: func(c *committedGuestMove) map[string]any {
				return validCP(c.iso, 99, []any{agent}, []any{})
			},
			wantErr: "native scheduler checkpoint epoch mismatch",
		},
		{
			name:   "mismatched agentIds fails closed",
			rebind: true,
			checkpoint: func(c *committedGuestMove) map[string]any {
				return validCP(c.iso, 1, []any{agent, "octogee-ann-other"}, []any{})
			},
			wantErr: "native scheduler snapshot scope mismatch",
		},
		{
			name:   "non-replaced target does not restage on missing operation",
			rebind: false,
			checkpoint: func(c *committedGuestMove) map[string]any {
				return validCP(c.iso, 1, []any{agent}, []any{})
			},
			wantErr: "Cron migration requires an exact nonempty agentIds scope",
		},
		{
			name:   "replaced target does not restage on unrelated scheduler error",
			rebind: true,
			checkpoint: func(c *committedGuestMove) map[string]any {
				return validCP(c.iso, 1, []any{agent}, []any{})
			},
			actErr: func(_, _ string) (int, string, string) {
				return http.StatusInternalServerError, "scheduler migration failed", "Cron migration target job conflict"
			},
			wantErr: "Cron migration target job conflict",
		},
		{
			name:   "already staged replacement pod activates without restaging",
			rebind: true,
			checkpoint: func(*committedGuestMove) map[string]any {
				return nil
			},
			preStaged:  true,
			wantOK:     true,
			wantStages: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, vmPod, oldShared, newShared := newNativeReturnMoveFixture(t)
			exportSnap := testNativeExportSnapshot(agent)
			fake := newPodScopedSchedulerFake(c.serve, exportSnap)
			fake.activateErr = tc.actErr

			sm, _ := c.nativeReturnAtFinalSync(t, oldShared, vmPod, false)
			tr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
			c.check(err)
			op := c.load()
			schedID, _ := op.SchedulerHandoff["migrationId"].(string)
			c.check(c.db.ScheduleTransfers.Patch(c.ctx, c.uid, "mig-"+c.opID, map[string]any{
				"nativeExport": map[string]any{
					"operationId": schedID,
					"agentIds":    []any{agent},
				},
			}, tr.Revision))
			if cp := tc.checkpoint(c); cp != nil {
				c.check(c.db.Users.Patch(c.ctx, c.uid, map[string]any{"scheduleCheckpoint": cp}, nil))
			}

			targetPod := oldShared
			if tc.rebind {
				targetPod = newShared
				sm.Target = newShared
			}
			if tc.preStaged {
				fake.stagedByPod[targetPod.PodIP+":"+schedID] = exportSnap
			}
			c.driveToRestore(t, sm, fake)

			c.wireFakeClient(t, &sm, fake)
			err = sm.Run(c.ctx, c.load())
			if tc.wantOK {
				if err != nil {
					t.Fatalf("expected success, got %v", err)
				}
				if got := len(fake.stageCalls[targetPod.PodIP]); got != tc.wantStages {
					t.Fatalf("expected %d stage calls, got %d", tc.wantStages, got)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected fail-closed error, got nil (step=%s status=%s)", lastStep(c.load()), c.load().Status)
			}
			if tc.wantErr != "" && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
			if !slices.Contains([]int{0}, len(fake.stageCalls[targetPod.PodIP])) {
				t.Fatalf("expected 0 stage calls on fail-closed case, got %d", len(fake.stageCalls[targetPod.PodIP]))
			}
		})
	}
}
