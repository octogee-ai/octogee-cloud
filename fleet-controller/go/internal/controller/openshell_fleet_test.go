package controller

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestFleetPoolDisabled(t *testing.T) {
	for _, env := range []string{"prod", "test", ""} {
		if c, err := newFleetPool(deploymentTarget{Environment: env}, ""); err != nil || c != nil {
			t.Fatalf("unexpected client for %q", env)
		}
		if _, err := newFleetPool(deploymentTarget{Environment: env}, `{"enabled":true}`); err == nil {
			t.Fatal("accepted incomplete config")
		}
	}
}

func TestPostgresFleetWorkspaceLifecycle(t *testing.T) {
	db, closeDB := openWakeTestStore(t)
	defer closeDB()
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug, agent, gateway = "test-owner", "luna", "octogee-luna-coach", "shared-old"
	now := time.Now().UTC().Truncate(time.Millisecond)
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "luna"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	for _, id := range []string{gateway, "shared-new"} {
		check(db.Gateways.CreateRoot(ctx, map[string]any{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": 1, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "running", "configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard"}))
		check(db.FleetRegistry.Create(ctx, map[string]any{"gatewayId": id, "runtime": "cluster", "lifecycle": "serving", "release": 1, "createdAt": 1, "helm": map[string]any{}, "lastError": map[string]any{}, "heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now.UnixMilli(), "mountedCustomers": []string{slug}}}))
	}
	attach := func(id string, epoch int) {
		check(db.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{GatewayID: id, UID: uid, Slug: slug, Epoch: epoch, State: "serving", Source: "onboarding", CreatedAt: 1, UpdatedAt: 1}))
		check(db.Users.Patch(ctx, uid, map[string]any{"gateway": map[string]any{"gatewayId": id, "gatewayAssignedAt": 1}, "openclaw": map[string]any{"status": "complete"}}, nil))
		check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: agent, GatewayID: &id, AssignmentEpoch: &epoch, StoreID: "11111111-0000-0000-0000-000000000001", Schema: "agent_luna", RecordedAt: 1}))
	}
	attach(gateway, 0)
	// Onboarding starts at assignment epoch zero. A retained store alone
	// must never make a removed or archived project eligible.
	const projectID = "octogee-luna-proj-lab-coach"
	check(db.Workspaces.Put(ctx, map[string]any{"slug": slug, "id": "ws-luna", "ownerUid": uid, "ownerActive": true, "giteaOrgName": slug}))
	check(db.AgentStores.Put(ctx, uid, platformstate.AgentStoreRecord{Kind: "agent", AgentID: projectID, GatewayID: new(gateway), AssignmentEpoch: new(0), StoreID: "11111111-0000-0000-0000-000000000002", Schema: "agent_luna_lab", RecordedAt: 1}))
	projectEligible := func(want bool) {
		t.Helper()
		intents := []fleetIntent{{identity: pool.Command{AgentID: projectID}}}
		check(readFleetAssignment(ctx, db, fleetOwner{UID: uid, Slug: slug, Projects: []string{"lab"}}, gateway, now, intents))
		if got := intents[0].binding != ""; got != want {
			t.Fatalf("project eligible = %v, want %v", got, want)
		}
	}
	projectEligible(false)
	check(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": slug, "projectSlug": "lab", "ownerUid": uid, "ownerActive": true, "giteaRepoName": "lab", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}}))
	projectEligible(true)
	t.Run("delayed-dispatch", func(t *testing.T) {
		owner := fleetOwner{UID: uid, Slug: slug, Projects: []string{"lab"}}
		intents := []fleetIntent{{identity: pool.Command{AgentID: agent}}, {identity: pool.Command{AgentID: projectID}}}
		dispatch := now.Add(89 * time.Second)
		check(readFleetAssignment(ctx, db, owner, gateway, dispatch, intents))
		calls := 0
		poolClient := fleetPool{command: func(_ context.Context, c pool.Command) (pool.Result, error) {
			calls++
			dispatch = dispatch.Add(3 * time.Second)
			return pool.Result{}, nil
		}}
		for _, in := range intents {
			if in.binding == "" {
				t.Fatal("unmounted fixture")
			}
			check(poolClient.drive(ctx, in, dispatch))
		}
		if calls != 1 {
			t.Fatalf("expired mount reached provider queue: %d commands", calls)
		}
	})
	check(db.Workspaces.PutProject(ctx, map[string]any{"workspaceSlug": slug, "projectSlug": "lab", "ownerUid": uid, "ownerActive": true, "giteaRepoName": "lab", "visibility": "private", "provisioningState": "active", "agent": map[string]any{"enabled": true}, "status": "archived"}))
	projectEligible(false)
	slot := pool.Resources{MilliCPU: 100, MemoryMiB: 256, Tasks: 32, Slots: 1, DiskMiB: 512, Inodes: 1000}
	var state pool.State
	apply := func(c pool.Command) pool.Placement {
		t.Helper()
		r, err := state.Apply(c, now)
		check(err)
		if r.Placement == nil {
			return pool.Placement{}
		}
		return *r.Placement
	}
	apply(pool.Command{Op: "configure", Resources: slot})
	apply(pool.Command{Op: "register", Region: "test", Resources: slot, WorkerID: "node", Realm: "realm"})
	p := func() pool.Placement { return state.Placements[state.Latest[pool.WorkspaceName(agent)]] }
	scope := "stable"
	var seen []string
	command := func(_ context.Context, c pool.Command) (pool.Result, error) {
		seen = append(seen, c.Op)
		if c.Op == "claim" {
			r := pool.Result{FleetClaim: "one-use", FleetScope: scope, FleetVacant: true}
			if got := p(); got.PlacementID != "" {
				r.Placement = &got
				r.FleetVacant = false
			}
			return r, nil
		}
		if c.FleetClaim != "one-use" || c.FleetBinding == "" {
			t.Fatalf("unfenced %s", c.Op)
		}
		return state.Apply(c, now)
	}
	owner := fleetOwner{UID: uid, Slug: slug, TenantID: "tenant-x"}
	f := &fleetPool{fleetConfig: fleetConfig{Region: "test", Resources: slot, Owners: []fleetOwner{owner}}, command: command}
	d := deploymentReconciler{store: db, fleet: f, now: func() time.Time { return now }}
	tick := func() { t.Helper(); check(d.fleetTick(ctx)) }
	verify := func() {
		t.Helper()
		q := p()
		if q.Phase != "fenced" {
			t.Fatalf("expected fenced, got %+v", q)
		}
		apply(pool.Command{Op: "verify", WorkerID: q.WorkerID, Realm: q.Realm, PlacementID: q.PlacementID, Epoch: q.Epoch, Receipt: &pool.Receipt{ID: "proof", WorkerID: q.WorkerID, Realm: q.Realm, PlacementID: q.PlacementID, Epoch: q.Epoch, WorkspaceName: q.WorkspaceName, WorkspaceID: q.WorkspaceID, VerifiedAt: now, AdminScope: true, Complete: true, Absent: true, Quiesced: true}})
	}
	t.Run("fresh-drain", func(t *testing.T) {
		f.Drain = true
		defer func() { f.Drain = false }()
		tick()
		if len(seen) != 0 {
			t.Fatalf("fresh drain blocked legacy reservations: %v", seen)
		}
	})
	t.Run("owner-mismatch", func(t *testing.T) {
		wrong := owner
		wrong.UID = "mistyped"
		_ = d.reconcileFleetOwner(ctx, wrong)
		if len(seen) != 0 {
			t.Fatal("mistyped owner claimed workspace")
		}
	})
	tick()
	if p().Phase != "held" {
		t.Fatal("reserve bypassed admission")
	}
	// A crash before dispatch and a lost reply after dispatch both
	// converge through a fresh claim without duplicating the reservation.
	for _, dispatched := range []bool{false, true} {
		f.command = func(ctx context.Context, c pool.Command) (pool.Result, error) {
			if c.Op != "admit" {
				return command(ctx, c)
			}
			u, err := db.Users.Get(ctx, uid)
			check(err)
			var enrolled fleetEnrollment
			check(json.Unmarshal([]byte(u.OpenShellFleetScope), &enrolled))
			if enrolled.Pins[fleetHash(agent)].Epoch != 1 {
				t.Fatal("admission before durable pin")
			}
			if dispatched {
				_, err = command(ctx, c)
				check(err)
			}
			return pool.Result{}, errFleetWait
		}
		if err := d.fleetTick(ctx); !errors.Is(err, errFleetWait) {
			t.Fatalf("admit interruption: %v", err)
		}
	}
	f.command = command
	first := p()
	if first.Phase != "reserved" || first.TenantID != "tenant-x" || first.GatewayID != gateway || first.Epoch != 1 {
		t.Fatalf("bad reserve %+v", first)
	}
	tick()
	if len(seen) != 6 {
		t.Fatalf("unexpected actions %v", seen)
	}
	apply(pool.Command{Op: "confirm", WorkerID: "node", Realm: "realm", PlacementID: first.PlacementID, Epoch: 1, WorkspaceID: "one"})
	now = now.Add(50 * time.Second)
	check(db.FleetRegistry.Patch(ctx, gateway, map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now.UnixMilli() + 1, "mountedCustomers": []string{slug}}}, nil))
	tick()
	if p().Phase != "active" {
		t.Fatalf("future heartbeat fenced active lease: %s", p().Phase)
	}
	if !p().ExpiresAt.After(first.ExpiresAt) {
		t.Fatal("active lease not renewed")
	}
	t.Run("lost-placement", func(t *testing.T) {
		c := userCleanup{UID: uid, Slug: slug, AgentIDs: []string{agent}}
		u, err := db.Users.Get(ctx, uid)
		check(err)
		held := state.Latest[pool.WorkspaceName(agent)]
		delete(state.Latest, pool.WorkspaceName(agent))
		defer func() { state.Latest[pool.WorkspaceName(agent)] = held }()
		if err := d.fleetErasure(ctx, c, u.OpenShellFleetScope); err == nil {
			t.Fatal("erasure accepted rolled-back vacancy")
		}
	})
	_, err := db.SleepState.EnsureAwake(ctx, gateway, "noop", "", 1)
	check(err)
	epoch, err := db.SleepState.BeginSleepPrep(ctx, gateway, "operator", 2, 1000)
	check(err)
	tick()
	check(db.SleepState.CommitSleeping(ctx, gateway, epoch, "snap", "hash", 1, nil, nil, 3))
	wake, err := db.SleepState.BeginWake(ctx, gateway, "operator", 4, 1001)
	check(err)
	check(db.SleepState.CommitAwake(ctx, gateway, wake, "", 5))
	tick()
	verify()
	tick()
	if p().Phase != "held" {
		t.Fatal("wake bypassed admission")
	}
	tick()
	if p().Epoch != 2 || p().Phase != "reserved" {
		t.Fatalf("wake did not replace placement %+v", p())
	}
	t.Run("older-receipt", func(t *testing.T) {
		u, err := db.Users.Get(ctx, uid)
		check(err)
		c := userCleanup{UID: uid, Slug: slug, AgentIDs: []string{agent}}
		name := pool.WorkspaceName(agent)
		latest := state.Latest[name]
		state.Latest[name] = first.PlacementID
		defer func() { state.Latest[name] = latest }()
		if err := d.fleetErasure(ctx, c, u.OpenShellFleetScope); err == nil {
			t.Fatal("previous receipt authorized erasure")
		}
	})
	attach("shared-new", 1)
	check(db.Gateways.DeleteAssignment(ctx, gateway, uid, nil))
	tick()
	verify()
	tick()
	if p().GatewayID != "shared-new" || p().Epoch != 3 {
		t.Fatalf("move did not replace placement %+v", p())
	}
	check(db.FleetRegistry.Patch(ctx, "shared-new", map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now.UnixMilli(), "mountedCustomers": []string{}}}, nil))
	tick()
	verify()
	tick()
	if p().Phase != "verified" {
		t.Fatal("evicted account still placed")
	}
	check(db.FleetRegistry.Patch(ctx, "shared-new", map[string]any{"heartbeat": map[string]any{"status": "ready", "lastHeartbeatAt": now.UnixMilli(), "mountedCustomers": []string{slug}}}, nil))
	tick()
	check(db.Gateways.PatchRoot(ctx, "shared-new", map[string]any{"desiredStatus": "retired"}, nil))
	tick()
	c := userCleanup{UID: uid, Slug: slug, AgentIDs: []string{agent}}
	ownerRecord, err := db.Users.Get(ctx, uid)
	check(err)
	marker := ownerRecord.OpenShellFleetScope
	if marker == "" {
		t.Fatal("missing durable marker")
	}
	if err := d.fleetErasure(ctx, c, marker); !errors.Is(err, errDependencyWait) {
		t.Fatalf("erasure bypassed receipt = %v", err)
	}
	verify()
	check(d.fleetErasure(ctx, c, marker))
	scope = "other"
	if err := d.fleetErasure(ctx, c, marker); err == nil {
		t.Fatal("erasure accepted replaced database")
	}
	d.fleet = nil
	if err := d.fleetErasure(ctx, c, marker); err == nil {
		t.Fatal("erasure bypassed by disabled client")
	}
	t.Run("withdrawal", func(t *testing.T) {
		d.fleet, scope = f, "stable"
		check(db.Gateways.PatchRoot(ctx, "shared-new", map[string]any{"desiredStatus": "running"}, nil))
		tick()
		tick()
		q := p()
		apply(pool.Command{Op: "confirm", WorkerID: q.WorkerID, Realm: q.Realm, PlacementID: q.PlacementID, Epoch: q.Epoch, WorkspaceID: "active"})
		_, err := db.Pool().Exec(ctx, "UPDATE "+db.Schema()+".users SET admitted=false WHERE uid=$1", uid)
		check(err)
		tick()
		if p().Phase != "fenced" {
			t.Fatal("withdrawn admission retained lease")
		}
	})
}

