package adminapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type recoverMissingFixture struct {
	t      *testing.T
	db     *platformstate.Store
	srv    *Server
	now    int64
	opID   string
	migID  string
	sched  string
	uid    string
	slug   string
	from   string
	to     string
	woken  []string
	audits []string
}

func newRecoverMissingFixture(t *testing.T) *recoverMissingFixture {
	t.Helper()
	db := postgresAdminFixture(t)
	now := int64(1_794_268_800_000)
	f := &recoverMissingFixture{
		t:     t,
		db:    db,
		now:   now,
		opID:  "builder-return-gw-ann-g1",
		uid:   "u-ann",
		slug:  "ann",
		from:  "gw-ann",
		to:    "shared-b",
		sched: "mig-builder-return-gw-ann-g1:scheduler:1:claim:1000",
	}
	f.migID = "mig-" + f.opID
	f.srv = NewServer(ServerDeps{
		Store:    db,
		Identity: stubIdentity(VerifiedIdentity{OwnerID: "operator:fixture", Operator: true, OperatorOnly: true}, nil),
		Now:      func() time.Time { return time.UnixMilli(f.now) },
		WakeLoop: func(name string) { f.woken = append(f.woken, name) },
	})
	f.seedCommittedStranded()
	return f
}

func (f *recoverMissingFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *recoverMissingFixture) seedCommittedStranded() {
	ctx := f.t.Context()
	f.check(f.db.Users.Create(ctx, platformstate.NewUserRecord{UID: f.uid, CreatedAt: 1}))
	f.check(f.db.Users.Admit(ctx, f.uid, platformstate.AdmitUserInput{Slug: f.slug, Persona: map[string]any{"name": "Ann"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	nextAttempt := f.now + 90_000
	f.check(f.db.Journal.CreateOperation(ctx, map[string]any{
		"id":                 f.opID,
		"kind":               "migrate-user",
		"status":             "running",
		"origin":             "automatic",
		"createdBy":          "glm-controller-placement-policy",
		"createdAt":          1000,
		"startedAt":          1000,
		"lastProgressAt":     5000,
		"nextAttemptAt":      nextAttempt,
		"cutoverCommittedAt": 6000,
		"inputUid":           f.uid,
		"gatewayId":          f.to,
		"input": map[string]any{
			"uid":           f.uid,
			"userSlug":      f.slug,
			"fromGatewayId": f.from,
			"toGatewayId":   f.to,
			"source":        "builder-activation-lease",
		},
		"output": map[string]any{
			"sharedMoveVersion": "1",
			"returnInstance":    "123456",
			"replacedPodUid":    "old-pod-uid-1",
		},
		"schedulerHandoff": map[string]any{
			"migrationId":   f.sched,
			"uid":           f.uid,
			"slug":          f.slug,
			"fromGatewayId": f.from,
			"toGatewayId":   f.to,
		},
		"steps": []any{
			map[string]any{"name": "retire-source-scheduler", "status": "done", "startedAt": 6000, "completedAt": 6500},
			map[string]any{"name": "restore-schedules", "status": "running", "startedAt": 6500},
		},
	}))
	f.check(f.db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{
		UID:             f.uid,
		MigrationID:     f.migID,
		Slug:            f.slug,
		SourceGatewayID: f.from,
		TargetGatewayID: f.to,
		Records:         []any{},
		Skipped:         []any{},
		SnapshotAt:      2000,
		NativeExport: map[string]any{
			"operationId": f.sched,
			"agentIds":    []any{"octogee-" + f.slug + "-coach"},
			"customMeta":  "keep-me",
		},
	}))
}

func (f *recoverMissingFixture) post(opID, query, body, idemKey string) (int, map[string]any) {
	f.t.Helper()
	target := "/api/admin/operations/" + opID + "/recover-missing-schedules"
	if query != "" {
		target += "?" + query
	}
	req := httptest.NewRequest(http.MethodPost, target, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer fixture")
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	rec := httptest.NewRecorder()
	f.srv.Handler().ServeHTTP(rec, req)
	var decoded map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil {
		f.t.Fatalf("status=%d non-JSON body=%q: %v", rec.Code, rec.Body.String(), err)
	}
	return rec.Code, decoded
}

func (f *recoverMissingFixture) getOp() *platformstate.OperationRecord {
	f.t.Helper()
	op, err := f.db.Journal.GetOperation(f.t.Context(), f.opID)
	f.check(err)
	return op
}

func (f *recoverMissingFixture) getTransfer() *platformstate.ScheduleTransfer {
	f.t.Helper()
	tr, err := f.db.ScheduleTransfers.Get(f.t.Context(), f.uid, f.migID)
	f.check(err)
	return tr
}

func TestPostgresRecoverMissingSchedulesDryRunApplyAndIdempotency(t *testing.T) {
	f := newRecoverMissingFixture(t)
	ctx := t.Context()
	beforeOp := f.getOp()
	beforeTr := f.getTransfer()

	// Dry run leaves state untouched.
	status, dryResp := f.post(f.opID, "dryRun=true", `{"reason":"  verified empty schedules  ","confirmEmptySchedules":true}`, "dry-1")
	if status != http.StatusOK || dryResp["dryRun"] != true {
		t.Fatalf("expected 200 dryRun=true, got status=%d body=%v", status, dryResp)
	}
	if afterDryOp := f.getOp(); afterDryOp.Revision != beforeOp.Revision || afterDryOp.NextAttemptAt == nil {
		t.Fatalf("dryRun mutated operation: %+v", afterDryOp)
	}
	if afterDryTr := f.getTransfer(); afterDryTr.Revision != beforeTr.Revision || afterDryTr.NativeExport["snapshot"] != nil {
		t.Fatalf("dryRun mutated schedule transfer: %+v", afterDryTr)
	}
	if len(f.woken) != 0 {
		t.Fatalf("dryRun must not wake loops, got %v", f.woken)
	}

	// Apply recovery.
	status, resp := f.post(f.opID, "", `{"reason":"  verified empty schedules  ","confirmEmptySchedules":true}`, "apply-1")
	if status != http.StatusAccepted || resp["operationId"] != f.opID || resp["recovered"] != true {
		t.Fatalf("expected 202 recovered=true, got status=%d body=%v", status, resp)
	}

	afterTr := f.getTransfer()
	if afterTr.NativeExport["customMeta"] != "keep-me" {
		t.Fatalf("expected existing NativeExport keys preserved, got %+v", afterTr.NativeExport)
	}
	snap, ok := afterTr.NativeExport["snapshot"].(map[string]any)
	if !ok {
		t.Fatalf("expected snapshot map persisted, got %+v", afterTr.NativeExport)
	}
	if snap["version"] != float64(1) || snap["operationId"] != f.sched {
		t.Fatalf("unexpected snapshot header: %+v", snap)
	}
	if agents, _ := snap["agentIds"].([]any); !slices.Equal(agents, []any{"octogee-ann-coach"}) {
		t.Fatalf("unexpected snapshot agentIds: %+v", snap["agentIds"])
	}
	if jobs, ok := snap["jobs"].([]any); !ok || len(jobs) != 0 {
		t.Fatalf("expected empty jobs array, got %#v", snap["jobs"])
	}
	if scratch, ok := snap["scratch"].([]any); !ok || len(scratch) != 0 {
		t.Fatalf("expected empty scratch array, got %#v", snap["scratch"])
	}
	if afterTr.NativeExport["operatorRecoveredAt"] != float64(f.now) {
		t.Fatalf("expected operatorRecoveredAt=%d, got %#v", f.now, afterTr.NativeExport["operatorRecoveredAt"])
	}
	if afterTr.NativeExport["operatorRecoveredBy"] == "" || afterTr.NativeExport["operatorRecoveredBy"] == nil {
		t.Fatalf("expected operatorRecoveredBy set, got %#v", afterTr.NativeExport["operatorRecoveredBy"])
	}
	if afterTr.NativeExport["operatorRecoveredReason"] != "verified empty schedules" {
		t.Fatalf("expected trimmed operatorRecoveredReason, got %#v", afterTr.NativeExport["operatorRecoveredReason"])
	}

	afterOp := f.getOp()
	if afterOp.NextAttemptAt != nil {
		t.Fatalf("expected nextAttemptAt cleared, got %v", *afterOp.NextAttemptAt)
	}
	if afterOp.LastProgressAt == nil || *afterOp.LastProgressAt != f.now {
		t.Fatalf("expected lastProgressAt=%d, got %v", f.now, afterOp.LastProgressAt)
	}
	if !slices.Contains(f.woken, "journal-operations") {
		t.Fatalf("expected journal-operations loop woken, got %v", f.woken)
	}

	// Verify audit record was written.
	audit, err := f.db.Journal.GetAuditByIdempotencyKey(ctx, "apply-1:recover-missing-schedules:"+f.opID+":"+beforeOp.Revision+":"+beforeTr.Revision)
	f.check(err)
	if audit == nil {
		t.Fatalf("expected audit entry for recover-missing-schedules")
	}
	if audit["status"] != "completed" || audit["why"] != "verified empty schedules" || audit["forced"] != true {
		t.Fatalf("unexpected audit entry: %+v", audit)
	}

	// Idempotent repeat call returns 202 with recovered=false, alreadyPresent=true and no second mutation.
	f.woken = nil
	status, repeatResp := f.post(f.opID, "", `{"reason":"retry","confirmEmptySchedules":true}`, "apply-2")
	if status != http.StatusAccepted || repeatResp["operationId"] != f.opID || repeatResp["recovered"] != false || repeatResp["alreadyPresent"] != true {
		t.Fatalf("expected 202 alreadyPresent=true, got status=%d body=%v", status, repeatResp)
	}
	if againTr := f.getTransfer(); againTr.Revision != afterTr.Revision {
		t.Fatalf("expected no transfer mutation on idempotent repeat")
	}
	if againOp := f.getOp(); againOp.Revision != afterOp.Revision {
		t.Fatalf("expected no operation mutation on idempotent repeat")
	}
}

func TestPostgresRecoverMissingSchedulesMultiAgentAndValidation(t *testing.T) {
	f := newRecoverMissingFixture(t)
	ctx := t.Context()

	// 404 for unknown operation.
	if status, _ := f.post("does-not-exist", "", `{"reason":"ok","confirmEmptySchedules":true}`, ""); status != http.StatusNotFound {
		t.Fatalf("expected 404 for missing op, got %d", status)
	}

	// 400 validation errors.
	badBodies := []string{
		`not-json`,
		`[]`,
		`{"reason":"","confirmEmptySchedules":true}`,
		`{"reason":"   ","confirmEmptySchedules":true}`,
		`{"confirmEmptySchedules":true}`,
		`{"reason":"ok"}`,
		`{"reason":"ok","confirmEmptySchedules":false}`,
		`{"reason":"ok","confirmEmptySchedules":"true"}`,
	}
	for _, body := range badBodies {
		status, _ := f.post(f.opID, "", body, "")
		if status != http.StatusBadRequest {
			t.Fatalf("body=%s expected 400, got %d", body, status)
		}
	}

	// Multiple owned agents (coach + project coach) succeed.
	tr := f.getTransfer()
	f.check(f.db.ScheduleTransfers.Patch(ctx, f.uid, f.migID, map[string]any{
		"nativeExport": map[string]any{
			"operationId": f.sched,
			"agentIds":    []any{"octogee-ann-coach", "octogee-ann-proj-app-coach"},
		},
	}, tr.Revision))
	status, resp := f.post(f.opID, "", `{"reason":"verified empty","confirmEmptySchedules":true}`, "multi-1")
	if status != http.StatusAccepted || resp["recovered"] != true {
		t.Fatalf("expected multi-agent recovery 202, got status=%d body=%v", status, resp)
	}
	snap := f.getTransfer().NativeExport["snapshot"].(map[string]any)
	agents, _ := snap["agentIds"].([]any)
	if !slices.Equal(agents, []any{"octogee-ann-coach", "octogee-ann-proj-app-coach"}) {
		t.Fatalf("unexpected multi-agent snapshot agentIds: %+v", agents)
	}
}

func TestPostgresRecoverMissingSchedulesPreconditions(t *testing.T) {
	cases := []struct {
		name     string
		wantCode string
		mutate   func(f *recoverMissingFixture)
	}{
		{
			name:     "not migrate-user",
			wantCode: "not-a-move",
			mutate: func(f *recoverMissingFixture) {
				f.opID = "rollout-op-1"
				f.check(f.db.Journal.CreateOperation(f.t.Context(), map[string]any{
					"id": f.opID, "kind": "rollout", "status": "running", "createdAt": 1, "startedAt": 1, "steps": []any{},
				}))
			},
		},
		{
			name:     "not running",
			wantCode: "operation-not-running",
			mutate: func(f *recoverMissingFixture) {
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{"status": "succeeded", "completedAt": f.now}, nil))
			},
		},
		{
			name:     "completedAt set",
			wantCode: "operation-not-running",
			mutate: func(f *recoverMissingFixture) {
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{"completedAt": f.now}, nil))
			},
		},
		{
			name:     "not committed",
			wantCode: "move-not-committed",
			mutate: func(f *recoverMissingFixture) {
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{"cutoverCommittedAt": platformstate.Clear}, nil))
			},
		},
		{
			name:     "wrong step name",
			wantCode: "wrong-step",
			mutate: func(f *recoverMissingFixture) {
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{
					"steps": []any{map[string]any{"name": "park-native-computer", "status": "running", "startedAt": 6500}},
				}, nil))
			},
		},
		{
			name:     "wrong step status",
			wantCode: "wrong-step",
			mutate: func(f *recoverMissingFixture) {
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{
					"steps": []any{map[string]any{"name": "restore-schedules", "status": "done", "startedAt": 6500, "completedAt": 6600}},
				}, nil))
			},
		},
		{
			name:     "missing replacedPodUid",
			wantCode: "target-pod-not-replaced",
			mutate: func(f *recoverMissingFixture) {
				op := f.getOp()
				delete(op.Output, "replacedPodUid")
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{"output": op.Output}, nil))
			},
		},
		{
			name:     "missing returnInstance",
			wantCode: "not-a-native-return",
			mutate: func(f *recoverMissingFixture) {
				op := f.getOp()
				delete(op.Output, "returnInstance")
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{"output": op.Output}, nil))
			},
		},
		{
			name:     "missing scheduler migrationId",
			wantCode: "scheduler-migration-missing",
			mutate: func(f *recoverMissingFixture) {
				op := f.getOp()
				delete(op.SchedulerHandoff, "migrationId")
				f.check(f.db.Journal.PatchOperation(f.t.Context(), f.opID, map[string]any{"schedulerHandoff": op.SchedulerHandoff}, nil))
			},
		},
		{
			name:     "missing schedule transfer",
			wantCode: "schedule-transfer-missing",
			mutate: func(f *recoverMissingFixture) {
				op := f.getOp()
				f.opID = "builder-return-gw-ann-g2"
				f.check(f.db.Journal.CreateOperation(f.t.Context(), map[string]any{
					"id": f.opID, "kind": "migrate-user", "status": "running", "createdAt": 1000, "startedAt": 1000,
					"cutoverCommittedAt": 6000, "input": op.Input, "output": op.Output,
					"schedulerHandoff": op.SchedulerHandoff, "steps": op.Steps,
				}))
			},
		},
		{
			name:     "already restored",
			wantCode: "schedule-already-restored",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"restoredTo": f.to, "restoredAt": f.now,
				}, tr.Revision))
			},
		},
		{
			name:     "nativeExport missing",
			wantCode: "native-export-missing",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"nativeExport": platformstate.Clear,
				}, tr.Revision))
			},
		},
		{
			name:     "nativeExport operationId mismatch",
			wantCode: "native-export-mismatch",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"nativeExport": map[string]any{"operationId": "other-sched-id", "agentIds": []any{"octogee-ann-coach"}},
				}, tr.Revision))
			},
		},
		{
			name:     "empty agentIds",
			wantCode: "native-export-agents-invalid",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"nativeExport": map[string]any{"operationId": f.sched, "agentIds": []any{}},
				}, tr.Revision))
			},
		},
		{
			name:     "foreign agentId",
			wantCode: "native-export-agents-invalid",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"nativeExport": map[string]any{"operationId": f.sched, "agentIds": []any{"octogee-ann-coach", "octogee-bob-coach"}},
				}, tr.Revision))
			},
		},
		{
			name:     "missing coach agentId",
			wantCode: "native-export-agents-invalid",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"nativeExport": map[string]any{"operationId": f.sched, "agentIds": []any{"octogee-ann-proj-app-coach"}},
				}, tr.Revision))
			},
		},
		{
			name:     "snapshot already present from NativeStage",
			wantCode: "snapshot-already-present",
			mutate: func(f *recoverMissingFixture) {
				tr := f.getTransfer()
				f.check(f.db.ScheduleTransfers.Patch(f.t.Context(), f.uid, f.migID, map[string]any{
					"nativeExport": map[string]any{
						"operationId": f.sched,
						"agentIds":    []any{"octogee-ann-coach"},
						"snapshot": map[string]any{
							"version":     1,
							"operationId": f.sched,
							"agentIds":    []any{"octogee-ann-coach"},
							"jobs":        []any{},
							"scratch":     []any{},
						},
					},
				}, tr.Revision))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoverMissingFixture(t)
			tc.mutate(f)

			for _, query := range []string{"dryRun=true", ""} {
				status, resp := f.post(f.opID, query, `{"reason":"check","confirmEmptySchedules":true}`, "")
				if status != http.StatusConflict {
					t.Fatalf("query=%q expected 409, got %d body=%v", query, status, resp)
				}
				if resp["code"] != "precondition-failed" {
					t.Fatalf("query=%q expected code=precondition-failed, got %v", query, resp)
				}
				if resp["reasonCode"] != tc.wantCode {
					t.Fatalf("query=%q expected reasonCode=%q, got %v", query, tc.wantCode, resp)
				}
			}
		})
	}
}
