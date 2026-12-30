package migration

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type builderCutoverFixture struct {
	t      *testing.T
	ctx    context.Context
	db     *platformstate.Store
	pool   *pgxpool.Pool
	schema string
	n      int
}

type builderCutoverSpec struct {
	Path, Flow, OpID, Origin, ManagedBy, AllocLease string
	Input, Output, Handoff, Lease, Ack, Registry    map[string]any
	Transfer                                        platformstate.ScheduleTransfer
	Retirement, PinRetirement, ArchivedProject      bool
}

type builderCutoverCase struct {
	f                                     *builderCutoverFixture
	uid, slug, shared, iso, instance, pod string
	finalAttempt, opRevision              string
	now                                   int64
	in                                    HandoffRequest
	spec                                  *builderCutoverSpec
}

type builderCutoverRefusal struct {
	name, flow, opID, want string
	read                   string
	reads                  bool
	edit                   func(*builderCutoverCase, *builderCutoverSpec)
	act                    func(*builderCutoverCase)
}

func builderCutoverDB(t *testing.T) *builderCutoverFixture {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := platformstate.NewPool(ctx, settings, "go-fleet-builder-cutover-test")
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("go_builder_cutover_%d", time.Now().UnixNano())
	if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fleet-fixture"}); err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
		pool.Close()
	})
	return &builderCutoverFixture{t: t, ctx: ctx, db: platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema}), pool: pool, schema: schema}
}