func TestPostgresFleetErasureRequiresVerifiedScope(t *testing.T) {
	ctx := t.Context()
	db, closeDB := openWakeTestStore(t)
	defer closeDB()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	uid, slug := "fleetUser", "celia"
	now := time.Now().Add(-time.Minute)
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, Persona: map[string]any{"name": "coach"}, CreatedAt: 1, ProvisioningStartedAt: 2}))
	owner := fleetOwner{UID: uid, Slug: slug, TenantID: "example"}
	var p *pool.Placement
	f := &fleetPool{fleetConfig: fleetConfig{Owners: []fleetOwner{owner}}, command: func(_ context.Context, c pool.Command) (pool.Result, error) {
		if c.Op != "claim" {
			t.Fatalf("unexpected %q", c.Op)
		}
		return pool.Result{FleetClaim: "claim", FleetScope: "realm", Placement: p, FleetVacant: p == nil}, nil
	}}
	intents, scope, err := f.claim(ctx, owner)
	check(err)
	scope, err = fleetMarker("", scope, intents)
	check(err)
	check(db.Transaction(ctx, platformstate.TransactionOptions{Label: "enroll-test"}, func(tx *platformstate.Store) error { return tx.Users.ChangeFleetEnrollment(ctx, uid, "", scope) }))
	if _, err := db.Pool().Exec(ctx, "DELETE FROM "+db.Schema()+".users WHERE uid=$1", uid); err == nil {
		t.Fatal("old controller bypassed fleet erasure")
	}
	d := deploymentReconciler{store: db, now: func() time.Time { return now }, fleet: f}
	plan, err := db.ScheduleCustomerDeletion(ctx, platformstate.DeletionRequest{UID: uid, Actor: "fixture", Now: now.UnixMilli(), EraseNow: true})
	check(err)
	operation := func(id string) platformstate.OperationRecord {
		t.Helper()
		op, err := db.Journal.GetOperation(ctx, id)
		check(err)
		return *op
	}
	job := func() *platformstate.UserDeletionJob {
		t.Helper()
		j, err := db.Jobs.GetDeletion(ctx, plan.DeletionID)
		check(err)
		return j
	}
	check(d.advanceOperation(ctx, operation(plan.SuspensionOperationID)))
	check(d.advanceOperation(ctx, operation(plan.SuspensionOperationID)))
	check(db.Jobs.PatchDeletion(ctx, plan.DeletionID, map[string]any{"status": "hibernating", "suspendedAt": now.UnixMilli()}, deletionFence(job())))
	check(db.Journal.PatchOperation(ctx, plan.SuspensionOperationID, map[string]any{"status": "succeeded", "completedAt": now.UnixMilli()}, opFence(operation(plan.SuspensionOperationID))))
	check(d.advanceOperation(ctx, operation(plan.ErasureOperationID)))
	op := operation(plan.ErasureOperationID)
	identity := intents[0].identity
	p = &pool.Placement{WorkerID: "w", Realm: "realm", BuilderID: identity.BuilderID, TenantID: identity.TenantID, AgentID: identity.AgentID, WorkspaceName: pool.WorkspaceName(identity.AgentID), Epoch: 1, Phase: "fenced", PlacementID: "placement", FleetBinding: "binding", FencedAt: now}
	if err := d.advanceOperation(ctx, op); !errors.Is(err, errDependencyWait) || job().ArchiveID != nil {
		t.Fatalf("premature archive: %v", err)
	}
	check(d.beginErasure(ctx, op))
	if err := d.finishErasure(ctx, op, job()); !errors.Is(err, errDependencyWait) {
		t.Fatalf("fenced cleanup accepted: %v", err)
	}
	p.Phase = "verified"
	p.Receipt = &pool.Receipt{WorkerID: p.WorkerID, Realm: p.Realm, PlacementID: p.PlacementID, Epoch: 1, WorkspaceName: p.WorkspaceName, AdminScope: true, Absent: true, Complete: true, Quiesced: true, VerifiedAt: now, ID: "proof"}
	check(d.finishErasure(ctx, op, job()))
	if job().ReceiptFor(uid) != "verified" {
		t.Fatal("user erasure did not complete")
	}
}

