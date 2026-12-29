package adminapi

import (
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func guestRelease(gatewayID, image string) platformstate.GatewayRelease {
	return platformstate.GatewayRelease{GatewayID: gatewayID, Release: 1, CreatedAt: 1, CreatedBy: "fixture", PayloadHash: "hash-" + image, Payload: map[string]any{
		"openclawSourceSha": strings.Repeat("a", 40),
		"profileImages":     map[string]any{"isolated": map[string]any{"imageRepository": "registry.example/builder", "imageTag": "build@sha256:" + strings.Repeat(image, 64)}},
		"gatewayEdgeImage":  map[string]any{"imageRepository": "registry.example/edge", "imageTag": "build@sha256:" + strings.Repeat("e", 64)},
	}}
}

func assertReleaseHold(t *testing.T, err error) {
	t.Helper()
	var refusal *HTTPRefusalError
	if !errors.As(err, &refusal) || refusal.Body["reasonCode"] != "assignment-changed" || refusal.Body["reason"] != "migration endpoints not settled" {
		t.Fatal("release mismatch must use the refusal Product retries", err)
	}
}

func TestPostgresLiveReturnAdmission(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	for i, scenario := range []string{"idle", "direct", "admin", "legacy-admin", "advance-first", "prepared", "prepared-explicit", "unrequested", "wrong-actor", "wrong-epoch", "wrong-operation", "missing-activation", "wrong-generation", "wrong-target", "target-unready", "release-mismatch", "release-missing"} {
		t.Run(scenario, func(t *testing.T) {
			suffix := strconv.Itoa(i)
			uid, slug, from, to := "u-ret-"+suffix, "bob"+suffix, "builder-bob"+suffix, "shared-blue"+suffix
			activation := "builder-activate-" + from + "-g19"
			m := PlacementMove{UID: uid, Slug: slug, From: from, To: to, ID: "builder-return-" + from + "-g19", Source: leaseSource}
			f := placementFixture{t: t, db: db, now: 50000}
			f.root(to, nil)
			f.runtime(to, f.ready(), nil)
			if scenario != "target-unready" {
				f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
			}
			f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}})
			f.isolated(from, uid, slug, placementRow{"allocation": placementRow{"leaseId": "lease", "generation": 19, "claimedByUid": uid}})
			f.check(f.db.Gateways.CreateInitialRelease(ctx, guestRelease(to, "b")))
			switch scenario {
			case "release-missing":
			case "release-mismatch":
				f.check(f.db.Gateways.CreateInitialRelease(ctx, guestRelease(from, "c")))
			default:
				f.check(f.db.Gateways.CreateInitialRelease(ctx, guestRelease(from, "b")))
			}
			f.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 27, CreatedAt: 1000, UpdatedAt: 1000}))
			f.mirror(uid, from)
			l := placementRow{"leaseId": "lease", "generation": 19, "status": "active", "builderSlug": slug, "sourceGatewayId": "shared-old", "sourceAssignmentEpoch": 26, "targetGatewayId": from, "activationOperationId": activation, "activeAt": 1200, "pendingDemand": placementRow{"eventKey": "demand"}}
			if scenario == "prepared" || scenario == "prepared-explicit" {
				f.isolated("gw-preparing"+suffix, uid, slug, nil)
				f.runtime("gw-preparing"+suffix, f.ready(), nil)
				f.check(f.db.FleetRegistry.Patch(ctx, "gw-preparing"+suffix, placementRow{"vmHome": placementRow{"durableRebuildCandidate": placementRow{"phase": "preparing"}}}, nil))
			}
			switch scenario {
			case "admin", "prepared-explicit":
				l["returnRequestedAt"] = 1500
			case "advance-first":
				l["status"], l["returningAt"], l["returnOperationId"] = "returning", 1500, m.ID
			case "legacy-admin", "unrequested", "wrong-actor", "wrong-epoch", "wrong-operation", "missing-activation":
				meta := placementRow{"returnRequestedBy": "admin", "returnRequestedAt": 1500}
				l["status"], l["reason"], l["metadata"] = "returning", "admin-return", meta
				if scenario == "wrong-actor" {
					meta["returnRequestedBy"] = ""
				}
				if scenario == "wrong-epoch" {
					l["sourceAssignmentEpoch"] = 27
				}
				if scenario == "wrong-operation" {
					l["returnOperationId"] = "builder-return-" + from + "-g18"
				}
				if scenario == "unrequested" {
					delete(l, "metadata")
				}
				if scenario != "missing-activation" {
					f.operation(activation, placementRow{"kind": "migrate-user", "origin": "automatic", "status": "succeeded", "createdAt": 1, "startedAt": 10, "completedAt": 1300, "rolledBack": false, "cutoverCommittedAt": 1000, "schedulerHandoffReleased": true, "schedulerHandoffReleasedAt": 1300, "inputUid": uid, "gatewayId": from, "input": placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": "shared-old", "toGatewayId": from, "source": leaseSource}})
				}
			case "wrong-generation":
				l["generation"] = 20
			case "wrong-target":
				l["targetGatewayId"] = "builder-other"
			}
			f.lease(uid, l)
			user := func() *platformstate.PlatformUserRecord { u, e := f.db.Users.Get(ctx, uid); f.check(e); return u }
			before := user()
			assertUnchanged := func() {
				t.Helper()
				op, e := f.db.Journal.GetOperation(ctx, m.ID)
				f.check(e)
				if op != nil || user().Revision != before.Revision {
					t.Fatal("changed state on refusal or preview")
				}
			}
			success := scenario == "direct" || scenario == "idle" || scenario == "admin" || scenario == "legacy-admin" || scenario == "advance-first" || scenario == "prepared-explicit"
			_, err := m.Enqueue(ctx, f.db, f.now, true)
			if success != (err == nil) {
				t.Fatal("dry-run", err)
			}
			assertUnchanged()
			var retryAfter int64
			if scenario == "idle" || scenario == "direct" {
				f.check(f.db.FleetRegistry.Create(ctx, placementRow{"gatewayId": from, "runtime": "gce-vm", "lifecycle": "serving", "createdAt": 1, "release": 1, "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": f.ready(slug), "vmHome": placementRow{"idleActivityAt": 1800, "idleSleep": placementRow{"epoch": 5000}}}))
				q := leaseCommand{uid: uid, id: "lease", from: "active", to: "returning", operation: m.ID, generation: 19}
				deps := &ServerDeps{Store: f.db, Now: func() time.Time { return time.UnixMilli(f.now) }}
				if scenario == "direct" {
					_, err = q.apply(ctx, deps, true)
					var refusal *HTTPRefusalError
					if !errors.As(err, &refusal) || refusal.Status != 409 || refusal.Body["reasonCode"] != "isolated-fence" || refusal.Body["reason"] != "isolated gateway must wake before changing the return lease" {
						t.Fatal("expected a retryable wake hold on lease preview", err)
					}
					assertUnchanged()
					preview, e := f.db.FleetRegistry.Get(ctx, from)
					f.check(e)
					if preview.VMHome["idleSleep"].(placementRow)["wakeRequestedAt"] != nil {
						t.Fatal("preview requested wake")
					}
					if _, e = q.apply(ctx, deps, false); e == nil {
						t.Fatal("lease changed before wake")
					}
				} else {
					_, err = m.Enqueue(ctx, f.db, f.now, true)
					assertReleaseHold(t, err)
					preview, e := f.db.FleetRegistry.Get(ctx, from)
					f.check(e)
					if preview.VMHome["idleSleep"].(placementRow)["wakeRequestedAt"] != nil {
						t.Fatal("preview requested wake")
					}
					_, err = m.Enqueue(ctx, f.db, f.now, false)
					assertReleaseHold(t, err)
				}
				assertUnchanged()
				guest, e := f.db.FleetRegistry.Get(ctx, from)
				f.check(e)
				receipt := guest.VMHome["idleSleep"].(placementRow)
				if receipt["wakeRequestedAt"] != float64(f.now) || receipt["returnRequestedAt"] != float64(f.now) || guest.VMHome["idleActivityAt"] != float64(1800) {
					t.Fatal("no durable wake before return")
				}
				// Simulate controller completion, then retry within the
				// return-specific deadline without inventing user activity.
				retryAfter = f.now + int64(5*time.Minute/time.Millisecond)
				delete(guest.VMHome, "idleSleep")
				guest.VMHome["idleRetryAfter"] = retryAfter
				f.check(f.db.FleetRegistry.Patch(ctx, from, placementRow{"vmHome": guest.VMHome}, nil))
				f.now++
				if scenario == "direct" {
					_, err = q.apply(ctx, deps, false)
					f.check(err)
					if user().ActivationLease["status"] != "returning" {
						t.Fatal("direct return could not retry after wake")
					}
				}
			}
			out, err := m.Enqueue(ctx, f.db, f.now, false)
			if !success {
				if err == nil {
					t.Fatal("unsafe return accepted")
				}
				assertUnchanged()
				if scenario == "release-mismatch" {
					assertReleaseHold(t, err)
					f.check(f.db.Gateways.ReplaceRelease(ctx, guestRelease(from, "b")))
					out, err = m.Enqueue(ctx, f.db, f.now, false)
					f.check(err)
					if out["outcome"] != "created" || user().ActivationLease["returnOperationId"] != m.ID {
						t.Fatal("return stayed held after the releases matched", out)
					}
				}
				return
			}
			f.check(err)
			after := user()
			next := after.ActivationLease
			if out["outcome"] != "created" || next["status"] != "returning" || next["returnOperationId"] != m.ID || next["returningAt"] == nil || next["pendingDemand"] == nil {
				t.Fatal("incomplete atomic return", next)
			}
			if scenario == "idle" || scenario == "direct" {
				guest, e := f.db.FleetRegistry.Get(ctx, from)
				f.check(e)
				if guest.VMHome["idleActivityAt"] != float64(1800) || guest.VMHome["idleRetryAfter"] != float64(retryAfter) {
					t.Fatal("return admission changed activity or retry window")
				}
			}
			if scenario == "legacy-admin" && (next["returnRequestedAt"] != float64(1500) || next["returnRequestedBy"] != "admin" || next["metadata"] == nil) {
				t.Fatal("request evidence lost", next)
			}
			again, err := m.Enqueue(ctx, f.db, f.now+1, false)
			f.check(err)
			q := leaseCommand{uid: uid, id: "lease", from: "active", to: "returning", operation: m.ID, generation: 19}
			_, err = q.apply(ctx, &ServerDeps{Store: f.db, Now: time.Now}, false)
			f.check(err)
			if again["outcome"] != "already-enqueued" || user().Revision != after.Revision {
				t.Fatal("replay changed lease")
			}
		})
	}
}

