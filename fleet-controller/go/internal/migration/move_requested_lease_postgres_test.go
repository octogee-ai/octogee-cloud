package migration

import (
	"fmt"
	"maps"
	"reflect"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

func (f *sharedCutoverFixture) requestActivationLease(t *testing.T, m sharedCutoverMove) platformstate.UserActivationLease {
	t.Helper()
	lease := platformstate.UserActivationLease{"leaseId": "5b0c7f0e-3c1d-4f7a-9d55-1f6c2b9a7e01", "generation": 1, "status": "requested", "lastActiveAt": 103, "requestedAt": 103, "builderSlug": m.in.Slug, "sourceGatewayId": m.in.From, "sourceAssignmentEpoch": 0, "entitlementTier": "builder", "sizingTier": "m", "cause": "chat", "eventKey": "chat-1"}
	sharedCutoverCheck(t, f.db.Users.SetActivationLease(f.ctx, m.in.UID, lease, platformstate.ActivationLeaseFence{HasLeaseID: true, HasGeneration: true}))
	u, err := f.db.Users.Get(f.ctx, m.in.UID)
	sharedCutoverCheck(t, err)
	return u.ActivationLease
}

func (f *sharedCutoverFixture) reloadMoveOperation(t *testing.T, m *sharedCutoverMove) {
	t.Helper()
	op, err := f.db.Journal.GetOperation(f.ctx, m.in.OperationID)
	sharedCutoverCheck(t, err)
	m.op = *op
}

func (f *sharedCutoverFixture) queuedSharedMove(t *testing.T) sharedCutoverMove {
	t.Helper()
	ctx, db := f.ctx, f.db
	f.next++
	n := f.next
	from, to := fmt.Sprintf("shared-q%ds", n), fmt.Sprintf("shared-q%dt", n)
	uid, slug := fmt.Sprintf("queued-user-%d", n), fmt.Sprintf("queued%d", n)
	f.sharedCutoverGateway(t, from)
	f.sharedCutoverGateway(t, to)
	f.sharedCutoverUser(t, uid, slug, from)
	epoch := 0
	sharedCutoverCheck(t, db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + slug + "-coach", GatewayID: &from, AssignmentEpoch: &epoch, StoreID: fmt.Sprintf("%08x-4321-4321-4321-123456789012", n), Schema: fmt.Sprintf("agent_queued_%d", n), RecordedAt: 100}))
	opID, err := db.Journal.EnqueueOperation(ctx, map[string]any{"kind": "migrate-user", "status": "pending", "createdAt": 100, "createdBy": "fixture", "input": map[string]any{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": to}, "steps": []any{}})
	sharedCutoverCheck(t, err)
	m := sharedCutoverMove{in: HandoffRequest{UID: uid, Slug: slug, OperationID: opID, MigrationID: "mig-" + opID, From: from, To: to}}
	f.reloadMoveOperation(t, &m)
	return m
}

func TestPostgresSharedMoveProceedsPastARequestedActivationLease(t *testing.T) {
	f := sharedCutoverDB(t)
	ctx, db := f.ctx, f.db

	readsWithLease := func(t *testing.T, m sharedCutoverMove) platformstate.UserActivationLease {
		t.Helper()
		if err := f.sharedCutoverReadMove(m); err != nil {
			t.Fatalf("move read before the lease request: %v", err)
		}
		lease := f.requestActivationLease(t, m)
		if err := f.sharedCutoverReadMove(m); err != nil {
			t.Fatalf("move read after the lease request: %v", err)
		}
		return lease
	}

	t.Run("while the move is queued", func(t *testing.T) {
		readsWithLease(t, f.queuedSharedMove(t))
	})

	t.Run("while the move prepares", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		sharedCutoverCheck(t, db.Users.SetFence(ctx, m.in.UID, "migration", map[string]any{"operationId": m.in.OperationID, "state": "preparing"}, nil))
		sharedCutoverCheck(t, db.Gateways.PatchAssignment(ctx, m.in.From, m.in.UID, map[string]any{"state": "serving"}, nil))
		f.reloadMoveOperation(t, &m)
		readsWithLease(t, m)
	})

	t.Run("while the user is quiesced, through the commit", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		lease := readsWithLease(t, m)
		sharedCutoverCheck(t, commitSharedCutover(ctx, db, m.in, sharedCutoverNow, ""))
		f.sharedCutoverAssertCommitted(t, m)
		if after := f.sharedCutoverSnapshot(t, m.in).User.ActivationLease; !reflect.DeepEqual(after, lease) {
			t.Fatalf("lease after cutover %+v, want %+v", after, lease)
		}
	})

	t.Run("after the commit", func(t *testing.T) {
		m := f.sharedCutoverMove(t)
		sharedCutoverCheck(t, commitSharedCutover(ctx, db, m.in, sharedCutoverNow, ""))
		f.reloadMoveOperation(t, &m)
		readsWithLease(t, m)
	})
}

