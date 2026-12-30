package migration

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const (
	readQueued     = "queued"
	readRetry      = "queued retry"
	readPreparing  = "preparing"
	readQuiescing  = "quiescing"
	readRemoving   = "removing schedules"
	readFinal      = "final sync"
	readRollback   = "rolling back a blocked snapshot"
	readRestoring  = "restoring schedules"
	readUnmounting = "unmounting the source"
)

var (
	readStages   = []string{readQueued, readRetry, readPreparing, readQuiescing, readRemoving, readFinal, readRollback, readRestoring, readUnmounting}
	readTransfer = []string{readRemoving, readFinal, readRollback, readRestoring, readUnmounting}
)

func readMoveStep(name, status string, at int64) map[string]any {
	step := map[string]any{"name": name, "status": status, "startedAt": at}
	if status != "running" {
		step["completedAt"] = at
	}
	return step
}

func readMoveSteps(done []string, last map[string]any) []any {
	var steps []any
	for _, name := range done {
		steps = append(steps, readMoveStep(name, "done", 101))
	}
	return append(steps, last)
}

func (f *sharedCutoverFixture) readMovePatch(t *testing.T, m sharedCutoverMove, patch map[string]any) {
	t.Helper()
	sharedCutoverCheck(t, f.db.Journal.PatchOperation(f.ctx, m.in.OperationID, patch, nil))
}

func (f *sharedCutoverFixture) readMoveQueuedRetry(t *testing.T, m sharedCutoverMove) {
	t.Helper()
	ctx, db := f.ctx, f.db
	msg := "expected exactly one ready pod for transport=" + m.in.From + "; found 0"
	history := []any{map[string]any{"attempt": 1, "startedAt": 101, "completedAt": 102, "classification": "transient", "error": msg, "steps": []any{map[string]any{"name": keysStep, "status": "failed", "error": msg}}}}
	h := map[string]any{"migrationId": m.in.MigrationID + ":scheduler:1:claim:101", "fromGatewayId": m.in.From, "toGatewayId": m.in.To, "uid": m.in.UID, "slug": m.in.Slug, "scheduleTransfer": true}
	sharedCutoverCheck(t, db.Users.SetFence(ctx, m.in.UID, "migration", map[string]any{"operationId": m.in.OperationID, "state": "preparing", "phase": "preparing", "startedAt": 101}, "absent"))
	f.readMovePatch(t, m, map[string]any{"schedulerHandoff": h, "schedulerHandoffReleased": false, "attempts": 1, "firstStartedAt": 101, "attemptHistory": history})
	sharedCutoverCheck(t, ReconcileSchedulerHolds(ctx, db, time.Now))
	op, err := db.Journal.GetOperation(ctx, m.in.OperationID)
	sharedCutoverCheck(t, err)
	if op.SchedulerHandoffReleased == nil || !*op.SchedulerHandoffReleased || op.SchedulerHandoffReleasedAt == nil {
		t.Fatalf("queued handoff not released: %+v", op)
	}
}

func (f *sharedCutoverFixture) readMoveAt(t *testing.T, stage string) sharedCutoverMove {
	t.Helper()
	m := f.readMoveBuild(t, stage)
	f.reloadMoveOperation(t, &m)
	return m
}

func (f *sharedCutoverFixture) readMoveBuild(t *testing.T, stage string) sharedCutoverMove {
	t.Helper()
	ctx, db := f.ctx, f.db
	f.next++
	n := f.next
	from, to := fmt.Sprintf("shared-r%ds", n), fmt.Sprintf("shared-r%dt", n)
	uid, slug := fmt.Sprintf("read-user-%d", n), fmt.Sprintf("read%d", n)
	f.sharedCutoverGateway(t, from)
	f.sharedCutoverGateway(t, to)
	f.sharedCutoverUser(t, uid, slug, from)
	epoch := 0
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("%08x-5678-5678-5678-123456789012", n), Schema: fmt.Sprintf("agent_read_%d", n), RecordedAt: 100}
	sharedCutoverCheck(t, db.AgentStores.Put(ctx, uid, store))
	opID, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "origin": "operator", "createdBy": "fixture", "createdAt": 100, "inputUid": uid, "gatewayId": to, "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
	sharedCutoverCheck(t, err)
	m := sharedCutoverMove{in: HandoffRequest{UID: uid, Slug: slug, OperationID: opID, MigrationID: "mig-" + opID, From: from, To: to, FromRelease: 1, ToRelease: 1}, store: store, other: fmt.Sprintf("read-other-%d", n), otherSlug: fmt.Sprintf("readother%d", n)}
	switch stage {
	case readQueued:
		return m
	case readRetry:
		f.readMoveQueuedRetry(t, m)
		return m
	}
	auth, err := ReadSourceAuthority(ctx, db, from)
	sharedCutoverCheck(t, err)
	m.in.Anchors, err = auth.Anchors()
	sharedCutoverCheck(t, err)
	m.in.ClaimStartedAt = 101
	h := map[string]any{"migrationId": m.in.MigrationID + ":scheduler:1:claim:101", "uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": to, "scheduleTransfer": true}
	output := map[string]any{"sharedMoveVersion": "1", "identity": "fixture-identity", "targetEndpoint": map[string]any{"name": "target-pod", "uid": "target-pod-uid"}, "sourcePodUid": "source-pod-uid"}
	sharedCutoverCheck(t, db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": opID, "state": "preparing", "phase": "preparing", "startedAt": 101}, "absent"); err != nil {
			return err
		}
		return tx.Journal.PatchOperation(ctx, opID, map[string]any{"status": "running", "startedAt": 101, "firstStartedAt": 101, "lastProgressAt": 101, "nextAttemptAt": platformstate.Clear, "output": output, "schedulerHandoff": h, "schedulerHandoffReleased": false, "steps": readMoveSteps(nil, readMoveStep(keysStep, "running", 101))}, &platformstate.OperationFence{Statuses: []string{"pending"}, HasStartedAt: true})
	}))
	if stage == readPreparing {
		return m
	}
	sharedCutoverCheck(t, db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Users.SetFence(ctx, uid, "migration", map[string]any{"state": "moving", "phase": "transferring", "operationId": opID, "startedAt": 101}, nil); err != nil {
			return err
		}
		if err := tx.Gateways.PatchAssignment(ctx, from, uid, map[string]any{"state": "quiescing", "updatedByOperationId": opID, "updatedAt": 102}, &platformstate.GatewayAssignmentFence{Epoch: &epoch, States: []string{"serving"}}); err != nil {
			return err
		}
		return tx.Journal.PatchOperation(ctx, opID, map[string]any{"lastProgressAt": 102, "steps": readMoveSteps([]string{keysStep, preStep, drainStep}, readMoveStep(stopStep, "running", 102))}, nil)
	}))
	if stage == readQuiescing {
		return m
	}
	snapshot := platformstate.ScheduleTransfer{UID: uid, MigrationID: m.in.MigrationID, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: 102, Records: []any{map[string]any{"sourceJobId": "job", "agentId": store.AgentID, "job": map[string]any{"name": "test"}}}, Skipped: []any{}}
	done := []string{keysStep, preStep, drainStep, stopStep}
	if stage == readRollback {
		snapshot.Skipped = []any{map[string]any{"jobId": "job-2", "name": "nightly", "reason": "host exec payload"}}
		sharedCutoverCheck(t, db.ScheduleTransfers.Create(ctx, snapshot))
		failed := readMoveStep(stopStep, "failed", 102)
		failed["error"] = "incomplete schedule snapshot: host execution"
		f.readMovePatch(t, m, map[string]any{"steps": append(readMoveSteps([]string{keysStep, preStep}, readMoveStep(drainStep, "done", 101)), failed, readMoveStep(revertStep, "running", 102))})
		return m
	}
	sharedCutoverCheck(t, db.ScheduleTransfers.Create(ctx, snapshot))
	f.readMovePatch(t, m, map[string]any{"steps": readMoveSteps(done, readMoveStep(removeStep, "running", 102))})
	if stage == readRemoving {
		return m
	}
	h["forwardRecovery"] = map[string]any{"schemaVersion": float64(1), "phase": "source-flushed", "sourceEpoch": float64(0)}
	done = append(done, removeStep, flushStep)
	f.readMovePatch(t, m, map[string]any{"schedulerHandoff": h, "schedulerHandoffReleased": false, "steps": readMoveSteps(done, readMoveStep(finalStep, "running", 103))})
	if stage == readFinal {
		return m
	}
	f.completeTransferTasks(t, m.in)
	f.reloadMoveOperation(t, &m)
	sharedCutoverCheck(t, CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, m.op.Revision))
	done = append(done, finalStep)
	f.readMovePatch(t, m, map[string]any{"steps": readMoveSteps(done, readMoveStep(restoreStep, "running", 105))})
	if stage == readRestoring {
		return m
	}
	tr, err := db.ScheduleTransfers.Get(ctx, uid, m.in.MigrationID)
	sharedCutoverCheck(t, err)
	sharedCutoverCheck(t, db.ScheduleTransfers.Patch(ctx, uid, m.in.MigrationID, map[string]any{"restoreAttemptedTo": to, "restoreAttemptedAt": 106, "restoreFailures": []any{}, "restoredTo": to, "restoredAt": 106}, tr.Revision))
	done = append(done, restoreStep)
	f.readMovePatch(t, m, map[string]any{"steps": readMoveSteps(done, readMoveStep(cleanupStep, "running", 106))})
	return m
}