func (f *builderCutoverFixture) check(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *builderCutoverFixture) user(uid, slug string) {
	f.t.Helper()
	f.check(f.db.Users.Create(f.ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: int64(1)}))
	f.check(f.db.Users.Admit(f.ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": slug}, CreatedAt: 1, ProvisioningStartedAt: 2}))
}

func builderCutoverStoreID(n, k int) string {
	return fmt.Sprintf("%08x-0000-4000-8000-%012x", n, k)
}

func (f *builderCutoverFixture) build(t *testing.T, path, flow, opID string, edit func(*builderCutoverCase, *builderCutoverSpec)) *builderCutoverCase {
	f.t = t
	t.Helper()
	f.n++
	n := f.n
	c := &builderCutoverCase{f: f, uid: fmt.Sprintf("bc-user-%d", n), slug: fmt.Sprintf("bcu%d", n), shared: fmt.Sprintf("shared-bc%d", n), iso: fmt.Sprintf("bc-iso-%d", n), instance: fmt.Sprintf("%d", 700000+n), pod: fmt.Sprintf("pod-bc%d", n), finalAttempt: fmt.Sprintf("attempt-final-bc%d", n), now: 5000}
	activate := path == "activate"
	from, to, epoch := c.shared, c.iso, 3
	if !activate {
		from, to, epoch = c.iso, c.shared, 4
	}
	if opID == "" {
		opID = fmt.Sprintf("builder-activate-%s-g1", c.iso)
		if !activate {
			opID = fmt.Sprintf("builder-return-%s-g1", c.iso)
		}
		if flow != "lease" {
			opID = fmt.Sprintf("bc-op-%d", n)
		}
	} else {
		opID = strings.ReplaceAll(opID, "ISO", c.iso)
	}
	migrationID := "mig-" + opID
	s := &builderCutoverSpec{Path: path, Flow: flow, OpID: opID, AllocLease: fmt.Sprintf("lease-bc%d", n)}
	s.Input = map[string]any{"uid": c.uid, "userSlug": c.slug, "fromGatewayId": from, "toGatewayId": to}
	s.Output = map[string]any{"sharedMoveVersion": "1"}
	s.Handoff = map[string]any{"migrationId": migrationID + ":scheduler:1:claim:1000", "uid": c.uid, "slug": c.slug, "fromGatewayId": from, "toGatewayId": to}
	switch flow {
	case "lease":
		s.Input["source"] = "builder-activation-lease"
		if activate {
			s.Lease = map[string]any{"leaseId": s.AllocLease, "generation": 1, "status": "activating", "activationOperationId": opID, "sourceGatewayId": c.shared, "sourceAssignmentEpoch": 3, "targetGatewayId": c.iso}
		} else {
			s.Lease = map[string]any{"leaseId": s.AllocLease, "generation": 1, "status": "returning", "activationOperationId": fmt.Sprintf("builder-activate-%s-g1", c.iso), "returnOperationId": opID, "sourceGatewayId": c.shared, "sourceAssignmentEpoch": 3, "targetGatewayId": c.iso}
		}
	case "operator-isolated":
		s.Input["source"] = "operator-isolated-gateway"
		s.ManagedBy = "operator"
		s.AllocLease = fmt.Sprintf("operator-bc%d", n)
	case "manual":
		s.Origin = "operator"
		s.ManagedBy = "operator"
		s.AllocLease = fmt.Sprintf("operator-bc%d", n)
	}
	if activate {
		s.Output["targetPodUid"] = c.pod
		s.Ack = map[string]any{"migrationId": migrationID, "slug": c.slug, "uid": c.uid, "gatewayId": to, "sourceGatewayId": from, "sourceEpoch": epoch, "claimStartedAt": 1000, "targetPodUid": c.pod, "transferAttemptId": c.finalAttempt, "systemConfigCommit": strings.Repeat("a", 40)}
	} else {
		s.Registry = map[string]any{"gatewayId": c.iso, "release": 1, "lifecycle": "serving", "createdAt": 100, "runtime": "cluster", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}}
	}
	coach := "octogee-" + c.slug + "-coach"
	s.Transfer = platformstate.ScheduleTransfer{UID: c.uid, MigrationID: migrationID, Slug: c.slug, SourceGatewayID: from, TargetGatewayID: to, SnapshotAt: 1001, Records: []any{map[string]any{"sourceJobId": "job-1", "agentId": coach, "job": map[string]any{"name": "daily"}}}, Skipped: []any{}}
	if path == "vm-return" {
		s.Registry["runtime"] = "gce-vm"
		s.Registry["vm"] = map[string]any{"instanceId": c.instance, "status": "RUNNING", "instanceName": "vm-" + c.iso, "zone": "z"}
		s.Registry["vmInstance"] = map[string]any{"ownerUid": c.uid, "builderSlug": c.slug, "replicas": 1}
		s.Output["returnInstance"] = c.instance
		s.Transfer.NativeExport = map[string]any{"operationId": s.Handoff["migrationId"]}
	}
	if edit != nil {
		edit(c, s)
	}
	c.spec = s
	ctx, db := f.ctx, f.db
	f.user(c.uid, c.slug)
	root := func(id, class string, status string) map[string]any {
		return map[string]any{"gatewayId": id, "createdAt": 100, "createdBy": "fixture", "updatedAt": 100, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": status, "configSchemaVersion": 1, "gatewayClass": class, "imageProfile": map[string]string{"shared": "standard", "isolated": "isolated"}[class]}
	}
	f.check(db.Gateways.CreateRoot(ctx, root(c.shared, "shared", "running")))
	iso := root(c.iso, "isolated", "running")
	maps.Copy(iso, map[string]any{"ownerUid": c.uid, "builderSlug": c.slug, "sizingTier": "s", "sizingProfile": "small", "builderAccess": map[string]any{"controlUiEnabled": true, "controlIdentity": "per-user"}, "allocation": map[string]any{"leaseId": s.AllocLease, "generation": 1, "claimedByUid": c.uid}})
	f.check(db.Gateways.CreateRoot(ctx, iso))
	mirror := map[string]any{"gatewayId": from, "gatewayAssignedAt": 100, "gatewayProfile": "standard", "controlUiEnabled": false}
	if !activate {
		mirror["gatewayProfile"], mirror["controlUiEnabled"] = "isolated", true
	}
	f.check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: from, UID: c.uid, Slug: c.slug, Source: "migrate-user", State: "serving", Epoch: epoch, CreatedAt: 100, UpdatedAt: 100}))
	openclaw := map[string]any{"status": "complete"}
	if s.ManagedBy != "" {
		openclaw["managedBy"] = s.ManagedBy
	}
	f.check(db.Users.Patch(ctx, c.uid, map[string]any{"openclaw": openclaw, "gateway": mirror}, nil))
	if s.Lease != nil {
		f.check(db.Users.SetActivationLease(ctx, c.uid, s.Lease, platformstate.ActivationLeaseFence{}))
	}
	store := platformstate.AgentStoreRecord{Kind: "agent", AgentID: coach, StoreID: builderCutoverStoreID(n, 1), Schema: fmt.Sprintf("agent_bc%d_1", n), GatewayID: &from, RecordedAt: 100}
	if activate {
		store.AssignmentEpoch = &epoch
	} else {
		one := 1
		store.Generation = &one
	}
	f.check(db.AgentStores.Put(ctx, c.uid, store))
	anchors := []SourceAnchor{{c.uid, c.slug, epoch, store.AgentID, store.StoreID, store.Schema}}
	if s.ArchivedProject {
		f.check(db.Workspaces.Put(ctx, map[string]any{"slug": c.slug, "id": "ws-" + c.slug, "ownerUid": c.uid, "ownerActive": true}))
		f.check(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": c.slug, "projectSlug": "old", "ownerUid": c.uid, "ownerActive": true, "giteaRepoName": "old", "visibility": "private", "provisioningState": "active", "status": "archived", "agent": map[string]any{"enabled": true}}))
		prior, priorEpoch := c.shared, epoch-1
		archived := platformstate.AgentStoreRecord{Kind: "agent", AgentID: "octogee-" + c.slug + "-proj-old-coach", StoreID: builderCutoverStoreID(n, 2), Schema: fmt.Sprintf("agent_bc%d_2", n), GatewayID: &prior, AssignmentEpoch: &priorEpoch, RecordedAt: 100}
		f.check(db.AgentStores.Put(ctx, c.uid, archived))
		anchors = append(anchors, SourceAnchor{c.uid, c.slug, epoch, archived.AgentID, archived.StoreID, archived.Schema})
	}
	if s.Retirement {
		c.retirement()
	}
	if s.Registry != nil {
		f.check(db.FleetRegistry.Create(ctx, s.Registry))
	}
	if s.Ack != nil {
		s.Handoff["builderAcknowledgment"] = s.Ack
	}
	op := map[string]any{"id": opID, "kind": "migrate-user", "status": "running", "createdBy": "fixture", "createdAt": 900, "startedAt": 1000, "firstStartedAt": 1000, "input": s.Input, "inputUid": c.uid, "gatewayId": to, "steps": []any{}, "output": s.Output, "schedulerHandoff": s.Handoff}
	if s.Origin != "" {
		op["origin"] = s.Origin
	}
	f.check(db.Journal.CreateOperation(ctx, op))
	f.check(db.Users.SetFence(ctx, c.uid, "migration", map[string]any{"operationId": opID, "state": "moving"}, "absent"))
	f.check(db.Gateways.PatchAssignment(ctx, from, c.uid, map[string]any{"updatedByOperationId": opID, "state": "quiescing"}, &platformstate.GatewayAssignmentFence{Epoch: &epoch}))
	f.check(db.ScheduleTransfers.Create(ctx, s.Transfer))
	modes := []string{"keys", "pre", "final"}
	if path == "vm-return" {
		modes = []string{"keys", "final"}
	}
	for _, mode := range modes {
		attempt := fmt.Sprintf("attempt-%s-bc%d", mode, n)
		c.transfer(migrationID, from, to, mode, attempt, 1, "")
	}
	c.in = HandoffRequest{ClaimStartedAt: 1000, FromRelease: 1, ToRelease: 1, UID: c.uid, Slug: c.slug, OperationID: opID, MigrationID: migrationID, From: from, To: to, Epoch: epoch, Anchors: anchors}
	if activate {
		c.in.BuilderLease = s.AllocLease
	} else {
		c.in.ReturnLease = s.AllocLease
	}
	if path == "vm-return" {
		c.in.ReturnInstance = c.instance
	}
	got, err := db.Journal.GetOperation(ctx, opID)
	f.check(err)
	c.opRevision = got.Revision
	return c
}

