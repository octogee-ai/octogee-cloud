package controller

import (
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

// Each case starts from the same live, approved operation while quiescing.
func testRejectedIsolatedDepartures(t *testing.T, r *rebuildRun, deleted string) {
	t.Helper()
	ctx := t.Context()
	for _, reason := range []string{"no receipt", "invalid roster", "other owner", "other registration", "recreated", "agent store", "duplicate", "job", "unknown jobs", "retained job", "changed schedule", "changed scratch", "changed workspace"} {
		t.Run(reason, func(t *testing.T) {
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			db := r.d.store
			switch reason {
			case "invalid roster":
				unrelated := []string{"octogee-unrelated-coach"}
				check(db.Users.AddAgents(ctx, r.uid, unrelated))
				defer func() { check(db.Users.RemoveAgents(ctx, r.uid, unrelated)) }()
			case "other owner", "other registration":
				check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: "another", CreatedAt: 1}))
				defer func() { check(db.Users.Delete(ctx, "another")) }()
				if reason == "other registration" {
					check(db.Users.AddAgents(ctx, "another", []string{deleted}))
					break
				}
				check(db.Users.Admit(ctx, "another", platformstate.AdmitUserInput{Slug: r.slug + "-proj-removed", Persona: map[string]any{"name": "Another"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			case "recreated":
				check(db.Workspaces.Put(ctx, map[string]any{"slug": r.slug, "id": "ws-" + r.slug, "ownerUid": r.uid, "ownerActive": true, "giteaOrgName": r.slug}))
				check(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": r.slug, "projectSlug": "removed", "ownerUid": r.uid, "ownerActive": true, "giteaRepoName": "removed", "visibility": "private", "provisioningState": "active"}))
				defer func() {
					check(db.Workspaces.DeleteProject(ctx, r.slug, "removed"))
					check(db.Workspaces.Delete(ctx, r.slug))
				}()
			case "agent store":
				check(db.AgentStores.Put(ctx, r.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: deleted, GatewayID: &r.from, StoreID: "12345678-1234-1234-1234-000000009932", Schema: "project_registered", RecordedAt: 1000}))
				defer func() { check(db.AgentStores.Delete(ctx, r.uid, deleted)) }()
			}
			err := r.tx(ctx, func(tx *platformstate.Store) error {
				coach := "octogee-" + r.slug + "-coach"
				snap := maps.Clone(nestedMap(r.u.ScheduleCheckpoint, "snapshot"))
				snap["operationId"], snap["agentIds"], snap["retainedJobIds"] = r.mig, []any{coach, deleted}, []any{}
				switch reason {
				case "no receipt":
					snap["agentIds"] = []any{coach, projectCoachID(r.slug, "unknown")}
				case "duplicate":
					snap["agentIds"] = []any{coach, deleted, deleted}
				case "job":
					snap["jobs"] = append(slices.Clone(snap["jobs"].([]any)), map[string]any{"id": "extra", "agentId": deleted})
				case "unknown jobs":
					delete(snap, "retainedJobIds")
				case "retained job":
					snap["retainedJobIds"] = []any{"unknown"}
				case "changed schedule":
					snap["jobs"] = []any{map[string]any{"id": "held", "agentId": coach, "enabled": true}}
				case "changed scratch":
					snap["scratch"] = []any{map[string]any{"jobId": "held", "content": "new note", "revision": 1, "updatedAtMs": 1, "sourceSha256": nil}}
					// Prove this is a valid schedule with only its scratch changed.
					u := *r.u
					u.ScheduleCheckpoint = maps.Clone(u.ScheduleCheckpoint)
					u.ScheduleCheckpoint["snapshot"] = withoutAgents(snap, []string{deleted})
					plan, err := adminapi.ReadRebuildPlan(ctx, tx, &u, r.from, r.epoch, textField(r.approval, "configRevision"))
					check(err)
					if plan == nil || plan.ScheduleHash == r.approval["scheduleCheckpoint"] {
						t.Fatal("expected a valid changed schedule")
					}
				case "changed workspace":
					r.u.WorkspaceCheckpoint["commits"] = map[string]any{"workspace": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}
				}
				_, _, err := r.isolatedDeparturePlan(ctx, tx, snap)
				return err
			})
			if !errors.Is(err, errRebuildApproval) {
				t.Fatalf("expected approval refusal, got %v", err)
			}
		})
	}
}
