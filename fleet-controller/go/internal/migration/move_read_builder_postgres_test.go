package migration

import (
	"maps"
	"reflect"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const builderReadScope = "migration scope changed"

type builderReadCase struct {
	name, path, flow, opID, stage string
	read, commit                  string
	edit                          func(*builderCutoverCase, *builderCutoverSpec)
	act                           func(*builderCutoverCase)
}

func (c *builderCutoverCase) readMove() (MoveState, error) {
	f := c.f
	op, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
	f.check(err)
	var state MoveState
	err = f.db.Transaction(f.ctx, platformstate.TransactionOptions{Label: "fixture", ReadOnly: true}, func(tx *platformstate.Store) error {
		var e error
		state, e = ReadMove(f.ctx, tx, *op)
		return e
	})
	return state, err
}

func (c *builderCutoverCase) readAccepts(t *testing.T) MoveState {
	t.Helper()
	state, err := c.readMove()
	if err != nil {
		t.Fatalf("move read refused with %q: %s", err, c.describe())
	}
	if state.Operation.Status == "running" && !reflect.DeepEqual(state.Request, c.in) {
		t.Fatalf("move read request %+v, want %+v", state.Request, c.in)
	}
	return state
}

func (c *builderCutoverCase) stageHolds(t *testing.T, stage string, s MoveState) {
	t.Helper()
	rt, err := c.f.db.FleetRegistry.Get(c.f.ctx, c.iso)
	c.f.check(err)
	if rt == nil {
		rt = &platformstate.FleetRegistryRecord{}
	}
	committed := s.Operation.CutoverCommittedAt != nil
	restored := s.Transfer != nil && s.Transfer.RestoredTo == c.in.To
	paused := s.Source.DesiredStatus == "paused" && s.Source.UpdatedBy == c.in.OperationID
	ok := map[string]bool{
		"queued":                 s.Operation.Status == "pending" && s.Assignment.State == "serving" && s.User.Fences.Migration == nil,
		"preparing":              s.Operation.Status == "running" && s.Assignment.State == "serving" && s.Transfer == nil && !committed,
		"quiesced-unsnapshotted": s.Assignment.State == "quiescing" && s.Assignment.GatewayID == c.in.From && s.Transfer == nil && !committed,
		"quiesced":               s.Assignment.State == "quiescing" && s.Assignment.GatewayID == c.in.From && s.Transfer != nil && !committed,
		"committed":              committed && s.Assignment.GatewayID == c.in.To && !restored,
		"restored":               committed && restored,
		"retired":                committed && s.User.Fences.PendingNativeSchedulerRetirement == nil && s.Operation.Output["priorSchedulerDigest"] == nil,
		"checkpoint-released":    committed && rt.VMHome["returnOperationId"] == nil && rt.VMHome["checkpointAcknowledgedAt"] != nil,
		"cleanup-pinned":         committed && s.Operation.Output["nativeCleanupSource"] != nil,
		"parked-suspended":       committed && paused && rt.VM["status"] == "SUSPENDED" && !restored,
		"parked-stopped":         committed && paused && rt.VM["status"] == "TERMINATED",
		"parked-restored":        committed && paused && restored,
	}[stage]
	if !ok {
		t.Fatalf("stage %s not reached: op=%s assignment=%s/%s transfer=%v source=%s/%s vmHome=%v", stage, s.Operation.Status, s.Assignment.GatewayID, s.Assignment.State, s.Transfer != nil, s.Source.DesiredStatus, s.Source.UpdatedBy, rt.VMHome)
	}
}

func (c *builderCutoverCase) readRefuses(t *testing.T, want string) {
	t.Helper()
	_, err := c.readMove()
	if err == nil {
		t.Fatalf("move read accepted: %s", c.describe())
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("move read refused with %q, want %q", err, want)
	}
}

func (c *builderCutoverCase) readAnswers(t *testing.T, a builderCutoverRefusal) {
	t.Helper()
	switch {
	case a.reads:
		c.readAccepts(t)
	case a.read != "":
		c.readRefuses(t, a.read)
	default:
		c.readRefuses(t, builderReadScope)
	}
}

func (c *builderCutoverCase) patchOp(patch map[string]any) {
	c.f.check(c.f.db.Journal.PatchOperation(c.f.ctx, c.in.OperationID, patch, nil))
	op, err := c.f.db.Journal.GetOperation(c.f.ctx, c.in.OperationID)
	c.f.check(err)
	c.opRevision = op.Revision
}

func (c *builderCutoverCase) output(change map[string]any) map[string]any {
	out := maps.Clone(c.spec.Output)
	for k, v := range change {
		if v == nil {
			delete(out, k)
		} else {
			out[k] = v
		}
	}
	return out
}

func (c *builderCutoverCase) steps(names ...string) []any {
	var steps []any
	for i, name := range names {
		status := "done"
		if i == len(names)-1 {
			status = "running"
		}
		steps = append(steps, map[string]any{"name": name, "status": status, "startedAt": 1000 + i})
	}
	return steps
}

func (c *builderCutoverCase) setLease(l map[string]any) {
	c.f.check(c.f.db.Users.SetActivationLease(c.f.ctx, c.uid, l, platformstate.ActivationLeaseFence{}))
}

func (c *builderCutoverCase) setFence(name string, value any) {
	c.f.check(c.f.db.Users.SetFence(c.f.ctx, c.uid, name, value, nil))
}

func (c *builderCutoverCase) unsnapshotted() {
	c.sql("DELETE FROM $schema.schedule_transfers WHERE uid = $1", c.uid)
	c.sql("DELETE FROM $schema.migration_transfer_tasks WHERE id = $1", platformstate.MigrationTransferTaskID(c.in.MigrationID, "final"))
}

func (c *builderCutoverCase) beforeQuiescence() {
	c.unsnapshotted()
	c.sql("DELETE FROM $schema.migration_transfer_tasks WHERE migration_id = $1", c.in.MigrationID)
	c.f.check(c.f.db.Gateways.PatchAssignment(c.f.ctx, c.in.From, c.uid, map[string]any{"state": "serving", "updatedByOperationId": platformstate.Clear}, nil))
}

func (c *builderCutoverCase) restored(to string) {
	tr, err := c.f.db.ScheduleTransfers.Get(c.f.ctx, c.uid, c.in.MigrationID)
	c.f.check(err)
	c.f.check(c.f.db.ScheduleTransfers.Patch(c.f.ctx, c.uid, c.in.MigrationID, map[string]any{"restoreAttemptedTo": to, "restoreAttemptedAt": c.now + 10, "restoreFailures": []any{}, "restoredTo": to, "restoredAt": c.now + 10}, tr.Revision))
}

func (c *builderCutoverCase) parked(stopped bool) {
	rt, err := c.f.db.FleetRegistry.Get(c.f.ctx, c.iso)
	c.f.check(err)
	u, err := c.f.db.Users.Get(c.f.ctx, c.uid)
	c.f.check(err)
	vm := map[string]any{"instanceId": c.instance, "status": "SUSPENDED", "instanceName": "vm-" + c.iso, "zone": "z", "stopReason": "idle", "updatedAt": c.now + 4}
	park := map[string]any{"parked": "suspended"}
	if stopped {
		vm["status"] = "TERMINATED"
		park = nativeSourceIdentity(rt, u)
		park["bootDiskId"], park["bootImageId"], park["parked"], park["stopReason"] = "601", "602", "stopped", "live source cleanup failed after retry"
	}
	c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused", "updatedAt": c.now + 4, "updatedBy": c.in.OperationID})
	c.registry(map[string]any{"vm": vm, "vmInstance": map[string]any{"ownerUid": c.uid, "builderSlug": c.slug, "replicas": 0}})
	c.patchOp(map[string]any{"output": c.output(map[string]any{"nativeSourcePark": park}), "nextAttemptAt": platformstate.Clear})
}

func (c *builderCutoverCase) stageTo(stage string) {
	f := c.f
	f.t.Helper()
	if c.spec.Path == "vm-return" {
		f.check(f.db.Users.Patch(f.ctx, c.uid, map[string]any{"home": map[string]any{"homeDisk": map[string]any{"id": "501", "source": "disk-" + c.slug}}}, nil))
	}
	switch stage {
	case "queued":
		c.beforeQuiescence()
		c.setFence("migration", platformstate.Clear)
		c.patchOp(map[string]any{"status": "pending", "startedAt": platformstate.Clear, "firstStartedAt": platformstate.Clear, "output": platformstate.Clear, "schedulerHandoff": platformstate.Clear, "steps": []any{}})
	case "preparing":
		c.beforeQuiescence()
		c.setFence("migration", map[string]any{"operationId": c.in.OperationID, "state": "preparing", "phase": "preparing", "startedAt": 1000})
		h := maps.Clone(c.spec.Handoff)
		delete(h, "builderAcknowledgment")
		c.patchOp(map[string]any{"schedulerHandoff": h, "schedulerHandoffReleased": false, "steps": c.steps(keysStep)})
	case "quiesced-unsnapshotted":
		c.unsnapshotted()
		c.patchOp(map[string]any{"steps": c.steps(keysStep, preStep, drainStep, stopStep)})
	case "quiesced":
		c.patchOp(map[string]any{"steps": c.steps(keysStep, preStep, drainStep, stopStep, removeStep, flushStep, finalStep)})
	default:
		f.check(c.commit())
		switch stage {
		case "committed":
		case "restored":
			c.restored(c.in.To)
		case "retired":
			c.setFence("pendingNativeSchedulerRetirement", platformstate.Clear)
			c.patchOp(map[string]any{"output": c.output(map[string]any{"priorSchedulerDigest": nil, "retiredSchedulerMigrationId": "prior-" + c.slug}), "steps": c.steps(finalStep, retirePriorStep, restoreStep)})
		default:
			c.registry(map[string]any{"vmHome": map[string]any{"checkpointAcknowledgedAt": c.now, "lastCheckpoint": map[string]any{"instanceId": c.instance, "completedAt": c.now + 1}}})
			c.patchOp(map[string]any{"steps": c.steps(finalStep, retireNativeStep)})
			switch stage {
			case "checkpoint-released":
			case "cleanup-pinned":
				c.pinCleanup()
			case "parked-suspended":
				c.parked(false)
			case "parked-stopped":
				c.pinCleanup()
				c.parked(true)
			case "parked-restored":
				c.parked(false)
				c.restored(c.in.To)
			default:
				f.t.Fatalf("unknown stage %s", stage)
			}
		}
	}
}

func (c *builderCutoverCase) pinCleanup() {
	rt, err := c.f.db.FleetRegistry.Get(c.f.ctx, c.iso)
	c.f.check(err)
	u, err := c.f.db.Users.Get(c.f.ctx, c.uid)
	c.f.check(err)
	c.patchOp(map[string]any{"output": c.output(map[string]any{"nativeCleanupSource": nativeSourceIdentity(rt, u)}), "nextAttemptAt": c.now + cleanupGraceMs, "steps": c.steps(finalStep, retireNativeStep, retryNativeStep)})
}

func builderReadStages(path string) []string {
	stages := []string{"queued", "preparing", "quiesced-unsnapshotted", "quiesced", "committed", "restored"}
	if path == "vm-return" {
		stages = append(stages[:5], "checkpoint-released", "cleanup-pinned", "parked-suspended", "parked-stopped", "parked-restored")
	}
	return stages
}

func TestPostgresBuilderMoveReadAcceptsEachStage(t *testing.T) {
	f := builderCutoverDB(t)
	pinned := func(c *builderCutoverCase, s *builderCutoverSpec) { s.Retirement, s.PinRetirement = true, true }
	for _, b := range []struct {
		name, path, flow string
		edit             func(*builderCutoverCase, *builderCutoverSpec)
		act              func(*builderCutoverCase)
	}{
		{"activate-lease", "activate", "lease", nil, nil},
		{"activate-lease-provisioning", "activate", "lease", func(c *builderCutoverCase, s *builderCutoverSpec) { s.Lease["status"] = "provisioning" }, nil},
		{"activate-lease-before-activation-claim", "activate", "lease", func(c *builderCutoverCase, s *builderCutoverSpec) { delete(s.Lease, "activationOperationId") }, nil},
		{"activate-operator-isolated", "activate", "operator-isolated", nil, nil},
		{"activate-operator-isolated-parked-lease", "activate", "operator-isolated", nil, func(c *builderCutoverCase) {
			c.setLease(map[string]any{"leaseId": "lease-old", "generation": 1, "status": "parked"})
		}},
		{"activate-manual", "activate", "manual", nil, nil},
		{"activate-manual-parked-lease", "activate", "manual", nil, func(c *builderCutoverCase) {
			c.setLease(map[string]any{"leaseId": "lease-old", "generation": 1, "status": "parked"})
		}},
		{"activate-lease-with-pinned-retirement-proof", "activate", "lease", pinned, nil},
		{"pod-return-lease", "pod-return", "lease", nil, nil},
		{"pod-return-manual", "pod-return", "manual", nil, nil},
		{"pod-return-manual-parked-lease", "pod-return", "manual", nil, func(c *builderCutoverCase) {
			c.setLease(map[string]any{"leaseId": "lease-old", "generation": 1, "status": "parked"})
		}},
		{"pod-return-archived-project-store", "pod-return", "lease", func(c *builderCutoverCase, s *builderCutoverSpec) { s.ArchivedProject = true }, nil},
		{"pod-return-lease-declared-skip", "pod-return", "lease", func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Transfer.Skipped = []any{map[string]any{"jobId": "job-2", "name": "declared", "reason": "declared job; the platform recreates it on the target"}}
		}, nil},
		{"vm-return-lease", "vm-return", "lease", nil, nil},
	} {
		t.Run(b.name, func(t *testing.T) {
			stages := []string{"quiesced"}
			switch b.name {
			case "activate-lease", "pod-return-lease", "vm-return-lease":
				stages = builderReadStages(b.path)
			case "activate-lease-with-pinned-retirement-proof":
				stages = append(stages, "retired")
			}
			for _, stage := range stages {
				t.Run(stage, func(t *testing.T) {
					c := f.build(t, b.path, b.flow, "", b.edit)
					if b.act != nil {
						b.act(c)
					}
					c.stageTo(stage)
					c.stageHolds(t, stage, c.readAccepts(t))
				})
			}
		})
	}
}

