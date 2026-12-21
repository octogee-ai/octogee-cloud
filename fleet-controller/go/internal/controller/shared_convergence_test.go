package controller

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestOperatorSharedMovePolicyAndRebuildOp(t *testing.T) {
	origin := "operator"
	actor := "operator-uid"
	now := int64(1000)
	base := migration.MoveState{
		Operation: platformstate.OperationRecord{
			ID:        "op-operator-shared",
			Kind:      "migrate-user",
			Status:    "pending",
			Origin:    &origin,
			CreatedBy: &actor,
			Input: map[string]any{
				"uid":           "u1",
				"userSlug":      "alice",
				"fromGatewayId": "shared-old",
				"toGatewayId":   "shared-new",
			},
		},
		Source:     platformstate.GatewayRoot{GatewayID: "shared-old", GatewayClass: "shared"},
		Target:     platformstate.GatewayRoot{GatewayID: "shared-new", GatewayClass: "shared"},
		Assignment: platformstate.GatewayAssignment{State: "serving", Epoch: 2},
	}

	for _, managedBy := range []string{"", "cowboy", "operator"} {
		s := base
		s.User.OpenClaw.ManagedBy = managedBy
		if automaticSharedPolicy(s) {
			t.Fatalf("automaticSharedPolicy accepted operator move with managedBy=%q", managedBy)
		}
		if !operatorSharedMovePolicy(s) {
			t.Fatalf("operatorSharedMovePolicy rejected operator move with managedBy=%q", managedBy)
		}
		if !sharedRebuildPlanPolicy(s) {
			t.Fatalf("sharedRebuildPlanPolicy rejected operator move with managedBy=%q", managedBy)
		}
	}

	autoOrigin := "automatic"
	rejectCases := []struct {
		name   string
		mutate func(*migration.MoveState)
	}{
		{"automatic origin", func(s *migration.MoveState) { s.Operation.Origin = &autoOrigin }},
		{"missing creator", func(s *migration.MoveState) { empty := ""; s.Operation.CreatedBy = &empty }},
		{"non-nil source", func(s *migration.MoveState) { s.Operation.Input["source"] = "continuous-placement-policy" }},
		{"builderLease set", func(s *migration.MoveState) { s.Operation.Input["builderLease"] = "operator-lease" }},
		{"returnLease set", func(s *migration.MoveState) { s.Operation.Input["returnLease"] = "operator-lease" }},
		{"durableRecovery set", func(s *migration.MoveState) { s.Operation.Input["durableRecovery"] = true }},
		{"durableRebuild set", func(s *migration.MoveState) { s.Operation.Input["durableRebuild"] = true }},
		{"retry parent set", func(s *migration.MoveState) { s.Operation.Input["sharedRebuildRetryOf"] = "prev" }},
		{"non-shared source", func(s *migration.MoveState) { s.Source.GatewayClass = "isolated" }},
		{"non-shared target", func(s *migration.MoveState) { s.Target.GatewayClass = "isolated" }},
		{"running status", func(s *migration.MoveState) { s.Operation.Status = "running" }},
		{"quiescing assignment", func(s *migration.MoveState) { s.Assignment.State = "quiescing" }},
		{"active migration fence", func(s *migration.MoveState) { s.User.Fences.Migration = map[string]any{"operationId": "other"} }},
		{"non-empty progress", func(s *migration.MoveState) { s.Operation.Progress = []any{"step"} }},
		{"completedAt set", func(s *migration.MoveState) { s.Operation.CompletedAt = &now }},
	}
	for _, tc := range rejectCases {
		s := base
		s.Operation.Input = map[string]any{}
		for k, v := range base.Operation.Input {
			s.Operation.Input[k] = v
		}
		tc.mutate(&s)
		if operatorSharedMovePolicy(s) {
			t.Fatalf("%s: expected operatorSharedMovePolicy=false", tc.name)
		}
	}

	if !isOperatorSharedRebuildOp(base.Operation) {
		t.Fatal("expected valid operator Shared rebuild op to be accepted")
	}
	for _, tc := range []struct {
		name   string
		mutate func(*platformstate.OperationRecord)
	}{
		{"automatic origin", func(op *platformstate.OperationRecord) { op.Origin = &autoOrigin }},
		{"missing creator", func(op *platformstate.OperationRecord) { empty := ""; op.CreatedBy = &empty }},
		{"source present", func(op *platformstate.OperationRecord) { op.Input["source"] = "continuous-placement-policy" }},
		{"builderLease present", func(op *platformstate.OperationRecord) { op.Input["builderLease"] = "l" }},
		{"returnLease present", func(op *platformstate.OperationRecord) { op.Input["returnLease"] = "l" }},
		{"durableRecovery present", func(op *platformstate.OperationRecord) { op.Input["durableRecovery"] = true }},
	} {
		op := base.Operation
		op.Input = map[string]any{}
		for k, v := range base.Operation.Input {
			op.Input[k] = v
		}
		tc.mutate(&op)
		if isOperatorSharedRebuildOp(op) {
			t.Fatalf("%s: expected isOperatorSharedRebuildOp=false", tc.name)
		}
	}
}