func (c *builderCutoverCase) transfer(migrationID, from, to, mode, attempt string, n int, revision string) {
	f := c.f
	f.t.Helper()
	owner := "controller-" + attempt
	start := int64(1000 + n)
	expires := int64(9000)
	task := platformstate.MigrationTransferTask{ID: platformstate.MigrationTransferTaskID(migrationID, mode), Kind: "gateway-rsync-transfer", MigrationID: migrationID, Slug: c.slug, Mode: mode, SourceGatewayID: from, TargetGatewayID: to, Status: "running", Attempt: n, AttemptID: attempt, LeaseOwner: &owner, LeasePod: &platformstate.MigrationTransferLeasePod{Name: "controller", UID: "controller-uid"}, LeaseExpiresAt: &expires, CreatedAt: start, UpdatedAt: start, StartedAt: start}
	if mode == "final" && n == 1 {
		task.AttemptID = c.finalAttempt
	}
	f.check(f.db.MigrationTasks.Claim(f.ctx, task, revision, revision == ""))
	f.check(f.db.MigrationTasks.Finish(f.ctx, task.ID, platformstate.MigrationTransferClaim{Attempt: n, AttemptID: task.AttemptID, LeaseOwner: owner}, start+1, nil))
}

func (c *builderCutoverCase) retirement() {
	f, s := c.f, c.spec
	f.t.Helper()
	old := "bc-old-" + c.slug
	prior := fmt.Sprintf("builder-return-%s-g1", old)
	r := map[string]any{"uid": c.uid, "slug": c.slug, "sourceGatewayId": old, "sharedGatewayId": c.shared, "returnOperationId": prior, "migrationId": "prior-" + c.slug, "homeDiskId": "501", "homeDiskSource": "disk-" + c.slug, "instanceName": "vm-" + c.iso, "zone": "z", "instanceId": c.instance, "cutoverCommittedAt": 50, "completedAt": 60}
	handoff := map[string]any{"uid": c.uid, "fromGatewayId": old, "toGatewayId": c.shared, "slug": c.slug, "migrationId": "prior-" + c.slug}
	f.check(f.db.Journal.CreateOperation(f.ctx, map[string]any{"id": prior, "kind": "migrate-user", "status": "succeeded", "createdBy": "fixture", "createdAt": 40, "startedAt": 41, "completedAt": 70, "cutoverCommittedAt": 50, "inputUid": c.uid, "input": map[string]any{"uid": c.uid, "userSlug": c.slug, "fromGatewayId": old, "toGatewayId": c.shared}, "schedulerHandoff": handoff, "steps": []any{}}))
	f.check(f.db.Users.Patch(f.ctx, c.uid, map[string]any{"home": map[string]any{"homeDisk": map[string]any{"id": "501", "source": "disk-" + c.slug}}}, nil))
	f.check(f.db.Users.SetFence(f.ctx, c.uid, "pendingNativeSchedulerRetirement", r, "absent"))
	f.check(f.db.FleetRegistry.Create(f.ctx, map[string]any{"gatewayId": c.iso, "release": 1, "lifecycle": "serving", "createdAt": 100, "runtime": "gce-vm", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}, "vm": map[string]any{"instanceId": c.instance, "status": "RUNNING", "instanceName": "vm-" + c.iso, "zone": "z"}, "vmInstance": map[string]any{"ownerUid": c.uid, "builderSlug": c.slug, "replicas": 1}}))
	u, err := f.db.Users.Get(f.ctx, c.uid)
	f.check(err)
	proof, err := ReadSchedulerRetirement(f.ctx, f.db, *u, c.iso, time.Now().UnixMilli())
	f.check(err)
	if proof == nil {
		f.t.Fatal("retirement fixture has no proof")
	}
	if s.PinRetirement {
		s.Output["priorSchedulerDigest"] = proof.digest()
	}
}

func (c *builderCutoverCase) revisions() string {
	f := c.f
	f.t.Helper()
	ctx, db := f.ctx, f.db
	var out []string
	u, err := db.Users.Get(ctx, c.uid)
	f.check(err)
	out = append(out, "user="+u.Revision)
	for _, id := range []string{c.shared, c.iso} {
		r, err := db.Gateways.GetRoot(ctx, id)
		f.check(err)
		out = append(out, id+"="+r.Revision)
		rows, err := db.Gateways.ListAssignments(ctx, id, 0)
		f.check(err)
		for _, a := range rows {
			out = append(out, a.GatewayID+"/"+a.UID+"="+a.Revision)
		}
	}
	stores, err := db.AgentStores.List(ctx, c.uid)
	f.check(err)
	for _, s := range stores {
		out = append(out, s.AgentID+"="+s.Revision)
	}
	op, err := db.Journal.GetOperation(ctx, c.in.OperationID)
	f.check(err)
	out = append(out, "op="+op.Revision)
	rt, err := db.FleetRegistry.Get(ctx, c.iso)
	f.check(err)
	if rt != nil {
		out = append(out, "registry="+rt.Revision)
	}
	return strings.Join(out, " ")
}

func (c *builderCutoverCase) describe() string {
	f := c.f
	rows, _ := f.db.Gateways.ListAssignmentsForUID(f.ctx, c.uid)
	var parts []string
	for _, a := range rows {
		root, _ := f.db.Gateways.GetRoot(f.ctx, a.GatewayID)
		owner, claimed, lease, gen := "", "", "", 0
		if root != nil && root.OwnerUID != nil {
			owner = *root.OwnerUID
		}
		if root != nil && root.Allocation != nil {
			claimed, lease, gen = root.Allocation.ClaimedByUID, root.Allocation.LeaseID, root.Allocation.Generation
		}
		parts = append(parts, fmt.Sprintf("%s state=%s epoch=%d owner=%q claimedBy=%q lease=%q gen=%d", a.GatewayID, a.State, a.Epoch, owner, claimed, lease, gen))
	}
	u, _ := f.db.Users.Get(f.ctx, c.uid)
	stores, _ := f.db.AgentStores.List(f.ctx, c.uid)
	for _, s := range stores {
		parts = append(parts, fmt.Sprintf("store %s gw=%v gen=%v epoch=%v", s.AgentID, builderCutoverDeref(s.GatewayID), builderCutoverDeref(s.Generation), builderCutoverDeref(s.AssignmentEpoch)))
	}
	return fmt.Sprintf("uid=%s mirror=%+v lease=%v assignments=[%s]", c.uid, u.Gateway, u.ActivationLease, strings.Join(parts, "; "))
}