func builderReadOwnershipActs(path string) []builderReadCase {
	const shard = "shared release or shard changed"
	side := "target"
	if path != "activate" {
		side = "source"
	}
	cases := []builderReadCase{
		{name: side + "-owner-cleared", commit: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"ownerUid": nil}) }},
		{name: side + "-builder-slug-cleared", commit: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"builderSlug": nil}) }},
		{name: side + "-allocation-claim-empty", commit: shard, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"claimedByUid": ""}) }},
		{name: side + "-allocation-lease-empty", commit: shard, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"leaseId": ""}) }},
	}
	if path != "activate" {
		cases = append(cases, builderReadCase{name: side + "-allocation-released", commit: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"allocation": nil}) }})
	}
	if path == "vm-return" {
		cases = append(cases,
			builderReadCase{name: "vm-instance-owned-by-another-user", commit: "", act: func(c *builderCutoverCase) {
				c.registry(map[string]any{"vmInstance": map[string]any{"ownerUid": c.otherUser(), "builderSlug": c.slug, "replicas": 1}})
			}},
			builderReadCase{name: "vm-instance-slug-of-another-user", commit: "", act: func(c *builderCutoverCase) {
				c.registry(map[string]any{"vmInstance": map[string]any{"ownerUid": c.uid, "builderSlug": c.slug + "-b", "replicas": 1}})
			}},
			builderReadCase{name: "vm-instance-unowned", commit: "", act: func(c *builderCutoverCase) {
				c.registry(map[string]any{"vmInstance": map[string]any{"replicas": 1}})
			}},
		)
	}
	return cases
}