func readMoveHolder(m sharedCutoverMove) string {
	if m.op.CutoverCommittedAt != nil {
		return m.in.To
	}
	return m.in.From
}

func TestPostgresReadMoveAcceptsEveryStageOfASharedMove(t *testing.T) {
	f := sharedCutoverDB(t)
	for _, stage := range readStages {
		t.Run(stage, func(t *testing.T) {
			m := f.readMoveAt(t, stage)
			var state MoveState
			sharedCutoverCheck(t, f.db.Transaction(f.ctx, platformstate.TransactionOptions{Label: "fixture", ReadOnly: true}, func(tx *platformstate.Store) error {
				var err error
				state, err = ReadMove(f.ctx, tx, m.op)
				return err
			}))
			if state.QueuedRetry != (stage == readRetry) || state.Request.From != m.in.From || state.Request.To != m.in.To || len(state.Request.Anchors) != 1 {
				t.Fatalf("state %+v", state.Request)
			}
			if wantTransfer := slices.Contains(readTransfer, stage); (state.Transfer != nil) != wantTransfer {
				t.Fatalf("transfer %+v", state.Transfer)
			}
		})
	}
}

type readMoveCase struct {
	name   string
	stages []string
	want   string
	at     map[string]string
	stale  bool
	change func(*testing.T, *sharedCutoverMove)
}

