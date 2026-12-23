package controller

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

type rebuiltGuest struct {
	compute.VmDescription
	home closingRow
}

type rebuiltFleet struct {
	*closingVM
	former []*rebuiltGuest
	verify func(compute.VmDescription)
	after  func(string) error
	gone   []string
	erased []string
}

func (v *rebuiltFleet) guests() []rebuiltGuest {
	all := []rebuiltGuest{{v.state, v.disks.Home}}
	for _, guest := range v.former {
		all = append(all, *guest)
	}
	return slices.DeleteFunc(all, func(guest rebuiltGuest) bool { return slices.Contains(v.gone, guest.ID) })
}

func (v *rebuiltFleet) List(_ context.Context, _ string, labels map[string]string) ([]compute.VmDescription, error) {
	var found []compute.VmDescription
	for _, guest := range v.guests() {
		matches := true
		for key, want := range labels {
			matches = matches && guest.Labels[key] == want
		}
		if matches {
			found = append(found, guest.VmDescription)
		}
	}
	return found, nil
}

func (v *rebuiltFleet) Get(ctx context.Context, zone, name string) (*compute.VmDescription, error) {
	for _, guest := range v.guests() {
		if guest.Name != name || guest.Zone != zone {
			continue
		}
		if guest.ID == v.state.ID {
			return v.closingVM.Get(ctx, zone, name)
		}
		return &guest.VmDescription, nil
	}
	return nil, nil
}

func (v *rebuiltFleet) VerifiedGuestDisks(_ context.Context, vm compute.VmDescription, uid, id string) (compute.GuestDisks, error) {
	if v.verify != nil {
		v.verify(vm)
	}
	for _, guest := range v.guests() {
		if guest.ID == vm.ID && guest.Metadata["octogee-owner-uid"] == uid && guest.Metadata["gateway-id"] == id {
			return compute.GuestDisks{Home: guest.home, BootDiskID: "55", BootImageID: "77"}, nil
		}
	}
	return compute.GuestDisks{}, errors.New("guest owner or disk set changed")
}

func (v *rebuiltFleet) Delete(_ context.Context, zone, name string) error {
	for _, guest := range v.guests() {
		if guest.Name == name && guest.Zone == zone {
			v.gone = append(v.gone, guest.ID)
		}
	}
	return nil
}

func (v *rebuiltFleet) EraseDetachedOwnerHome(_ context.Context, home map[string]any, _ string, check func() error) error {
	id := textField(home, "id")
	for _, guest := range v.guests() {
		if guest.home["id"] == id {
			return errors.New("home disk still attached")
		}
	}
	if err := check(); err != nil {
		return err
	}
	if !slices.Contains(v.erased, id) {
		v.erased = append(v.erased, id)
	}
	if v.after != nil {
		if err := v.after(id); err != nil {
			return err
		}
	}
	return check()
}

type rebuiltAccount struct {
	*closingFixture
	fleet *rebuiltFleet
}

func rebuiltDisk(id, name string) closingRow {
	return closingRow{"id": id, "name": name, "projectId": "project", "zone": "zone", "sizeGb": 10, "diskType": "pd-balanced", "source": "projects/project/zones/zone/disks/" + name}
}

func (f *rebuiltAccount) candidateName(id string) string {
	return "octogee-computer-test-rebuild-" + helm.CanonicalFingerprint([]string{f.uid, id})[:24]
}

func newRebuiltAccount(t *testing.T) *rebuiltAccount {
	f := &rebuiltAccount{closingFixture: newClosingFixtureAt(t, time.Now().AddDate(0, 0, -100))}
	f.fleet = &rebuiltFleet{closingVM: f.vm}
	f.d.vm = f.fleet
	f.vm.disks.Home = rebuiltDisk("1240", "home")
	f.vm.state.Name, f.vm.state.Labels["purpose"] = f.candidateName(f.id), "octogee-rebuild-candidate"
	f.vm.state.Disks = rebuiltDisks("home")
	f.check(f.db.Users.Patch(t.Context(), f.uid, closingRow{"home": closingRow{"homeDisk": f.vm.disks.Home}}, nil))
	rt := f.guest()
	rt.VM["instanceName"] = f.vm.state.Name
	f.patchGuest(closingRow{"vm": rt.VM})
	f.rebuilding("promoted")
	return f
}