func (f *sharedCutoverFixture) allocateRequestedLease(t *testing.T, m sharedCutoverMove) {
	t.Helper()
	ctx, db := f.ctx, f.db
	u, err := db.Users.Get(ctx, m.in.UID)
	sharedCutoverCheck(t, err)
	leaseID, _ := u.ActivationLease["leaseId"].(string)
	generation := 1
	fence := platformstate.ActivationLeaseFence{HasLeaseID: true, LeaseID: &leaseID, HasGeneration: true, Generation: &generation, Statuses: []string{"requested"}}
	next := maps.Clone(u.ActivationLease)
	next["sourceGatewayId"], next["sourceAssignmentEpoch"] = u.Gateway.GatewayID, m.in.Epoch+1
	sharedCutoverCheck(t, db.Users.SetActivationLease(ctx, m.in.UID, next, fence))
	id := "isolated-" + m.in.Slug
	artifact := map[string]any{"imageRepository": "reg/octogee-gateway", "imageTag": "build"}
	sharedCutoverCheck(t, db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdBy": "fixture", "updatedBy": "fixture", "createdAt": 105, "updatedAt": 105, "configSchemaVersion": 1, "desiredRelease": 1, "latestRelease": 1, "desiredStatus": "running", "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": m.in.UID, "builderSlug": m.in.Slug, "allocation": map[string]any{"leaseId": leaseID, "generation": generation, "claimedByUid": m.in.UID}}))
	sharedCutoverCheck(t, db.Gateways.CreateInitialRelease(ctx, platformstate.GatewayRelease{GatewayID: id, Release: 1, CreatedAt: 105, CreatedBy: "fixture", Payload: artifact, PayloadHash: helm.CanonicalFingerprint(artifact)}))
	next["status"], next["targetGatewayId"], next["provisionedAt"] = "provisioning", id, 105
	sharedCutoverCheck(t, db.Users.SetActivationLease(ctx, m.in.UID, next, fence))
}

func TestPostgresCommittedSharedMoveFinishesAfterTheLeaseIsAllocated(t *testing.T) {
	f := sharedCutoverDB(t)
	ctx, db := f.ctx, f.db

	m := f.sharedCutoverMove(t)
	f.requestActivationLease(t, m)
	sharedCutoverCheck(t, commitSharedCutover(ctx, db, m.in, sharedCutoverNow, ""))
	f.allocateRequestedLease(t, m)

	sharedCutoverCheck(t, db.Journal.PatchOperation(ctx, m.in.OperationID, map[string]any{"steps": []any{map[string]any{"name": restoreStep, "status": "running", "startedAt": 105}}}, nil))
	f.reloadMoveOperation(t, &m)
	if err := f.sharedCutoverReadMove(m); err != nil {
		t.Fatalf("move read restoring schedules: %v", err)
	}

	tr, err := db.ScheduleTransfers.Get(ctx, m.in.UID, m.in.MigrationID)
	sharedCutoverCheck(t, err)
	sharedCutoverCheck(t, db.ScheduleTransfers.Patch(ctx, m.in.UID, m.in.MigrationID, map[string]any{"restoreAttemptedTo": m.in.To, "restoreAttemptedAt": 106, "restoreFailures": []any{}, "restoredTo": m.in.To, "restoredAt": 106}, tr.Revision))
	sharedCutoverCheck(t, db.Journal.PatchOperation(ctx, m.in.OperationID, map[string]any{"steps": []any{map[string]any{"name": restoreStep, "status": "done", "startedAt": 105, "completedAt": 106}, map[string]any{"name": cleanupStep, "status": "running", "startedAt": 106}}}, nil))
	f.reloadMoveOperation(t, &m)
	if err := f.sharedCutoverReadMove(m); err != nil {
		t.Fatalf("move read unmounting the source: %v", err)
	}
}
