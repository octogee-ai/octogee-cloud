package migration

import (
	"context"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type sharedCutoverFixture struct {
	ctx    context.Context
	pool   *pgxpool.Pool
	schema string
	db     *platformstate.Store
	next   int
}

type sharedCutoverMove struct {
	in        HandoffRequest
	store     platformstate.AgentStoreRecord
	other     string
	otherSlug string
	op        platformstate.OperationRecord
}

type sharedCutoverSnapshot struct {
	User        *platformstate.PlatformUserRecord
	Assignments []platformstate.GatewayAssignment
	Stores      []platformstate.AgentStoreRecord
	Op          *platformstate.OperationRecord
	Transfer    *platformstate.ScheduleTransfer
}

const sharedCutoverNow = int64(104)

func sharedCutoverCheck(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func sharedCutoverDB(t *testing.T) *sharedCutoverFixture {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	sharedCutoverCheck(t, err)
	pool, err := platformstate.NewPool(ctx, settings, "go-shared-cutover-test")
	sharedCutoverCheck(t, err)
	t.Cleanup(pool.Close)
	schema := fmt.Sprintf("go_shared_cutover_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"})
	sharedCutoverCheck(t, err)
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	})
	return &sharedCutoverFixture{ctx: ctx, pool: pool, schema: schema, db: platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})}
}