func TestFleetClientScope(t *testing.T) {
	const cfg = `{"region":"test","owners":[{"uid":"u1","slug":"owner","tenantId":"tenant","projects":["first"]}],"resources":{"milliCPU":100,"memoryMiB":100,"slots":1,"inodes":10,"diskMiB":100,"tasks":5}}`
	parsed, err := parseFleetConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{cfg + cfg, strings.Replace(cfg, "first", "../../", 1), strings.Replace(cfg, `"first"`, `"first","first"`, 1), strings.Replace(cfg, `"slots":1`, `"slots":2`, 1), strings.Replace(cfg, `"region"`, `"unknown"`, 1)} {
		if _, err := parseFleetConfig(bad); err == nil {
			t.Fatal("invalid opt-in accepted")
		}
	}
	var calls int
	response := `{"fleetClaim":"claim","fleetScope":"scope","fleetVacant":true}`
	client := &http.Client{Transport: registryTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		var c pool.Command
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil || r.URL.String() != fleetPoolURL || r.Method != "POST" || c.Op != "claim" || c.Receipt != nil || c.TenantID != "tenant" || c.BuilderID != fleetHash("u1") {
			t.Fatalf("unexpected dispatch: %v", err)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
	})}
	f := fleetPool{fleetConfig: parsed, command: fleetCommandClient(client)}
	if _, _, err := f.claim(t.Context(), parsed.Owners[0]); err != nil || calls != 2 {
		t.Fatalf("incomplete project cohort: %d, %v", calls, err)
	}
	for _, bad := range []string{`{"fleetClaim":"claim","fleetScope":"scope"}`, strings.Repeat("x", 20000), response + response} {
		response = bad
		if _, _, err := f.claim(t.Context(), parsed.Owners[0]); err == nil {
			t.Fatal("malformed absence accepted")
		}
	}
}