func rebuiltDisks(home string) []compute.AttachedGuestDisk {
	return []compute.AttachedGuestDisk{{DeviceName: "boot", Boot: true, AutoDelete: true}, {DeviceName: "octogee-home", Source: "projects/project/zones/zone/disks/" + home}}
}

func (f *rebuiltAccount) formerID() string {
	return f.fleet.former[0].Metadata["gateway-id"]
}

func (f *rebuiltAccount) replaced(order, instance, disk string, rebuilt bool) *rebuiltGuest {
	f.t.Helper()
	id := "gw-" + order + "-" + strings.TrimPrefix(f.id, "gw-")
	ctx, stopped := f.t.Context(), f.now-60_000
	name, purpose := "former-"+instance, "octogee-computer"
	home := rebuiltDisk(disk, "home-"+disk)
	custody := closingRow{"durableRebuildRetiredHome": closingRow{"uid": f.uid, "instanceId": instance, "operationId": "rebuild-" + instance, "home": home}}
	if rebuilt {
		name, purpose = f.candidateName(id), "octogee-rebuild-candidate"
		custody["durableRebuildCandidate"] = closingRow{"phase": "promoted", "uid": f.uid, "instanceId": instance, "home": home}
	}
	guest := &rebuiltGuest{home: home, VmDescription: compute.VmDescription{ID: instance, Name: name, Zone: "zone", Status: "TERMINATED", Disks: rebuiltDisks("home-" + disk),
		Metadata: map[string]string{"octogee-owner-uid": f.uid, "gateway-id": id},
		Labels:   map[string]string{"octogee-owner-uid": strings.ToLower(f.uid), "octogee-gateway-id": id, "octogee-environment": "test", "purpose": purpose}}}
	f.fleet.former = append(f.fleet.former, guest)
	f.check(f.db.Gateways.CreateRoot(ctx, closingRow{"gatewayId": id, "createdAt": 1, "createdBy": "fixture", "updatedAt": stopped, "updatedBy": "fixture", "latestRelease": 1, "desiredRelease": 1, "liveRelease": 1, "desiredStatus": "paused",
		"configSchemaVersion": 1, "gatewayClass": "isolated", "imageProfile": "isolated", "ownerUid": f.uid, "builderSlug": f.slug, "sizingTier": "s", "sizingProfile": "small"}))
	fields := initialRegistry(id, 1)
	maps.Copy(fields, closingRow{"runtime": "gce-vm", "release": 1, "lifecycle": "serving", "vmHome": custody,
		"vm":         closingRow{"instanceId": instance, "instanceName": name, "zone": "zone", "status": "TERMINATED", "stopReason": "operator", "updatedAt": stopped},
		"vmInstance": closingRow{"replicas": 0, "gatewayId": id, "ownerUid": f.uid, "builderSlug": f.slug}})
	f.check(f.db.FleetRegistry.Create(ctx, fields))
	return guest
}