func (f *sharedCutoverFixture) sharedCutoverGateway(t *testing.T, id string) {
	t.Helper()
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	sharedCutoverCheck(t, f.db.Gateways.CreateRoot(f.ctx, map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
	sharedCutoverCheck(t, f.db.Gateways.CreateInitialRelease(f.ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 100, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	sharedCutoverCheck(t, f.db.Gateways.PatchRoot(f.ctx, id, map[string]any{"liveRelease": 1}, nil))
}

func (f *sharedCutoverFixture) sharedCutoverUser(t *testing.T, uid, slug, gatewayID string) {
	t.Helper()
	ctx := f.ctx
	sharedCutoverCheck(t, f.db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	sharedCutoverCheck(t, f.db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "Fixture"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	sharedCutoverCheck(t, f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: gatewayID, UID: uid, Slug: slug, Source: "onboarding", State: "serving", Epoch: 0, CreatedAt: 100, UpdatedAt: 100}); err != nil {
			return err
		}
		return tx.Users.Patch(ctx, uid, map[string]any{"openclaw": map[string]any{"status": "complete"}, "gateway": map[string]any{"gatewayId": gatewayID, "gatewayAssignedAt": 100}}, nil)
	}))
}

func sharedCutoverTask(in HandoffRequest, mode string, startedAt int64) platformstate.MigrationTransferTask {
	owner := "controller"
	return platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(in.MigrationID, mode), Kind: "gateway-rsync-transfer", MigrationID: in.MigrationID, Slug: in.Slug, Mode: mode, SourceGatewayID: in.From, TargetGatewayID: in.To, Status: "running", Attempt: 1, AttemptID: "attempt-" + mode, LeaseOwner: &owner, CreatedAt: startedAt, UpdatedAt: startedAt, StartedAt: startedAt}
}

func (f *sharedCutoverFixture) sharedCutoverRetask(t *testing.T, task platformstate.MigrationTransferTask, completedAt int64, failure *string) {
	t.Helper()
	current, err := f.db.MigrationTasks.Get(f.ctx, task.ID)
	sharedCutoverCheck(t, err)
	task.Attempt, task.AttemptID = current.Attempt+1, fmt.Sprintf("attempt-%d", current.Attempt+1)
	sharedCutoverCheck(t, f.db.MigrationTasks.Claim(f.ctx, task, current.Revision, false))
	if completedAt > 0 {
		sharedCutoverCheck(t, f.db.MigrationTasks.Finish(f.ctx, task.ID, platformstate.MigrationTransferClaim{Attempt: task.Attempt, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}, completedAt, failure))
	}
}

func (f *sharedCutoverFixture) completeTransferTasks(t *testing.T, in HandoffRequest) {
	t.Helper()
	ctx, db := f.ctx, f.db
	for _, mode := range []string{"keys", "pre", "final"} {
		task := sharedCutoverTask(in, mode, 102)
		sharedCutoverCheck(t, db.MigrationTasks.Claim(ctx, task, "", true))
		sharedCutoverCheck(t, db.MigrationTasks.Finish(ctx, task.ID, platformstate.MigrationTransferClaim{Attempt: 1, AttemptID: task.AttemptID, LeaseOwner: *task.LeaseOwner}, 103, nil))
	}
}

func fixtureAnchors(uid, slug string, store platformstate.AgentStoreRecord) []SourceAnchor {
	return []SourceAnchor{{UID: uid, Slug: slug, Epoch: *store.AssignmentEpoch, AgentID: store.AgentID, StoreID: store.StoreID, Schema: store.Schema}}
}

func (f *sharedCutoverFixture) sharedCutoverMove(t *testing.T) sharedCutoverMove {
	t.Helper()
	ctx, db := f.ctx, f.db
	f.next++
	n := f.next
	from, to := fmt.Sprintf("shared-c%ds", n), fmt.Sprintf("shared-c%dt", n)
	uid, slug := fmt.Sprintf("cutover-user-%d", n), fmt.Sprintf("cutover%d", n)
	f.sharedCutoverGateway(t, from)
	f.sharedCutoverGateway(t, to)
	f.sharedCutoverUser(t, uid, slug, from)
	epoch := 0
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("%08x-1234-1234-1234-123456789012", n), Schema: fmt.Sprintf("agent_cutover_%d", n), RecordedAt: 100}
	sharedCutoverCheck(t, db.AgentStores.Put(ctx, uid, store))
	anchors := fixtureAnchors(uid, slug, store)
	opID, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "running", "createdAt": 100, "startedAt": 101, "createdBy": "fixture", "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
	sharedCutoverCheck(t, err)
	sharedCutoverCheck(t, db.Journal.PatchOperation(ctx, opID, map[string]any{"schedulerHandoff": map[string]any{"migrationId": "mig-" + opID, "scheduleTransfer": true}, "output": map[string]any{"sharedMoveVersion": "1"}}, nil))
	sharedCutoverCheck(t, db.Users.SetFence(ctx, uid, "migration", map[string]any{"operationId": opID, "state": "moving"}, "absent"))
	sharedCutoverCheck(t, db.Gateways.PatchAssignment(ctx, from, uid, map[string]any{"updatedByOperationId": opID, "state": "quiescing"}, &platformstate.GatewayAssignmentFence{Epoch: &epoch}))
	in := HandoffRequest{UID: uid, Slug: slug, OperationID: opID, MigrationID: "mig-" + opID, From: from, To: to, Epoch: epoch, ClaimStartedAt: 101, FromRelease: 1, ToRelease: 1, Anchors: anchors}
	sharedCutoverCheck(t, db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{UID: uid, MigrationID: in.MigrationID, Slug: slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: 102, Records: []any{map[string]any{"sourceJobId": "job", "agentId": store.AgentID, "job": map[string]any{"name": "test"}}}, Skipped: []any{}}))
	f.completeTransferTasks(t, in)
	other, otherSlug := fmt.Sprintf("cutover-other-%d", n), fmt.Sprintf("cutoverother%d", n)
	op, err := db.Journal.GetOperation(ctx, opID)
	sharedCutoverCheck(t, err)
	return sharedCutoverMove{in: in, store: store, other: other, otherSlug: otherSlug, op: *op}
}

func (f *sharedCutoverFixture) sharedCutoverSnapshot(t *testing.T, in HandoffRequest) sharedCutoverSnapshot {
	t.Helper()
	var s sharedCutoverSnapshot
	var err error
	s.User, err = f.db.Users.Get(f.ctx, in.UID)
	sharedCutoverCheck(t, err)
	s.Assignments, err = f.db.Gateways.ListAssignmentsForUID(f.ctx, in.UID)
	sharedCutoverCheck(t, err)
	s.Stores, err = f.db.AgentStores.List(f.ctx, in.UID)
	sharedCutoverCheck(t, err)
	s.Op, err = f.db.Journal.GetOperation(f.ctx, in.OperationID)
	sharedCutoverCheck(t, err)
	s.Transfer, err = f.db.ScheduleTransfers.Get(f.ctx, in.UID, in.MigrationID)
	sharedCutoverCheck(t, err)
	return s
}