func builderCutoverDeref[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

func (c *builderCutoverCase) commit() error {
	return CommitSharedCutover(c.f.ctx, c.f.db, c.in, c.now, c.opRevision)
}

func (c *builderCutoverCase) refuse(t *testing.T, want string) {
	t.Helper()
	before := c.revisions()
	err := c.commit()
	if err == nil {
		t.Fatalf("commit accepted: %s", c.describe())
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("refused with %q, want %q", err, want)
	}
	if after := c.revisions(); after != before {
		t.Fatalf("refused commit wrote state:\nbefore %s\nafter  %s", before, after)
	}
}

func (c *builderCutoverCase) committed(t *testing.T) {
	t.Helper()
	f := c.f
	f.check(c.commit())
	ctx, db := f.ctx, f.db
	rows, err := db.Gateways.ListAssignmentsForUID(ctx, c.uid)
	f.check(err)
	if len(rows) != 1 || rows[0].GatewayID != c.in.To || rows[0].State != "serving" || rows[0].Epoch != c.in.Epoch+1 || rows[0].Source != "migrate-user" {
		t.Fatalf("assignments %+v", rows)
	}
	u, err := db.Users.Get(ctx, c.uid)
	f.check(err)
	profile, control := "standard", false
	if c.in.BuilderLease != "" {
		profile, control = "isolated", true
	}
	if u.Gateway == nil || u.Gateway.GatewayID != c.in.To || u.Gateway.GatewayProfile != profile || u.Gateway.ControlUIEnabled == nil || *u.Gateway.ControlUIEnabled != control || u.Gateway.GatewayAssignedAt == nil || *u.Gateway.GatewayAssignedAt != c.now || u.Fences.Migration != nil {
		t.Fatalf("user %+v fences %+v", u.Gateway, u.Fences)
	}
	stores, err := db.AgentStores.List(ctx, c.uid)
	f.check(err)
	if len(stores) != len(c.in.Anchors) {
		t.Fatalf("stores %+v", stores)
	}
	for _, s := range stores {
		ok := s.GatewayID != nil && *s.GatewayID == c.in.To
		if c.in.BuilderLease != "" {
			ok = ok && s.AssignmentEpoch == nil && s.Generation != nil && *s.Generation == 1
		} else {
			ok = ok && s.Generation == nil && s.AssignmentEpoch != nil && *s.AssignmentEpoch == c.in.Epoch+1
		}
		if !ok {
			t.Fatalf("store not rebound: %s gw=%v gen=%v epoch=%v", s.AgentID, builderCutoverDeref(s.GatewayID), builderCutoverDeref(s.Generation), builderCutoverDeref(s.AssignmentEpoch))
		}
	}
	op, err := db.Journal.GetOperation(ctx, c.in.OperationID)
	f.check(err)
	if op.CutoverCommittedAt == nil || *op.CutoverCommittedAt != c.now || op.LastProgressAt == nil || *op.LastProgressAt != c.now || op.Status != "running" {
		t.Fatalf("operation %+v", op)
	}
	rt, err := db.FleetRegistry.Get(ctx, c.iso)
	f.check(err)
	if c.in.ReturnInstance != "" {
		if rt.VMHome["returnOperationId"] != c.in.OperationID || rt.VMHome["checkpointRequestedAt"] != float64(c.now) || rt.VMHome["parkRequestedAt"] != float64(c.now) {
			t.Fatalf("checkpoint not requested: %+v", rt.VMHome)
		}
	} else if rt != nil && rt.VMHome != nil {
		t.Fatalf("unexpected checkpoint request: %+v", rt.VMHome)
	}
	if err := c.commit(); err == nil {
		t.Fatal("second commit accepted")
	}
}

func (c *builderCutoverCase) patchRoot(id string, patch map[string]any) {
	c.f.check(c.f.db.Gateways.PatchRoot(c.f.ctx, id, patch, nil))
}

func (c *builderCutoverCase) allocation(change map[string]any) {
	a := map[string]any{"leaseId": c.spec.AllocLease, "generation": 1, "claimedByUid": c.uid}
	maps.Copy(a, change)
	c.patchRoot(c.iso, map[string]any{"allocation": a})
}

func (c *builderCutoverCase) diskless() {
	f := c.f
	c.allocation(map[string]any{"ephemeralHomeGiB": 4})
	c.patchRoot(c.iso, map[string]any{"ephemeralWriter": map[string]any{"podUid": c.pod, "podName": "octogee-gateway-" + c.iso}})
	f.check(f.db.FleetRegistry.Create(f.ctx, map[string]any{"gatewayId": c.iso, "release": 1, "lifecycle": "serving", "createdAt": 100, "runtime": "cluster", "helm": map[string]any{}, "heartbeat": map[string]any{}, "lastError": map[string]any{}}))
	root, err := f.db.Gateways.GetRoot(f.ctx, c.iso)
	f.check(err)
	output := maps.Clone(c.spec.Output)
	output["disklessWriter"] = disklessPin(*root)
	f.check(f.db.Journal.PatchOperation(f.ctx, c.in.OperationID, map[string]any{"output": output}, nil))
	op, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
	f.check(err)
	c.in.Diskless, c.opRevision = true, op.Revision
}

func (c *builderCutoverCase) lease(change map[string]any) {
	l := maps.Clone(c.spec.Lease)
	for k, v := range change {
		if v == nil {
			delete(l, k)
		} else {
			l[k] = v
		}
	}
	c.f.check(c.f.db.Users.SetActivationLease(c.f.ctx, c.uid, l, platformstate.ActivationLeaseFence{}))
}

func (c *builderCutoverCase) otherUser() string {
	uid := c.uid + "-b"
	c.f.user(uid, c.slug+"-b")
	return uid
}

func (c *builderCutoverCase) assign(gateway, uid, slug, state string) {
	c.f.check(c.f.db.Gateways.CreateAssignment(c.f.ctx, platformstate.GatewayAssignment{GatewayID: gateway, UID: uid, Slug: slug, Source: "migrate-user", State: state, Epoch: 0, CreatedAt: 100, UpdatedAt: 100}))
}

func (c *builderCutoverCase) registry(patch map[string]any) {
	c.f.check(c.f.db.FleetRegistry.Patch(c.f.ctx, c.iso, patch, nil))
}

func (c *builderCutoverCase) sql(query string, args ...any) {
	_, err := c.f.pool.Exec(c.f.ctx, strings.ReplaceAll(query, "$schema", c.f.schema), args...)
	c.f.check(err)
}

func (c *builderCutoverCase) putStore(agentID string, gateway string, generation, epoch *int) {
	k := 1
	if agentID != "octogee-"+c.slug+"-coach" {
		k = 2
	}
	n := 0
	fmt.Sscanf(strings.TrimPrefix(c.slug, "bcu"), "%d", &n)
	c.f.check(c.f.db.AgentStores.Put(c.f.ctx, c.uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agentID, StoreID: builderCutoverStoreID(n, k), Schema: fmt.Sprintf("agent_bc%d_%d", n, k), GatewayID: &gateway, Generation: generation, AssignmentEpoch: epoch, RecordedAt: 200}))
}