// agentStore gives the owner a store that every gateway of the owner can open.
// The result tells whether the store remains.
func (f *rebuiltAccount) agentStore() func() bool {
	f.t.Helper()
	gateways := []string{f.id}
	for _, former := range f.fleet.former {
		gateways = append(gateways, former.Metadata["gateway-id"])
	}
	ctx := context.Background()
	db, err := pgx.Connect(ctx, f.d.env["OPENCLAW_AGENT_STORE_ADMIN_DSN"])
	f.check(err)
	schema, scope := "agent_closing_"+fixtureSuffix(), db.Config().Database
	owner := storeRole("builder", scope+":"+f.uid)
	roles := []string{owner}
	f.t.Cleanup(func() {
		_, _ = db.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		_, _ = db.Exec(ctx, "REVOKE CREATE ON DATABASE "+pgx.Identifier{scope}.Sanitize()+" FROM "+owner)
		for _, role := range roles {
			_, _ = db.Exec(ctx, "DROP ROLE IF EXISTS "+role)
		}
		_ = db.Close(ctx)
	})
	f.check(pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		for _, id := range gateways {
			s := gatewayStore{id: id, uid: f.uid, scope: scope, owner: "builder:" + f.uid}
			roles = append(roles, s.login())
			if err := s.issue(ctx, tx, "fixture", func() error { return nil }); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "SET LOCAL ROLE "+owner+"; CREATE SCHEMA "+schema+"; SET LOCAL search_path="+schema+`;
			CREATE TABLE schema_meta (meta_key text,role text,agent_id text);
			INSERT INTO schema_meta VALUES ('primary','agent','octogee-`+f.slug+`-coach');
			CREATE TABLE openclaw_schema_meta (store text,store_id text);
			INSERT INTO openclaw_schema_meta VALUES ('agent','11111111-2222-3333-4444-555555555555')`)
		return err
	}))
	return func() (remains bool) {
		f.t.Helper()
		f.check(db.QueryRow(ctx, "SELECT to_regnamespace($1) IS NOT NULL", schema).Scan(&remains))
		return remains
	}
}

func (f *rebuiltAccount) until(id string, limit time.Duration) (string, error) {
	f.t.Helper()
	ctx := f.t.Context()
	var last error
	for end := f.now + limit.Milliseconds(); f.now < end; f.now += 30_000 {
		f.answer()
		op := f.op(id)
		if op.Status != "pending" && op.Status != "running" {
			return op.Status, last
		}
		if op.NextAttemptAt == nil || *op.NextAttemptAt <= f.now {
			if err := f.d.runOperation(ctx, op); err != nil {
				last = err
			}
		}
		active, err := f.db.Journal.ListOperationsByStatus(ctx, []string{"pending", "running"})
		f.check(err)
		for _, child := range active {
			if child.Kind == "retire-gateway" {
				f.runner.gateway = textField(child.Input, "gatewayId")
				f.check(f.d.advanceOperation(ctx, child))
			}
		}
	}
	return f.op(id).Status, last
}

func (f *rebuiltAccount) suspended() {
	f.t.Helper()
	f.close()
	if status, err := f.until(f.plan.SuspensionOperationID, 2*time.Hour); status != "succeeded" {
		f.t.Fatalf("suspension %s after two hours, computer %s: %v", status, f.vm.state.Status, err)
	}
	if f.vm.state.Status != "TERMINATED" || len(f.fleet.gone)+len(f.fleet.erased) > 0 {
		f.t.Fatalf("computer %s, removed %v and disks %v before the erasure", f.vm.state.Status, f.fleet.gone, f.fleet.erased)
	}
	owner, err := f.db.Users.Get(f.t.Context(), f.uid)
	f.check(err)
	if owner.Home.Computer["instanceId"] != f.vm.state.ID || owner.Home.HomeDisk["id"] != "1240" {
		f.t.Fatalf("the owner's own computer was replaced: %v", owner.Home)
	}
}