func TestPostgresReadMoveRefusesSharedMoveStates(t *testing.T) {
	f := sharedCutoverDB(t)
	ctx, db := f.ctx, f.db
	const (
		scope          = "migration scope changed"
		unavailable    = "shared target unavailable"
		anchorUnusable = "source recovery assignment is unavailable"
		anchorCustody  = "source recovery PostgreSQL anchor custody changed"
		anchorShared   = "source recovery PostgreSQL anchor ownership is ambiguous"
		roster         = "source recovery PostgreSQL roster is incomplete"
		badSnapshot    = "invalid scheduler snapshot"
		badSkip        = "incomplete schedule snapshot: invalid skip receipt"
		hostExec       = "incomplete schedule snapshot: host execution"
	)
	patchOp := func(patch map[string]any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) { f.readMovePatch(t, *m, patch) }
	}
	patchInput := func(key, value string) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			input := maps.Clone(m.op.Input)
			input[key] = value
			f.readMovePatch(t, *m, map[string]any{"input": input})
		}
	}
	patchHandoff := func(key string, value any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			h := maps.Clone(m.op.SchedulerHandoff)
			h[key] = value
			f.readMovePatch(t, *m, map[string]any{"schedulerHandoff": h})
		}
	}
	patchHistory := func(key string, value any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			entry := maps.Clone(m.op.AttemptHistory[0].(map[string]any))
			entry[key] = value
			f.readMovePatch(t, *m, map[string]any{"attemptHistory": []any{entry}})
		}
	}
	patchUser := func(patch map[string]any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Users.Patch(ctx, m.in.UID, patch, nil))
		}
	}
	setFence := func(name string, value func(*testing.T, *sharedCutoverMove) any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Users.SetFence(ctx, m.in.UID, name, value(t, m), nil))
		}
	}
	marker := func(change map[string]any) func(*testing.T, *sharedCutoverMove) any {
		return func(t *testing.T, m *sharedCutoverMove) any {
			u, err := db.Users.Get(ctx, m.in.UID)
			sharedCutoverCheck(t, err)
			next := maps.Clone(u.Fences.Migration)
			if next == nil {
				next = map[string]any{}
			}
			maps.Copy(next, change)
			return next
		}
	}
	fixed := func(value any) func(*testing.T, *sharedCutoverMove) any {
		return func(*testing.T, *sharedCutoverMove) any { return value }
	}
	patchHeld := func(patch map[string]any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.PatchAssignment(ctx, readMoveHolder(*m), m.in.UID, patch, nil))
		}
	}
	exec := func(sql string, args ...func(*sharedCutoverMove) any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			values := make([]any, len(args))
			for i, arg := range args {
				values[i] = arg(m)
			}
			f.sharedCutoverExec(t, sql, values...)
		}
	}
	refused := func(code string, statements ...string) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			for _, sql := range statements {
				_, err := f.pool.Exec(ctx, strings.ReplaceAll(sql, "$schema", f.schema), m.in.UID, m.in.To)
				var pgErr *pgconn.PgError
				if !errors.As(err, &pgErr) || pgErr.Code != code {
					t.Fatalf("%s: error %v, want SQLSTATE %s", sql, err, code)
				}
			}
		}
	}
	uidArg := func(m *sharedCutoverMove) any { return m.in.UID }
	opArg := func(m *sharedCutoverMove) any { return m.in.OperationID }
	patchRoot := func(which string, patch map[string]any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			id := m.in.To
			if which == "source" {
				id = m.in.From
			}
			sharedCutoverCheck(t, db.Gateways.PatchRoot(ctx, id, patch, nil))
		}
	}
	rootID := func(m *sharedCutoverMove, which string) string {
		if which == "source" {
			return m.in.From
		}
		return m.in.To
	}
	lease := func(status string, extra map[string]any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			l := map[string]any{"leaseId": "5b0c7f0e-3c1d-4f7a-9d55-1f6c2b9a7e01", "generation": 1, "status": status, "lastActiveAt": 103}
			maps.Copy(l, extra)
			sharedCutoverCheck(t, db.Users.SetActivationLease(ctx, m.in.UID, l, platformstate.ActivationLeaseFence{}))
		}
	}
	targetUser := func(t *testing.T, m *sharedCutoverMove) {
		f.sharedCutoverUser(t, m.other, m.otherSlug, m.in.To)
	}
	putStore := func(change func(*sharedCutoverMove, *platformstate.AgentStoreRecord)) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			rows, err := db.AgentStores.List(ctx, m.in.UID)
			sharedCutoverCheck(t, err)
			s := rows[0]
			change(m, &s)
			sharedCutoverCheck(t, db.AgentStores.Put(ctx, m.in.UID, s))
		}
	}
	addStore := func(agent, storeID, schema string) func(*testing.T, *sharedCutoverMove) {
		return putStore(func(m *sharedCutoverMove, s *platformstate.AgentStoreRecord) {
			s.AgentID = strings.ReplaceAll(agent, "SLUG", m.in.Slug)
			if storeID != "" {
				s.StoreID = storeID
			}
			if schema != "" {
				s.Schema = schema
			}
		})
	}
	putTransfer := func(change func(*sharedCutoverMove, *platformstate.ScheduleTransfer)) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			tr, err := db.ScheduleTransfers.Get(ctx, m.in.UID, m.in.MigrationID)
			sharedCutoverCheck(t, err)
			change(m, tr)
			sharedCutoverCheck(t, db.ScheduleTransfers.Put(ctx, *tr))
		}
	}
	records := func(job map[string]any, more ...map[string]any) func(*testing.T, *sharedCutoverMove) {
		return putTransfer(func(m *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
			tr.Records = nil
			for _, r := range append([]map[string]any{job}, more...) {
				r = maps.Clone(r)
				if r["agentId"] == "COACH" {
					r["agentId"] = m.store.AgentID
				}
				if inner, ok := r["job"].(map[string]any); ok && inner["agentId"] == "COACH" {
					inner = maps.Clone(inner)
					inner["agentId"] = m.store.AgentID
					r["job"] = inner
				}
				tr.Records = append(tr.Records, r)
			}
		})
	}
	skipped := func(rows ...map[string]any) func(*testing.T, *sharedCutoverMove) {
		return putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
			tr.Skipped = []any{}
			for _, r := range rows {
				tr.Skipped = append(tr.Skipped, r)
			}
		})
	}
	rollbackSteps := func(change func([]any)) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			steps := make([]any, len(m.op.Steps))
			for i, s := range m.op.Steps {
				steps[i] = maps.Clone(s.(map[string]any))
			}
			change(steps)
			f.readMovePatch(t, *m, map[string]any{"steps": steps})
		}
	}
	moveUserTo := func(gateway func(*testing.T, *sharedCutoverMove) string) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			to := gateway(t, m)
			held := readMoveHolder(*m)
			sharedCutoverCheck(t, db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
				rows, err := tx.Gateways.ListAssignmentsForUID(ctx, m.in.UID)
				if err != nil {
					return err
				}
				a := rows[0]
				a.GatewayID, a.Revision = to, ""
				if err := tx.Gateways.DeleteAssignment(ctx, held, m.in.UID, nil); err != nil {
					return err
				}
				if err := tx.Gateways.CreateAssignment(ctx, a); err != nil {
					return err
				}
				return tx.Users.Patch(ctx, m.in.UID, map[string]any{"gateway": map[string]any{"gatewayId": to, "gatewayAssignedAt": 103}}, nil)
			}))
		}
	}
	third := func(t *testing.T, m *sharedCutoverMove) string {
		id := strings.TrimSuffix(m.in.From, "s") + "x"
		f.sharedCutoverGateway(t, id)
		return id
	}
	unanchored := map[string]string{readRetry: scope}

	var cases []readMoveCase
	add := func(c readMoveCase) { cases = append(cases, c) }

	add(readMoveCase{name: "refuses a deleted operation", want: scope, change: exec("DELETE FROM $schema.operations WHERE id = $1", opArg)})
	add(readMoveCase{name: "refuses an operation without input", want: scope, change: exec("UPDATE $schema.operations SET input = NULL WHERE id = $1", opArg)})
	add(readMoveCase{name: "refuses an operation of another kind", want: scope, change: exec("UPDATE $schema.operations SET kind = 'add-gateway' WHERE id = $1", opArg)})
	add(readMoveCase{name: "refuses a stale operation revision", want: scope, stale: true, change: patchOp(map[string]any{"lastProgressAt": 150})})
	add(readMoveCase{name: "refuses a failed operation", want: scope, change: patchOp(map[string]any{"status": "failed", "completedAt": 150, "error": "stalled"})})
	add(readMoveCase{name: "refuses a superseded operation", want: scope, change: patchOp(map[string]any{"supersededBy": map[string]any{"operationId": "other-op"}})})
	add(readMoveCase{name: "refuses a cancellation request", want: scope, change: patchOp(map[string]any{"cancellationRequestedAt": 150})})
	add(readMoveCase{name: "refuses a source transfer execution", want: scope, change: patchOp(map[string]any{"sourceTransferExecution": map[string]any{"mode": "final"}})})
	add(readMoveCase{name: "refuses a restore attempt", want: scope, change: patchOp(map[string]any{"restoreAttempt": map[string]any{"attempt": 1}})})
	add(readMoveCase{name: "refuses a user migration record", want: scope, change: patchOp(map[string]any{"userMigrationV2": map[string]any{"phase": "copy"}})})
	add(readMoveCase{name: "refuses a lost scheduler handoff", want: scope, change: patchOp(map[string]any{"schedulerHandoffLost": "lost"})})
	add(readMoveCase{name: "refuses a source runtime recovery", want: scope, change: patchOp(map[string]any{"sourceRuntimeRecovery": map[string]any{"state": "requested"}})})

	add(readMoveCase{name: "refuses an input without a uid", want: scope, change: patchInput("uid", "")})
	add(readMoveCase{name: "refuses an input with an invalid slug", want: scope, change: patchInput("userSlug", "Read_Bad")})
	add(readMoveCase{name: "refuses an input moving to its own source", want: scope, change: func(t *testing.T, m *sharedCutoverMove) { patchInput("toGatewayId", m.in.From)(t, m) }})
	add(readMoveCase{name: "refuses an input with an invalid source", want: scope, change: patchInput("fromGatewayId", "Shared_Bad")})
	add(readMoveCase{name: "reads after the database refuses a gateway name outside the pattern", change: refused("23514", "UPDATE $schema.gateways SET gateway_id = 'Shared_Bad' WHERE gateway_id = $2 AND $1 <> ''")})
	add(readMoveCase{name: "refuses an input with an invalid target", want: scope, change: patchInput("toGatewayId", "Shared_Bad")})
	add(readMoveCase{name: "refuses an indexed uid for another user", want: scope, change: patchOp(map[string]any{"inputUid": "read-stranger"})})
	add(readMoveCase{name: "refuses an indexed gateway other than the target", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		f.readMovePatch(t, *m, map[string]any{"gatewayId": m.in.From})
	}})
	add(readMoveCase{name: "reads an operation without the indexed uid and gateway", change: patchOp(map[string]any{"inputUid": platformstate.Clear, "gatewayId": platformstate.Clear})})

	add(readMoveCase{name: "refuses a queued move with a start time", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"startedAt": 150})})
	add(readMoveCase{name: "refuses a queued move with a commit time", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"cutoverCommittedAt": 150})})
	add(readMoveCase{name: "refuses a queued move with output", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"output": map[string]any{"sharedMoveVersion": "1"}})})
	add(readMoveCase{name: "refuses a queued move with steps", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"steps": []any{readMoveStep(keysStep, "running", 150)}})})
	add(readMoveCase{name: "refuses a queued move that already started once", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"firstStartedAt": 99})})
	add(readMoveCase{name: "refuses a queued move holding a scheduler handoff", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"schedulerHandoff": map[string]any{"migrationId": "held"}})})
	add(readMoveCase{name: "refuses a queued move with an unreleased handoff flag", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"schedulerHandoffReleased": false})})
	add(readMoveCase{name: "refuses a queued move with a handoff release time", stages: []string{readQueued}, want: scope, change: patchOp(map[string]any{"schedulerHandoffReleasedAt": 150})})
	add(readMoveCase{name: "refuses a queued retry released without a release time", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"schedulerHandoffReleasedAt": platformstate.Clear})})
	add(readMoveCase{name: "refuses a queued retry with a release time but an unreleased handoff", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"schedulerHandoffReleased": false})})

	add(readMoveCase{name: "refuses a running move with a handoff release time", want: scope, change: patchOp(map[string]any{"schedulerHandoffReleasedAt": 150})})
	add(readMoveCase{name: "refuses a running move with a released handoff", want: scope, change: patchOp(map[string]any{"schedulerHandoffReleased": true})})
	add(readMoveCase{name: "reads a running move without a handoff release flag", change: patchOp(map[string]any{"schedulerHandoffReleased": platformstate.Clear})})
	add(readMoveCase{name: "refuses a running move without a start time", want: scope, change: patchOp(map[string]any{"startedAt": platformstate.Clear})})
	add(readMoveCase{name: "refuses a running move started at zero", want: scope, change: patchOp(map[string]any{"startedAt": 0})})
	add(readMoveCase{name: "refuses a running move without a scheduler handoff", want: scope, change: patchOp(map[string]any{"schedulerHandoff": platformstate.Clear})})
	add(readMoveCase{name: "refuses a running move of another shared version", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		output := maps.Clone(m.op.Output)
		output["sharedMoveVersion"] = "2"
		f.readMovePatch(t, *m, map[string]any{"output": output})
	}})

	add(readMoveCase{name: "refuses a deleted user", want: scope, change: exec("DELETE FROM $schema.users WHERE uid = $1", uidArg)})
	add(readMoveCase{name: "refuses a user without a slug", want: scope, change: exec("UPDATE $schema.users SET admitted = false, slug = NULL WHERE uid = $1", uidArg)})
	add(readMoveCase{name: "refuses a user whose slug changed", want: scope, change: func(t *testing.T, m *sharedCutoverMove) { patchUser(map[string]any{"slug": m.otherSlug})(t, m) }})
	add(readMoveCase{name: "refuses a user without a gateway", want: scope, change: exec("UPDATE $schema.users SET gateway_id = NULL WHERE uid = $1", uidArg)})
	add(readMoveCase{name: "refuses a user whose runtime is provisioning", want: scope, change: patchUser(map[string]any{"openclaw": map[string]any{"status": "provisioning"}})})
	add(readMoveCase{name: "refuses a user with a restore fence", want: scope, change: setFence("restoreFence", fixed(map[string]any{"operationId": "other-op"}))})
	add(readMoveCase{name: "refuses a user with a computer recovery", want: scope, change: setFence("computerRecovery", fixed(map[string]any{"operationId": "other-op"}))})
	add(readMoveCase{name: "refuses a user with a runtime reset", want: scope, change: setFence("runtimeReset", fixed(map[string]any{"operationId": "other-op"}))})
	add(readMoveCase{name: "reads a user whose runtime reset was acknowledged", change: setFence("runtimeReset", fixed(map[string]any{"operationId": "other-op", "status": "acknowledged"}))})
	add(readMoveCase{name: "refuses a suspended account", want: scope, change: patchUser(map[string]any{"accountLifecycle": map[string]any{"status": "suspended", "suspendedAt": 150}})})
	add(readMoveCase{name: "reads an active account", change: patchUser(map[string]any{"accountLifecycle": map[string]any{"status": "active"}})})

	add(readMoveCase{name: "refuses a second assignment for the user", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		id := third(t, m)
		sharedCutoverCheck(t, db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: m.in.UID, Slug: m.in.Slug, Source: "repair", State: "serving", CreatedAt: 103, UpdatedAt: 103}))
	}})
	add(readMoveCase{name: "refuses an assignment under another slug", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		f.sharedCutoverExec(t, "UPDATE $schema.gateway_assignments SET slug = $1 WHERE uid = $2", m.otherSlug, m.in.UID)
	}})
	add(readMoveCase{name: "reads after the database refuses a negative assignment epoch", change: refused("23514", "UPDATE $schema.gateway_assignments SET epoch = -1 WHERE uid = $1 AND $2 <> ''")})
	add(readMoveCase{name: "reads after the database refuses a user mirroring a gateway it is not assigned to", change: refused("23514", "UPDATE $schema.users SET gateway_id = $2 WHERE uid = $1")})
	add(readMoveCase{name: "refuses an assignment in shared forward recovery", want: scope, change: patchHeld(map[string]any{"sharedSurgeForwardRecovery": map[string]any{"phase": "source-flushed"}})})
	add(readMoveCase{name: "refuses a user and assignment moved to a third gateway", stages: []string{readQueued, readRetry, readQuiescing, readRestoring}, want: anchorUnusable, at: unanchored, change: moveUserTo(third)})
	add(readMoveCase{name: "refuses a user and assignment moved to the target before the commit", stages: []string{readQueued, readRetry, readQuiescing}, want: unavailable, at: unanchored, change: moveUserTo(func(_ *testing.T, m *sharedCutoverMove) string { return m.in.To })})
	add(readMoveCase{name: "refuses a user and assignment moved back to the source after the commit", stages: []string{readRestoring}, want: anchorUnusable, change: moveUserTo(func(_ *testing.T, m *sharedCutoverMove) string { return m.in.From })})
	add(readMoveCase{name: "refuses a queued assignment that is quiescing", stages: []string{readQueued, readRetry, readPreparing}, want: scope, at: map[string]string{readQueued: anchorUnusable}, change: patchHeld(map[string]any{"state": "quiescing"})})

	add(readMoveCase{name: "refuses a queued retry whose attempt is not recorded", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"attempts": platformstate.Clear})})
	add(readMoveCase{name: "refuses a queued retry whose handoff names another attempt", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		patchHandoff("migrationId", m.in.MigrationID+":scheduler:2:claim:101")(t, m)
	}})
	add(readMoveCase{name: "refuses a queued retry whose handoff names another user", stages: []string{readRetry}, want: scope, change: patchHandoff("uid", "read-stranger")})
	add(readMoveCase{name: "refuses a queued retry staged after a cutover", stages: []string{readRetry}, want: scope, change: patchHandoff("stageAfterCutover", true)})
	add(readMoveCase{name: "refuses a queued retry with forward recovery", stages: []string{readRetry}, want: scope, change: patchHandoff("forwardRecovery", map[string]any{"schemaVersion": 1})})
	add(readMoveCase{name: "refuses a queued retry that found a ready pod", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		patchHistory("error", "expected exactly one ready pod for transport="+m.in.From+"; found 2")(t, m)
	}})
	add(readMoveCase{name: "refuses a queued retry after a permanent failure", stages: []string{readRetry}, want: scope, change: patchHistory("classification", "permanent")})
	add(readMoveCase{name: "refuses a queued retry that was resumed", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"lastResumedAt": 150})})
	add(readMoveCase{name: "refuses a queued retry that was rolled back", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"rolledBack": true})})
	add(readMoveCase{name: "refuses a queued retry whose fence is waiting", stages: []string{readRetry}, want: scope, change: setFence("migration", marker(map[string]any{"phase": "waiting"}))})
	add(readMoveCase{name: "refuses a queued retry whose fence has no start time", stages: []string{readRetry}, want: scope, change: setFence("migration", marker(map[string]any{"startedAt": 0}))})
	add(readMoveCase{name: "refuses a queued retry whose assignment it already changed", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		patchHeld(map[string]any{"updatedByOperationId": m.in.OperationID})(t, m)
	}})
	add(readMoveCase{name: "reads a queued retry whose assignment another operation changed", stages: []string{readRetry}, change: patchHeld(map[string]any{"updatedByOperationId": "other-op"})})
	retryHistory := func(entries ...map[string]any) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			msg := func(found string) string {
				return "expected exactly one ready pod for transport=" + m.in.From + "; found " + found
			}
			var history []any
			last := int64(101)
			for i, e := range entries {
				found, _ := e["found"].(string)
				entry := map[string]any{"attempt": i + 1, "startedAt": 101, "completedAt": 102, "classification": "transient", "error": msg(found), "steps": []any{map[string]any{"name": keysStep, "status": "failed", "error": msg(found)}}}
				for k, v := range e {
					if k != "found" {
						entry[k] = v
					}
				}
				if v, ok := entry["startedAt"].(int64); ok {
					last = v
				}
				history = append(history, entry)
			}
			attempts := len(entries)
			h := maps.Clone(m.op.SchedulerHandoff)
			h["migrationId"] = fmt.Sprintf("%s:scheduler:%d:claim:%d", m.in.MigrationID, attempts, last)
			f.readMovePatch(t, *m, map[string]any{"attempts": attempts, "attemptHistory": history, "schedulerHandoff": h})
		}
	}
	add(readMoveCase{name: "refuses a queued retry with a completion time", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"completedAt": 150})})
	add(readMoveCase{name: "refuses a queued retry that was resumed once", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"resumeCount": 1})})
	add(readMoveCase{name: "reads a queued retry with a zero resume count", stages: []string{readRetry}, change: patchOp(map[string]any{"resumeCount": 0})})
	add(readMoveCase{name: "refuses a queued retry with a staged handoff", stages: []string{readRetry}, want: scope, change: patchHandoff("stagedAt", 150)})
	add(readMoveCase{name: "refuses a queued retry with a source recovery handoff", stages: []string{readRetry}, want: scope, change: patchHandoff("sourceRecovery", map[string]any{"state": "requested"})})
	add(readMoveCase{name: "refuses a queued retry whose handoff names another slug", stages: []string{readRetry}, want: scope, change: patchHandoff("slug", "stranger")})
	add(readMoveCase{name: "refuses a queued retry whose handoff names another source", stages: []string{readRetry}, want: scope, change: patchHandoff("fromGatewayId", "shared-elsewhere")})
	add(readMoveCase{name: "refuses a queued retry whose handoff names another target", stages: []string{readRetry}, want: scope, change: patchHandoff("toGatewayId", "shared-elsewhere")})
	add(readMoveCase{name: "refuses a queued retry with a source transfer mode", stages: []string{readRetry}, want: scope, change: patchInput("sourceTransferMode", "final")})
	add(readMoveCase{name: "refuses a queued retry with zero attempts", stages: []string{readRetry}, want: scope, change: patchOp(map[string]any{"attempts": 0})})
	add(readMoveCase{name: "refuses a queued retry missing an attempt from its history", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		retryHistory(map[string]any{"found": "0"}, map[string]any{"found": "0"})(t, m)
		entry := maps.Clone(m.op.AttemptHistory[0].(map[string]any))
		entry["attempt"] = 2
		f.readMovePatch(t, *m, map[string]any{"attemptHistory": []any{entry}})
	}})
	add(readMoveCase{name: "refuses a queued retry whose fence is moving", stages: []string{readRetry}, want: scope, change: setFence("migration", marker(map[string]any{"state": "moving"}))})
	add(readMoveCase{name: "refuses a queued retry whose assignment names an empty operation", stages: []string{readRetry}, want: scope, change: patchHeld(map[string]any{"updatedByOperationId": ""})})
	add(readMoveCase{name: "refuses a queued retry whose attempt failed in two steps", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		entry := maps.Clone(m.op.AttemptHistory[0].(map[string]any))
		entry["steps"] = append(slices.Clone(entry["steps"].([]any)), map[string]any{"name": preStep, "status": "failed"})
		f.readMovePatch(t, *m, map[string]any{"attemptHistory": []any{entry}})
	}})
	add(readMoveCase{name: "refuses a queued retry whose attempt finished before it started", stages: []string{readRetry}, want: scope, change: patchHistory("completedAt", 100)})
	add(readMoveCase{name: "refuses a queued retry whose attempt started at a fraction", stages: []string{readRetry}, want: scope, change: retryHistory(map[string]any{"found": "0", "startedAt": 101.5, "completedAt": 102})})
	add(readMoveCase{name: "refuses a queued retry whose attempt finished at a fraction", stages: []string{readRetry}, want: scope, change: patchHistory("completedAt", 102.5)})
	add(readMoveCase{name: "refuses a queued retry whose attempt finished beyond exact integers", stages: []string{readRetry}, want: scope, change: patchHistory("completedAt", float64(1<<53))})
	add(readMoveCase{name: "refuses a queued retry whose attempt has no start time", stages: []string{readRetry}, want: scope, change: retryHistory(map[string]any{"found": "0", "startedAt": int64(0)})})
	add(readMoveCase{name: "refuses a queued retry whose attempt number is wrong", stages: []string{readRetry}, want: scope, change: patchHistory("attempt", 2)})
	add(readMoveCase{name: "refuses a queued retry whose error pads the pod count", stages: []string{readRetry}, want: scope, change: retryHistory(map[string]any{"found": "00"})})
	add(readMoveCase{name: "refuses a queued retry whose earlier attempt found one pod", stages: []string{readRetry}, want: scope, change: retryHistory(map[string]any{"found": "1"}, map[string]any{"found": "0"})})
	add(readMoveCase{name: "reads a queued retry after two transient attempts", stages: []string{readRetry}, change: retryHistory(map[string]any{"found": "3"}, map[string]any{"found": "0"})})
	add(readMoveCase{name: "refuses a queued retry whose failed step reports another error", stages: []string{readRetry}, want: scope, change: patchHistory("steps", []any{map[string]any{"name": keysStep, "status": "failed", "error": "other"}})})
	add(readMoveCase{name: "refuses a queued retry whose step did not fail", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		msg := m.op.AttemptHistory[0].(map[string]any)["error"]
		patchHistory("steps", []any{map[string]any{"name": keysStep, "status": "done", "error": msg}})(t, m)
	}})
	add(readMoveCase{name: "refuses a queued retry whose failed step is not the keys sync", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		msg := m.op.AttemptHistory[0].(map[string]any)["error"]
		patchHistory("steps", []any{map[string]any{"name": preStep, "status": "failed", "error": msg}})(t, m)
	}})
	add(readMoveCase{name: "refuses a queued retry whose user moved to a gateway its history names", stages: []string{readRetry}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		id := ""
		moveUserTo(func(t *testing.T, m *sharedCutoverMove) string {
			id = third(t, m)
			return id
		})(t, m)
		msg := "expected exactly one ready pod for transport=" + id + "; found 0"
		entry := maps.Clone(m.op.AttemptHistory[0].(map[string]any))
		entry["error"], entry["steps"] = msg, []any{map[string]any{"name": keysStep, "status": "failed", "error": msg}}
		f.readMovePatch(t, *m, map[string]any{"attemptHistory": []any{entry}})
	}})
	add(readMoveCase{name: "refuses a queued retry asked to recover only its source", stages: []string{readRetry}, want: scope, change: patchInput("recoverSourceOnly", "true")})

	for _, which := range []string{"source", "target"} {
		deletable := []string{readQuiescing}
		if which == "source" {
			deletable = []string{readRestoring}
		}
		add(readMoveCase{name: "refuses a deleted " + which, stages: deletable, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.DeleteRoot(ctx, rootID(m, which), nil))
		}})
		add(readMoveCase{name: "refuses a shared " + which + " with an owner", want: scope, change: patchRoot(which, map[string]any{"ownerUid": "read-stranger"})})
		add(readMoveCase{name: "refuses a shared " + which + " with a builder slug", want: scope, change: patchRoot(which, map[string]any{"builderSlug": "stranger"})})
		add(readMoveCase{name: "refuses a shared " + which + " with an allocation", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(which, map[string]any{"allocation": map[string]any{"leaseId": "lease-stray", "generation": 1, "claimedByUid": m.in.UID}})(t, m)
		}})
		add(readMoveCase{name: "refuses a " + which + " isolated for another user", want: scope, change: patchRoot(which, map[string]any{"gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": "read-stranger", "builderSlug": "stranger", "allocation": map[string]any{"leaseId": "lease-stranger", "generation": 1, "claimedByUid": "read-stranger"}})})
		add(readMoveCase{name: "refuses a " + which + " with a runtime restart fence", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.CompareAndSetRuntimeRestartFence(ctx, rootID(m, which), nil, map[string]any{"operationId": "restart-op", "requestedAt": 103}))
		}})
		add(readMoveCase{name: "refuses a " + which + " with a retirement claim", want: scope, change: patchRoot(which, map[string]any{"retirementClaim": map[string]any{"operationId": "retire-op", "claimedAt": 103}})})
		add(readMoveCase{name: "refuses a " + which + " without a live release", want: scope, change: patchRoot(which, map[string]any{"liveRelease": platformstate.Clear})})
		add(readMoveCase{name: "refuses a " + which + " whose desired release is ahead of its live release", want: scope, change: func(t *testing.T, m *sharedCutoverMove) { f.sharedCutoverRelease(t, rootID(m, which), false) }})
		add(readMoveCase{name: "refuses a " + which + " in another agent store shard", want: scope, change: patchRoot(which, map[string]any{"agentStoreShardId": "agent_store_02"})})
		add(readMoveCase{name: "refuses a " + which + " paused", want: scope, change: patchRoot(which, map[string]any{"desiredStatus": "paused"})})
		add(readMoveCase{name: "refuses a " + which + " retired", want: scope, change: patchRoot(which, map[string]any{"desiredStatus": "retired"})})
	}
	add(readMoveCase{name: "reads after the database refuses a live release of zero", change: refused("23514", "UPDATE $schema.gateways SET desired_release = 0, live_release = 0 WHERE gateway_id = $2 AND $1 <> ''")})
	add(readMoveCase{name: "reads after the database refuses an agent store shard outside the pattern", change: refused("23514", "UPDATE $schema.gateways SET agent_store_shard_id = 'agent_store_x' WHERE gateway_id = $2 AND $1 <> ''", "UPDATE $schema.users SET agent_store_shard_id = 'agent_store_x' WHERE uid = $1 AND $2 <> ''")})
	add(readMoveCase{name: "reads after the database refuses an allocation without a generation of at least one", change: refused("23514", "UPDATE $schema.gateways SET allocation_lease_id = 'lease-x', allocation_generation = 0, allocation_claimed_by_uid = $1 WHERE gateway_id = $2", "UPDATE $schema.gateways SET allocation_lease_id = 'lease-x', allocation_claimed_by_uid = $1 WHERE gateway_id = $2")})
	add(readMoveCase{name: "reads a source pinned to the first shard by name", change: patchRoot("source", map[string]any{"agentStoreShardId": "agent_store_01"})})
	add(readMoveCase{name: "reads a draining source", change: patchRoot("source", map[string]any{"desiredStatus": "draining"})})
	add(readMoveCase{name: "refuses a draining target", want: scope, change: patchRoot("target", map[string]any{"desiredStatus": "draining"})})
	add(readMoveCase{name: "refuses a source paused by this move", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		patchRoot("source", map[string]any{"desiredStatus": "paused", "updatedBy": m.in.OperationID})(t, m)
	}})

	committedReads := map[string]string{readRestoring: "", readUnmounting: ""}
	add(readMoveCase{name: "refuses a target at the configured shared capacity", want: unavailable, at: committedReads, change: func(t *testing.T, m *sharedCutoverMove) {
		sharedCutoverCheck(t, db.Config.PatchOrchestrator(ctx, map[string]any{"sharedGatewayAutoscaling": map[string]any{"enabled": true, "buildersPerGateway": 2}}, ""))
		t.Cleanup(func() { f.sharedCutoverExec(t, "DELETE FROM $schema.orchestrator_config") })
		targetUser(t, m)
		f.sharedCutoverUser(t, m.other+"-b", m.otherSlug+"b", m.in.To)
	}})
	add(readMoveCase{name: "reads after the database refuses a shared capacity below two", change: func(t *testing.T, m *sharedCutoverMove) {
		sharedCutoverCheck(t, db.Config.PatchOrchestrator(ctx, map[string]any{"sharedGatewayAutoscaling": map[string]any{"enabled": true, "buildersPerGateway": 2}}, ""))
		t.Cleanup(func() { f.sharedCutoverExec(t, "DELETE FROM $schema.orchestrator_config") })
		refused("23514", "UPDATE $schema.orchestrator_config SET shared_users_per_gateway = 1 WHERE $1 <> $2")(t, m)
	}})
	add(readMoveCase{name: "reads a target below the configured shared capacity", change: func(t *testing.T, m *sharedCutoverMove) {
		sharedCutoverCheck(t, db.Config.PatchOrchestrator(ctx, map[string]any{"sharedGatewayAutoscaling": map[string]any{"enabled": true, "buildersPerGateway": 3}}, ""))
		t.Cleanup(func() { f.sharedCutoverExec(t, "DELETE FROM $schema.orchestrator_config") })
		targetUser(t, m)
	}})
	add(readMoveCase{name: "refuses a target holding the slug for another user", want: unavailable, change: func(t *testing.T, m *sharedCutoverMove) {
		targetUser(t, m)
		f.sharedCutoverExec(t, "UPDATE $schema.gateway_assignments SET slug = $1 WHERE uid = $2", m.in.Slug, m.other)
	}})
	add(readMoveCase{name: "refuses a target with another user quiescing", want: unavailable, at: committedReads, change: func(t *testing.T, m *sharedCutoverMove) {
		targetUser(t, m)
		sharedCutoverCheck(t, db.Gateways.PatchAssignment(ctx, m.in.To, m.other, map[string]any{"state": "quiescing", "updatedByOperationId": "other-op"}, nil))
	}})
	markAutoDrain := func(t *testing.T, m *sharedCutoverMove) {
		input := maps.Clone(m.op.Input)
		input["source"] = "continuous-placement-policy"
		f.sharedCutoverExec(t, "UPDATE $schema.operations SET origin = 'automatic', created_by = 'glm-controller-placement-policy' WHERE id = $1", m.in.OperationID)
		f.readMovePatch(t, *m, map[string]any{"input": input})
	}
	peerMigrating := func(fromGateway string) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			targetUser(t, m)
			src := fromGateway
			if src == "" {
				src = m.in.From
			}
			peerOpID := "peer-" + m.in.OperationID
			f.sharedCutoverExec(t, "UPDATE $schema.gateway_assignments SET state = 'migrating', source = 'migrate-user', epoch = 1, updated_by_operation_id = $1 WHERE gateway_id = $2 AND uid = $3", peerOpID, m.in.To, m.other)
			sharedCutoverCheck(t, db.Journal.CreateOperation(ctx, map[string]any{
				"id": peerOpID, "kind": "migrate-user", "status": "running", "origin": "automatic", "createdAt": 100, "createdBy": "glm-controller-placement-policy", "steps": []any{},
				"inputUid": m.other,
				"input": map[string]any{
					"source": "continuous-placement-policy", "uid": m.other, "userSlug": m.otherSlug, "fromGatewayId": src, "toGatewayId": m.in.To,
					"durableRebuild": true, "plannedSharedRestore": map[string]any{"targetPodUid": "target-pod-uid"},
				},
				"output": map[string]any{"sharedRebuildVersion": "1", "phase": "holding"},
			}))
			t.Cleanup(func() { _ = db.Journal.DeleteOperation(ctx, peerOpID) })
		}
	}
	add(readMoveCase{name: "refuses a target with an unverified migrating peer", want: unavailable, at: committedReads, change: func(t *testing.T, m *sharedCutoverMove) {
		markAutoDrain(t, m)
		targetUser(t, m)
		sharedCutoverCheck(t, db.Gateways.PatchAssignment(ctx, m.in.To, m.other, map[string]any{"state": "migrating", "updatedByOperationId": "missing-op"}, nil))
	}})
	add(readMoveCase{name: "refuses a manual move when an automatic peer is migrating", want: unavailable, at: committedReads, change: peerMigrating("")})
	add(readMoveCase{name: "refuses an automatic shared drain when migrating peer is from another source", want: unavailable, at: committedReads, change: func(t *testing.T, m *sharedCutoverMove) {
		markAutoDrain(t, m)
		peerMigrating("other-shared")(t, m)
	}})
	add(readMoveCase{name: "reads an automatic shared drain with a verified migrating peer", change: func(t *testing.T, m *sharedCutoverMove) {
		markAutoDrain(t, m)
		peerMigrating("")(t, m)
	}})

	add(readMoveCase{name: "refuses a committed assignment that is quiescing", stages: []string{readRestoring}, want: scope, change: patchHeld(map[string]any{"state": "quiescing", "updatedByOperationId": "other-op"})})
	add(readMoveCase{name: "refuses a committed assignment from another source", stages: []string{readRestoring}, want: scope, change: exec("UPDATE $schema.gateway_assignments SET source = 'repair' WHERE uid = $1", uidArg)})
	add(readMoveCase{name: "refuses a committed assignment at epoch zero", stages: []string{readRestoring}, want: scope, change: exec("UPDATE $schema.gateway_assignments SET epoch = 0 WHERE uid = $1", uidArg)})
	add(readMoveCase{name: "refuses a committed move holding a migration fence", stages: []string{readRestoring}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		setFence("migration", fixed(map[string]any{"operationId": m.in.OperationID, "state": "moving"}))(t, m)
	}})

	add(readMoveCase{name: "refuses a migration fence held by another operation", stages: []string{readQueued, readRetry, readPreparing, readRestoring}, want: scope, at: map[string]string{readQueued: anchorUnusable}, change: setFence("migration", fixed(map[string]any{"operationId": "other-op", "state": "preparing", "phase": "preparing", "startedAt": 101}))})
	add(readMoveCase{name: "refuses a released migration fence", stages: []string{readPreparing}, want: scope, change: setFence("migration", fixed(platformstate.Clear))})
	add(readMoveCase{name: "refuses a serving assignment under a moving fence", stages: []string{readPreparing}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		setFence("migration", marker(map[string]any{"state": "moving"}))(t, m)
		patchHeld(map[string]any{"state": "serving"})(t, m)
	}})
	add(readMoveCase{name: "refuses a quiescing assignment under a preparing fence", want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		setFence("migration", marker(map[string]any{"state": "preparing"}))(t, m)
		patchHeld(map[string]any{"state": "quiescing", "updatedByOperationId": m.in.OperationID})(t, m)
	}})
	add(readMoveCase{name: "refuses a quiescing assignment without an operation", want: scope, change: exec("UPDATE $schema.gateway_assignments SET updated_by_operation_id = NULL WHERE uid = $1", uidArg)})
	add(readMoveCase{name: "refuses a quiescing assignment changed by another operation", want: scope, change: patchHeld(map[string]any{"updatedByOperationId": "other-op"})})
	add(readMoveCase{name: "refuses an assignment in another state", want: scope, change: patchHeld(map[string]any{"state": "migrating"})})

	add(readMoveCase{name: "refuses an activation lease already provisioning before the commit", stages: []string{readQuiescing, readRestoring, readUnmounting}, want: scope, at: committedReads, change: lease("provisioning", nil)})
	add(readMoveCase{name: "refuses a parked activation lease with pending demand before the commit", want: scope, at: committedReads, change: lease("parked", map[string]any{"pendingDemand": map[string]any{"cause": "chat"}})})
	add(readMoveCase{name: "refuses an active activation lease before the commit", stages: []string{readQuiescing, readRestoring}, want: scope, at: committedReads, change: lease("active", nil)})
	add(readMoveCase{name: "reads a parked activation lease", change: lease("parked", nil)})
	add(readMoveCase{name: "reads a requested activation lease", change: lease("requested", nil)})

	add(readMoveCase{name: "refuses a project store that is not a coach", want: anchorCustody, change: addStore("octogee-SLUG-proj-app-helper", "abcdef07-1234-1234-1234-123456789012", "agent_read_helper")})
	add(readMoveCase{name: "refuses an extra store for an agent the user does not own", want: anchorCustody, change: addStore("octogee-stranger-coach", "abcdef03-1234-1234-1234-123456789012", "agent_stranger")})
	add(readMoveCase{name: "refuses a store without a gateway", want: anchorCustody, change: putStore(func(_ *sharedCutoverMove, s *platformstate.AgentStoreRecord) { s.GatewayID = nil })})
	add(readMoveCase{name: "refuses a store bound to the other gateway", stages: []string{readQuiescing, readRestoring}, want: anchorCustody, change: putStore(func(m *sharedCutoverMove, s *platformstate.AgentStoreRecord) {
		other := m.in.To
		if readMoveHolder(*m) == m.in.To {
			other = m.in.From
		}
		s.GatewayID = &other
	})})
	add(readMoveCase{name: "refuses a store from another assignment epoch", want: anchorCustody, change: putStore(func(_ *sharedCutoverMove, s *platformstate.AgentStoreRecord) {
		epoch := 5
		s.AssignmentEpoch = &epoch
	})})
	add(readMoveCase{name: "refuses a store without an assignment epoch", want: anchorCustody, change: putStore(func(_ *sharedCutoverMove, s *platformstate.AgentStoreRecord) { s.AssignmentEpoch = nil })})
	add(readMoveCase{name: "refuses a store with a malformed store id", want: anchorCustody, change: putStore(func(_ *sharedCutoverMove, s *platformstate.AgentStoreRecord) { s.StoreID = "not-a-store" })})
	add(readMoveCase{name: "refuses a store with a malformed schema", want: anchorCustody, change: putStore(func(_ *sharedCutoverMove, s *platformstate.AgentStoreRecord) { s.Schema = "Agent-Schema" })})
	add(readMoveCase{name: "refuses a project store sharing the coach schema", want: anchorShared, change: addStore("octogee-SLUG-proj-app-coach", "abcdef04-1234-1234-1234-123456789012", "")})
	add(readMoveCase{name: "refuses a project store sharing the coach store id", want: anchorShared, change: func(t *testing.T, m *sharedCutoverMove) {
		addStore("octogee-SLUG-proj-app-coach", "", "agent_read_shared_id")(t, m)
	}})
	add(readMoveCase{name: "refuses a project store with a malformed agent id", want: anchorCustody, change: addStore("octogee-SLUG-proj-App-coach", "abcdef05-1234-1234-1234-123456789012", "agent_read_malformed")})
	add(readMoveCase{name: "reads a project store the user owns", change: addStore("octogee-SLUG-proj-app-coach", "abcdef06-1234-1234-1234-123456789012", "agent_read_project")})
	add(readMoveCase{name: "refuses a user without a coach store", want: roster, change: func(t *testing.T, m *sharedCutoverMove) {
		sharedCutoverCheck(t, db.AgentStores.Delete(ctx, m.in.UID, m.store.AgentID))
	}})

	add(readMoveCase{name: "refuses a queued move with a schedule transfer", stages: []string{readQueued}, want: scope, change: func(t *testing.T, m *sharedCutoverMove) {
		sharedCutoverCheck(t, db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: m.in.UID, MigrationID: m.in.MigrationID, Slug: m.in.Slug, SourceGatewayID: m.in.From, TargetGatewayID: m.in.To, SnapshotAt: 102, Records: []any{}, Skipped: []any{}}))
	}})
	add(readMoveCase{name: "reads after the database refuses a schedule transfer without a skip list", stages: []string{readRemoving}, change: refused("23502", "UPDATE $schema.schedule_transfers SET skipped = NULL WHERE uid = $1 AND $2 <> ''")})
	add(readMoveCase{name: "refuses a schedule transfer from another source", stages: []string{readRemoving}, want: scope, change: putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
		tr.SourceGatewayID = "shared-elsewhere"
	})})
	add(readMoveCase{name: "refuses a schedule transfer to another target", stages: []string{readRemoving}, want: scope, change: putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
		tr.TargetGatewayID = "shared-elsewhere"
	})})
	add(readMoveCase{name: "refuses a schedule transfer for another slug", stages: []string{readRemoving}, want: scope, change: putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) { tr.Slug = "stranger" })})
	add(readMoveCase{name: "refuses a schedule transfer taken before the claim", stages: []string{readRemoving}, want: scope, change: putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) { tr.SnapshotAt = 100 })})
	add(readMoveCase{name: "refuses a schedule transfer with a native export", stages: []string{readRemoving}, want: scope, change: putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
		tr.NativeExport = map[string]any{"operationId": "other-op"}
	})})
	add(readMoveCase{name: "refuses a schedule transfer restored to a third gateway", stages: []string{readRemoving}, want: scope, change: putTransfer(func(_ *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
		tr.RestoredTo, tr.RestoredAt = "shared-elsewhere", 104
	})})
	add(readMoveCase{name: "refuses a schedule transfer restored to the source after the commit", stages: []string{readRemoving, readRestoring}, at: map[string]string{readRemoving: "", readFinal: "", readRollback: ""}, want: scope, change: putTransfer(func(m *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
		tr.RestoredTo, tr.RestoredAt = m.in.From, 104
	})})
	add(readMoveCase{name: "refuses a schedule transfer restored to the target before the commit", stages: []string{readRemoving, readRestoring}, at: committedReads, want: scope, change: putTransfer(func(m *sharedCutoverMove, tr *platformstate.ScheduleTransfer) {
		tr.RestoredTo, tr.RestoredAt = m.in.To, 104
	})})
	add(readMoveCase{name: "refuses a committed move without a schedule transfer", stages: []string{readRestoring}, want: scope, change: exec("DELETE FROM $schema.schedule_transfers WHERE uid = $1", uidArg)})

	add(readMoveCase{name: "refuses a scheduled job without an id", stages: []string{readRemoving}, want: badSnapshot, change: records(map[string]any{"sourceJobId": "", "agentId": "COACH", "job": map[string]any{"name": "test"}})})
	add(readMoveCase{name: "refuses a scheduled job recorded twice", stages: []string{readRemoving}, want: badSnapshot, change: records(map[string]any{"sourceJobId": "job", "agentId": "COACH", "job": map[string]any{"name": "test"}}, map[string]any{"sourceJobId": "job", "agentId": "COACH", "job": map[string]any{"name": "again"}})})
	add(readMoveCase{name: "refuses a scheduled job without its job", stages: []string{readRemoving}, want: badSnapshot, change: records(map[string]any{"sourceJobId": "job", "agentId": "COACH"})})
	add(readMoveCase{name: "refuses a scheduled job for an unanchored agent", stages: []string{readRemoving}, want: badSnapshot, change: records(map[string]any{"sourceJobId": "job", "agentId": "octogee-stranger-coach", "job": map[string]any{"name": "test"}})})
	add(readMoveCase{name: "refuses a scheduled job naming another agent", stages: []string{readRemoving}, want: badSnapshot, change: records(map[string]any{"sourceJobId": "job", "agentId": "COACH", "job": map[string]any{"name": "test", "agentId": "octogee-stranger-coach"}})})
	add(readMoveCase{name: "reads a scheduled job naming its own agent", stages: []string{readRemoving}, change: records(map[string]any{"sourceJobId": "job", "agentId": "COACH", "job": map[string]any{"name": "test", "agentId": "COACH"}})})

	add(readMoveCase{name: "refuses a skip receipt without a job id", stages: []string{readRemoving}, want: badSkip, change: skipped(map[string]any{"jobId": " ", "name": "nightly", "reason": "plugin command job"})})
	add(readMoveCase{name: "refuses a skip receipt without a name", stages: []string{readRemoving}, want: badSkip, change: skipped(map[string]any{"jobId": "job-2", "reason": "plugin command job"})})
	add(readMoveCase{name: "refuses a skip receipt without a reason", stages: []string{readRemoving}, want: badSkip, change: skipped(map[string]any{"jobId": "job-2", "name": "nightly", "reason": ""})})
	add(readMoveCase{name: "refuses a skip receipt for a recorded job", stages: []string{readRemoving}, want: badSkip, change: skipped(map[string]any{"jobId": "job", "name": "nightly", "reason": "declared job; the platform recreates it on the target"})})
	add(readMoveCase{name: "refuses a skip receipt repeated", stages: []string{readRemoving}, want: badSkip, change: skipped(map[string]any{"jobId": "job-2", "name": "nightly", "reason": "declared job; the platform recreates it on the target"}, map[string]any{"jobId": "job-2", "name": "nightly", "reason": "declared job; the platform recreates it on the target"})})
	add(readMoveCase{name: "refuses a skipped host exec job", stages: []string{readRemoving}, want: hostExec, change: skipped(map[string]any{"jobId": "job-2", "name": "nightly", "reason": "host exec payload"})})
	add(readMoveCase{name: "reads a skipped declared job", stages: []string{readRemoving}, change: skipped(map[string]any{"jobId": "job-2", "name": "nightly", "reason": "declared job; the platform recreates it on the target"})})

	add(readMoveCase{name: "refuses a blocked snapshot after a stop step that did not fail", stages: []string{readRollback}, want: hostExec, change: rollbackSteps(func(s []any) { s[len(s)-2].(map[string]any)["status"] = "done" })})
	add(readMoveCase{name: "refuses a blocked snapshot after a stop step that never completed", stages: []string{readRollback}, want: hostExec, change: rollbackSteps(func(s []any) { delete(s[len(s)-2].(map[string]any), "completedAt") })})
	add(readMoveCase{name: "refuses a blocked snapshot after a step other than stop", stages: []string{readRollback}, want: hostExec, change: rollbackSteps(func(s []any) { s[len(s)-2].(map[string]any)["name"] = removeStep })})
	add(readMoveCase{name: "refuses a blocked snapshot whose rollback is not running", stages: []string{readRollback}, want: hostExec, change: rollbackSteps(func(s []any) { s[len(s)-1].(map[string]any)["status"] = "failed" })})
	add(readMoveCase{name: "refuses a blocked snapshot outside the rollback", stages: []string{readRollback}, want: hostExec, change: rollbackSteps(func(s []any) { s[len(s)-1].(map[string]any)["name"] = removeStep })})
	add(readMoveCase{name: "refuses a blocked snapshot with a single step", stages: []string{readRollback}, want: hostExec, change: func(t *testing.T, m *sharedCutoverMove) {
		f.readMovePatch(t, *m, map[string]any{"steps": []any{m.op.Steps[len(m.op.Steps)-1]}})
	}})
	add(readMoveCase{name: "refuses a blocked snapshot with forward recovery", stages: []string{readRollback}, want: hostExec, change: patchHandoff("forwardRecovery", map[string]any{"schemaVersion": float64(1), "phase": "source-flushed", "sourceEpoch": float64(0)})})
	add(readMoveCase{name: "refuses a blocked snapshot after the commit", stages: []string{readRestoring}, want: hostExec, change: func(t *testing.T, m *sharedCutoverMove) {
		skipped(map[string]any{"jobId": "job-2", "name": "nightly", "reason": "host exec payload"})(t, m)
		steps := slices.Clone(m.op.Steps)
		failed := readMoveStep(stopStep, "failed", 102)
		steps = append(steps[:len(steps)-1], failed, readMoveStep(revertStep, "running", 106))
		f.readMovePatch(t, *m, map[string]any{"steps": steps})
	}})

	for _, c := range cases {
		stages := c.stages
		if len(stages) == 0 {
			stages = []string{readQuiescing}
		}
		for _, stage := range stages {
			t.Run(stage+"/"+c.name, func(t *testing.T) {
				m := f.readMoveAt(t, stage)
				c.change(t, &m)
				if !c.stale {
					if op, err := db.Journal.GetOperation(ctx, m.in.OperationID); err == nil && op != nil {
						m.op = *op
					}
				}
				want := c.want
				if w, ok := c.at[stage]; ok {
					want = w
				}
				if err := f.sharedCutoverReadMove(m); want == "" && err != nil || want != "" && (err == nil || err.Error() != want) {
					t.Fatalf("move read error %v, want %q", err, want)
				}
			})
		}
	}
}