func builderCutoverInt(v int) *int { return &v }

func builderCutoverActivationRefusals() []builderCutoverRefusal {
	const (
		shard     = "shared release or shard changed"
		owner     = "user migration ownership changed"
		ack       = "builder handoff acknowledgment missing"
		custody   = "assignment custody changed"
		capacity  = "shared target unavailable"
		retire    = "native scheduler retirement authority changed"
		anchor    = "PostgreSQL anchor custody changed"
		available = "gateway unavailable for cutover"
	)
	return []builderCutoverRefusal{
		{name: "target-owned-by-another-user", want: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"ownerUid": c.otherUser()}) }},
		{name: "target-allocation-claimed-by-another-user", want: shard, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"claimedByUid": c.otherUser()}) }},
		{name: "target-reassigned-to-another-user", want: shard, act: func(c *builderCutoverCase) {
			b := c.otherUser()
			c.patchRoot(c.iso, map[string]any{"ownerUid": b, "builderSlug": c.slug + "-b", "allocation": map[string]any{"leaseId": c.spec.AllocLease, "generation": 1, "claimedByUid": b}})
		}},
		{name: "target-builder-slug-differs", want: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"builderSlug": "someone-else"}) }},
		{name: "target-allocation-lease-differs", want: owner, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"leaseId": "lease-other"}) }},
		{name: "target-allocation-generation-differs", want: owner, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"generation": 2}) }},
		{name: "target-allocation-ephemeral-home", want: shard, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"ephemeralHomeGiB": 2}) }},
		{name: "target-allocation-released", want: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"allocation": nil}) }},
		{name: "target-paused", want: available, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused"}) }},
		{name: "target-retirement-claimed", want: shard, act: func(c *builderCutoverCase) {
			c.patchRoot(c.iso, map[string]any{"retirementClaim": map[string]any{"operationId": "retire-x", "version": 1}, "retirementVersion": 1})
		}},
		{name: "target-live-release-behind", want: shard, act: func(c *builderCutoverCase) {
			c.sql("UPDATE $schema.gateways SET latest_release = 2, desired_release = 2 WHERE gateway_id = $1", c.iso)
		}},
		{name: "lease-status-active", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"status": "active"}) }},
		{name: "lease-status-returning", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"status": "returning"}) }},
		{name: "lease-names-another-target", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"targetGatewayId": "bc-iso-other"}) }},
		{name: "lease-names-another-source-gateway", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"sourceGatewayId": "shared-other"}) }},
		{name: "lease-names-another-source-epoch", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"sourceAssignmentEpoch": 2}) }},
		{name: "lease-names-another-activation-operation", want: owner, act: func(c *builderCutoverCase) {
			c.lease(map[string]any{"activationOperationId": "builder-activate-other-g1"})
		}},
		{name: "lease-id-differs", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"leaseId": "lease-other"}) }},
		{name: "lease-generation-differs", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"generation": 2}) }},
		{name: "lease-cleared", want: owner, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.SetActivationLease(c.f.ctx, c.uid, nil, platformstate.ActivationLeaseFence{}))
		}},
		{name: "user-not-admitted", want: owner, act: func(c *builderCutoverCase) { c.sql("UPDATE $schema.users SET admitted = false WHERE uid = $1", c.uid) }},
		{name: "user-now-operator-managed", want: owner, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.Patch(c.f.ctx, c.uid, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}}, nil))
		}},
		{name: "retirement-pending-without-proof", read: retire, want: retire, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.SetFence(c.f.ctx, c.uid, "pendingNativeSchedulerRetirement", map[string]any{"uid": c.uid, "returnOperationId": "builder-return-x-g1"}, "absent"))
		}},
		{name: "retirement-proof-not-pinned-by-move", read: retire, want: retire, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Retirement = true }},
		{name: "retirement-proof-on-operator-isolated-flow", flow: "operator-isolated", want: owner, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Retirement, s.PinRetirement = true, true }},
		{name: "retirement-proof-on-manual-flow", flow: "manual", want: owner, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Retirement, s.PinRetirement = true, true }},
		{name: "operation-id-names-another-generation", opID: "builder-activate-ISO-g2", want: owner},
		{name: "operation-id-names-another-gateway", opID: "builder-activate-bc-iso-other-g1", want: owner},
		{name: "operation-id-unpatterned", opID: "bc-op-unpatterned", want: owner},
		{name: "operator-isolated-flow-with-activation-lease", flow: "operator-isolated", want: owner, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.SetActivationLease(c.f.ctx, c.uid, map[string]any{"leaseId": "lease-x", "generation": 1, "status": "activating", "targetGatewayId": c.iso}, platformstate.ActivationLeaseFence{}))
		}},
		{name: "operator-isolated-flow-user-not-operator-managed", flow: "operator-isolated", want: owner, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.Patch(c.f.ctx, c.uid, map[string]any{"openclaw": map[string]any{"managedBy": "cowboy"}}, nil))
		}},
		{name: "manual-flow-non-operator-lease", flow: "manual", want: owner, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.AllocLease = "lease-not-operator" }},
		{name: "target-holds-another-user", read: capacity, want: capacity, act: func(c *builderCutoverCase) { c.assign(c.iso, c.otherUser(), c.slug+"-b", "serving") }},
		{name: "target-holds-this-user", want: custody, act: func(c *builderCutoverCase) { c.assign(c.iso, c.uid, c.slug, "serving") }},
		{name: "acknowledgment-missing", reads: true, want: ack, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Ack = nil }},
		{name: "acknowledgment-names-another-pod", reads: true, want: ack, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Ack["targetPodUid"] = "pod-other" }},
		{name: "acknowledgment-names-another-attempt", reads: true, want: ack, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Ack["transferAttemptId"] = "attempt-other" }},
		{name: "acknowledgment-names-another-target", reads: true, want: ack, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Ack["gatewayId"] = "bc-iso-other" }},
		{name: "acknowledgment-names-another-source-epoch", reads: true, want: ack, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Ack["sourceEpoch"] = 2 }},
		{name: "final-transfer-rerun-after-acknowledgment", reads: true, want: ack, act: func(c *builderCutoverCase) {
			task, err := c.f.db.MigrationTasks.Get(c.f.ctx, platformstate.MigrationTransferTaskID(c.in.MigrationID, "final"))
			c.f.check(err)
			c.transfer(c.in.MigrationID, c.in.From, c.in.To, "final", "attempt-final-rerun", 2, task.Revision)
		}},
		{name: "source-store-rebound-elsewhere", read: anchor, want: anchor, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-coach", "shared-other", nil, builderCutoverInt(3))
		}},
		{name: "source-store-stale-epoch", read: anchor, want: anchor, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-coach", c.shared, nil, builderCutoverInt(2))
		}},
	}
}