func builderReadOperandCases() []builderReadCase {
	const (
		owner    = "user migration ownership changed"
		retire   = "native scheduler retirement authority changed"
		pod      = "isolated pod return identity changed"
		guest    = "native checkpoint already held or guest changed"
		snapshot = "durable scheduler snapshot required"
		ready    = "gateway unavailable for cutover"
	)
	identity := func(c *builderCutoverCase) map[string]any {
		return map[string]any{"instanceName": "vm-" + c.iso, "zone": "z", "homeDiskId": "501", "homeDiskSource": "disk-" + c.slug}
	}
	operatorManaged := func(managedBy string) func(*builderCutoverCase) {
		return func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.Patch(c.f.ctx, c.uid, map[string]any{"openclaw": map[string]any{"managedBy": managedBy}}, nil))
		}
	}
	activeLease := func(c *builderCutoverCase) {
		c.setLease(map[string]any{"leaseId": "lease-x", "generation": 1, "status": "active", "targetGatewayId": "bc-iso-other"})
	}
	demandedLease := func(c *builderCutoverCase) {
		c.setLease(map[string]any{"leaseId": "lease-x", "generation": 1, "status": "parked", "pendingDemand": map[string]any{"cause": "chat"}})
	}
	retirement := func(c *builderCutoverCase) {
		c.setFence("pendingNativeSchedulerRetirement", map[string]any{"uid": c.uid, "returnOperationId": "builder-return-x-g1"})
	}
	notAdmitted := func(c *builderCutoverCase) { c.sql("UPDATE $schema.users SET admitted = false WHERE uid = $1", c.uid) }
	origin := func(o string) func(*builderCutoverCase, *builderCutoverSpec) {
		return func(c *builderCutoverCase, s *builderCutoverSpec) { s.Origin = o }
	}
	leaseSource := func(c *builderCutoverCase, s *builderCutoverSpec) { s.Input["source"] = "builder-activation-lease" }
	var cases []builderReadCase
	for _, path := range []string{"activate", "pod-return"} {
		cases = append(cases,
			builderReadCase{name: "manual-flow-active-lease", path: path, flow: "manual", commit: owner, act: activeLease},
			builderReadCase{name: "manual-flow-lease-with-pending-demand", path: path, flow: "manual", commit: owner, act: demandedLease},
			builderReadCase{name: "manual-flow-user-not-operator-managed", path: path, flow: "manual", commit: owner, act: operatorManaged("cowboy")},
			builderReadCase{name: "manual-flow-automatic-origin", path: path, flow: "manual", commit: owner, edit: origin("automatic")},
			builderReadCase{name: "manual-flow-with-lease-source", path: path, flow: "manual", commit: owner, edit: leaseSource},
		)
	}
	cases = append(cases,
		builderReadCase{name: "activation-from-another-source", path: "activate", commit: owner, edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Input["source"] = "continuous-placement-policy"
		}},
		builderReadCase{name: "retirement-digest-pinned-without-retirement", path: "activate", read: retire, commit: retire, edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Output["priorSchedulerDigest"] = "0"
		}},
		builderReadCase{name: "retirement-proof-lost-after-pinning", path: "activate", read: retire, commit: retire, edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Retirement, s.PinRetirement = true, true
		}, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmInstance": map[string]any{"ownerUid": c.uid, "builderSlug": c.slug, "replicas": 0}})
		}},
		builderReadCase{name: "operator-isolated-flow-lease-with-pending-demand", path: "activate", flow: "operator-isolated", commit: owner, act: demandedLease},
		builderReadCase{name: "manual-flow-retirement-pending", path: "pod-return", flow: "manual", commit: owner, act: retirement},
		builderReadCase{name: "manual-flow-user-not-admitted", path: "pod-return", flow: "manual", commit: owner, act: notAdmitted},
		builderReadCase{name: "registry-runtime-unset", path: "pod-return", commit: pod, act: func(c *builderCutoverCase) {
			c.sql("UPDATE $schema.fleet_registry SET runtime = NULL WHERE gateway_id = $1", c.iso)
		}},
		builderReadCase{name: "registry-stop-on-park", path: "pod-return", commit: pod, act: func(c *builderCutoverCase) { c.registry(map[string]any{"vmStopOnPark": map[string]any{"at": 1}}) }},
		builderReadCase{name: "registry-gained-vm-instance", path: "pod-return", commit: pod, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmInstance": map[string]any{"ownerUid": c.uid, "builderSlug": c.slug, "replicas": 1}})
		}},
		builderReadCase{name: "registry-gained-boot-recovery", path: "pod-return", commit: pod, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmBootRecovery": map[string]any{"instanceId": c.instance, "ready": true}})
		}},
		builderReadCase{name: "native-export-on-pod-return", path: "pod-return", commit: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Transfer.NativeExport = map[string]any{"operationId": s.Handoff["migrationId"]}
		}},
		builderReadCase{name: "schedules-restored-elsewhere-before-cutover", path: "pod-return", commit: snapshot, act: func(c *builderCutoverCase) { c.restored("shared-other") }},
		builderReadCase{name: "source-paused-by-this-operation-after-cutover", path: "pod-return", stage: "committed", act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused", "updatedBy": c.in.OperationID})
		}},
		builderReadCase{name: "target-paused-by-this-operation-after-cutover", path: "activate", stage: "committed", act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused", "updatedBy": c.in.OperationID})
		}},
		builderReadCase{name: "transfer-names-another-source", path: "pod-return", commit: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Transfer.SourceGatewayID = "shared-other" }},
		builderReadCase{name: "transfer-names-another-target", path: "pod-return", commit: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Transfer.TargetGatewayID = "shared-other" }},
		builderReadCase{name: "transfer-names-another-slug", path: "pod-return", commit: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Transfer.Slug = c.slug + "-b" }},
		builderReadCase{name: "transfer-snapshot-before-claim", path: "vm-return", commit: "", edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Transfer.SnapshotAt = 999 }},
		builderReadCase{name: "target-holds-another-user-under-this-slug", path: "pod-return", read: "shared target unavailable", commit: "shared target unavailable", act: func(c *builderCutoverCase) {
			c.assign(c.shared, c.otherUser(), c.slug, "serving")
		}},
		builderReadCase{name: "shared-target-gained-builder-slug", path: "pod-return", commit: "shared release or shard changed", act: func(c *builderCutoverCase) {
			c.patchRoot(c.shared, map[string]any{"builderSlug": c.slug})
		}},
		builderReadCase{name: "shared-target-gained-allocation", path: "pod-return", commit: "shared release or shard changed", act: func(c *builderCutoverCase) {
			c.patchRoot(c.shared, map[string]any{"allocation": map[string]any{"leaseId": "lease-x", "generation": 1, "claimedByUid": c.uid}})
		}},
		builderReadCase{name: "vm-instance-id-missing-while-queued", path: "vm-return", stage: "queued", act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vm": map[string]any{"status": "RUNNING", "instanceName": "vm-" + c.iso, "zone": "z"}})
		}},
		builderReadCase{name: "transfer-while-queued", path: "pod-return", stage: "queued", act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.ScheduleTransfers.Create(c.f.ctx, c.spec.Transfer))
		}},
		builderReadCase{name: "vm-instance-id-missing", path: "vm-return", commit: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vm": map[string]any{"status": "RUNNING", "instanceName": "vm-" + c.iso, "zone": "z"}})
		}},
		builderReadCase{name: "operation-names-another-instance", path: "vm-return", commit: "", edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Output["returnInstance"] = "999" + c.instance
		}},
		builderReadCase{name: "source-paused-by-this-operation-before-cutover", path: "vm-return", commit: ready, act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused", "updatedBy": c.in.OperationID})
		}},
		builderReadCase{name: "source-paused-by-another-writer-after-cutover", path: "vm-return", stage: "checkpoint-released", act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused", "updatedBy": "operator"})
		}},
		builderReadCase{name: "parked-source-touched-by-another-writer", path: "vm-return", stage: "parked-suspended", act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"updatedBy": "operator"})
		}},
		builderReadCase{name: "source-retired-by-this-operation-after-cutover", path: "vm-return", stage: "checkpoint-released", act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"desiredStatus": "retired", "updatedBy": c.in.OperationID})
		}},
		builderReadCase{name: "cleanup-pinned-while-checkpoint-held", path: "vm-return", stage: "committed", act: func(c *builderCutoverCase) {
			c.patchOp(map[string]any{"output": c.output(map[string]any{"nativeCleanupSource": identity(c)})})
		}},
		builderReadCase{name: "cleanup-pinned-before-cutover", path: "vm-return", commit: "", edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Output["nativeCleanupSource"] = map[string]any{"zone": "z"}
		}},
		builderReadCase{name: "cleanup-pin-names-another-home", path: "vm-return", stage: "cleanup-pinned", act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.Patch(c.f.ctx, c.uid, map[string]any{"home": map[string]any{"homeDisk": map[string]any{"id": "777", "source": "disk-other"}}}, nil))
		}},
		builderReadCase{name: "cleanup-pin-names-another-zone", path: "vm-return", stage: "cleanup-pinned", act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vm": map[string]any{"instanceId": c.instance, "status": "RUNNING", "instanceName": "vm-" + c.iso, "zone": "z2"}})
		}},
		builderReadCase{name: "checkpoint-acknowledgment-lost-after-cutover", path: "vm-return", stage: "cleanup-pinned", act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmHome": map[string]any{"lastCheckpoint": map[string]any{"instanceId": c.instance, "completedAt": c.now + 1}}})
		}},
		builderReadCase{name: "boot-recovery-blocked-before-cutover", path: "vm-return", commit: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmBootRecovery": map[string]any{"instanceId": "other", "ready": true}})
		}},
		builderReadCase{name: "transfer-without-native-export-queued-forward", path: "vm-return", stage: "committed", act: func(c *builderCutoverCase) {
			c.sql("UPDATE $schema.schedule_transfers SET native_export = NULL WHERE uid = $1", c.uid)
		}},
	)
	for _, path := range []string{"activate", "pod-return", "vm-return"} {
		for _, o := range builderReadOwnershipActs(path) {
			o.path = path
			cases = append(cases, o)
		}
	}
	return cases
}