func TestReusablePreStartFailedReturn(t *testing.T) {
	str := func(s string) *string { return &s }
	i64 := func(v int64) *int64 { return &v }
	nint := func(v int) *int { return &v }
	bval := func(v bool) *bool { return &v }

	m := PlacementMove{
		UID:    "u-1",
		Slug:   "ceckert",
		From:   "ceckert-m-cf3cad90",
		To:     "shared-new",
		ID:     "builder-return-ceckert-m-cf3cad90-g69",
		Source: leaseSource,
	}
	src := &platformstate.GatewayRoot{GatewayID: m.From, GatewayClass: "isolated"}
	dst := &platformstate.GatewayRoot{GatewayID: m.To, GatewayClass: "shared"}
	base := func() *platformstate.OperationRecord {
		return &platformstate.OperationRecord{
			ID:             m.ID,
			Kind:           "migrate-user",
			Status:         "failed",
			Origin:         str("automatic"),
			CreatedBy:      str(placementActor),
			CreatedAt:      1000,
			CompletedAt:    i64(5000),
			LastProgressAt: i64(5000),
			WaitingOn:      str("parked; an operator resumes it"),
			Attempts:       nint(6),
			Error:          str("superseded by release 11 rollout before ship_prod convergence"),
			GatewayID:      str("shared-retired"),
			InputUID:       str(m.UID),
			ExpireAt:       i64(9000),
			Steps:          []any{},
			AttemptHistory: []any{
				map[string]any{"attempt": 1, "classification": "transient", "startedAt": 1100, "completedAt": 1200, "error": "migrate-user failed (abc)", "steps": []any{}},
			},
			Input: map[string]any{
				"uid":           m.UID,
				"userSlug":      m.Slug,
				"fromGatewayId": m.From,
				"toGatewayId":   "shared-retired",
				"source":        leaseSource,
			},
		}
	}

	if !reusablePreStartFailedReturn(base(), m, src, dst) {
		t.Fatal("expected pre-start failed return to be reusable")
	}
	withFalseRollback := base()
	withFalseRollback.RolledBack = bval(false)
	if !reusablePreStartFailedReturn(withFalseRollback, m, src, dst) {
		t.Fatal("expected pre-start failed return with rolledBack=false to be reusable")
	}
	withPreStartCancel := base()
	withPreStartCancel.RolledBack = bval(true)
	withPreStartCancel.Error = str(migration.CancelledBeforeStart)
	if !reusablePreStartFailedReturn(withPreStartCancel, m, src, dst) {
		t.Fatal("expected pre-start operator-cancelled return with rolledBack=true to be reusable")
	}

	rejections := []struct {
		name   string
		mutate func(*platformstate.OperationRecord, *PlacementMove, *platformstate.GatewayRoot, *platformstate.GatewayRoot)
	}{
		{"started", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.StartedAt = i64(2000)
		}},
		{"firstStarted", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.FirstStartedAt = i64(2000)
		}},
		{"lastResumed", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.LastResumedAt = i64(2000)
		}},
		{"steps", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Steps = []any{map[string]any{"name": "quiesce"}}
		}},
		{"attemptHistorySteps", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.AttemptHistory = []any{map[string]any{"attempt": 1, "steps": []any{map[string]any{"name": "quiesce"}}}}
		}},
		{"progress", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Progress = []any{map[string]any{"stage": "copy"}}
		}},
		{"output", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Output = map[string]any{"phase": "quiescing"}
		}},
		{"rolledBackTrue", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.RolledBack = bval(true)
		}},
		{"cutoverCommitted", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.CutoverCommittedAt = i64(3000)
		}},
		{"schedulerHandoff", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.SchedulerHandoff = map[string]any{"id": "h"}
		}},
		{"sourceTransferExecution", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.SourceTransferExecution = map[string]any{"id": "t"}
		}},
		{"userMigrationV2", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.UserMigrationV2 = map[string]any{"phase": "copy"}
		}},
		{"cancellationRequested", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.CancellationRequestedAt = i64(4000)
		}},
		{"cancelledByDeletion", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.CancelledByDeletionID = str("del-1")
		}},
		{"superseded", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.SupersededBy = map[string]any{"operationId": "op-2"}
		}},
		{"retryRequested", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.RetryRequestedAt = i64(4000)
		}},
		{"restoreAttempt", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.RestoreAttempt = map[string]any{"attempt": 1}
		}},
		{"sourceRuntimeRecovery", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.SourceRuntimeRecovery = map[string]any{"phase": "pending"}
		}},
		{"statusRolledBack", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Status = "rolled-back"
		}},
		{"durableRecoveryInput", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Input["durableRecovery"] = true
		}},
		{"durableRebuildInput", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Input["durableRebuild"] = true
		}},
		{"wrongFromGateway", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.Input["fromGatewayId"] = "other-iso"
		}},
		{"gatewayIdMismatch", func(op *platformstate.OperationRecord, _ *PlacementMove, _, _ *platformstate.GatewayRoot) {
			op.GatewayID = str("shared-other")
		}},
		{"nonLeaseSource", func(_ *platformstate.OperationRecord, mv *PlacementMove, _, _ *platformstate.GatewayRoot) {
			mv.Source = placementSource
		}},
		{"durableRecoveryMove", func(_ *platformstate.OperationRecord, mv *PlacementMove, _, _ *platformstate.GatewayRoot) {
			mv.DurableRecovery = true
		}},
		{"sharedSourceClass", func(_ *platformstate.OperationRecord, _ *PlacementMove, s, _ *platformstate.GatewayRoot) {
			s.GatewayClass = "shared"
		}},
		{"isolatedTargetClass", func(_ *platformstate.OperationRecord, _ *PlacementMove, _, d *platformstate.GatewayRoot) {
			d.GatewayClass = "isolated"
		}},
	}

	for _, tc := range rejections {
		t.Run(tc.name, func(t *testing.T) {
			op := base()
			mv := m
			s := *src
			d := *dst
			tc.mutate(op, &mv, &s, &d)
			if reusablePreStartFailedReturn(op, mv, &s, &d) {
				t.Fatalf("expected %s to be rejected", tc.name)
			}
		})
	}
}