func TestPostgresClosingAccountErasesEveryRebuiltComputer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before       func(*rebuiltAccount)
		gone, erased []string
	}{
		"rebuilt from Shared": {gone: []string{"785480"}, erased: []string{"1240"}},
		"rebuilt from an earlier computer": {before: func(f *rebuiltAccount) { f.replaced("a", "122", "87", false) },
			gone: []string{"122", "785480"}, erased: []string{"87", "1240"}},
		"rebuilt from a computer whose gateway sorts last": {before: func(f *rebuiltAccount) { f.replaced("z", "122", "87", false) },
			gone: []string{"122", "785480"}, erased: []string{"87", "1240"}},
		"provider response lost after the last disk": {before: func(f *rebuiltAccount) {
			f.replaced("a", "122", "87", false)
			f.fleet.after = func(id string) error {
				if id != "1240" {
					return nil
				}
				f.fleet.after = nil
				return errors.New("provider response lost")
			}
		}, gone: []string{"122", "785480"}, erased: []string{"87", "1240"}},
		"rebuilt from a computer without a stop time": {before: func(f *rebuiltAccount) { f.replaced("a", "122", "87", false); f.stopTime(0) },
			gone: []string{"122", "785480"}, erased: []string{"87", "1240"}},
		"rebuilt from a computer with a future stop time": {before: func(f *rebuiltAccount) {
			f.replaced("a", "122", "87", false)
			f.stopTime(f.now + int64(400*24*time.Hour/time.Millisecond))
		}, gone: []string{"122", "785480"}, erased: []string{"87", "1240"}},
		"rebuilt twice": {before: func(f *rebuiltAccount) {
			f.replaced("a", "122", "87", false)
			f.replaced("z", "123", "88", true)
		}, gone: []string{"122", "123", "785480"}, erased: []string{"87", "88", "1240"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRebuiltAccount(t)
			if tc.before != nil {
				tc.before(f)
			}
			remains := f.agentStore()
			f.suspended()
			if _, err := f.until(f.plan.ErasureOperationID, time.Hour); len(f.fleet.gone) > 0 || !remains() {
				t.Fatalf("erased %v before the deadline: %v", f.fleet.gone, err)
			}
			f.now = f.plan.EraseAfter
			status, err := f.until(f.plan.ErasureOperationID, time.Hour)
			if status != "succeeded" || remains() {
				t.Errorf("erasure %s, agent store remains %v: %v", status, remains(), err)
			}
			for _, got := range []struct{ all, want []string }{{f.fleet.gone, tc.gone}, {f.fleet.erased, tc.erased}} {
				own := len(got.want) - 1
				if len(got.all) != len(got.want) || got.all[own] != got.want[own] || !slices.Equal(slices.Sorted(slices.Values(got.all)), slices.Sorted(slices.Values(got.want))) {
					t.Fatalf("removed %v, want %v with the owner's own last: %v", got.all, got.want, err)
				}
			}
		})
	}
}

func TestPostgresErasureKeepsTheStoreOfAGatewayThatHasAComputer(t *testing.T) {
	t.Parallel()
	f := newRebuiltAccount(t)
	f.replaced("a", "122", "87", false)
	remains := f.agentStore()
	f.suspended()
	f.fleet.after = func(id string) error {
		if id == "1240" {
			f.unknown()
			stray := f.fleet.former[len(f.fleet.former)-1]
			stray.Labels["octogee-gateway-id"], stray.Labels["octogee-owner-uid"] = f.formerID(), "other"
		}
		return nil
	}
	f.now = f.plan.EraseAfter
	status, err := f.until(f.plan.ErasureOperationID, time.Hour)
	if !slices.Contains(f.fleet.erased, "1240") || status == "succeeded" || !remains() {
		t.Fatalf("erasure %s after disks %v, agent store remains %v: %v", status, f.fleet.erased, remains(), err)
	}
}