func TestOperatorSharedRebuildStallResumeAndHelmGuard(t *testing.T) {
	origin, actor := "operator", "admin-uid"
	now := int64(10_000)
	op := platformstate.OperationRecord{
		ID:        "op-op-shared",
		Kind:      "migrate-user",
		Status:    "running",
		Origin:    &origin,
		CreatedBy: &actor,
		Input: map[string]any{
			"uid":                  "u1",
			"userSlug":             "alice",
			"fromGatewayId":        "shared-old",
			"toGatewayId":          "shared-new",
			"durableRebuild":       true,
			"plannedSharedRestore": map[string]any{"targetPodUid": "pod-dst", "targetPodName": "shared-new-0"},
		},
		Output: map[string]any{"sharedRebuildVersion": "1", "phase": "saved"},
	}
	if !sharedRebuildUses(op, "shared-old") || !sharedRebuildUses(op, "shared-new") {
		t.Fatal("sharedRebuildUses did not guard operator Shared durable rebuild endpoints")
	}
	if sharedRebuildUses(op, "shared-other") {
		t.Fatal("sharedRebuildUses matched unrelated gateway")
	}

	// Verify trackRebuildStall does not early-return on operator Shared rebuild (hits store).
	stallErr := errors.New("boom")
	d := &deploymentReconciler{
		now: func() time.Time { return time.UnixMilli(now) },
	}
	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected trackRebuildStall to enter Shared stall tracking path for operator rebuild")
		}
	}()
	_ = d.trackRebuildStall(t.Context(), op, stallErr)
}