func TestPostgresBuilderMoveReadRefusesChangedOwnership(t *testing.T) {
	f := builderCutoverDB(t)
	for _, k := range builderReadOperandCases() {
		t.Run(k.path+"/"+k.name, func(t *testing.T) {
			flow, stage, want := k.flow, k.stage, k.read
			if flow == "" {
				flow = "lease"
			}
			if stage == "" {
				stage = "quiesced"
			}
			if want == "" {
				want = builderReadScope
			}
			c := f.build(t, k.path, flow, k.opID, k.edit)
			c.stageTo(stage)
			if k.act != nil {
				k.act(c)
			}
			c.readRefuses(t, want)
			if stage != "quiesced" {
				return
			}
			if err := c.commit(); k.commit == "" && err != nil || k.commit != "" && (err == nil || !strings.Contains(err.Error(), k.commit)) {
				t.Fatalf("commit answered %v, want %q", err, k.commit)
			}
		})
	}
}

func TestPostgresBuilderMoveReadFollowsAReleasedManualAllocation(t *testing.T) {
	f := builderCutoverDB(t)
	for _, path := range []string{"activate", "pod-return"} {
		t.Run(path, func(t *testing.T) {
			c := f.build(t, path, "manual", "", nil)
			c.stageTo("quiesced")
			c.allocation(map[string]any{"leaseId": "operator-other"})
			state, err := c.readMove()
			if err != nil {
				t.Fatalf("move read refused with %q", err)
			}
			lease := state.Request.BuilderLease + state.Request.ReturnLease
			if lease != "operator-other" {
				t.Fatalf("move read request lease %q", lease)
			}
			c.refuse(t, "user migration ownership changed")
		})
	}
}