func TestFleetProofTimes(t *testing.T) {
	now := time.Now()
	r := pool.Receipt{ID: "receipt", VerifiedAt: now, Absent: true, Complete: true, Quiesced: true, AdminScope: true, PlacementID: "p", Epoch: 1, Realm: "r", WorkerID: "w", WorkspaceName: "name"}
	p := pool.Placement{Phase: "verified", FencedAt: now, Receipt: &r, PlacementID: "p", Epoch: 1, Realm: "r", WorkerID: "w", WorkspaceName: "name"}
	if !verifiedFleetPlacement(&p) {
		t.Fatal("valid receipt refused")
	}
	for _, times := range [][2]time.Time{{{}, {}}, {{}, now}, {now, {}}} {
		p.FencedAt, r.VerifiedAt = times[0], times[1]
		if verifiedFleetPlacement(&p) {
			t.Fatalf("missing cleanup timestamp accepted: %v", times)
		}
	}
}

func TestFleetDrainConfig(t *testing.T) {
	const cfg = `{"region":"test","owners":[{"uid":"u1","slug":"owner","tenantId":"tenant"}],"resources":{"milliCPU":100,"memoryMiB":100,"slots":1,"inodes":10,"diskMiB":100,"tasks":5}`
	for _, field := range []string{"", `,"drain":true`, `,"drain":false`} {
		out, err := parseFleetConfig(cfg + field + "}")
		if err != nil || out.Drain != (field == `,"drain":true`) {
			t.Fatalf("drain %q: %v", field, err)
		}
	}
	for _, field := range []string{`,"drain":null`, `,"drain":true,"drain":false`, `,"Drain":null`} {
		if _, err := parseFleetConfig(cfg + field + "}"); err == nil {
			t.Fatalf("unsafe drain %q accepted", field)
		}
	}
}

func TestFleetDuplicateConfig(t *testing.T) {
	const cfg = `{"region":"test","owners":[{"uid":"u1","slug":"owner","tenantId":"tenant","projects":["stale"]}],"resources":{"milliCPU":100,"memoryMiB":100,"slots":1,"inodes":10,"diskMiB":100,"tasks":5}}`
	for _, bad := range []string{
		strings.Replace(cfg, `"resources"`, `"owners":[{"uid":"u2","slug":"new","tenantId":"tenant"}],"resources"`, 1),
		strings.Replace(cfg, `"resources"`, `"Owners":[{"uid":"u2","slug":"new","tenantId":"tenant"}],"resources"`, 1),
		strings.Replace(cfg, `"u1"`, `"u1","UID":"u2"`, 1),
		strings.Replace(cfg, `"slots":1`, `"slots":2,"slots":1`, 1),
	} {
		if _, err := parseFleetConfig(bad); err == nil {
			t.Fatalf("accepted duplicate configuration: %s", bad)
		}
	}
}
