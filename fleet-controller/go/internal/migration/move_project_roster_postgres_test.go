package migration

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresQuiescedMoveCommitsWithStorelessProjectAgent(t *testing.T) {
	f := sharedCutoverDB(t)
	for _, tc := range []struct {
		name    string
		project func(t *testing.T, m sharedCutoverMove)
	}{
		{"created", func(t *testing.T, m sharedCutoverMove) {
			sharedCutoverCheck(t, f.db.Workspaces.PutProject(f.ctx, map[string]any{"workspaceSlug": m.in.Slug, "projectSlug": "app1", "name": "App", "ownerUid": m.in.UID, "ownerActive": true, "giteaRepoName": "app1", "agent": map[string]any{"status": "provisioning", "updatedAt": int64(105)}, "provisioningState": "provisioning", "pendingVisibility": "private", "visibility": "private", "status": "building", "updatedAt": int64(105)}))
		}},
		{"restored", func(t *testing.T, m sharedCutoverMove) {
			sharedCutoverCheck(t, f.db.Workspaces.PutProject(f.ctx, map[string]any{"workspaceSlug": m.in.Slug, "projectSlug": "app1", "name": "App", "ownerUid": m.in.UID, "ownerActive": true, "giteaRepoName": "app1", "agent": map[string]any{"status": "provisioning", "updatedAt": int64(90)}, "provisioningState": "active", "visibility": "private", "status": "active", "archived": true, "archivedAt": int64(90), "commercialLifecycleStatus": "archived", "updatedAt": int64(90)}))
			sharedCutoverCheck(t, f.sharedCutoverReadMove(m))
			p, err := f.db.Workspaces.GetProject(f.ctx, m.in.Slug, "app1")
			sharedCutoverCheck(t, err)
			sharedCutoverCheck(t, f.db.Workspaces.PatchProject(f.ctx, m.in.Slug, "app1", map[string]any{"archived": false, "archivedAt": nil, "commercialLifecycleStatus": "active", "updatedAt": int64(105)}, p.Revision))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := f.sharedCutoverMove(t)
			sharedCutoverCheck(t, f.db.Workspaces.Put(f.ctx, map[string]any{"slug": m.in.Slug, "id": m.in.Slug, "ownerUid": m.in.UID, "updatedAt": int64(1)}))
			tc.project(t, m)
			if err := f.sharedCutoverReadMove(m); err != nil {
				t.Fatalf("quiesced move refused a project agent the source has not stored yet: %v", err)
			}
			sharedCutoverCheck(t, CommitSharedCutover(f.ctx, f.db, m.in, sharedCutoverNow, m.op.Revision))
			f.sharedCutoverAssertCommitted(t, m)
			op, err := f.db.Journal.GetOperation(f.ctx, m.in.OperationID)
			sharedCutoverCheck(t, err)
			m.op = *op
			if err := f.sharedCutoverReadMove(m); err != nil {
				t.Fatalf("committed move refused a project agent the target has not stored yet: %v", err)
			}
		})
	}
}

func TestPostgresIsolatedReturnRefusesProjectAgentWithoutStore(t *testing.T) {
	f := builderCutoverDB(t)
	c := f.build(t, "pod-return", "lease", "", nil)
	read := func() error {
		op, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
		f.check(err)
		return f.db.Transaction(f.ctx, platformstate.TransactionOptions{Label: "fixture", ReadOnly: true}, func(tx *platformstate.Store) error {
			_, err := ReadMove(f.ctx, tx, *op)
			return err
		})
	}
	f.check(read())
	f.check(f.db.Workspaces.Put(f.ctx, map[string]any{"slug": c.slug, "id": c.slug, "ownerUid": c.uid, "updatedAt": int64(1)}))
	f.check(f.db.Workspaces.PutProject(f.ctx, map[string]any{"workspaceSlug": c.slug, "projectSlug": "app1", "name": "App", "ownerUid": c.uid, "ownerActive": true, "giteaRepoName": "app1", "agent": map[string]any{"status": "provisioning", "updatedAt": int64(5001)}, "provisioningState": "provisioning", "visibility": "private", "status": "building", "updatedAt": int64(5001)}))
	if err := read(); err == nil || err.Error() != "source recovery PostgreSQL roster is incomplete" {
		t.Fatalf("return from an isolated source read with an unregistered project agent store: %v", err)
	}
}

func TestPostgresCommittedActivationReadsProjectAgentWithoutStore(t *testing.T) {
	f := builderCutoverDB(t)
	c := f.build(t, "activate", "lease", "", nil)
	c.committed(t)
	f.check(f.db.Workspaces.Put(f.ctx, map[string]any{"slug": c.slug, "id": c.slug, "ownerUid": c.uid, "updatedAt": int64(1)}))
	f.check(f.db.Workspaces.PutProject(f.ctx, map[string]any{"workspaceSlug": c.slug, "projectSlug": "app1", "name": "App", "ownerUid": c.uid, "ownerActive": true, "giteaRepoName": "app1", "agent": map[string]any{"status": "provisioning", "updatedAt": int64(5001)}, "provisioningState": "provisioning", "visibility": "private", "status": "building", "updatedAt": int64(5001)}))
	op, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
	f.check(err)
	err = f.db.Transaction(f.ctx, platformstate.TransactionOptions{Label: "fixture", ReadOnly: true}, func(tx *platformstate.Store) error {
		_, err := ReadMove(f.ctx, tx, *op)
		return err
	})
	if err != nil {
		t.Fatalf("committed move from a shared source refused a project agent the target has not stored yet: %v", err)
	}
}