func TestPostgresErasureKeepsAComputerItCannotProve(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		change func(own, former *rebuiltGuest, f *rebuiltAccount)
		former bool
	}{
		"rebuilt computer with another name":           {change: func(own, _ *rebuiltGuest, f *rebuiltAccount) { f.rename("octogee-computer-test-rebuild-0") }},
		"rebuilt computer of another gateway":          {change: func(own, _ *rebuiltGuest, f *rebuiltAccount) { f.rename(f.candidateName("gw-other")) }},
		"rebuilt computer with another purpose":        {change: func(own, _ *rebuiltGuest, _ *rebuiltAccount) { own.Labels["purpose"] = "other" }},
		"rebuilt computer of another owner":            {change: func(own, _ *rebuiltGuest, _ *rebuiltAccount) { own.Labels["octogee-owner-uid"] = "other" }},
		"rebuilt computer with another home":           {change: func(own, _ *rebuiltGuest, _ *rebuiltAccount) { own.home["id"] = "9123" }},
		"unknown computer of the owner":                {change: func(_, _ *rebuiltGuest, f *rebuiltAccount) { f.unknown() }},
		"former computer that runs":                    {former: true, change: func(_, former *rebuiltGuest, _ *rebuiltAccount) { former.Status = "RUNNING" }},
		"former computer that was replaced":            {former: true, change: func(_, former *rebuiltGuest, _ *rebuiltAccount) { former.ID = "124" }},
		"former computer of another owner":             {former: true, change: func(_, former *rebuiltGuest, _ *rebuiltAccount) { former.Metadata["octogee-owner-uid"] = "other" }},
		"former computer with another home":            {former: true, change: func(_, former *rebuiltGuest, _ *rebuiltAccount) { former.home = rebuiltDisk("89", "home-89") }},
		"former computer without a retirement of ours": {former: true, change: func(_, _ *rebuiltGuest, f *rebuiltAccount) { f.recorded("ownerUid", "other") }},
		"former computer with the current home":        {former: true, change: func(_, former *rebuiltGuest, f *rebuiltAccount) { f.recordedHome(former, f.vm.disks.Home) }},
		"former computer with the current disk id": {former: true, change: func(_, former *rebuiltGuest, f *rebuiltAccount) {
			f.recordedHome(former, rebuiltDisk("1240", "home-87"))
		}},
		"former computer with the current disk": {former: true, change: func(_, former *rebuiltGuest, f *rebuiltAccount) { f.recordedHome(former, rebuiltDisk("87", "home")) }},
		"former computer with an incomplete home": {former: true, change: func(_, former *rebuiltGuest, f *rebuiltAccount) {
			home := rebuiltDisk("87", "home-87")
			delete(home, "projectId")
			f.recordedHome(former, home)
		}},
		"former computer of an owner without a home": {former: true, change: func(_, _ *rebuiltGuest, f *rebuiltAccount) {
			f.ownerHome(closingRow{"homeDisk": platformstate.Clear})
		}},
		"former computer of an owner whose disk has no source": {former: true, change: func(_, former *rebuiltGuest, f *rebuiltAccount) {
			f.recordedHome(former, rebuiltDisk("87", "home"))
			f.ownerHome(closingRow{"homeDisk": closingRow{"id": "1240", "zone": "zone"}})
		}},
		"former computer whose gateway serves the owner again during the erasure": {former: true, change: func(own, former *rebuiltGuest, f *rebuiltAccount) {
			f.fleet.verify = func(vm compute.VmDescription) {
				if vm.ID == former.ID {
					f.serving(f.formerID(), own)
				}
			}
		}},
		"former computer that serves the owner": {former: true, change: func(_, former *rebuiltGuest, f *rebuiltAccount) { f.serving(f.id, former) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRebuiltAccount(t)
			former := f.replaced("a", "122", "87", false)
			f.suspended()
			own := &rebuiltGuest{f.vm.state, f.vm.disks.Home}
			tc.change(own, former, f)
			f.now = f.plan.EraseAfter
			status, err := f.until(f.plan.ErasureOperationID, time.Hour)
			if status == "succeeded" || slices.Contains(f.fleet.gone, "785480") || slices.Contains(f.fleet.erased, "1240") {
				t.Fatalf("erasure %s, removed %v and disks %v: %v", status, f.fleet.gone, f.fleet.erased, err)
			}
			if tc.former && len(f.fleet.gone)+len(f.fleet.erased) > 0 {
				t.Fatalf("removed %v and disks %v", f.fleet.gone, f.fleet.erased)
			}
		})
	}
}

func (f *rebuiltAccount) rename(name string) {
	f.t.Helper()
	ctx := f.t.Context()
	owner, err := f.db.Users.Get(ctx, f.uid)
	f.check(err)
	owner.Home.Computer["instanceName"], f.vm.state.Name = name, name
	f.ownerHome(closingRow{"computer": owner.Home.Computer})
	f.patchRetirement(f.id, func(output closingRow) { nestedMap(output, "parked")["instanceName"] = name })
}

func (f *rebuiltAccount) stopTime(at int64) {
	f.t.Helper()
	rt, err := f.db.FleetRegistry.Get(f.t.Context(), f.formerID())
	f.check(err)
	rt.VM["updatedAt"] = at
	f.check(f.db.FleetRegistry.Patch(f.t.Context(), f.formerID(), closingRow{"vm": rt.VM}, nil))
}