func builderCutoverReturnRefusals(path string) []builderCutoverRefusal {
	const (
		shard     = "shared release or shard changed"
		owner     = "user migration ownership changed"
		custody   = "assignment custody changed"
		capacity  = "shared target unavailable"
		anchor    = "PostgreSQL anchor custody changed"
		available = "gateway unavailable for cutover"
		pod       = "isolated pod return identity changed"
		snapshot  = "durable scheduler snapshot required"
		guest     = "native checkpoint already held or guest changed"
	)
	refusals := []builderCutoverRefusal{
		{name: "source-owned-by-another-user", want: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"ownerUid": c.otherUser()}) }},
		{name: "source-allocation-claimed-by-another-user", want: shard, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"claimedByUid": c.otherUser()}) }},
		{name: "source-builder-slug-differs", want: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"builderSlug": "someone-else"}) }},
		{name: "source-allocation-lease-differs", want: owner, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"leaseId": "lease-other"}) }},
		{name: "source-allocation-generation-differs", want: owner, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"generation": 2}) }},
		{name: "source-allocation-ephemeral-home", want: shard, act: func(c *builderCutoverCase) { c.allocation(map[string]any{"ephemeralHomeGiB": 2}) }},
		{name: "source-paused", want: available, act: func(c *builderCutoverCase) { c.patchRoot(c.iso, map[string]any{"desiredStatus": "paused"}) }},
		{name: "target-gained-owner", want: shard, act: func(c *builderCutoverCase) { c.patchRoot(c.shared, map[string]any{"ownerUid": c.otherUser()}) }},
		{name: "target-draining", want: available, act: func(c *builderCutoverCase) { c.patchRoot(c.shared, map[string]any{"desiredStatus": "draining"}) }},
		{name: "lease-status-active", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"status": "active"}) }},
		{name: "lease-names-another-target", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"targetGatewayId": "bc-iso-other"}) }},
		{name: "lease-names-another-return-operation", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"returnOperationId": "builder-return-other-g1"}) }},
		{name: "lease-id-differs", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"leaseId": "lease-other"}) }},
		{name: "lease-generation-differs", want: owner, act: func(c *builderCutoverCase) { c.lease(map[string]any{"generation": 2}) }},
		{name: "user-not-admitted", want: owner, act: func(c *builderCutoverCase) { c.sql("UPDATE $schema.users SET admitted = false WHERE uid = $1", c.uid) }},
		{name: "user-now-operator-managed", want: owner, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.Patch(c.f.ctx, c.uid, map[string]any{"openclaw": map[string]any{"managedBy": "operator"}}, nil))
		}},
		{name: "retirement-pending", want: owner, act: func(c *builderCutoverCase) {
			c.f.check(c.f.db.Users.SetFence(c.f.ctx, c.uid, "pendingNativeSchedulerRetirement", map[string]any{"uid": c.uid, "returnOperationId": "builder-return-x-g1"}, "absent"))
		}},
		{name: "operation-id-names-another-generation", opID: "builder-return-ISO-g2", want: owner},
		{name: "operation-source-not-activation-lease", want: owner, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Input["source"] = "continuous-placement-policy" }},
		{name: "manual-flow-non-operator-lease", flow: "manual", want: owner, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.AllocLease = "lease-not-operator" }},
		{name: "target-at-capacity", read: capacity, want: capacity, act: func(c *builderCutoverCase) {
			for i := range 10 {
				uid := fmt.Sprintf("%s-n%d", c.uid, i)
				c.f.user(uid, fmt.Sprintf("%s-n%d", c.slug, i))
				c.assign(c.shared, uid, fmt.Sprintf("%s-n%d", c.slug, i), "serving")
			}
		}},
		{name: "target-holds-quiescing-assignment", read: capacity, want: capacity, act: func(c *builderCutoverCase) { c.assign(c.shared, c.otherUser(), c.slug+"-b", "quiescing") }},
		{name: "target-holds-this-user", want: custody, act: func(c *builderCutoverCase) { c.assign(c.shared, c.uid, c.slug, "serving") }},
		{name: "source-store-wrong-generation", read: anchor, want: anchor, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-coach", c.iso, builderCutoverInt(2), nil)
		}},
		{name: "source-store-wrong-epoch", read: anchor, want: anchor, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-coach", c.iso, builderCutoverInt(1), builderCutoverInt(3))
		}},
		{name: "source-store-on-prior-shared-gateway", read: anchor, want: anchor, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-coach", c.shared, nil, builderCutoverInt(3))
		}},
		{name: "archived-store-project-active", read: anchor, want: anchor, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.ArchivedProject = true }, act: func(c *builderCutoverCase) {
			p, err := c.f.db.Workspaces.GetProject(c.f.ctx, c.slug, "old")
			c.f.check(err)
			c.f.check(c.f.db.Workspaces.PatchProject(c.f.ctx, c.slug, "old", map[string]any{"status": "active"}, p.Revision))
		}},
		{name: "archived-store-on-another-shared-gateway", read: anchor, want: anchor, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.ArchivedProject = true }, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-proj-old-coach", "shared-other", nil, builderCutoverInt(3))
		}},
		{name: "archived-store-older-epoch", read: anchor, want: anchor, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.ArchivedProject = true }, act: func(c *builderCutoverCase) {
			c.putStore("octogee-"+c.slug+"-proj-old-coach", c.shared, nil, builderCutoverInt(2))
		}},
	}
	if path == "pod-return" {
		return append(refusals,
			builderCutoverRefusal{name: "registry-runtime-changed", want: pod, act: func(c *builderCutoverCase) { c.registry(map[string]any{"runtime": "gce-vm"}) }},
			builderCutoverRefusal{name: "registry-release-changed", want: pod, act: func(c *builderCutoverCase) { c.registry(map[string]any{"release": 2}) }},
			builderCutoverRefusal{name: "registry-gained-vm", want: pod, act: func(c *builderCutoverCase) {
				c.registry(map[string]any{"vm": map[string]any{"instanceId": c.instance, "status": "RUNNING"}})
			}},
			builderCutoverRefusal{name: "registry-gained-vm-home", want: pod, act: func(c *builderCutoverCase) { c.registry(map[string]any{"vmHome": map[string]any{"id": "x"}}) }},
			builderCutoverRefusal{name: "registry-missing", want: pod, act: func(c *builderCutoverCase) { c.f.check(c.f.db.FleetRegistry.Delete(c.f.ctx, c.iso)) }},
			builderCutoverRefusal{name: "operation-names-return-instance", want: pod, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Output["returnInstance"] = c.instance }},
		)
	}
	for _, mode := range []string{"keys", "final"} {
		refusals = append(refusals, builderCutoverRefusal{name: "missing-" + mode + "-transfer", reads: true, want: "missing completed transfer proof", act: func(c *builderCutoverCase) {
			c.sql("DELETE FROM $schema.migration_transfer_tasks WHERE id = $1", platformstate.MigrationTransferTaskID(c.in.MigrationID, mode))
		}})
	}
	return append(refusals,
		builderCutoverRefusal{name: "native-export-missing", want: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) { s.Transfer.NativeExport = nil }},
		builderCutoverRefusal{name: "native-export-names-another-operation", want: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Transfer.NativeExport = map[string]any{"operationId": "mig-other:scheduler:1:claim:1000"}
		}},
		builderCutoverRefusal{name: "skipped-schedule-entries", want: snapshot, edit: func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Transfer.Skipped = []any{map[string]any{"jobId": "job-2", "name": "declared", "reason": "declared job; the platform recreates it on the target"}}
		}},
		builderCutoverRefusal{name: "checkpoint-already-requested", reads: true, want: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmHome": map[string]any{"checkpointRequestedAt": 10}})
		}},
		builderCutoverRefusal{name: "checkpoint-held-by-another-return", reads: true, want: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmHome": map[string]any{"returnOperationId": "builder-return-other-g1"}})
		}},
		builderCutoverRefusal{name: "guest-replaced", want: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vm": map[string]any{"instanceId": "999" + c.instance, "status": "RUNNING"}})
		}},
		builderCutoverRefusal{name: "guest-stopped", reads: true, want: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vm": map[string]any{"instanceId": c.instance, "status": "TERMINATED"}})
		}},
		builderCutoverRefusal{name: "guest-stop-on-park", want: guest, act: func(c *builderCutoverCase) { c.registry(map[string]any{"vmStopOnPark": map[string]any{"at": 1}}) }},
		builderCutoverRefusal{name: "guest-boot-recovery-blocked", want: guest, act: func(c *builderCutoverCase) {
			c.registry(map[string]any{"vmBootRecovery": map[string]any{"instanceId": c.instance, "ready": false}})
		}},
		builderCutoverRefusal{name: "registry-runtime-cluster", want: guest, act: func(c *builderCutoverCase) { c.registry(map[string]any{"runtime": "cluster"}) }},
	)
}

