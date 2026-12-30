package adminapi

import (
	"context"
	"fmt"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresDurableRecoveryAfterFailedLiveReturn(t *testing.T) {
	ctx := context.Background()
	db := postgresAdminFixture(t)

	scenarios := []struct {
		name         string
		leaseStatus  string
		differentDst bool
		preStart     bool
		staleRetry   bool
		wantRearm    bool
		mutate       func(f *placementFixture, opID, uid, slug, from, priorTo string, writer placementRow, opRow placementRow)
	}{
		{name: "returning-same-target", leaseStatus: "returning", wantRearm: true},
		{name: "active-different-target", leaseStatus: "active", differentDst: true, wantRearm: true},
		{name: "returning-with-stale-retry-request", leaseStatus: "returning", staleRetry: true, wantRearm: true},
		{name: "prestart-failed-live-return", leaseStatus: "returning", preStart: true, differentDst: true, wantRearm: true},
		{name: "reject-running", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["status"] = "running"
			delete(opRow, "completedAt")
		}},
		{name: "reject-succeeded", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["status"] = "succeeded"
		}},
		{name: "reject-cutover-committed", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["cutoverCommittedAt"] = int64(25000)
		}},
		{name: "reject-not-rolled-back", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["rolledBack"] = false
		}},
		{name: "reject-handoff-not-released", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["schedulerHandoffReleased"] = false
			delete(opRow, "schedulerHandoffReleasedAt")
		}},
		{name: "reject-cancelled", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["cancellationRequestedAt"] = int64(26000)
		}},
		{name: "reject-superseded", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["supersededBy"] = placementRow{"operationId": "other-op"}
		}},
		{name: "reject-source-pod-mismatch", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			out := opRow["output"].(placementRow)
			out["sourcePodUid"] = "different-pod-uid"
		}},
		{name: "reject-final-task-exists", leaseStatus: "returning", mutate: func(f *placementFixture, opID, _, slug, from, priorTo string, _, _ placementRow) {
			migID := "mig-" + opID
			done, failure := int64(24000), "final copy interrupted"
			f.check(f.db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
				ID: platformstate.MigrationTransferTaskID(migID, "final"), Kind: "gateway-rsync-transfer",
				MigrationID: migID, Slug: slug, Mode: "final", SourceGatewayID: from, TargetGatewayID: priorTo,
				Status: "failed", Error: &failure, Attempt: 1, AttemptID: "a-final", CreatedAt: 23000, UpdatedAt: done, StartedAt: 23000, CompletedAt: &done,
			}, "", true))
		}},
		{name: "reject-schedule-not-restored", leaseStatus: "returning", mutate: func(f *placementFixture, opID, uid, slug, from, priorTo string, _, _ placementRow) {
			migID := "mig-" + opID
			tr, err := f.db.ScheduleTransfers.Get(ctx, uid, migID)
			f.check(err)
			tr.RestoredTo = priorTo
			f.check(f.db.ScheduleTransfers.Put(ctx, *tr))
		}},
		{name: "reject-writer-not-excluded", leaseStatus: "returning", mutate: func(f *placementFixture, _, _, _, from, _ string, writer placementRow, _ placementRow) {
			delete(writer, "exclusion")
			f.check(f.db.Gateways.PatchRoot(ctx, from, placementRow{"ephemeralWriter": writer}, nil))
		}},
		{name: "reject-durable-rebuild-input", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			in := opRow["input"].(placementRow)
			in["durableRebuild"] = true
		}},
		{name: "reject-pending-started", leaseStatus: "returning", mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["status"] = "pending"
			delete(opRow, "completedAt")
		}},
		{name: "reject-competing-active-op", leaseStatus: "returning", mutate: func(f *placementFixture, _, uid, _, _, to string, _, _ placementRow) {
			f.operation("competing-"+uid, placementRow{
				"kind": "migrate-user", "status": "running", "origin": "automatic", "createdBy": placementActor,
				"createdAt": 40000, "startedAt": 40000, "inputUid": uid, "gatewayId": to, "steps": []any{},
				"input": placementRow{"uid": uid},
			})
		}},
		{name: "reject-prestart-with-steps", leaseStatus: "returning", preStart: true, mutate: func(_ *placementFixture, _, _, _, _, _ string, _, opRow placementRow) {
			opRow["steps"] = []any{placementRow{"name": "keys-sync-state", "status": "done"}}
		}},
	}

	for i, tc := range scenarios {
		t.Run(tc.name, func(t *testing.T) {
			suffix := strconv.Itoa(i)
			uid := "u-doc-" + suffix
			slug := "doc" + suffix
			from := "doc" + suffix + "-s-9b9b0c13"
			to := "shared-new" + suffix
			priorTo := to
			if tc.differentDst {
				priorTo = "shared-old" + suffix
			}
			opID := "builder-return-" + from + "-g3"
			migID := "mig-" + opID
			const startedAt = int64(20000)
			const completedAt = int64(26000)
			const now = int64(50000)
			rev := strings.Repeat("c", 40)

			f := placementFixture{t: t, db: db, now: now}
			f.root(to, nil)
			f.runtime(to, f.ready(), nil)
			f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": now - 1000}}, nil))
			if tc.differentDst {
				f.root(priorTo, nil)
			}
			f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}})
			writer := placementRow{
				"podUid":  "pod-evicted-4v4zj",
				"podName": "octogee-gateway-" + from + "-4v4zj",
				"exclusion": placementRow{
					"at":     now - 5000,
					"method": "terminal-pod",
				},
			}
			f.isolated(from, uid, slug, placementRow{
				"allocation": placementRow{
					"leaseId":          "lease-g3",
					"generation":       3,
					"claimedByUid":     uid,
					"ephemeralHomeGiB": 4,
				},
				"ephemeralWriter": writer,
			})
			f.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 5, CreatedAt: 1000, UpdatedAt: 1000,
			}))
			f.mirror(uid, from)
			f.check(f.db.Users.Patch(ctx, uid, placementRow{
				"workspaceCheckpoint": placementRow{"gatewayId": from, "assignmentEpoch": 5, "commits": placementRow{"workspace": rev}, "observedAt": now - 6000},
				"scheduleCheckpoint":  placementRow{"gatewayId": from, "assignmentEpoch": 5, "observedAt": now - 6000, "snapshot": placementRow{"version": 1, "operationId": "saved", "agentIds": []string{"octogee-" + slug + "-coach"}, "jobs": []any{}, "scratch": []any{}}},
			}, nil))
			lease := placementRow{
				"leaseId":               "lease-g3",
				"generation":            3,
				"status":                tc.leaseStatus,
				"builderSlug":           slug,
				"sourceGatewayId":       priorTo,
				"sourceAssignmentEpoch": 4,
				"targetGatewayId":       from,
				"activationOperationId": "builder-activate-" + from + "-g3",
				"activeAt":              1200,
			}
			if tc.leaseStatus == "returning" {
				lease["returnOperationId"] = opID
				lease["returningAt"] = 19000
			}
			f.lease(uid, lease)

			var opRow placementRow
			if tc.preStart {
				opRow = placementRow{
					"kind":           "migrate-user",
					"status":         "failed",
					"origin":         "automatic",
					"createdBy":      placementActor,
					"createdAt":      19500,
					"completedAt":    completedAt,
					"lastProgressAt": completedAt,
					"waitingOn":      "parked; an operator resumes it",
					"attempts":       6,
					"error":          "superseded by release rollout",
					"gatewayId":      priorTo,
					"inputUid":       uid,
					"steps":          []any{},
					"attemptHistory": []any{placementRow{"attempt": 1, "classification": "transient", "startedAt": 19600, "completedAt": 19700, "error": "failed before start", "steps": []any{}}},
					"input":          placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": priorTo, "source": leaseSource},
				}
			} else {
				writerPin := placementRow{"podUid": writer["podUid"], "podName": writer["podName"]}
				steps := []any{
					placementRow{"name": "keys-sync-state", "status": "done", "startedAt": int64(20000), "completedAt": int64(21000)},
					placementRow{"name": "pre-sync-state", "status": "done", "startedAt": int64(21000), "completedAt": int64(22000)},
					placementRow{"name": "wait-for-active-work", "status": "done", "startedAt": int64(22000), "completedAt": int64(23000)},
					placementRow{"name": "quiesce-source", "status": "done", "startedAt": int64(23000), "completedAt": int64(24000)},
					placementRow{"name": "remove-schedules", "status": "failed", "startedAt": int64(24000), "completedAt": int64(25000)},
					placementRow{"name": "rollback:unmount-target", "status": "done", "startedAt": int64(25000), "completedAt": completedAt},
				}
				opRow = placementRow{
					"kind":                       "migrate-user",
					"status":                     "failed",
					"origin":                     "automatic",
					"createdBy":                  placementActor,
					"createdAt":                  19500,
					"startedAt":                  startedAt,
					"firstStartedAt":             startedAt,
					"completedAt":                completedAt,
					"lastProgressAt":             completedAt,
					"rolledBack":                 true,
					"error":                      "remove-schedules failed",
					"gatewayId":                  priorTo,
					"inputUid":                   uid,
					"steps":                      steps,
					"schedulerHandoff":           placementRow{"migrationId": fmt.Sprintf("%s:scheduler:1:claim:%d", migID, startedAt), "uid": uid, "slug": slug, "fromGatewayId": from, "toGatewayId": priorTo, "scheduleTransfer": true},
					"schedulerHandoffReleased":   true,
					"schedulerHandoffReleasedAt": completedAt,
					"output": placementRow{
						"sharedMoveVersion": "1",
						"sourcePodUid":      writer["podUid"],
						"disklessWriter":    placementRow{"gatewayId": from, "sizeGiB": float64(4), "writer": writerPin},
					},
					"input": placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": priorTo, "source": leaseSource},
				}
				if tc.staleRetry {
					opRow["retryRequestedAt"] = completedAt + 1000
					opRow["retryRequestedBy"] = "op-admin"
				}
				keysEnd := int64(20900)
				preEnd := int64(21900)
				f.check(f.db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
					ID: platformstate.MigrationTransferTaskID(migID, "keys"), Kind: "gateway-rsync-transfer",
					MigrationID: migID, Slug: slug, Mode: "keys", SourceGatewayID: from, TargetGatewayID: priorTo,
					Status: "succeeded", Attempt: 1, AttemptID: "a-keys", CreatedAt: 20100, UpdatedAt: keysEnd, StartedAt: 20100, CompletedAt: &keysEnd,
				}, "", true))
				f.check(f.db.MigrationTasks.Claim(ctx, platformstate.MigrationTransferTask{
					ID: platformstate.MigrationTransferTaskID(migID, "pre"), Kind: "gateway-rsync-transfer",
					MigrationID: migID, Slug: slug, Mode: "pre", SourceGatewayID: from, TargetGatewayID: priorTo,
					Status: "succeeded", Attempt: 1, AttemptID: "a-pre", CreatedAt: 21100, UpdatedAt: preEnd, StartedAt: 21100, CompletedAt: &preEnd,
				}, "", true))
				f.check(f.db.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{
					UID: uid, MigrationID: migID, Slug: slug, SourceGatewayID: from, TargetGatewayID: priorTo,
					Records: []any{}, Skipped: []any{}, SnapshotAt: 23500,
					RestoreAttemptedTo: from, RestoredTo: from, RestoreAttemptedAt: completedAt, RestoredAt: completedAt,
					RestoreFailures: []any{},
				}))
			}

			if tc.mutate != nil {
				tc.mutate(&f, opID, uid, slug, from, priorTo, writer, opRow)
			}
			f.operation(opID, opRow)

			m := PlacementMove{UID: uid, Slug: slug, From: from, To: to, ID: opID, Source: leaseSource, DurableRecovery: true}
			getOp := func() *platformstate.OperationRecord {
				op, err := f.db.Journal.GetOperation(ctx, opID)
				f.check(err)
				return op
			}
			before := getOp()
			assertUnchanged := func() {
				t.Helper()
				after := getOp()
				if after.Revision != before.Revision || !reflect.DeepEqual(after.Input, before.Input) || after.Status != before.Status {
					t.Fatalf("state changed on refusal or dry-run: before=%+v after=%+v", before, after)
				}
			}

			dryOut, dryErr := m.Enqueue(ctx, f.db, now, true)
			if tc.wantRearm != (dryErr == nil) {
				t.Fatalf("dry-run wantRearm=%v err=%v out=%v", tc.wantRearm, dryErr, dryOut)
			}
			if tc.wantRearm && dryOut["outcome"] != "rearmed" {
				t.Fatalf("expected dry-run outcome rearmed, got %v", dryOut["outcome"])
			}
			assertUnchanged()

			out, err := m.Enqueue(ctx, f.db, now, false)
			if !tc.wantRearm {
				if err == nil {
					t.Fatalf("expected refusal for %s, got out=%v", tc.name, out)
				}
				assertUnchanged()
				return
			}
			f.check(err)
			if out["outcome"] != "rearmed" {
				t.Fatalf("expected outcome rearmed, got %v", out["outcome"])
			}
			after := getOp()
			if after.Status != "pending" || after.Input["durableRecovery"] != true || after.Input["toGatewayId"] != to ||
				ptrStringValue(after.GatewayID) != to || after.StartedAt != nil || after.FirstStartedAt != nil ||
				after.CompletedAt != nil || after.Error != nil || after.RolledBack != nil ||
				len(after.Steps) != 0 || len(after.Output) != 0 || after.SchedulerHandoff != nil ||
				after.SchedulerHandoffReleased != nil || after.SchedulerHandoffReleasedAt != nil ||
				after.RetryRequestedAt != nil || after.RetryRequestedBy != nil {
				t.Fatalf("rearmed durable recovery operation not cleanly reset: %+v", after)
			}
			if tc.preStart {
				if after.Attempts != nil || len(after.AttemptHistory) != 0 {
					t.Fatalf("expected empty history for pre-start rearm, got attempts=%v history=%+v", after.Attempts, after.AttemptHistory)
				}
			} else {
				archive := fmt.Sprintf("rollback-%s-%d", opID, startedAt)
				if after.Attempts == nil || *after.Attempts != 1 || len(after.AttemptHistory) != 1 {
					t.Fatalf("expected 1 archived rolled-back attempt, got attempts=%v history=%+v", after.Attempts, after.AttemptHistory)
				}
				entry, _ := after.AttemptHistory[0].(map[string]any)
				if entry["classification"] != "rolled-back" || entry["archivedMigrationId"] != archive || entry["targetGatewayId"] != priorTo {
					t.Fatalf("unexpected attemptHistory entry: %+v", entry)
				}
				if tc.staleRetry {
					if entry["retryRequestedBy"] != "op-admin" || rollbackNumber(entry["retryRequestedAt"]) != completedAt+1000 {
						t.Fatalf("expected stale retry metadata archived, got %+v", entry)
					}
				}
				liveTransfer, err := f.db.ScheduleTransfers.Get(ctx, uid, migID)
				f.check(err)
				if liveTransfer != nil {
					t.Fatalf("expected active schedule transfer to be archived before durable recovery, got %+v", liveTransfer)
				}
				archivedTransfer, err := f.db.ScheduleTransfers.Get(ctx, uid, archive)
				f.check(err)
				if archivedTransfer == nil || archivedTransfer.RestoredTo != from {
					t.Fatalf("expected archived schedule transfer at %s, got %+v", archive, archivedTransfer)
				}
				for _, mode := range []string{"keys", "pre"} {
					archivedTask, err := f.db.MigrationTasks.Get(ctx, platformstate.MigrationTransferTaskID(archive, mode))
					f.check(err)
					if archivedTask == nil || archivedTask.Status != "succeeded" {
						t.Fatalf("expected archived %s transfer task at %s, got %+v", mode, archive, archivedTask)
					}
				}
			}

			replay, err := m.Enqueue(ctx, f.db, now+1, false)
			f.check(err)
			if replay["outcome"] != "already-enqueued" {
				t.Fatalf("expected replay already-enqueued, got %v", replay["outcome"])
			}
		})
	}
}