func (f *rebuiltAccount) ownerHome(home closingRow) {
	f.t.Helper()
	f.check(f.db.Users.Patch(f.t.Context(), f.uid, closingRow{"home": home}, nil))
}

func (f *rebuiltAccount) serving(id string, guest *rebuiltGuest) {
	f.t.Helper()
	f.ownerHome(closingRow{"computer": closingRow{"gatewayId": id, "instanceId": guest.ID, "instanceName": guest.Name, "zone": guest.Zone, "parkedAt": 1}})
}

func (f *rebuiltAccount) unknown() {
	stray := &rebuiltGuest{home: rebuiltDisk("90", "home-90"), VmDescription: f.vm.state}
	stray.ID, stray.Name, stray.Labels = "125", "stray", maps.Clone(f.vm.state.Labels)
	stray.Labels["octogee-gateway-id"] = "gw-stray"
	f.fleet.former = append(f.fleet.former, stray)
}

func (f *rebuiltAccount) recorded(key string, value any) {
	f.patchRetirement(f.formerID(), func(output closingRow) { output[key] = value })
}

func (f *rebuiltAccount) recordedHome(former *rebuiltGuest, home closingRow) {
	former.home = home
	f.patchRetirement(f.formerID(), func(output closingRow) { nestedMap(output, "replacedComputer")["home"] = home })
}

func (f *rebuiltAccount) patchRetirement(id string, change func(closingRow)) {
	f.t.Helper()
	root, err := f.db.Gateways.GetRoot(f.t.Context(), id)
	f.check(err)
	op := f.op(textField(root.RetirementClaim, "operationId"))
	change(op.Output)
	f.check(f.db.Journal.PatchOperation(f.t.Context(), op.ID, closingRow{"output": op.Output}, nil))
}

func TestPostgresClosingAccountKeepsAFormerComputerItCannotProve(t *testing.T) {
	t.Parallel()
	custody := func(f *rebuiltAccount, key string, value any) {
		rt, err := f.db.FleetRegistry.Get(f.t.Context(), f.formerID())
		f.check(err)
		nestedMap(rt.VMHome, "durableRebuildRetiredHome")[key] = value
		f.check(f.db.FleetRegistry.Patch(f.t.Context(), f.formerID(), closingRow{"vmHome": rt.VMHome}, nil))
	}
	for name, change := range map[string]func(*rebuiltAccount, *rebuiltGuest){
		"left by another owner's rebuild": func(f *rebuiltAccount, _ *rebuiltGuest) { custody(f, "uid", "other") },
		"left by another computer":        func(f *rebuiltAccount, _ *rebuiltGuest) { custody(f, "instanceId", "124") },
		"without a recorded home":         func(f *rebuiltAccount, _ *rebuiltGuest) { custody(f, "home", nil) },
		"with the current home": func(f *rebuiltAccount, former *rebuiltGuest) {
			custody(f, "home", f.vm.disks.Home)
			former.home = f.vm.disks.Home
		},
		"with the current disk of an owner whose record has no source": func(f *rebuiltAccount, former *rebuiltGuest) {
			former.home = rebuiltDisk("87", "home")
			custody(f, "home", former.home)
			f.off()
			f.patchRoot(closingRow{"desiredStatus": "paused"})
			f.ownerHome(closingRow{"homeDisk": closingRow{"id": "1240", "zone": "zone"}})
		},
		"with another home": func(_ *rebuiltAccount, former *rebuiltGuest) { former.home = rebuiltDisk("89", "home-89") },
		"that serves the owner on another gateway": func(f *rebuiltAccount, former *rebuiltGuest) {
			f.off()
			f.patchRoot(closingRow{"desiredStatus": "paused"})
			f.serving(f.id, former)
		},
		"whose gateway has the owner's current computer": func(f *rebuiltAccount, _ *rebuiltGuest) {
			f.off()
			f.patchRoot(closingRow{"desiredStatus": "paused"})
			f.serving(f.formerID(), &rebuiltGuest{f.vm.state, f.vm.disks.Home})
		},
		"rebuilt under another name": func(_ *rebuiltAccount, former *rebuiltGuest) {
			former.Labels["purpose"] = "octogee-rebuild-candidate"
		},
		"with another purpose":         func(_ *rebuiltAccount, former *rebuiltGuest) { former.Labels["purpose"] = "other" },
		"of another environment":       func(_ *rebuiltAccount, former *rebuiltGuest) { former.Labels["octogee-environment"] = "other" },
		"labelled for another gateway": func(_ *rebuiltAccount, former *rebuiltGuest) { former.Labels["octogee-gateway-id"] = "gw-other" },
		"that left no record": func(f *rebuiltAccount, _ *rebuiltGuest) {
			custody(f, "instanceId", nil)
			f.check(f.db.FleetRegistry.Patch(f.t.Context(), f.formerID(), closingRow{"vm": platformstate.Clear, "vmInstance": platformstate.Clear}, nil))
			f.fleet.gone = []string{"122"}
			f.off()
			f.patchRoot(closingRow{"desiredStatus": "paused"})
			f.serving(f.id, &rebuiltGuest{f.vm.state, f.vm.disks.Home})
		},
		"that runs": func(_ *rebuiltAccount, former *rebuiltGuest) { former.Status = "RUNNING" },
		"with another owner": func(_ *rebuiltAccount, former *rebuiltGuest) {
			former.Labels = map[string]string{"octogee-owner-uid": "other"}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newRebuiltAccount(t)
			former := f.replaced("a", "122", "87", false)
			change(f, former)
			gone := len(f.fleet.gone)
			f.close()
			status, err := f.until(f.plan.SuspensionOperationID, time.Hour)
			rt, e := f.db.FleetRegistry.Get(t.Context(), f.formerID())
			f.check(e)
			if status == "succeeded" || err == nil || rt == nil || len(f.fleet.gone) > gone || len(f.fleet.erased) > 0 {
				t.Fatalf("suspension %s, former record %v, removed %v: %v", status, rt != nil, f.fleet.gone, err)
			}
		})
	}
}

