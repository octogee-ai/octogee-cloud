package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

func TestPostgresNativeReturnRecoverMissingSchedulesEndToEnd(t *testing.T) {
	t.Parallel()
	c, vmPod, oldShared, newShared := newNativeReturnMoveFixture(t)
	agent := "octogee-ann-coach"
	exportSnap := testNativeExportSnapshot(agent)
	fake := newPodScopedSchedulerFake(c.serve, exportSnap)

	sm, _ := c.nativeReturnAtFinalSync(t, oldShared, vmPod, false)
	tr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	op := c.load()
	schedID, _ := op.SchedulerHandoff["migrationId"].(string)

	// Simulate pre-#1583 NativeExport (missing snapshot) and overwritten post-cutover target ScheduleCheckpoint.
	c.check(c.db.ScheduleTransfers.Patch(c.ctx, c.uid, "mig-"+c.opID, map[string]any{
		"nativeExport": map[string]any{
			"operationId": schedID,
			"agentIds":    []any{agent},
		},
	}, tr.Revision))
	c.check(c.db.Users.Patch(c.ctx, c.uid, map[string]any{
		"scheduleCheckpoint": map[string]any{
			"gatewayId":       c.shared,
			"assignmentEpoch": 2,
			"observedAt":      c.clock.UnixMilli(),
			"snapshot": map[string]any{
				"version":     1,
				"operationId": "target-empty-cp",
				"agentIds":    []any{agent},
				"jobs":        []any{},
				"scratch":     []any{},
			},
		},
	}, nil))

	// Replace Shared target pod and drive to restore-schedules.
	sm.Target = newShared
	c.driveToRestore(t, sm, fake)

	// Confirm #1583 fails closed before operator recovery.
	c.wireFakeClient(t, &sm, fake)
	if err := sm.Run(c.ctx, c.load()); err == nil || !strings.Contains(err.Error(), "native scheduler snapshot unavailable for replaced target") {
		t.Fatalf("expected #1583 fail-closed error before operator recovery, got %v", err)
	}
	if len(fake.stageCalls[newShared.PodIP]) != 0 {
		t.Fatalf("expected 0 stage calls before operator recovery, got %d", len(fake.stageCalls[newShared.PodIP]))
	}

	// Simulate backoff delay on the stranded op.
	backoff := c.clock.UnixMilli() + 90_000
	c.check(c.db.Journal.PatchOperation(c.ctx, c.opID, map[string]any{"nextAttemptAt": backoff}, nil))
	stranded := c.load()

	var woken []string
	srv := adminapi.NewServer(adminapi.ServerDeps{
		Store:              c.db,
		InternalServiceKey: "test-operator-key",
		Now:                func() time.Time { return *c.clock },
		WakeLoop:           func(name string) { woken = append(woken, name) },
	})
	call := func(query, body, key string) (int, map[string]any) {
		t.Helper()
		url := "/api/admin/operations/" + c.opID + "/recover-missing-schedules"
		if query != "" {
			url += "?" + query
		}
		req := httptest.NewRequest(http.MethodPost, url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Internal-Service-Key", "test-operator-key")
		if key != "" {
			req.Header.Set("Idempotency-Key", key)
		}
		rec := httptest.NewRecorder()
		srv.Handler().ServeHTTP(rec, req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("status=%d invalid JSON %q: %v", rec.Code, rec.Body.String(), err)
		}
		return rec.Code, out
	}

	// Dry run leaves DB unchanged.
	beforeTr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	if status, resp := call("dryRun=true", `{"reason":"verified no portable schedules","confirmEmptySchedules":true}`, "dry-key"); status != http.StatusOK || resp["dryRun"] != true {
		t.Fatalf("expected dryRun 200, got status=%d body=%v", status, resp)
	}
	afterDryTr, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	if afterDryTr.Revision != beforeTr.Revision || c.load().NextAttemptAt == nil {
		t.Fatalf("dryRun mutated stranded operation/transfer")
	}

	// Apply recovery.
	const reason = "pre-#1583 replaced target pod; verified empty schedules"
	status, resp := call("", `{"reason":"`+reason+`","confirmEmptySchedules":true}`, "apply-key")
	if status != http.StatusAccepted || resp["operationId"] != stranded.ID || resp["recovered"] != true {
		t.Fatalf("expected 202 recovered=true, got status=%d body=%v", status, resp)
	}
	if opAfter := c.load(); opAfter.NextAttemptAt != nil {
		t.Fatalf("expected nextAttemptAt cleared immediately, got %v", *opAfter.NextAttemptAt)
	}
	if !slices.Contains(woken, "journal-operations") {
		t.Fatalf("expected journal-operations woken, got %v", woken)
	}
	beforeOp := c.load()
	audit, err := c.db.Journal.GetAuditByIdempotencyKey(c.ctx, "apply-key:recover-missing-schedules:"+c.opID+":"+stranded.Revision+":"+beforeTr.Revision)
	c.check(err)
	if audit == nil || audit["status"] != "completed" || audit["why"] != reason || beforeOp.NextAttemptAt != nil {
		t.Fatalf("expected completed audit entry and cleared nextAttemptAt, got audit=%+v nextAttemptAt=%v", audit, beforeOp.NextAttemptAt)
	}

	// Run next controller ticks: StageScheduler + ActivateScheduler + Park + VerifyTarget all succeed.
	c.wireFakeClient(t, &sm, fake)
	if err := sm.Run(c.ctx, c.load()); err != nil {
		t.Fatalf("expected restore-schedules to succeed after operator recovery: %v", err)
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
	if stagedSnap["operationId"] != schedID {
		t.Fatalf("expected staged snapshot operationId=%q, got %v", schedID, stagedSnap["operationId"])
	}
	if jobs, ok := stagedSnap["jobs"].([]any); !ok || len(jobs) != 0 {
		t.Fatalf("expected empty staged jobs, got %#v", stagedSnap["jobs"])
	}
	if scratch, ok := stagedSnap["scratch"].([]any); !ok || len(scratch) != 0 {
		t.Fatalf("expected empty staged scratch, got %#v", stagedSnap["scratch"])
	}
	trAfter, err := c.db.ScheduleTransfers.Get(c.ctx, c.uid, "mig-"+c.opID)
	c.check(err)
	if trAfter.RestoredTo != c.shared {
		t.Fatalf("expected RestoredTo=%s, got %s", c.shared, trAfter.RestoredTo)
	}
}