func TestPostgresRearmPreStartFailedReturn(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	scenarios := []string{"rearm-active-new-target", "rearm-returning-same-target", "rearm-prestart-cancelled", "reject-started", "reject-steps", "reject-cutover", "reject-cancelled", "release-mismatch"}
	for i, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			suffix := strconv.Itoa(i)
			uid, slug, from, to := "u-rearm-"+suffix, "rearm"+suffix, "builder-rearm"+suffix, "shared-new"+suffix
			priorTo := "shared-old" + suffix
			if scenario == "rearm-returning-same-target" {
				priorTo = to
			}
			m := PlacementMove{UID: uid, Slug: slug, From: from, To: to, ID: "builder-return-" + from + "-g69", Source: leaseSource}
			f := placementFixture{t: t, db: db, now: 50000}
			f.root(to, nil)
			f.runtime(to, f.ready(), nil)
			f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49000}}, nil))
			f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}})
			f.isolated(from, uid, slug, placementRow{"allocation": placementRow{"leaseId": "lease", "generation": 69, "claimedByUid": uid}})
			f.check(f.db.Gateways.CreateInitialRelease(ctx, guestRelease(to, "b")))
			image := "b"
			if scenario == "release-mismatch" {
				image = "c"
			}
			f.check(f.db.Gateways.CreateInitialRelease(ctx, guestRelease(from, image)))
			f.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 170, CreatedAt: 1000, UpdatedAt: 1000}))
			f.mirror(uid, from)
			l := placementRow{"leaseId": "lease", "generation": 69, "status": "active", "builderSlug": slug, "sourceGatewayId": priorTo, "sourceAssignmentEpoch": 169, "targetGatewayId": from, "activationOperationId": "builder-activate-" + from + "-g69", "activeAt": 1200}
			if scenario == "rearm-returning-same-target" {
				l["status"], l["returningAt"], l["returnOperationId"] = "returning", 1500, m.ID
			}
			f.lease(uid, l)

			priorRow := placementRow{
				"kind":           "migrate-user",
				"status":         "failed",
				"origin":         "automatic",
				"createdBy":      placementActor,
				"createdAt":      2000,
				"completedAt":    4000,
				"lastProgressAt": 4000,
				"waitingOn":      "parked; an operator resumes it",
				"attempts":       6,
				"error":          "superseded by release 11 rollout before ship_prod convergence",
				"gatewayId":      priorTo,
				"inputUid":       uid,
				"expireAt":       99999,
				"steps":          []any{},
				"attemptHistory": []any{placementRow{"attempt": 1, "classification": "transient", "startedAt": 2100, "completedAt": 2200, "error": "migrate-user failed (deadbeef)", "steps": []any{}}},
				"input":          placementRow{"uid": uid, "userSlug": slug, "fromGatewayId": from, "toGatewayId": priorTo, "source": leaseSource},
			}
			switch scenario {
			case "rearm-prestart-cancelled":
				priorRow["rolledBack"] = true
				priorRow["error"] = migration.CancelledBeforeStart
			case "reject-started":
				priorRow["startedAt"] = 2100
			case "reject-steps":
				priorRow["steps"] = []any{placementRow{"name": "quiesce", "status": "done"}}
			case "reject-cutover":
				priorRow["cutoverCommittedAt"] = 3500
			case "reject-cancelled":
				priorRow["cancellationRequestedAt"] = 3600
			}
			f.operation(m.ID, priorRow)

			getOp := func() *platformstate.OperationRecord {
				op, e := f.db.Journal.GetOperation(ctx, m.ID)
				f.check(e)
				return op
			}
			getUser := func() *platformstate.PlatformUserRecord { u, e := f.db.Users.Get(ctx, uid); f.check(e); return u }
			beforeOp, beforeUser := getOp(), getUser()
			assertUnchanged := func() {
				t.Helper()
				if getOp().Revision != beforeOp.Revision || getUser().Revision != beforeUser.Revision {
					t.Fatal("changed state on refusal or preview")
				}
			}

			shouldSucceed := scenario == "rearm-active-new-target" || scenario == "rearm-returning-same-target" || scenario == "rearm-prestart-cancelled"
			dryOut, err := m.Enqueue(ctx, f.db, f.now, true)
			if shouldSucceed != (err == nil) {
				t.Fatalf("dry-run unexpected err=%v", err)
			}
			if shouldSucceed && dryOut["outcome"] != "rearmed" {
				t.Fatalf("expected dry-run outcome rearmed, got %v", dryOut["outcome"])
			}
			assertUnchanged()

			out, err := m.Enqueue(ctx, f.db, f.now, false)
			if !shouldSucceed {
				if err == nil {
					t.Fatal("unsafe pre-start rearm accepted")
				}
				assertUnchanged()
				if scenario == "release-mismatch" {
					assertReleaseHold(t, err)
					f.check(f.db.Gateways.ReplaceRelease(ctx, guestRelease(from, "b")))
					out, err = m.Enqueue(ctx, f.db, f.now, false)
					f.check(err)
					if out["outcome"] != "rearmed" || getOp().Status != "pending" {
						t.Fatal("failed return stayed held after the releases matched", out)
					}
				}
				return
			}
			f.check(err)
			if out["outcome"] != "rearmed" {
				t.Fatalf("expected outcome rearmed, got %v", out["outcome"])
			}
			afterOp, afterUser := getOp(), getUser()
			if afterOp.Status != "pending" || afterOp.CreatedAt != 2000 || ptrStringValue(afterOp.GatewayID) != to || afterOp.Input["toGatewayId"] != to ||
				afterOp.StartedAt != nil || afterOp.CompletedAt != nil || afterOp.LastProgressAt != nil || afterOp.WaitingOn != nil ||
				afterOp.Attempts != nil || afterOp.Error != nil || afterOp.RolledBack != nil || len(afterOp.AttemptHistory) != 0 || afterOp.ExpireAt != nil || len(afterOp.Steps) != 0 {
				t.Fatalf("rearmed operation not cleanly reset: %+v", afterOp)
			}
			next := afterUser.ActivationLease
			if next["status"] != "returning" || next["returnOperationId"] != m.ID || next["returningAt"] == nil {
				t.Fatalf("lease not bound on rearm: %+v", next)
			}
			again, err := m.Enqueue(ctx, f.db, f.now+1, false)
			f.check(err)
			if again["outcome"] != "already-enqueued" || getOp().Revision != afterOp.Revision || getUser().Revision != afterUser.Revision {
				t.Fatalf("replay mutated rearmed return: out=%v", again)
			}
		})
	}
}