func TestPostgresOperatorSharedRebuild(t *testing.T) {
	ctx := t.Context()
	f := newAutoSharedFixture(t, "quiescing")
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, managedBy := range []string{"operator", "cowboy"} {
		t.Run("managedBy-"+managedBy, func(t *testing.T) {
			uid := "op-user-" + managedBy
			slug := "op" + managedBy
			opID := "op-mig-" + managedBy
			check(f.db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
			check(f.db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": slug}, CreatedAt: 1, ProvisioningStartedAt: 2}))
			check(f.db.Users.Patch(ctx, uid, map[string]any{
				"gateway":  map[string]any{"gatewayId": f.from, "gatewayAssignedAt": 1},
				"openclaw": map[string]any{"status": "complete", "managedBy": managedBy},
			}, nil))
			check(f.db.Users.SetActivationLease(ctx, uid, map[string]any{
				"status":                "requested",
				"leaseId":               "lease-" + managedBy,
				"generation":            float64(2),
				"sourceGatewayId":       f.from,
				"sourceAssignmentEpoch": float64(3),
				"targetGatewayId":       nil,
			}, platformstate.ActivationLeaseFence{}))
			row := platformstate.GatewayAssignment{GatewayID: f.from, UID: uid, Slug: slug, Epoch: 3, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}
			check(f.db.Gateways.CreateAssignment(ctx, row))
			check(f.db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{
				Kind:            "agent",
				AgentID:         "octogee-" + slug + "-coach",
				GatewayID:       &row.GatewayID,
				AssignmentEpoch: &row.Epoch,
				StoreID:         "22222222-0000-0000-0000-" + map[string]string{"operator": "000000000001", "cowboy": "000000000002"}[managedBy],
				Schema:          "agent_op_" + managedBy,
				RecordedAt:      1,
			}))
			check(f.db.Journal.CreateOperation(ctx, map[string]any{
				"id":        opID,
				"kind":      "migrate-user",
				"status":    "pending",
				"origin":    "operator",
				"createdBy": "admin-uid",
				"createdAt": f.now.UnixMilli(),
				"inputUid":  uid,
				"gatewayId": f.to,
				"input": map[string]any{
					"uid":           uid,
					"userSlug":      slug,
					"fromGatewayId": f.from,
					"toGatewayId":   f.to,
				},
				"steps": []any{},
			}))

			op, err := f.db.Journal.GetOperation(ctx, opID)
			check(err)
			initial, err := migration.ReadMove(ctx, f.db, *op)
			check(err)
			if !sharedRebuildPlanPolicy(initial) {
				t.Fatal("expected operator Shared->Shared move to satisfy sharedRebuildPlanPolicy")
			}

			_, key, err := ed25519.GenerateKey(rand.Reader)
			check(err)
			raw, err := x509.MarshalPKCS8PrivateKey(key)
			check(err)
			d := &deploymentReconciler{
				store: f.db,
				now:   func() time.Time { return f.now },
				surge: &surge.SurgeRuntimeClient{
					PrivateKey: string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: raw})),
					Transport: registryTransport(func(req *http.Request) (*http.Response, error) {
						var b map[string]any
						check(json.NewDecoder(req.Body).Decode(&b))
						w := httptest.NewRecorder()
						if b["gatewayId"] == f.from {
							check(json.NewEncoder(w).Encode(map[string]any{
								"durableExclusionReceipts": true,
								"sourcePodUid":             f.pods[0].UID,
								"sourceOpenClawSourceSha":  f.shas[0],
							}))
						} else {
							check(json.NewEncoder(w).Encode(map[string]any{
								"eligible":                true,
								"targetPodUid":            f.pods[1].UID,
								"targetOpenClawSourceSha": f.shas[1],
							}))
						}
						return w.Result(), nil
					}),
				},
			}
			check(d.armSharedPlan(ctx, initial, f.pods[0], f.pods[1], func() error { return nil }))

			armed, err := f.db.Journal.GetOperation(ctx, opID)
			check(err)
			if value(armed.Origin) != "operator" || value(armed.CreatedBy) != "admin-uid" || armed.Input["source"] != nil || armed.Input["durableRebuild"] != true || armed.Output["sharedRebuildVersion"] != "1" {
				t.Fatalf("unexpected armed operator rebuild op: origin=%q createdBy=%q input=%#v output=%#v", value(armed.Origin), value(armed.CreatedBy), armed.Input, armed.Output)
			}
			if err := d.rebuildRun(*armed).loadAutomatic(ctx, f.db, armed); err != nil {
				t.Fatalf("loadAutomatic rejected armed operator Shared rebuild: %v", err)
			}

			// Verify automatic origin still rejects managedBy=operator.
			if managedBy == "operator" {
				autoOp := *armed
				autoOrigin := "automatic"
				autoInput := map[string]any{}
				for k, v := range armed.Input {
					autoInput[k] = v
				}
				autoInput["source"] = "continuous-placement-policy"
				autoOp.Origin = &autoOrigin
				autoOp.Input = autoInput
				if err := d.rebuildRun(autoOp).loadAutomatic(ctx, f.db, &autoOp); err == nil {
					t.Fatal("loadAutomatic accepted automatic drain for managedBy=operator")
				}
			}

			u, err := f.db.Users.Get(ctx, uid)
			check(err)
			if u.OpenClaw.ManagedBy != managedBy {
				t.Fatalf("managedBy mutated from %q to %q", managedBy, u.OpenClaw.ManagedBy)
			}

			// Verify requested lease with targetGatewayId set or active/provisioning lease is rejected before cutover.
			for _, badLease := range []map[string]any{
				{"status": "requested", "leaseId": "l", "generation": float64(2), "targetGatewayId": "builder-1", "sourceGatewayId": f.from, "sourceAssignmentEpoch": float64(3)},
				{"status": "requested", "leaseId": "l", "generation": float64(2), "targetGatewayId": nil, "sourceGatewayId": "shared-other", "sourceAssignmentEpoch": float64(3)},
				{"status": "requested", "leaseId": "l", "generation": float64(2), "targetGatewayId": nil, "sourceGatewayId": f.from, "sourceAssignmentEpoch": float64(2)},
				{"status": "provisioning", "leaseId": "l", "generation": float64(2)},
				{"status": "activating", "leaseId": "l", "generation": float64(2)},
				{"status": "returning", "leaseId": "l", "generation": float64(2)},
				{"status": "active", "leaseId": "l", "generation": float64(2)},
				{"status": "parked", "leaseId": "l", "generation": float64(2), "pendingDemand": map[string]any{"cause": "chat"}},
			} {
				check(f.db.Users.SetActivationLease(ctx, uid, badLease, platformstate.ActivationLeaseFence{}))
				if err := d.rebuildRun(*armed).loadAutomatic(ctx, f.db, armed); err == nil {
					t.Fatalf("loadAutomatic accepted invalid pre-cutover lease %#v", badLease)
				}
			}
			check(f.db.Users.SetActivationLease(ctx, uid, map[string]any{
				"status":                "requested",
				"leaseId":               "lease-" + managedBy,
				"generation":            float64(2),
				"sourceGatewayId":       f.from,
				"sourceAssignmentEpoch": float64(3),
				"targetGatewayId":       nil,
			}, platformstate.ActivationLeaseFence{}))

			// Verify stall tracking + resume work for operator Shared rebuilds before cutover.
			if managedBy == "operator" {
				check(d.trackRebuildStall(ctx, *armed, errors.New("transient")))
				stalled, err := f.db.Journal.GetOperation(ctx, opID)
				check(err)
				if number(stalled.Output["failures"]) != 1 {
					t.Fatalf("expected trackRebuildStall to record failure=1 for operator rebuild, got %#v", stalled.Output)
				}
				parkedAt := f.now.UnixMilli()
				check(f.db.Journal.PatchOperation(ctx, opID, map[string]any{
					"status":    "pending",
					"startedAt": platformstate.Clear,
					"stallPark": map[string]any{"parkedAt": parkedAt, "resumedAt": parkedAt + 1, "reason": "repeated-failure"},
				}, opFence(*stalled)))
				parkedOp, err := f.db.Journal.GetOperation(ctx, opID)
				check(err)
				check(d.resumeRebuild(ctx, *parkedOp))
				armed, err = f.db.Journal.GetOperation(ctx, opID)
				check(err)
				if armed.Status != "running" || armed.StartedAt == nil || armed.Output["sharedRebuildVersion"] != "1" {
					t.Fatalf("resumeRebuild did not resume operator Shared rebuild: status=%q startedAt=%v output=%#v", armed.Status, armed.StartedAt, armed.Output)
				}
			}

			// Simulate staged state and verify promote() preserves managedBy and rebinds requested lease.
			r := d.rebuildRun(*armed)
			check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.operator-promote"}, func(tx *platformstate.Store) error {
				at := f.now.UnixMilli()
				if err := tx.ScheduleTransfers.Create(ctx, platformstate.ScheduleTransfer{
					UID: uid, MigrationID: r.mig, Slug: slug, SourceGatewayID: f.from, TargetGatewayID: f.to,
					SnapshotAt: at, NativeExport: map[string]any{"agentIds": []any{"octogee-" + slug + "-coach"}, "snapshot": map[string]any{"operationId": r.mig, "agentIds": []any{"octogee-" + slug + "-coach"}, "jobs": []any{}, "scratch": []any{}}},
					Records: []any{}, Skipped: []any{},
				}); err != nil {
					return err
				}
				if err := tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
					GatewayID: f.to, UID: uid, Slug: slug, State: "migrating", Source: "migrate-user", Epoch: 4, CreatedAt: at, UpdatedAt: at, UpdatedByOperationID: &opID,
				}); err != nil {
					return err
				}
				saved := map[string]any{"kind": "durable-rebuild", "sourceEpoch": 3, "expectedSystemConfigCommit": strings.Repeat("c", 40), "workspaceCommits": map[string]any{}, "savedAt": at, "targetPreflight": map[string]any{"targetPodUid": f.pods[1].UID, "configRevision": strings.Repeat("c", 40), "skippedSettings": []any{}}, "sharedSourceExclusionStarted": map[string]any{"podUid": f.pods[0].UID, "excludedAgentIds": []any{"octogee-" + slug + "-coach"}}, "sharedSourceExclusionConfirmed": map[string]any{"podUid": f.pods[0].UID, "excludedAgentIds": []any{"octogee-" + slug + "-coach"}}, "targetSchedulerMigrationId": r.mig + "-declarations"}
				dispatch := map[string]any{"uid": uid, "slug": slug, "gatewayId": f.to, "fromGatewayId": f.from, "assignmentEpoch": 4, "operationId": opID, "claimStartedAt": *armed.StartedAt, "attemptId": opID + "-1", "dispatchClaimStartedAt": *armed.StartedAt, "phase": "dispatched", "dispatchedAt": at, "targetRelease": armed.Input["targetRelease"], "expectedSystemConfigCommit": strings.Repeat("c", 40), "workspaceCommits": map[string]any{}, "freshRuntimeStores": true, "rebuildActivationScope": activationScope(u), "plannedSharedRestore": armed.Input["plannedSharedRestore"], "sharedSourceExclusion": saved["sharedSourceExclusionConfirmed"], "freshRuntimeStoreReceipt": map[string]any{"roster": []any{"octogee-" + slug + "-coach"}}}
				fence := maps.Clone(dispatch)
				delete(fence, "freshRuntimeStoreReceipt")
				if err := tx.Users.SetFence(ctx, uid, "restoreFence", fence, "absent"); err != nil {
					return err
				}
				if err := tx.Journal.PatchOperation(ctx, opID, map[string]any{
					"sourceRuntimeRecovery": saved,
					"restoreAttempt":        dispatch,
					"output":                map[string]any{"sharedRebuildVersion": "1", "phase": "staged"},
				}, opFence(*armed)); err != nil {
					return err
				}
				cur, err := tx.Journal.GetOperation(ctx, opID)
				if err != nil {
					return err
				}
				r2 := d.rebuildRun(*cur)
				if err := r2.loadAutomatic(ctx, tx, cur); err != nil {
					return err
				}
				return r2.promote(ctx, tx)
			}))
			after, err := f.db.Users.Get(ctx, uid)
			check(err)
			if after.Gateway == nil || after.Gateway.GatewayID != f.to {
				t.Fatalf("expected user gateway %s after promote, got %#v", f.to, after.Gateway)
			}
			if after.OpenClaw.ManagedBy != managedBy {
				t.Fatalf("managedBy changed during promote: got %q want %q", after.OpenClaw.ManagedBy, managedBy)
			}
			if after.ActivationLease["status"] != "requested" || after.ActivationLease["sourceGatewayId"] != f.to || number(after.ActivationLease["sourceAssignmentEpoch"]) != 4 {
				t.Fatalf("expected requested lease rebound to %s epoch 4 after promote, got %#v", f.to, after.ActivationLease)
			}
			// Clean up assignment/user fence so next subtest starts cleanly on the same gateways.
			check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "test.cleanup-op-rebuild"}, func(tx *platformstate.Store) error {
				if err := tx.Gateways.DeleteAssignment(ctx, f.to, uid, nil); err != nil {
					return err
				}
				return tx.Users.SetGatewayMirror(ctx, uid, nil, nil)
			}))
		})
	}
}
