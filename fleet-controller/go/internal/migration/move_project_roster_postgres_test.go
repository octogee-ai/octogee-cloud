package migration

import "testing"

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
			sharedCutoverCheck(t, CommitSharedCutover(f.ctx, f.db, m.in, sharedCutoverNow))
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