func TestPostgresVMSleepProjection(t *testing.T) {
	ctx := t.Context()
	f := placementFixture{t: t, db: postgresAdminFixture(t)}
	const id, uid, slug = "builder-bob", "uid-bob", "bob"
	f.user(uid, slug, "", nil)
	f.isolated(id, uid, slug, nil)
	f.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, State: "serving", Source: "migrate-user", Epoch: 2, CreatedAt: 1000, UpdatedAt: 1000}))
	f.mirror(uid, id)
	f.check(f.db.FleetRegistry.Create(ctx, placementRow{
		"gatewayId": id, "runtime": "gce-vm", "lifecycle": "serving", "createdAt": 1, "release": 1, "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": f.ready(slug),
		"vmInstance": placementRow{"ownerUid": uid, "builderSlug": slug}, "vm": placementRow{"instanceId": "42", "status": "SUSPENDED", "startedAt": 10},
		"vmHome": placementRow{"idleActivityAt": 1800, "idleSleep": placementRow{"epoch": 5000, "assignmentEpoch": 2, "assignedAt": 1000, "uid": uid, "slug": slug, "leaseId": "lease-bob", "generation": 1, "instanceId": "42", "nextWakeAt": 12000}},
	}))
	root, e := f.db.Gateways.GetRoot(ctx, id)
	f.check(e)
	project := func() *platformstate.GatewaySleepState {
		rt, e := f.db.FleetRegistry.Get(ctx, id)
		f.check(e)
		return gatewaySleepView(*root, rt, nil)
	}
	if ss := project(); ss == nil || ss.SleepState != "sleeping" || ss.NextScheduledWakeAt == nil || *ss.NextScheduledWakeAt != 12000 {
		t.Fatal("missing current sleep receipt", ss)
	}
	root.Allocation.Generation++
	if project() != nil {
		t.Fatal("previous lease projected on replacement")
	}
	root.Allocation.Generation--
	f.check(f.db.FleetRegistry.Patch(ctx, id, placementRow{"vm": placementRow{"instanceId": "43", "status": "SUSPENDED", "startedAt": 10}}, nil))
	if project() != nil {
		t.Fatal("previous instance projected on replacement")
	}
	f.check(f.db.FleetRegistry.Patch(ctx, id, placementRow{"vm": placementRow{"instanceId": "42", "status": "SUSPENDED", "startedAt": 10}}, nil))
	f.check(f.db.Gateways.PatchAssignment(ctx, id, uid, placementRow{"epoch": 3}, nil))
	if project() != nil {
		t.Fatal("previous assignment projected on replacement")
	}
}