func (f *sharedCutoverFixture) sharedCutoverReadMove(m sharedCutoverMove) error {
	return f.db.Transaction(f.ctx, platformstate.TransactionOptions{Label: "fixture", ReadOnly: true}, func(tx *platformstate.Store) error {
		_, err := ReadMove(f.ctx, tx, m.op)
		return err
	})
}

func (f *sharedCutoverFixture) sharedCutoverExec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := f.pool.Exec(f.ctx, strings.ReplaceAll(sql, "$schema", f.schema), args...)
	sharedCutoverCheck(t, err)
}

func (f *sharedCutoverFixture) sharedCutoverAssertCommitted(t *testing.T, m sharedCutoverMove) {
	t.Helper()
	in := m.in
	s := f.sharedCutoverSnapshot(t, in)
	if len(s.Assignments) != 1 || s.Assignments[0].GatewayID != in.To || s.Assignments[0].State != "serving" || s.Assignments[0].Epoch != in.Epoch+1 || s.Assignments[0].Source != "migrate-user" {
		t.Fatalf("assignments after cutover: %+v", s.Assignments)
	}
	if s.User.Gateway == nil || s.User.Gateway.GatewayID != in.To || s.User.Fences.Migration != nil {
		t.Fatalf("user after cutover: gateway %+v migration %+v", s.User.Gateway, s.User.Fences.Migration)
	}
	if len(s.Stores) != 1 || s.Stores[0].GatewayID == nil || *s.Stores[0].GatewayID != in.To || s.Stores[0].AssignmentEpoch == nil || *s.Stores[0].AssignmentEpoch != in.Epoch+1 || s.Stores[0].StoreID != m.store.StoreID || s.Stores[0].Schema != m.store.Schema {
		t.Fatalf("stores after cutover: %+v", s.Stores)
	}
	if s.Op.CutoverCommittedAt == nil || *s.Op.CutoverCommittedAt != sharedCutoverNow || s.Op.Status != "running" {
		t.Fatalf("operation after cutover: %+v", s.Op)
	}
}

func (f *sharedCutoverFixture) sharedCutoverRelease(t *testing.T, id string, live bool) {
	t.Helper()
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "next"}
	_, err := f.db.Gateways.AppendRelease(f.ctx, platformstate.AppendGatewayReleaseInput{GatewayID: id, ExpectedLatestRelease: 1, CreatedAt: 103, CreatedBy: "fixture", UpdatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact), Activate: true})
	sharedCutoverCheck(t, err)
	if live {
		sharedCutoverCheck(t, f.db.Gateways.PatchRoot(f.ctx, id, map[string]any{"liveRelease": 2}, nil))
	}
}