func TestPostgresActiveLeaseResume(t *testing.T) {
	f := builderCutoverDB(t)
	c := f.build(t, "activate", "lease", "", func(c *builderCutoverCase, s *builderCutoverSpec) {
		s.Retirement, s.PinRetirement = true, true
	})
	read := func() error {
		op, err := f.db.Journal.GetOperation(f.ctx, c.in.OperationID)
		f.check(err)
		_, err = ReadMove(f.ctx, f.db, *op)
		return err
	}
	c.lease(map[string]any{"status": "active", "activeAt": c.now + 1})
	if read() == nil {
		t.Fatal("active lease admitted before cutover")
	}
	c.lease(nil)
	c.committed(t)
	for k, v := range map[string]any{"activationOperationId": nil, "leaseId": "other", "generation": 2, "sourceGatewayId": "other", "sourceAssignmentEpoch": 4, "targetGatewayId": "other", "returnOperationId": "return-other", "activeAt": c.now - 1} {
		c.lease(map[string]any{"status": "active", "activeAt": c.now + 1, k: v})
		if read() == nil {
			t.Fatalf("resumed with changed %s", k)
		}
	}
	c.lease(map[string]any{"status": "active", "activeAt": c.now + 1, "activationOperationId": "other"})
	if read() == nil {
		t.Fatal("resumed another activation")
	}
	c.lease(map[string]any{"status": "active", "activeAt": c.now + 1})
	f.check(read())
	c.spec.Ack["transferAttemptId"] = "unrelated"
	f.check(f.db.Journal.PatchOperation(f.ctx, c.in.OperationID, map[string]any{"schedulerHandoff": c.spec.Handoff}, nil))
	if read() == nil {
		t.Fatal("resumed with an unrelated final acknowledgment")
	}
}