func TestReturnReleasesCompatible(t *testing.T) {
	payload := func(shaChar, imgChar, edgeChar string) map[string]any {
		return map[string]any{
			"openclawSourceSha": strings.Repeat(shaChar, 40),
			"profileImages":     map[string]any{"isolated": map[string]any{"imageRepository": "registry.example/builder", "imageTag": "build@sha256:" + strings.Repeat(imgChar, 64)}},
			"gatewayEdgeImage":  map[string]any{"imageRepository": "registry.example/edge", "imageTag": "build@sha256:" + strings.Repeat(edgeChar, 64)},
		}
	}
	shared := platformstate.GatewayRoot{GatewayID: "shared-1", GatewayClass: "shared"}
	persistent := platformstate.GatewayRoot{
		GatewayID:    "builder-vm",
		GatewayClass: "isolated",
		Allocation:   &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease", Generation: 1, ClaimedByUID: "u1"},
	}
	ephemGiB := 4
	ephemeral := platformstate.GatewayRoot{
		GatewayID:    "builder-pod",
		GatewayClass: "isolated",
		Allocation:   &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease", Generation: 1, ClaimedByUID: "u1", EphemeralHomeGiB: &ephemGiB},
	}
	zeroGiB := 0
	zeroEphem := platformstate.GatewayRoot{
		GatewayID:    "builder-zero",
		GatewayClass: "isolated",
		Allocation:   &platformstate.IsolatedGatewayAllocation{Kind: "disposable-builder", LeaseID: "lease", Generation: 1, ClaimedByUID: "u1", EphemeralHomeGiB: &zeroGiB},
	}

	oldRel := payload("a", "1", "e")
	newerSHASameImages := payload("b", "1", "e")
	newerImageSameOC := payload("a", "2", "f")
	newerBuild := payload("b", "2", "f")
	malformed := map[string]any{"openclawSourceSha": "not-a-sha"}

	for _, tc := range []struct {
		name       string
		src, dst   platformstate.GatewayRoot
		fromP, toP map[string]any
		want       bool
	}{
		{"persistent matching", persistent, shared, oldRel, oldRel, true},
		{"persistent image mismatch", persistent, shared, oldRel, newerImageSameOC, false},
		{"persistent openclaw sha mismatch", persistent, shared, oldRel, newerSHASameImages, false},
		{"ephemeral matching", ephemeral, shared, oldRel, oldRel, true},
		{"ephemeral rolled-ahead image same openclaw", ephemeral, shared, oldRel, newerImageSameOC, true},
		{"ephemeral rolled-ahead openclaw build", ephemeral, shared, oldRel, newerBuild, true},
		{"ephemeral malformed source", ephemeral, shared, malformed, newerBuild, false},
		{"ephemeral malformed target", ephemeral, shared, oldRel, malformed, false},
		{"ephemeral zero gib rejected on mismatch", zeroEphem, shared, oldRel, newerBuild, false},
		{"activation into ephemeral rejected on mismatch", shared, ephemeral, oldRel, newerBuild, false},
		{"shared to shared rejected on mismatch", shared, shared, oldRel, newerBuild, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ReturnReleasesCompatible(tc.src, tc.dst, tc.fromP, tc.toP); got != tc.want {
				t.Fatalf("ReturnReleasesCompatible(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
	if !hasEphemeralHome(&ephemeral) || hasEphemeralHome(&persistent) || hasEphemeralHome(&zeroEphem) || hasEphemeralHome(nil) {
		t.Fatal("hasEphemeralHome disagreed with positive EphemeralHomeGiB contract")
	}
}

func TestPostgresEphemeralHomeCrossBuildReturnAdmission(t *testing.T) {
	ctx := t.Context()
	db := postgresAdminFixture(t)
	releaseFor := func(gwID, shaChar, imgChar, edgeChar string) platformstate.GatewayRelease {
		return platformstate.GatewayRelease{
			GatewayID:   gwID,
			Release:     1,
			CreatedAt:   1,
			CreatedBy:   "fixture",
			PayloadHash: "hash-" + shaChar + "-" + imgChar,
			Payload: map[string]any{
				"openclawSourceSha": strings.Repeat(shaChar, 40),
				"profileImages":     map[string]any{"isolated": map[string]any{"imageRepository": "registry.example/builder", "imageTag": "build@sha256:" + strings.Repeat(imgChar, 64)}},
				"gatewayEdgeImage":  map[string]any{"imageRepository": "registry.example/edge", "imageTag": "build@sha256:" + strings.Repeat(edgeChar, 64)},
			},
		}
	}

	for i, tc := range []struct {
		name      string
		targetRel *platformstate.GatewayRelease
		wantOK    bool
	}{
		{"rolled-ahead image same openclaw", func() *platformstate.GatewayRelease { r := releaseFor("shared-ephem0", "a", "2", "f"); return &r }(), true},
		{"rolled-ahead openclaw build", func() *platformstate.GatewayRelease { r := releaseFor("shared-ephem1", "b", "2", "f"); return &r }(), true},
		{"missing target release", nil, false},
		{"malformed target release", &platformstate.GatewayRelease{GatewayID: "shared-ephem3", Release: 1, CreatedAt: 1, CreatedBy: "fixture", PayloadHash: "bad", Payload: map[string]any{"openclawSourceSha": "bad"}}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			suffix := strconv.Itoa(i)
			uid, slug, from, to := "u-eph-ret-"+suffix, "eph"+suffix, "builder-eph"+suffix, "shared-ephem"+suffix
			m := PlacementMove{UID: uid, Slug: slug, From: from, To: to, ID: "builder-return-" + from + "-g3", Source: leaseSource}
			f := placementFixture{t: t, db: db, now: 50_000}
			f.root(to, nil)
			f.runtime(to, f.ready(), nil)
			f.check(f.db.FleetRegistry.Patch(ctx, to, placementRow{"kubernetes": placementRow{"status": "ready", "readyPods": 1, "totalPods": 1, "observedAt": 49_000}}, nil))
			f.user(uid, slug, "", placementRow{"openclaw": placementRow{"status": "complete"}})
			f.isolated(from, uid, slug, placementRow{
				"allocation":      placementRow{"leaseId": "lease", "generation": 3, "claimedByUid": uid, "ephemeralHomeGiB": 4},
				"ephemeralWriter": placementRow{"podName": "octogee-gateway-" + from + "-pod", "podUid": "pod-uid-" + suffix},
			})
			f.check(f.db.FleetRegistry.Create(ctx, placementRow{
				"gatewayId": from, "runtime": "cluster", "lifecycle": "serving", "createdAt": 1, "release": 1,
				"helm": placementRow{}, "lastError": placementRow{}, "heartbeat": f.ready(slug),
			}))
			f.check(f.db.Gateways.CreateInitialRelease(ctx, releaseFor(from, "a", "1", "e")))
			if tc.targetRel != nil {
				f.check(f.db.Gateways.CreateInitialRelease(ctx, *tc.targetRel))
			}
			f.check(f.db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID: from, UID: uid, Slug: slug, Source: "migrate-user", State: "serving", Epoch: 5, CreatedAt: 1000, UpdatedAt: 1000,
			}))
			f.mirror(uid, from)
			f.lease(uid, placementRow{
				"leaseId": "lease", "generation": 3, "status": "active", "builderSlug": slug,
				"sourceGatewayId": "shared-old", "sourceAssignmentEpoch": 4, "targetGatewayId": from,
				"activationOperationId": "builder-activate-" + from + "-g3", "activeAt": 1200, "returnRequestedAt": 1500,
			})

			_, err := m.Enqueue(ctx, f.db, f.now, true)
			if tc.wantOK != (err == nil) {
				t.Fatalf("dry-run: err=%v wantOK=%v", err, tc.wantOK)
			}
			out, err := m.Enqueue(ctx, f.db, f.now, false)
			if !tc.wantOK {
				assertReleaseHold(t, err)
				op, gErr := f.db.Journal.GetOperation(ctx, m.ID)
				f.check(gErr)
				if op != nil {
					t.Fatalf("refused return still created op: %+v", op)
				}
				return
			}
			f.check(err)
			if out["outcome"] != "created" {
				t.Fatalf("expected created outcome, got %v", out)
			}
			u, uErr := f.db.Users.Get(ctx, uid)
			f.check(uErr)
			if u.ActivationLease["status"] != "returning" || u.ActivationLease["returnOperationId"] != m.ID {
				t.Fatalf("lease not bound on cross-build ephemeral return: %+v", u.ActivationLease)
			}
		})
	}
}