func TestPostgresFormerComputerOutlivesAReopenedAccount(t *testing.T) {
	t.Parallel()
	f := newRebuiltAccount(t)
	f.replaced("a", "122", "87", false)
	reads := 0
	f.fleet.verify = func(vm compute.VmDescription) {
		if vm.ID != "122" {
			return
		}
		if reads++; reads == 2 {
			f.check(f.db.Users.Patch(t.Context(), f.uid, closingRow{"accountLifecycle": closingRow{"status": "active"}}, nil))
		}
	}
	f.close()
	_, err := f.until(f.plan.SuspensionOperationID, time.Hour)
	rt, e := f.db.FleetRegistry.Get(t.Context(), f.formerID())
	f.check(e)
	if reads < 2 || rt == nil || len(f.fleet.gone)+len(f.fleet.erased) > 0 {
		t.Fatalf("former record %v after %d reads, removed %v and disks %v: %v", rt != nil, reads, f.fleet.gone, f.fleet.erased, err)
	}
}

func TestPostgresFormerComputerOutlivesAnOpenAccount(t *testing.T) {
	t.Parallel()
	f := newRebuiltAccount(t)
	f.replaced("a", "122", "87", false)
	ctx := t.Context()
	root, err := f.db.Gateways.GetRoot(ctx, f.formerID())
	f.check(err)
	f.check(f.db.Transaction(ctx, platformstate.TransactionOptions{Label: "retire-former"}, func(tx *platformstate.Store) error {
		return adminapi.ClaimRetirement(ctx, tx, root, "by-hand", "operator", f.now, closingRow{})
	}))
	if status, _ := f.until("by-hand", time.Hour); status != "failed" {
		t.Fatalf("retirement %s", status)
	}
	rt, err := f.db.FleetRegistry.Get(ctx, f.formerID())
	f.check(err)
	if nestedMap(rt.VMHome, "durableRebuildRetiredHome")["instanceId"] != "122" {
		t.Fatalf("lost the record of the former computer: %v", rt)
	}
}