func TestPostgresSharedCutover(t *testing.T) {
	f := sharedCutoverDB(t)
	ctx, db := f.ctx, f.db

	t.Run("refuses a missing checkpoint revision", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		before := f.sharedCutoverSnapshot(t, m.in)
		if err := CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, ""); err == nil || !strings.Contains(err.Error(), "migration checkpoint changed") {
			t.Fatalf("commit without checkpoint revision: %v", err)
		}
		if !reflect.DeepEqual(before, f.sharedCutoverSnapshot(t, m.in)) {
			t.Fatal("commit without checkpoint revision wrote state")
		}
	})

	t.Run("commits a quiesced shared move", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		sharedCutoverCheck(t, CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, m.op.Revision))
		f.sharedCutoverAssertCommitted(t, m)
	})

	t.Run("preserves the placement operation on a Shared drain", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		m.op.Input["source"] = "continuous-placement-policy"
		sharedCutoverCheck(t, db.Journal.PatchOperation(ctx, m.op.ID, map[string]any{"input": m.op.Input}, nil))
		f.reloadMoveOperation(t, &m)
		sharedCutoverCheck(t, CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, m.op.Revision))
		row, err := db.Gateways.GetAssignment(ctx, m.in.To, m.in.UID)
		sharedCutoverCheck(t, err)
		if row == nil || row.UpdatedByOperationID == nil || *row.UpdatedByOperationID != m.op.ID {
			t.Fatalf("missing placement receipt: %+v", row)
		}
	})

	t.Run("move read accepts the quiesced fixture", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		sharedCutoverCheck(t, f.sharedCutoverReadMove(m))
	})

	t.Run("plan from the read state matches the commit", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		var next platformstate.GatewayAssignment
		var rebound []platformstate.AgentStoreRecord
		sharedCutoverCheck(t, db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
			state, err := ReadSharedCutover(ctx, tx, m.in)
			if err != nil {
				return err
			}
			next, rebound, err = PlanSharedCutover(m.in, state, sharedCutoverNow)
			return err
		}))
		if next.GatewayID != m.in.To || next.Epoch != 1 || next.State != "serving" || len(rebound) != 1 || *rebound[0].GatewayID != m.in.To {
			t.Fatalf("plan %+v %+v", next, rebound)
		}
	})

	t.Run("rollback needs a stable source but can reclaim stores from an unavailable target", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		sharedCutoverCheck(t, db.Journal.PatchOperation(ctx, m.op.ID, map[string]any{
			"steps": []any{map[string]any{"name": revertStep, "status": "running", "startedAt": 103}},
		}, nil))
		f.sharedCutoverRelease(t, m.in.To, false)
		state, err := ReadSharedCutover(ctx, db, m.in)
		sharedCutoverCheck(t, err)
		if _, _, err := PlanSharedCutover(m.in, state, sharedCutoverNow); err == nil {
			t.Fatal("planned forward cutover to a target between releases")
		}
		anchors, err := CheckRollbackStoreHandoff(m.in, state, sharedCutoverNow)
		sharedCutoverCheck(t, err)
		if !reflect.DeepEqual(anchors, m.in.Anchors) {
			t.Fatalf("rollback returned %+v, want original anchors %+v", anchors, m.in.Anchors)
		}
		f.sharedCutoverRelease(t, m.in.From, false)
		state, err = ReadSharedCutover(ctx, db, m.in)
		sharedCutoverCheck(t, err)
		if _, err := CheckRollbackStoreHandoff(m.in, state, sharedCutoverNow); err == nil {
			t.Fatal("reclaimed stores for a source between releases")
		}
	})

	t.Run("database refuses a quiescing source assignment removed under the mirror", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		if err := db.Gateways.DeleteAssignment(ctx, m.in.From, m.in.UID, nil); err == nil || !strings.Contains(err.Error(), "mirrors a gateway without an assignment") {
			t.Fatalf("delete: %v", err)
		}
	})

	t.Run("a clock regression cannot finish the final transfer or consume the claim", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		task := sharedCutoverTask(m.in, "final", 103)
		f.sharedCutoverRetask(t, task, 0, nil)
		live, err := db.MigrationTasks.Get(ctx, task.ID)
		sharedCutoverCheck(t, err)
		claim := platformstate.MigrationTransferClaim{Attempt: live.Attempt, AttemptID: live.AttemptID, LeaseOwner: *live.LeaseOwner}
		if err := db.MigrationTasks.Finish(ctx, task.ID, claim, task.StartedAt-1, nil); platformstate.SQLState(err) != "23514" {
			t.Fatalf("finish before start: %v", err)
		}
		sharedCutoverCheck(t, db.MigrationTasks.Finish(ctx, task.ID, claim, task.StartedAt, nil))
		sharedCutoverCheck(t, CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, m.op.Revision))
		f.sharedCutoverAssertCommitted(t, m)
	})

	t.Run("database refuses a transfer task under another mode", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		task := sharedCutoverTask(m.in, "keys", 102)
		task.Mode = "pre"
		if err := db.MigrationTasks.Claim(ctx, task, "", true); err == nil {
			t.Fatal("claimed keys task as pre")
		}
	})

	const (
		claimChanged    = "migration claim changed"
		releaseChanged  = "shared release or shard changed"
		unavailable     = "gateway unavailable for cutover"
		custodyChanged  = "assignment custody changed"
		ownerChanged    = "user migration ownership changed"
		snapshotNeeded  = "durable scheduler snapshot required"
		anchorCustody   = "PostgreSQL anchor custody changed"
		anchorMissing   = "PostgreSQL anchor missing"
		proofMissing    = "missing completed transfer proof"
		stateIncomplete = "incomplete cutover state"
	)
	failure := "rsync exited 23"
	patchOp := func(t *testing.T, m sharedCutoverMove, patch map[string]any) {
		sharedCutoverCheck(t, db.Journal.PatchOperation(ctx, m.in.OperationID, patch, nil))
	}
	patchRoot := func(t *testing.T, id string, patch map[string]any) {
		sharedCutoverCheck(t, db.Gateways.PatchRoot(ctx, id, patch, nil))
	}
	patchSource := func(t *testing.T, m sharedCutoverMove, patch map[string]any) {
		sharedCutoverCheck(t, db.Gateways.PatchAssignment(ctx, m.in.From, m.in.UID, patch, nil))
	}
	setFence := func(t *testing.T, m sharedCutoverMove, name string, value any) {
		sharedCutoverCheck(t, db.Users.SetFence(ctx, m.in.UID, name, value, nil))
	}
	putTransfer := func(t *testing.T, m sharedCutoverMove, change func(*platformstate.ScheduleTransfer)) {
		tr, err := db.ScheduleTransfers.Get(ctx, m.in.UID, m.in.MigrationID)
		sharedCutoverCheck(t, err)
		change(tr)
		sharedCutoverCheck(t, db.ScheduleTransfers.Put(ctx, *tr))
	}
	putStore := func(t *testing.T, m sharedCutoverMove, change func(*platformstate.AgentStoreRecord)) {
		s := m.store
		change(&s)
		sharedCutoverCheck(t, db.AgentStores.Put(ctx, m.in.UID, s))
	}
	retask := func(mode string, change func(*platformstate.MigrationTransferTask), completedAt int64, failure *string) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			task := sharedCutoverTask(m.in, mode, 103)
			change(&task)
			f.sharedCutoverRetask(t, task, completedAt, failure)
		}
	}
	same := func(*platformstate.MigrationTransferTask) {}
	isolate := func(owner, slug string) func(*testing.T, *sharedCutoverMove) {
		return func(t *testing.T, m *sharedCutoverMove) {
			if owner == "" {
				owner, slug = m.in.UID, m.in.Slug
			}
			patchRoot(t, m.in.To, map[string]any{"gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": owner, "builderSlug": slug, "allocation": map[string]any{"leaseId": "lease-" + owner, "generation": 1, "claimedByUid": owner}})
		}
	}

	refusals := []struct {
		name   string
		want   string
		change func(*testing.T, *sharedCutoverMove)
	}{
		{"empty migration key with complete transfer rows", claimChanged, func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) { tr.MigrationID = "" })
			m.in.MigrationID = ""
			f.completeTransferTasks(t, m.in)
		}},
		{"refuses after the operation failed", claimChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchOp(t, *m, map[string]any{"status": "failed", "completedAt": 103, "error": "stalled"})
		}},
		{"refuses a second commit", stateIncomplete, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, m.op.Revision))
		}},
		{"refuses after the operation was claimed again", claimChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchOp(t, *m, map[string]any{"startedAt": 103})
		}},
		{"refuses a stale checkpoint revision", "migration checkpoint changed", func(t *testing.T, m *sharedCutoverMove) {
			patchOp(t, *m, map[string]any{"lastProgressAt": 103})
		}},
		{"refuses when another operation holds the migration fence", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			setFence(t, *m, "migration", map[string]any{"operationId": "other-op", "state": "moving"})
		}},
		{"refuses when the migration fence is still preparing", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			setFence(t, *m, "migration", map[string]any{"operationId": m.in.OperationID, "state": "preparing"})
		}},
		{"refuses when the migration fence was released", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			setFence(t, *m, "migration", platformstate.Clear)
		}},
		{"refuses a source assignment back to serving", custodyChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchSource(t, *m, map[string]any{"state": "serving"})
		}},
		{"refuses a source assignment quiesced by another operation", custodyChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchSource(t, *m, map[string]any{"updatedByOperationId": "other-op"})
		}},
		{"refuses a source assignment whose epoch moved", custodyChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchSource(t, *m, map[string]any{"epoch": 1})
		}},
		{"refuses a source assignment made under another slug", custodyChanged, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverExec(t, "UPDATE $schema.gateway_assignments SET slug = $1 WHERE gateway_id = $2 AND uid = $3", m.otherSlug, m.in.From, m.in.UID)
		}},
		{"refuses when the target already has an assignment for the user", custodyChanged, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: m.in.To, UID: m.in.UID, Slug: m.in.Slug, Source: "repair", State: "serving", Epoch: 0, CreatedAt: 103, UpdatedAt: 103}))
		}},
		{"refuses a paused target", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.To, map[string]any{"desiredStatus": "paused"})
		}},
		{"refuses a draining target", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.To, map[string]any{"desiredStatus": "draining"})
		}},
		{"refuses a retired target", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.To, map[string]any{"desiredStatus": "retired"})
		}},
		{"refuses a paused source", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.From, map[string]any{"desiredStatus": "paused"})
		}},
		{"refuses a retired source", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.From, map[string]any{"desiredStatus": "retired"})
		}},
		{"refuses a target with a retirement claim", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.To, map[string]any{"retirementClaim": map[string]any{"operationId": "retire-op", "claimedAt": 103}})
		}},
		{"refuses a source with a retirement claim", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.From, map[string]any{"retirementClaim": map[string]any{"operationId": "retire-op", "claimedAt": 103}})
		}},
		{"refuses a target with a runtime restart fence", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.CompareAndSetRuntimeRestartFence(ctx, m.in.To, nil, map[string]any{"operationId": "restart-op", "requestedAt": 103}))
		}},
		{"refuses a source with a runtime restart fence", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.CompareAndSetRuntimeRestartFence(ctx, m.in.From, nil, map[string]any{"operationId": "restart-op", "requestedAt": 103}))
		}},
		{"refuses a target whose desired release is ahead of its live release", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverRelease(t, m.in.To, false)
		}},
		{"refuses a source whose desired release is ahead of its live release", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverRelease(t, m.in.From, false)
		}},
		{"refuses a target serving a release other than the requested one", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverRelease(t, m.in.To, true)
		}},
		{"refuses a source serving a release other than the requested one", unavailable, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverRelease(t, m.in.From, true)
		}},
		{"refuses a target isolated for another user", releaseChanged, isolate("cutover-stranger", "stranger")},
		{"refuses a target isolated for this user without a builder lease", ownerChanged, isolate("", "")},
		{"refuses a shared target carrying an allocation", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.To, map[string]any{"allocation": map[string]any{"leaseId": "lease-stray", "generation": 1, "claimedByUid": m.in.UID}})
		}},
		{"refuses a target in another agent store shard", releaseChanged, func(t *testing.T, m *sharedCutoverMove) {
			patchRoot(t, m.in.To, map[string]any{"agentStoreShardId": "agent_store_02"})
		}},
		{"refuses a target that no longer exists", stateIncomplete, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Gateways.DeleteRoot(ctx, m.in.To, nil))
		}},
		{"refuses without a keys transfer", proofMissing, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverExec(t, "DELETE FROM $schema.migration_transfer_tasks WHERE id = $1", platformstate.MigrationTransferTaskID(m.in.MigrationID, "keys"))
		}},
		{"refuses without a pre transfer", proofMissing, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverExec(t, "DELETE FROM $schema.migration_transfer_tasks WHERE id = $1", platformstate.MigrationTransferTaskID(m.in.MigrationID, "pre"))
		}},
		{"refuses without a final transfer", proofMissing, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverExec(t, "DELETE FROM $schema.migration_transfer_tasks WHERE id = $1", platformstate.MigrationTransferTaskID(m.in.MigrationID, "final"))
		}},
		{"refuses a failed final transfer", proofMissing, retask("final", same, 104, &failure)},
		{"refuses a running final transfer", proofMissing, retask("final", same, 0, nil)},
		{"refuses a final transfer started before the claim", proofMissing, retask("final", func(task *platformstate.MigrationTransferTask) { task.StartedAt = 100 }, 103, nil)},
		{"refuses a keys transfer started before the claim", proofMissing, retask("keys", func(task *platformstate.MigrationTransferTask) { task.StartedAt = 100 }, 103, nil)},
		{"refuses a final transfer to another gateway", proofMissing, retask("final", func(task *platformstate.MigrationTransferTask) { task.TargetGatewayID = "shared-elsewhere" }, 104, nil)},
		{"refuses a final transfer from another gateway", proofMissing, retask("final", func(task *platformstate.MigrationTransferTask) { task.SourceGatewayID = "shared-elsewhere" }, 104, nil)},
		{"refuses a final transfer for another slug", proofMissing, retask("final", func(task *platformstate.MigrationTransferTask) { task.Slug = "stranger" }, 104, nil)},
		{"refuses a final transfer of another kind", proofMissing, retask("final", func(task *platformstate.MigrationTransferTask) { task.Kind = "other-transfer" }, 104, nil)},
		{"refuses without a schedule transfer", stateIncomplete, func(t *testing.T, m *sharedCutoverMove) {
			f.sharedCutoverExec(t, "DELETE FROM $schema.schedule_transfers WHERE uid = $1", m.in.UID)
		}},
		{"refuses an already restored schedule transfer", snapshotNeeded, func(t *testing.T, m *sharedCutoverMove) {
			tr, err := db.ScheduleTransfers.Get(ctx, m.in.UID, m.in.MigrationID)
			sharedCutoverCheck(t, err)
			sharedCutoverCheck(t, db.ScheduleTransfers.Patch(ctx, m.in.UID, m.in.MigrationID, map[string]any{"restoredTo": m.in.From, "restoredAt": 103, "restoreFailures": []any{}}, tr.Revision))
		}},
		{"refuses a schedule transfer to another gateway", snapshotNeeded, func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) { tr.TargetGatewayID = "shared-elsewhere" })
		}},
		{"refuses a schedule transfer for another slug", snapshotNeeded, func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) { tr.Slug = "stranger" })
		}},
		{"refuses a schedule transfer without a snapshot time", snapshotNeeded, func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) { tr.SnapshotAt = 0 })
		}},
		{"refuses a schedule transfer with a native export", snapshotNeeded, func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) { tr.NativeExport = map[string]any{"operationId": "other-op"} })
		}},
		{"refuses a schedule transfer that skipped a host exec job", "incomplete schedule snapshot: host execution", func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) {
				tr.Skipped = []any{map[string]any{"jobId": "job-2", "name": "nightly", "reason": "host exec payload"}}
			})
		}},
		{"refuses a schedule transfer with a job for an unanchored agent", "invalid scheduler snapshot", func(t *testing.T, m *sharedCutoverMove) {
			putTransfer(t, *m, func(tr *platformstate.ScheduleTransfer) {
				tr.Records = []any{map[string]any{"sourceJobId": "job", "agentId": "octogee-stranger-coach", "job": map[string]any{"name": "test"}}}
			})
		}},
		{"refuses an agent store added after the anchors", anchorCustody, func(t *testing.T, m *sharedCutoverMove) {
			putStore(t, *m, func(s *platformstate.AgentStoreRecord) {
				s.AgentID, s.StoreID, s.Schema = "octogee-"+m.in.Slug+"-proj-late-coach", "abcdef01-1234-1234-1234-123456789012", s.Schema+"_late"
			})
		}},
		{"refuses an anchored store with a new store id", anchorCustody, func(t *testing.T, m *sharedCutoverMove) {
			putStore(t, *m, func(s *platformstate.AgentStoreRecord) { s.StoreID = "abcdef02-1234-1234-1234-123456789012" })
		}},
		{"refuses an anchored store with a new schema", anchorCustody, func(t *testing.T, m *sharedCutoverMove) {
			putStore(t, *m, func(s *platformstate.AgentStoreRecord) { s.Schema += "_moved" })
		}},
		{"refuses an anchored store already bound to the target", anchorCustody, func(t *testing.T, m *sharedCutoverMove) {
			putStore(t, *m, func(s *platformstate.AgentStoreRecord) { s.GatewayID = &m.in.To })
		}},
		{"refuses an anchor whose store is gone", anchorMissing, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.AgentStores.Delete(ctx, m.in.UID, m.store.AgentID))
		}},
		{"refuses a user mirrored to another gateway", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			third := strings.TrimSuffix(m.in.From, "s") + "x"
			f.sharedCutoverGateway(t, third)
			sharedCutoverCheck(t, db.Transaction(ctx, platformstate.TransactionOptions{Label: "fixture"}, func(tx *platformstate.Store) error {
				if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: third, UID: m.in.UID, Slug: m.in.Slug, Source: "repair", State: "serving", CreatedAt: 103, UpdatedAt: 103}); err != nil {
					return err
				}
				return tx.Users.Patch(ctx, m.in.UID, map[string]any{"gateway": map[string]any{"gatewayId": third, "gatewayAssignedAt": 103}}, nil)
			}))
		}},
		{"refuses a user with a restore fence", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			setFence(t, *m, "restoreFence", map[string]any{"operationId": "other-op"})
		}},
		{"refuses an activation lease already provisioning", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Users.SetActivationLease(ctx, m.in.UID, map[string]any{"leaseId": "5b0c7f0e-3c1d-4f7a-9d55-1f6c2b9a7e01", "generation": 1, "status": "provisioning", "lastActiveAt": 103}, platformstate.ActivationLeaseFence{}))
		}},
		{"refuses a user whose slug changed", ownerChanged, func(t *testing.T, m *sharedCutoverMove) {
			sharedCutoverCheck(t, db.Users.Patch(ctx, m.in.UID, map[string]any{"slug": m.otherSlug}, nil))
		}},
	}
	moveReads := map[string]string{
		"empty migration key with complete transfer rows":                 "",
		"refuses a target serving a release other than the requested one": "",
		"refuses a source serving a release other than the requested one": "",
		"refuses without a keys transfer":                                 "",
		"refuses without a pre transfer":                                  "",
		"refuses without a final transfer":                                "",
		"refuses a failed final transfer":                                 "",
		"refuses a running final transfer":                                "",
		"refuses a final transfer started before the claim":               "",
		"refuses a keys transfer started before the claim":                "",
		"refuses a final transfer to another gateway":                     "",
		"refuses a final transfer from another gateway":                   "",
		"refuses a final transfer for another slug":                       "",
		"refuses a final transfer of another kind":                        "",
		"refuses without a schedule transfer":                             "",
		"refuses an already restored schedule transfer":                   "",
		"refuses an agent store added after the anchors":                  "",
		"refuses an anchored store with a new store id":                   "",
		"refuses an anchored store with a new schema":                     "",
		"refuses a source assignment whose epoch moved":                   "source recovery PostgreSQL anchor custody changed",
		"refuses a schedule transfer that skipped a host exec job":        "incomplete schedule snapshot: host execution",
		"refuses a schedule transfer with a job for an unanchored agent":  "invalid scheduler snapshot",
		"refuses an anchored store already bound to the target":           "source recovery PostgreSQL anchor custody changed",
		"refuses an anchor whose store is gone":                           "source recovery PostgreSQL roster is incomplete",
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			m := f.sharedCutoverMove(t)
			tc.change(t, &m)
			readWant, listed := moveReads[tc.name]
			if !listed {
				readWant = "migration scope changed"
			}
			if err := f.sharedCutoverReadMove(m); readWant == "" && err != nil || readWant != "" && (err == nil || !strings.Contains(err.Error(), readWant)) {
				t.Fatalf("move read error %v, want %q", err, readWant)
			}
			before := f.sharedCutoverSnapshot(t, m.in)
			revision := before.Op.Revision
			if tc.want == "migration checkpoint changed" {
				revision = m.op.Revision
			}
			err := CommitSharedCutover(ctx, db, m.in, sharedCutoverNow+1, revision)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("commit error %v, want %q", err, tc.want)
			}
			if after := f.sharedCutoverSnapshot(t, m.in); !reflect.DeepEqual(before, after) {
				t.Fatalf("refused commit wrote state\nbefore %+v\nafter  %+v", before, after)
			}
		})
	}

	t.Run("commits onto a target already at the shared capacity limit", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		sharedCutoverCheck(t, db.Config.PatchOrchestrator(ctx, map[string]any{"sharedGatewayAutoscaling": map[string]any{"enabled": true, "buildersPerGateway": 2}}, ""))
		f.sharedCutoverUser(t, m.other, m.otherSlug, m.in.To)
		f.sharedCutoverUser(t, m.other+"-b", m.otherSlug+"b", m.in.To)
		sharedCutoverCheck(t, CommitSharedCutover(ctx, db, m.in, sharedCutoverNow, m.op.Revision))
		f.sharedCutoverAssertCommitted(t, m)
		rows, err := db.Gateways.ListAssignments(ctx, m.in.To, 0)
		sharedCutoverCheck(t, err)
		if len(rows) != 3 {
			t.Fatalf("target rows %d", len(rows))
		}
	})
}