func TestPostgresBuilderMoveReadMarksAPodBackedTarget(t *testing.T) {
	f := builderCutoverDB(t)
	vm := map[string]any{"instanceId": "1", "status": "RUNNING", "instanceName": "vm", "zone": "z"}
	for _, b := range []struct {
		name     string
		registry map[string]any
		want     bool
	}{
		{"cluster", map[string]any{"runtime": "cluster"}, true},
		{"missing", nil, false},
		{"without-runtime", map[string]any{}, false},
		{"vm-runtime", map[string]any{"runtime": "gce-vm"}, false},
		{"cluster-with-vm", map[string]any{"runtime": "cluster", "vm": vm}, false},
		{"cluster-with-vm-instance", map[string]any{"runtime": "cluster", "vmInstance": map[string]any{"replicas": 1}}, false},
	} {
		t.Run(b.name, func(t *testing.T) {
			c := f.build(t, "activate", "lease", "", nil)
			if b.registry != nil {
				rt := map[string]any{"gatewayId": c.iso, "release": 1, "lifecycle": "serving", "createdAt": 100, "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}}
				maps.Copy(rt, b.registry)
				f.check(f.db.FleetRegistry.Create(f.ctx, rt))
			}
			c.stageTo("quiesced")
			if got := c.readAccepts(t).TargetPodBacked; got != b.want {
				t.Fatalf("pod-backed target %v, want %v", got, b.want)
			}
		})
	}
}

func TestPostgresBuilderMoveReadResumesAnActiveLeaseOnlyForItsCommit(t *testing.T) {
	f := builderCutoverDB(t)
	active := func(change map[string]any) func(*builderCutoverCase) {
		return func(c *builderCutoverCase) {
			l := map[string]any{"status": "active", "activeAt": c.now + 1}
			maps.Copy(l, change)
			c.lease(l)
		}
	}
	times := func(commit, assignment, assigned int64) func(*builderCutoverCase) {
		return func(c *builderCutoverCase) {
			active(nil)(c)
			c.sql("UPDATE $schema.operations SET cutover_committed_at=$2 WHERE id=$1", c.in.OperationID, commit)
			c.sql("UPDATE $schema.gateway_assignments SET created_at=$2 WHERE uid=$1", c.uid, assignment)
			c.sql("UPDATE $schema.users SET gateway_assigned_at=$2 WHERE uid=$1", c.uid, assigned)
		}
	}
	for _, b := range []struct {
		name, stage, want string
		act               func(*builderCutoverCase)
	}{
		{name: "active-after-commit", stage: "committed", act: active(nil)},
		{name: "active-after-restore", stage: "restored", act: active(nil)},
		{name: "active-before-commit", stage: "quiesced", want: builderReadScope, act: active(nil)},
		{name: "active-before-the-commit-time", stage: "committed", want: builderReadScope, act: active(map[string]any{"activeAt": 1})},
		{name: "active-without-activation-claim", stage: "committed", want: builderReadScope, act: active(map[string]any{"activationOperationId": nil})},
		{name: "active-with-return", stage: "committed", want: builderReadScope, act: active(map[string]any{"returnOperationId": "return-other"})},
		{name: "active-committed-before-the-claim", stage: "committed", want: builderReadScope, act: times(999, 999, 999)},
		{name: "active-assignment-not-from-commit", stage: "committed", want: builderReadScope, act: func(c *builderCutoverCase) {
			active(nil)(c)
			c.sql("UPDATE $schema.gateway_assignments SET created_at=created_at+1 WHERE uid=$1", c.uid)
		}},
		{name: "active-user-assigned-at-another-time", stage: "committed", want: builderReadScope, act: func(c *builderCutoverCase) {
			active(nil)(c)
			c.sql("UPDATE $schema.users SET gateway_assigned_at=gateway_assigned_at+1 WHERE uid=$1", c.uid)
		}},
		{name: "parked-after-commit", stage: "committed", want: builderReadScope, act: active(map[string]any{"status": "parked"})},
		{name: "active-assignment-and-user-not-from-commit", stage: "committed", want: builderReadScope, act: func(c *builderCutoverCase) {
			active(nil)(c)
			c.sql("UPDATE $schema.gateway_assignments SET created_at=created_at+1 WHERE uid=$1", c.uid)
			c.sql("UPDATE $schema.users SET gateway_assigned_at=gateway_assigned_at+1 WHERE uid=$1", c.uid)
		}},
		{name: "active-without-assignment-time", stage: "committed", want: builderReadScope, act: func(c *builderCutoverCase) {
			active(nil)(c)
			c.sql("UPDATE $schema.users SET gateway_assigned_at=NULL WHERE uid=$1", c.uid)
		}},
		{name: "active-with-user-back-on-source", stage: "committed", want: builderReadScope, act: func(c *builderCutoverCase) {
			active(nil)(c)
			c.sql("WITH moved AS (UPDATE $schema.gateway_assignments SET gateway_id=$2 WHERE uid=$1) UPDATE $schema.users SET gateway_id=$2 WHERE uid=$1", c.uid, c.in.From)
		}},
		{name: "active-with-unrelated-acknowledgment", stage: "committed", want: "builder final delivery is not acknowledged", act: func(c *builderCutoverCase) {
			active(nil)(c)
			c.spec.Ack["transferAttemptId"] = "unrelated"
			c.patchOp(map[string]any{"schedulerHandoff": c.spec.Handoff})
		}},
		{name: "activating-assignment-not-from-commit", stage: "committed", act: func(c *builderCutoverCase) {
			c.sql("UPDATE $schema.gateway_assignments SET created_at=created_at+1 WHERE uid=$1", c.uid)
		}},
	} {
		t.Run(b.name, func(t *testing.T) {
			c := f.build(t, "activate", "lease", "", nil)
			c.stageTo(b.stage)
			b.act(c)
			if b.want == "" {
				c.readAccepts(t)
			} else {
				c.readRefuses(t, b.want)
			}
		})
	}
}