func TestPostgresBuilderCutover(t *testing.T) {
	f := builderCutoverDB(t)
	run := func(path string, refusals []builderCutoverRefusal) {
		t.Run(path, func(t *testing.T) {
			for _, a := range refusals {
				t.Run(a.name, func(t *testing.T) {
					flow := a.flow
					if flow == "" {
						flow = "lease"
					}
					c := f.build(t, path, flow, a.opID, a.edit)
					if a.act != nil {
						a.act(c)
					}
					c.readAnswers(t, a)
					c.refuse(t, a.want)
				})
			}
		})
	}
	t.Run("handoff expires the previous assignment replay cursor", func(t *testing.T) {
		c := f.build(t, "activate", "lease", "", nil)
		sleep := f.db.SleepState
		_, err := sleep.EnsureAwake(f.ctx, c.iso, "gke-pod-snapshot", "", 1)
		f.check(err)
		epoch, err := sleep.BeginSleepPrep(f.ctx, c.iso, "fleet", 10, 100)
		f.check(err)
		f.check(sleep.CommitSleeping(f.ctx, c.iso, epoch, "snap", "hash", 1, nil, map[string]string{"dm": "previous-post"}, 20))
		wake, err := sleep.BeginWake(f.ctx, c.iso, "fleet", 30, 100)
		f.check(err)
		c.refuse(t, "isolated gateway wake")
		f.check(sleep.CommitAwake(f.ctx, c.iso, wake, "http://10.0.0.2", 40))
		c.committed(t)
		row, err := sleep.Get(f.ctx, c.iso)
		f.check(err)
		if len(row.LastSeenPosts) != 0 || row.LastActivityAt < c.now || row.SleepEpoch != wake {
			t.Fatalf("new owner inherited an obsolete replay boundary: %+v", row)
		}
	})
	t.Run("pending VM replay cannot move to Shared", func(t *testing.T) {
		c := f.build(t, "vm-return", "lease", "", func(c *builderCutoverCase, s *builderCutoverSpec) {
			s.Registry["vmHome"] = map[string]any{"idleSleep": map[string]any{"epoch": 100, "assignmentEpoch": 4}}
		})
		c.refuse(t, "isolated gateway wake")
	})
	t.Run("baseline", func(t *testing.T) {
		for _, b := range []struct {
			name, path, flow string
			edit             func(*builderCutoverCase, *builderCutoverSpec)
		}{
			{"activate-lease", "activate", "lease", nil},
			{"activate-operator-isolated", "activate", "operator-isolated", nil},
			{"activate-manual", "activate", "manual", nil},
			{"activate-lease-with-pinned-retirement-proof", "activate", "lease", func(c *builderCutoverCase, s *builderCutoverSpec) { s.Retirement, s.PinRetirement = true, true }},
			{"pod-return-lease", "pod-return", "lease", nil},
			{"pod-return-manual", "pod-return", "manual", nil},
			{"pod-return-archived-project-store", "pod-return", "lease", func(c *builderCutoverCase, s *builderCutoverSpec) { s.ArchivedProject = true }},
			{"vm-return-lease", "vm-return", "lease", nil},
		} {
			t.Run(b.name, func(t *testing.T) {
				c := f.build(t, b.path, b.flow, "", b.edit)
				c.committed(t)
			})
		}
	})
	t.Run("a gateway without a disk starts from the source checkpoints", func(t *testing.T) {
		for name, tc := range map[string]struct {
			disk    bool
			epoch   int
			foreign string
			carried []string
		}{
			"both current":                   {epoch: 3, carried: []string{"workspace", "schedule"}},
			"earlier assignment":             {epoch: 2},
			"workspace from another gateway": {epoch: 3, foreign: "workspace", carried: []string{"schedule"}},
			"schedule from another gateway":  {epoch: 3, foreign: "schedule", carried: []string{"workspace"}},
			"target gateway that has a disk": {disk: true, epoch: 3},
		} {
			t.Run(name, func(t *testing.T) {
				c := f.build(t, "activate", "lease", "", nil)
				if !tc.disk {
					c.diskless()
				}
				saved := map[string]map[string]any{
					"workspace": {"commits": map[string]any{"workspace": strings.Repeat("b", 40)}},
					"schedule":  {"podUid": "shared-pod", "snapshot": map[string]any{"operationId": "saved"}},
				}
				for kind, cp := range saved {
					cp["gatewayId"], cp["assignmentEpoch"], cp["observedAt"] = c.shared, tc.epoch, 4500
					if kind == tc.foreign {
						cp["gatewayId"] = "shared-elsewhere"
					}
				}
				f.check(f.db.Users.Patch(f.ctx, c.uid, map[string]any{"workspaceCheckpoint": saved["workspace"], "scheduleCheckpoint": saved["schedule"]}, nil))
				c.committed(t)
				for _, kind := range tc.carried {
					saved[kind]["gatewayId"], saved[kind]["assignmentEpoch"] = c.iso, 4
					if kind == "schedule" {
						saved[kind]["podUid"] = c.pod
					}
				}
				u, err := f.db.Users.Get(f.ctx, c.uid)
				f.check(err)
				got, _ := json.Marshal([]any{u.WorkspaceCheckpoint, u.ScheduleCheckpoint})
				want, _ := json.Marshal([]any{saved["workspace"], saved["schedule"]})
				if string(got) != string(want) {
					t.Fatalf("checkpoints %s, want %s", got, want)
				}
			})
		}
	})
	run("activate", builderCutoverActivationRefusals())
	run("pod-return", builderCutoverReturnRefusals("pod-return"))
	run("vm-return", builderCutoverReturnRefusals("vm-return"))
}
