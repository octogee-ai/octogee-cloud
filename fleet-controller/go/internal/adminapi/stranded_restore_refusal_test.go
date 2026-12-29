package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func recordedSteps(steps ...string) []sourceStep {
	var out []sourceStep
	for _, step := range steps {
		status, name, _ := strings.Cut(step, " ")
		out = append(out, sourceStep{name, status})
	}
	return out
}

func TestOnlyOneFlushedFinalCopyProvesTheSource(t *testing.T) {
	flushed := recordedSteps("done quiesce-source", "done flush-source", "failed final-sync-state")
	for _, tc := range []struct {
		name     string
		attempts [][]sourceStep
		want     bool
	}{
		{"the copy failed after the flush", [][]sourceStep{flushed}, true},
		{"an earlier attempt rolled back cleanly", [][]sourceStep{recordedSteps("failed pre-sync-state", "done rollback:unmount-target"), flushed}, true},
		{"later attempts failed before touching the stores", [][]sourceStep{flushed, recordedSteps("failed keys-sync-state")}, true},
		{"no attempt reached the final copy", [][]sourceStep{recordedSteps("done quiesce-source", "failed flush-source")}, false},
		{"an earlier rollback did not finish", [][]sourceStep{recordedSteps("failed pre-sync-state", "failed rollback:unmount-target"), flushed}, false},
		{"the final copy was tried twice", [][]sourceStep{flushed, flushed}, false},
		{"a later attempt left no steps", [][]sourceStep{flushed, nil}, false},
		{"a later attempt got past the key copy", [][]sourceStep{flushed, recordedSteps("done keys-sync-state", "failed pre-sync-state")}, false},
		{"the final copy finished", [][]sourceStep{recordedSteps("done quiesce-source", "done flush-source", "done final-sync-state")}, false},
		{"the source was not flushed", [][]sourceStep{recordedSteps("done quiesce-source", "failed flush-source", "failed final-sync-state")}, false},
		{"no flush is recorded", [][]sourceStep{recordedSteps("done quiesce-source", "done pre-sync-state", "failed final-sync-state")}, false},
		{"the source was never quiesced", [][]sourceStep{recordedSteps("done pre-sync-state", "done flush-source", "failed final-sync-state")}, false},
		{"a step before the flush did not finish", [][]sourceStep{recordedSteps("running quiesce-source", "done flush-source", "failed final-sync-state")}, false},
		{"a step is recorded twice", [][]sourceStep{recordedSteps("done quiesce-source", "done quiesce-source", "done flush-source", "failed final-sync-state")}, false},
		{"a rollback step came before the copy", [][]sourceStep{recordedSteps("done quiesce-source", "done rollback:unmount-target", "done flush-source", "failed final-sync-state")}, false},
	} {
		if got := singleFinalCopy(tc.attempts); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestOnlyARollbackBeforeTheFinalCopyProvesTheSource(t *testing.T) {
	flushFailed := []string{"done quiesce-source", "failed flush-source", "done rollback:unmount-target"}
	closed := recordedSteps(append(slices.Clone(flushFailed), "failed rollback:resume-ingress")...)
	for _, tc := range []struct {
		name                             string
		steps                            []sourceStep
		prior                            [][]sourceStep
		want, unconfirmed, failedQuiesce bool
	}{
		{name: "the ingress did not resume", steps: closed, want: true},
		{name: "the ingress resumed but serving was not recorded", steps: recordedSteps(append(slices.Clone(flushFailed), "done rollback:resume-ingress")...), want: true},
		{name: "the quiesce failed", steps: recordedSteps("failed quiesce-source", "done rollback:unmount-target", "failed rollback:resume-ingress"), want: true, failedQuiesce: true},
		{name: "the target unmount failed", steps: recordedSteps("done quiesce-source", "failed flush-source", "failed rollback:unmount-target"), want: true, unconfirmed: true},
		{name: "an earlier final copy resumed the source", steps: closed, prior: [][]sourceStep{recordedSteps("failed final-sync-state", "done rollback:resume-ingress")}, want: true},
		{name: "an earlier final copy never resumed the source", steps: closed, prior: [][]sourceStep{recordedSteps("failed final-sync-state", "done rollback:unmount-target")}},
		{name: "an earlier rollback step failed", steps: closed, prior: [][]sourceStep{recordedSteps("failed pre-sync-state", "failed rollback:unmount-target")}},
		{name: "no steps", steps: nil},
		{name: "the final copy failed", steps: recordedSteps("done quiesce-source", "done flush-source", "failed final-sync-state", "done rollback:unmount-target", "failed rollback:resume-ingress")},
		{name: "the source was never quiesced", steps: recordedSteps("failed flush-source", "done rollback:unmount-target", "failed rollback:resume-ingress")},
		{name: "nothing failed before the rollback", steps: recordedSteps("done quiesce-source", "done flush-source", "done rollback:unmount-target", "failed rollback:resume-ingress")},
		{name: "an earlier step did not finish", steps: recordedSteps("running pre-sync-state", "done quiesce-source", "failed flush-source", "done rollback:unmount-target", "failed rollback:resume-ingress")},
		{name: "a cutover was reversed", steps: recordedSteps("done quiesce-source", "done rollback:cutover-firestore", "failed flush-source", "done rollback:unmount-target", "failed rollback:resume-ingress")},
		{name: "a step repeats", steps: recordedSteps("done quiesce-source", "done quiesce-source", "failed flush-source", "done rollback:unmount-target", "failed rollback:resume-ingress")},
		{name: "the rollback stopped before the ingress", steps: recordedSteps(flushFailed...)},
		{name: "the ingress is still resuming", steps: recordedSteps(append(slices.Clone(flushFailed), "running rollback:resume-ingress")...)},
		{name: "the target unmount is still running", steps: recordedSteps("done quiesce-source", "failed flush-source", "running rollback:unmount-target")},
		{name: "the ingress resumed after a failed unmount", steps: recordedSteps("done quiesce-source", "failed flush-source", "failed rollback:unmount-target", "done rollback:resume-ingress")},
	} {
		s := &sourceRecovery{}
		if got := s.rollbackShape(tc.steps, tc.prior); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		} else if got && (s.unconfirmed != tc.unconfirmed || s.failedQuiesce != tc.failedQuiesce) {
			t.Errorf("%s: unconfirmed unmount %v, failed quiesce %v", tc.name, s.unconfirmed, s.failedQuiesce)
		}
	}
}

type strandedFixture struct {
	*placementFixture
	uid, slug, from, to, move string
	calls                     []string
	unmount                   func() (placementRow, error)
}

func strandedMove(t *testing.T, db *platformstate.Store, slug string, op placementRow) *strandedFixture {
	t.Helper()
	f := &strandedFixture{placementFixture: &placementFixture{t: t, db: db, now: 9_000_000}, uid: "uid-" + slug, slug: slug, from: "shared-from" + slug, to: "shared-to" + slug, move: "move-" + slug}
	f.root(f.from, nil)
	f.root(f.to, nil)
	f.user(f.uid, slug, f.from, nil)
	f.check(db.Gateways.PatchAssignment(t.Context(), f.from, f.uid, placementRow{"state": "quiescing", "updatedByOperationId": f.move, "updatedAt": 2}, nil))
	row := placementRow{"kind": "migrate-user", "status": "failed", "createdAt": 1, "startedAt": 10, "completedAt": 20, "inputUid": f.uid, "input": f.input(nil),
		"steps": journalSteps("done quiesce-source", "failed flush-source", "done rollback:unmount-target", "failed rollback:resume-ingress")}
	for key, value := range op {
		if key == "input" {
			value = f.input(value.(placementRow))
		}
		if value == nil {
			delete(row, key)
			continue
		}
		row[key] = value
	}
	f.operation(f.move, row)
	return f
}

func (f *strandedFixture) input(change placementRow) placementRow {
	in := placementRow{"uid": f.uid, "userSlug": f.slug, "fromGatewayId": f.from, "toGatewayId": f.to}
	maps.Copy(in, change)
	return in
}

func journalSteps(steps ...string) []any {
	var out []any
	for _, step := range recordedSteps(steps...) {
		out = append(out, placementRow{"name": step.name, "status": step.status})
	}
	return out
}

func (f *strandedFixture) restore() (int, placementRow) {
	f.t.Helper()
	server := NewServer(ServerDeps{Store: f.db, Now: func() time.Time { return time.UnixMilli(f.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
		StrandedSourceRPC: func(_ context.Context, id, migration, slug, action string, _ map[string]any) (map[string]any, error) {
			f.calls = append(f.calls, action+" "+id)
			ack := placementRow{"migrationId": migration, "slug": slug, "imported": false, "resumed": true}
			if action == "unmount" && f.unmount != nil {
				reply, err := f.unmount()
				if err != nil {
					return nil, err
				}
				maps.Copy(ack, reply)
			}
			return ack, nil
		}})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin/users/"+f.uid+"/restore-serving", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(w, req)
	var body placementRow
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func (f *strandedFixture) state() []any {
	f.t.Helper()
	ctx := f.t.Context()
	user, err := f.db.Users.Get(ctx, f.uid)
	f.check(err)
	assignments, err := f.db.Gateways.ListAssignmentsForUID(ctx, f.uid)
	f.check(err)
	op, err := f.db.Journal.GetOperation(ctx, f.move)
	f.check(err)
	return []any{user, assignments, op}
}

func TestPostgresStrandedSourceRestoreRefusesWhatItCannotProve(t *testing.T) {
	db := postgresAdminFixture(t)
	assignment := func(patch placementRow) func(*strandedFixture) {
		return func(f *strandedFixture) {
			f.check(f.db.Gateways.PatchAssignment(f.t.Context(), f.from, f.uid, patch, nil))
		}
	}
	sourceRoot := func(status string) func(*strandedFixture) {
		return func(f *strandedFixture) {
			f.check(f.db.Gateways.PatchRoot(f.t.Context(), f.from, placementRow{"desiredStatus": status}, nil))
		}
	}
	userPatch := func(patch placementRow) func(*strandedFixture) {
		return func(f *strandedFixture) { f.check(f.db.Users.Patch(f.t.Context(), f.uid, patch, nil)) }
	}
	fence := func(name string, value placementRow) func(*strandedFixture) {
		return func(f *strandedFixture) {
			f.check(f.db.Users.SetFence(f.t.Context(), f.uid, name, value, "absent"))
		}
	}
	const notStranded, notProven, changed, inFlight = "source-not-stranded", "rollback-not-proven", "fleet-state-changed", "migration-in-flight"
	const wrongMove, unproven, noAttempt = "operation does not move this user from the source", "move journal does not prove an intact source", "failed move attempt not proven"
	for i, tc := range []struct {
		name, reasonCode, message string
		op                        placementRow
		change                    func(*strandedFixture)
	}{
		{"the user serves", notStranded, "no quiescing assignment", nil, assignment(placementRow{"state": "serving"})},
		{"the assignment names no operation", notStranded, "names no operation", nil, assignment(placementRow{"updatedByOperationId": nil})},
		{"the operation is not a move", notStranded, wrongMove, placementRow{"kind": "restart-gateway"}, nil},
		{"the move is for another user", notStranded, wrongMove, placementRow{"input": placementRow{"uid": "uid-other"}}, nil},
		{"the move names another slug", notStranded, wrongMove, placementRow{"input": placementRow{"userSlug": "other"}}, nil},
		{"the move left another gateway", notStranded, wrongMove, placementRow{"input": placementRow{"fromGatewayId": "shared-other"}}, nil},
		{"the move names no target", notStranded, wrongMove, placementRow{"input": placementRow{"toGatewayId": ""}}, nil},
		{"the move is running", inFlight, "migration is active", placementRow{"status": "running", "completedAt": nil}, nil},
		{"the move is pending again", inFlight, "migration is active", placementRow{"status": "pending", "startedAt": nil, "completedAt": nil}, nil},
		{"another operation for the user is pending", inFlight, "another operation is active", nil, func(f *strandedFixture) {
			f.operation("other-"+f.slug, placementRow{"kind": "migrate-user", "status": "pending", "createdAt": 1, "inputUid": f.uid, "input": f.input(nil)})
		}},
		{"an operation on the source is running", inFlight, "another operation is active", nil, func(f *strandedFixture) {
			f.operation("restart-"+f.slug, placementRow{"kind": "restart-gateway", "status": "running", "createdAt": 1, "input": placementRow{"gatewayId": f.from}})
		}},
		{"the move left the journal", notProven, "does not name a journal operation", nil, assignment(placementRow{"updatedByOperationId": "gone"})},
		{"the move succeeded", notProven, noAttempt, placementRow{"status": "succeeded"}, nil},
		{"the move records no start", notProven, noAttempt, placementRow{"startedAt": nil}, nil},
		{"the cutover committed", notProven, unproven, placementRow{"cutoverCommittedAt": 15}, nil},
		{"the move holds forward state", notProven, unproven, placementRow{"userMigrationV2": placementRow{"phase": "sourceQuiesced"}}, nil},
		{"the move holds a source transfer", notProven, unproven, placementRow{"sourceTransferExecution": placementRow{"attempt": 1}}, nil},
		{"a cancellation is pending", notProven, unproven, placementRow{"cancellationRequestedAt": 15}, nil},
		{"the move only recovers its source", notProven, unproven, placementRow{"input": placementRow{"recoverSourceOnly": true}}, nil},
		{"the assignment waits for a forward recovery", notProven, unproven, nil, assignment(placementRow{"sharedSurgeForwardRecovery": placementRow{"operationId": "op", "targetPodUid": "pod-1", "receivingPodUid": "pod-1"}})},
		{"the steps do not prove a rollback", notProven, unproven, placementRow{"steps": []any{}}, nil},
		{"an earlier attempt has no steps", notProven, unproven, placementRow{"attempts": 2, "attemptHistory": []any{placementRow{"attempt": 1, "startedAt": 5}}}, nil},
		{"the source is retired", "source-gateway-retired", "retired or absent", nil, sourceRoot("retired")},
		{"the source is paused", "source-gateway-paused", "paused", nil, sourceRoot("paused")},
		{"the account is suspended", "account-not-active", "account inactive", nil, userPatch(placementRow{"accountLifecycle": placementRow{"status": "suspended", "suspendedAt": 5}})},
		{"the account is being erased", "account-not-active", "account inactive", nil, userPatch(placementRow{"accountLifecycle": placementRow{"status": "erasing", "deletionId": "del-1"}})},
		{"the user also holds the target", changed, "exactly one source assignment", nil, func(f *strandedFixture) { f.assignment(f.to, f.uid, f.slug, "migrating", 1) }},
		{"the user has no gateway", changed, "no longer matches", nil, func(f *strandedFixture) {
			f.check(f.db.Users.SetGatewayMirror(f.t.Context(), f.uid, nil, nil))
		}},
		{"a restore is unresolved", changed, "unresolved restore", nil, fence("restoreFence", placementRow{"operationId": "restore-1"})},
		{"another move fences the user", changed, "unresolved restore", nil, fence("migration", placementRow{"operationId": "another", "state": "moving", "startedAt": 10})},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := strandedMove(t, db, "case"+string(rune('a'+i/26))+string(rune('a'+i%26)), tc.op)
			if tc.change != nil {
				tc.change(f)
			}
			before := f.state()
			status, body := f.restore()
			if status != 409 || body["code"] != "precondition-failed" || body["reasonCode"] != tc.reasonCode || !strings.Contains(asString(body["error"]), tc.message) {
				t.Errorf("got %d %v, want %s %q", status, body, tc.reasonCode, tc.message)
			}
			if len(f.calls) != 0 || !reflect.DeepEqual(f.state(), before) {
				t.Errorf("a refused restore called %v or changed stored state", f.calls)
			}
		})
	}
	t.Run("a proven source serves again", func(t *testing.T) {
		f := strandedMove(t, db, "proven", nil)
		if status, body := f.restore(); status != 200 || !slices.Equal(f.calls, []string{"resume " + f.from}) {
			t.Fatalf("%d %v after %v", status, body, f.calls)
		}
		if a, err := db.Gateways.GetAssignment(t.Context(), f.from, f.uid); err != nil || a.State != "serving" {
			t.Fatalf("assignment %+v %v", a, err)
		}
	})
}

func TestPostgresPendingFinalCopyRestoreRefusesAChangedHandoff(t *testing.T) {
	db := postgresAdminFixture(t)
	for i, tc := range []struct {
		name, reasonCode string
		handoff, forward placementRow
		target           placementRow
		proven           bool
	}{
		{name: "the recorded handoff still holds", proven: true},
		{name: "the source was not flushed", forward: placementRow{"phase": "source-quiesced"}},
		{name: "the source epoch moved on", forward: placementRow{"sourceEpoch": 2}},
		{name: "the record has another version", forward: placementRow{"schemaVersion": 2}},
		{name: "the source is being reconciled", forward: placementRow{"sourceReconcile": placementRow{"phase": "started"}}},
		{name: "the target import is held", forward: placementRow{"sharedTargetImportHold": placementRow{"podUid": "pod-1"}}},
		{name: "the handoff is for another user", handoff: placementRow{"uid": "uid-other"}},
		{name: "the handoff goes to another gateway", handoff: placementRow{"toGatewayId": "shared-other"}},
		{name: "the handoff passed the cutover", handoff: placementRow{"stageAfterCutover": "restore"}},
		{name: "the target still reports the user", reasonCode: "fleet-state-changed", target: placementRow{"mountedCustomers": []any{"finaluser"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slug := "final" + string(rune('a'+i))
			if tc.target != nil {
				slug = "finaluser"
			}
			forward := placementRow{"phase": "source-flushed", "schemaVersion": 1, "sourceEpoch": 1}
			maps.Copy(forward, tc.forward)
			handoff := placementRow{"uid": "uid-" + slug, "slug": slug, "fromGatewayId": "shared-from" + slug, "toGatewayId": "shared-to" + slug, "forwardRecovery": forward}
			maps.Copy(handoff, tc.handoff)
			f := strandedMove(t, db, slug, placementRow{"status": "pending", "startedAt": nil, "completedAt": nil, "steps": []any{}, "schedulerHandoff": handoff,
				"attemptHistory": []any{placementRow{"attempt": 1, "startedAt": 5, "steps": journalSteps("done quiesce-source", "done flush-source", "failed final-sync-state")}}})
			heartbeat := f.ready()
			maps.Copy(heartbeat, tc.target)
			f.runtime(f.to, heartbeat, nil)
			before := f.state()
			status, body := f.restore()
			if tc.proven {
				if len(f.calls) == 0 {
					t.Fatalf("a proven final copy was refused: %d %v", status, body)
				}
				return
			}
			reason := tc.reasonCode
			if reason == "" {
				reason = "rollback-not-proven"
			}
			if status != 409 || body["reasonCode"] != reason || len(f.calls) != 0 || !reflect.DeepEqual(f.state(), before) {
				t.Fatalf("got %d %v after %v", status, body, f.calls)
			}
		})
	}
}

func TestPostgresStrandedSourceWaitsUntilTheTargetLetsGo(t *testing.T) {
	db := postgresAdminFixture(t)
	for i, tc := range []struct {
		name       string
		heartbeat  func(*strandedFixture) placementRow
		reply      placementRow
		lost       error
		status     int
		reasonCode string
	}{
		{name: "the target unmounts and reports nothing", status: 200, reply: placementRow{"unmounted": true}},
		{name: "the target had already unmounted", status: 200, reply: placementRow{"unmounted": false}},
		{name: "the target still reports the user mounted", status: 409, reasonCode: "fleet-state-changed", reply: placementRow{"unmounted": true},
			heartbeat: func(f *strandedFixture) placementRow { return placementRow{"mountedCustomers": []any{"other", f.slug}} }},
		{name: "the target still reports the user arriving", status: 409, reasonCode: "fleet-state-changed", reply: placementRow{"unmounted": true},
			heartbeat: func(f *strandedFixture) placementRow { return placementRow{"migratingIn": []any{f.slug}} }},
		{name: "the target's last report is too old", status: 409, reasonCode: "rollback-not-proven", reply: placementRow{"unmounted": true},
			heartbeat: func(f *strandedFixture) placementRow { return placementRow{"lastHeartbeatAt": f.now - 180_001} }},
		{name: "the target does not say whether it unmounted", status: 503},
		{name: "the target refuses the unmount", status: 502, lost: &surge.SchedulerError{Status: 409}},
		{name: "the target cannot be reached", status: 503, lost: errors.New("connection refused")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := strandedMove(t, db, "target"+string(rune('a'+i)), placementRow{"steps": journalSteps("done quiesce-source", "failed flush-source", "failed rollback:unmount-target")})
			heartbeat := f.ready()
			if tc.heartbeat != nil {
				maps.Copy(heartbeat, tc.heartbeat(f))
			}
			f.runtime(f.to, heartbeat, nil)
			f.unmount = func() (placementRow, error) { return tc.reply, tc.lost }
			before := f.state()
			status, body := f.restore()
			if status != tc.status || asString(body["reasonCode"]) != tc.reasonCode || status >= 500 && body["code"] != "target-discard-failed" {
				t.Fatalf("got %d %v", status, body)
			}
			calls := []string{"abort-rsync-import " + f.to, "abort-rsync-import " + f.to, "abort-rsync-import " + f.to, "unmount " + f.to}
			if status == 200 {
				calls = append(calls, "resume "+f.from)
			}
			if !slices.Equal(f.calls, calls) {
				t.Errorf("got calls %v, want %v", f.calls, calls)
			}
			if status != 200 && !reflect.DeepEqual(f.state(), before) {
				t.Error("the source changed before the target let go")
			}
		})
	}
}
