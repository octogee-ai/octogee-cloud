package adminapi

import (
	"context"
	"encoding/json"
	"maps"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

const vmPortForce = `{"force":true,"acceptBootDataLoss":true}`

type vmAdmissionPort struct{ *placementFixture }

func newVMAdmissionPort(t *testing.T) *vmAdmissionPort {
	t.Helper()
	return &vmAdmissionPort{&placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}}
}

func (p *vmAdmissionPort) call(path, body string) (int, map[string]any) {
	p.t.Helper()
	server := NewServer(ServerDeps{Store: p.db, Now: func() time.Time { return time.UnixMilli(p.now) },
		Identity: IdentityProviderFunc{Fn: func(context.Context, string) (VerifiedIdentity, error) {
			return VerifiedIdentity{OwnerID: "operator", Operator: true, OperatorOnly: true}, nil
		}},
	})
	defer server.Shutdown(context.Background())
	w := httptest.NewRecorder()
	req := httptest.NewRequest("POST", "/api/admin"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer operator")
	req.Header.Set("Content-Type", "application/json")
	server.Handler().ServeHTTP(w, req)
	var out map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func (p *vmAdmissionPort) computerRuntime(id string, vm placementRow, runtime string) {
	p.t.Helper()
	row := placementRow{"gatewayId": id, "runtime": runtime, "createdAt": 1, "release": 1, "lifecycle": "serving", "helm": placementRow{}, "lastError": placementRow{}, "heartbeat": placementRow{}}
	if vm != nil {
		row["vm"] = vm
	}
	p.check(p.db.FleetRegistry.Create(p.t.Context(), row))
}

func (p *vmAdmissionPort) boundVM(name string) placementRow {
	return placementRow{"instanceName": "octo-" + name, "zone": "us-central1-a", "instanceId": "rt-" + name, "status": "RUNNING"}
}

func (p *vmAdmissionPort) parkedOwner(name string, checkpoint string, computer placementRow) (uid, gateway string) {
	p.t.Helper()
	uid, gateway = "uid-"+name, "gw-"+name
	parked := placementRow{"gatewayId": gateway, "instanceName": "octo-" + name, "zone": "us-central1-a", "instanceId": "i-" + name, "status": "SUSPENDED", "parkedAt": 100, "checkpoint": placementRow{"outcome": checkpoint, "requestedAt": 90, "completedAt": 95}}
	maps.Copy(parked, computer)
	disk := placementRow{"projectId": "project", "zone": "us-central1-a", "name": "home-" + name, "source": "projects/project/zones/us-central1-a/disks/home-" + name, "id": "33", "sizeGb": 50, "diskType": "pd-balanced"}
	p.user(uid, name, "shared-a", placementRow{"home": placementRow{"computer": parked, "homeDisk": disk}})
	return uid, gateway
}

func (p *vmAdmissionPort) vmOperations() []platformstate.OperationRecord {
	p.t.Helper()
	ops, err := p.db.Journal.ListOperationsByStatus(p.t.Context(), []string{"pending", "running", "failed"})
	p.check(err)
	var out []platformstate.OperationRecord
	for _, op := range ops {
		if op.Kind == "gateway-vm" {
			out = append(out, op)
		}
	}
	return out
}

func (p *vmAdmissionPort) owner(uid string) *platformstate.PlatformUserRecord {
	p.t.Helper()
	u, err := p.db.Users.Get(p.t.Context(), uid)
	p.check(err)
	return u
}

func TestPostgresBoundVMReplacementQueuesOnlyForTheOwnersCurrentIsolatedGateway(t *testing.T) {
	p := newVMAdmissionPort(t)
	p.root("shared-a", nil)
	p.isolated("gw-live", "uid-live", "live", nil)
	p.computerRuntime("gw-live", p.boundVM("live"), "gce-vm")
	p.user("uid-live", "live", "gw-live", nil)

	p.isolated("gw-retired", "uid-retired", "retired", placementRow{"desiredStatus": "retired"})
	p.computerRuntime("gw-retired", p.boundVM("retired"), "gce-vm")
	p.isolated("gw-claimed", "uid-claimed", "claimed", placementRow{"retirementClaim": placementRow{"claimedAt": 1}})
	p.computerRuntime("gw-claimed", p.boundVM("claimed"), "gce-vm")
	p.isolated("gw-orphan", "uid-nobody", "orphan", nil)
	p.computerRuntime("gw-orphan", p.boundVM("orphan"), "gce-vm")
	p.root("shared-vm", nil)
	p.computerRuntime("shared-vm", p.boundVM("shared"), "gce-vm")
	p.isolated("gw-pod", "uid-pod", "pod", nil)
	p.computerRuntime("gw-pod", p.boundVM("pod"), "cluster")
	p.isolated("gw-novm", "uid-novm", "novm", nil)
	p.computerRuntime("gw-novm", nil, "gce-vm")
	p.isolated("gw-moved", "uid-moved", "moved", nil)
	p.computerRuntime("gw-moved", p.boundVM("moved"), "gce-vm")
	p.user("uid-moved", "moved", "shared-a", nil)

	const invalid = "invalid VM request or missing boot data loss confirmation"
	for _, tc := range []struct{ name, path, body, message string }{
		{"destructive action", "/gateways/gw-live/vm/replace", `{"action":"delete"}`, invalid},
		{"caller-chosen owner", "/gateways/gw-live/vm/replace", `{"ownerUid":"someone-else"}`, invalid},
		{"force on a bound VM", "/gateways/gw-live/vm/replace", `{"force":true}`, invalid},
		{"array body", "/gateways/gw-live/vm/replace", `[]`, "invalid VM replacement request"},
		{"malformed gateway", "/gateways/invalid%2Fgateway/vm/replace", `{}`, invalid},
		{"malformed owner", "/users/invalid%2Fowner/vm/replace", `{}`, invalid},
		{"archive with a physical disk", "/users/uid-live/vm/archive", `{"disk":"unknown"}`, invalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if status, body := p.call(tc.path, tc.body); status != 400 || body["error"] != tc.message {
				t.Fatalf("%d %v, want 400 %q", status, body, tc.message)
			}
		})
	}
	const unowned, unbound = "replacement requires an owned, non-retiring isolated gateway", "gateway has no bound VM"
	for _, tc := range []struct {
		id      string
		status  int
		message string
	}{
		{"gw-missing", 404, "gateway not found"},
		{"gw-retired", 409, unowned},
		{"gw-claimed", 409, unowned},
		{"gw-orphan", 404, "owner not found"},
		{"shared-vm", 409, unowned},
		{"gw-pod", 409, unbound},
		{"gw-novm", 409, unbound},
		{"gw-moved", 409, "gateway is no longer the owner's current assignment"},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if status, body := p.call("/gateways/"+tc.id+"/vm/replace", `{}`); status != tc.status || body["error"] != tc.message {
				t.Fatalf("%d %v, want %d %q", status, body, tc.status, tc.message)
			}
		})
	}
	if ops := p.vmOperations(); len(ops) != 0 {
		t.Fatalf("refused requests queued %v", ops)
	}

	p.operation("mig-live", placementRow{"kind": "migrate-user", "status": "running", "createdAt": 1, "inputUid": "uid-live", "input": placementRow{"uid": "uid-live"}})
	if status, body := p.call("/gateways/gw-live/vm/replace", `{}`); status != 409 || !strings.Contains(asString(body["error"]), "VM operation already in flight") {
		t.Fatalf("owner busy: %d %v", status, body)
	}
	p.check(p.db.Journal.PatchOperation(t.Context(), "mig-live", placementRow{"status": "succeeded", "completedAt": 2}, nil))
	status, body := p.call("/gateways/gw-live/vm/replace", `{}`)
	if status != 202 || body["gatewayId"] != "gw-live" {
		t.Fatalf("replace: %d %v", status, body)
	}
	ops := p.vmOperations()
	want := map[string]any{"gatewayId": "gw-live", "uid": "uid-live", "action": "replace"}
	if len(ops) != 1 || ops[0].ID != body["operationId"] || ops[0].Status != "pending" || ptrStringValue(ops[0].CreatedBy) != "operator" || ptrStringValue(ops[0].InputUID) != "uid-live" || !reflect.DeepEqual(ops[0].Input, want) {
		t.Fatalf("queued %+v", ops)
	}
	rt, err := p.db.FleetRegistry.Get(t.Context(), "gw-live")
	p.check(err)
	if !reflect.DeepEqual(rt.VM, map[string]any(p.boundVM("live"))) {
		t.Fatalf("admission changed the bound VM: %v", rt.VM)
	}
}

func TestPostgresParkedVMReplacementNeedsAFreshCheckpointOrAnAcknowledgedForce(t *testing.T) {
	p := newVMAdmissionPort(t)
	ctx := t.Context()
	p.root("shared-a", nil)

	fresh, freshGateway := p.parkedOwner("fresh", "fresh", nil)
	p.isolated(freshGateway, fresh, "fresh", placementRow{"desiredStatus": "paused"})
	p.computerRuntime(freshGateway, nil, "gce-vm")
	for _, body := range []string{`{"force":true}`, `{"acceptBootDataLoss":true}`, `{"force":false,"acceptBootDataLoss":true}`} {
		if status, out := p.call("/users/"+fresh+"/vm/replace", body); status != 400 {
			t.Fatalf("%s: %d %v", body, status, out)
		}
	}
	status, body := p.call("/users/"+fresh+"/vm/replace", `{}`)
	if status != 202 {
		t.Fatalf("parked replace: %d %v", status, body)
	}
	ops := p.vmOperations()
	if len(ops) != 1 || !reflect.DeepEqual(ops[0].Input, map[string]any{"ownerUid": fresh, "uid": fresh, "action": "replace"}) || p.owner(fresh).Fences.ComputerRecovery != nil {
		t.Fatalf("parked replacement %+v", ops)
	}

	empty := "uid-empty"
	p.user(empty, "empty", "shared-a", nil)
	stale, _ := p.parkedOwner("stale", "stale", nil)
	bound, boundGateway := p.parkedOwner("bound", "fresh", nil)
	p.isolated(boundGateway, bound, "bound", placementRow{"desiredStatus": "paused"})
	p.computerRuntime(boundGateway, placementRow{"instanceName": "octo-bound", "zone": "us-central1-a", "instanceId": "rt-bound", "status": "SUSPENDED"}, "gce-vm")
	for _, tc := range []struct {
		uid  string
		want int
	}{{empty, 404}, {stale, 409}, {bound, 409}} {
		if status, out := p.call("/users/"+tc.uid+"/vm/replace", `{}`); status != tc.want {
			t.Fatalf("%s: %d %v", tc.uid, status, out)
		}
	}
	if ops := p.vmOperations(); len(ops) != 1 {
		t.Fatalf("refused parked replacement queued %d operations", len(ops))
	}

	refused := map[string]func(uid, gateway string){
		"no-instance": func(string, string) {},
		"running":     func(uid, gateway string) { p.isolated(gateway, uid, "running", nil) },
		"tenant": func(_, gateway string) {
			p.isolated(gateway, "uid-other", "tenant", placementRow{"desiredStatus": "paused"})
		},
	}
	for _, status := range []string{"requested", "provisioning", "activating", "active", "returning"} {
		refused["lease-"+status] = func(uid, _ string) {
			lease := placementRow{"leaseId": "lease-1", "generation": 1, "status": status}
			if status == "requested" {
				// Only a start that has no gateway yet may wait for the rebuild.
				lease["targetGatewayId"] = "gw-target"
			}
			p.check(p.db.Users.SetActivationLease(ctx, uid, lease, platformstate.ActivationLeaseFence{HasLeaseID: true}))
		}
	}
	for name, seed := range refused {
		t.Run(name, func(t *testing.T) {
			var computer placementRow
			if name == "no-instance" {
				computer = placementRow{"instanceId": nil}
			}
			uid, gateway := p.parkedOwner(name, "stale", computer)
			seed(uid, gateway)
			if status, out := p.call("/users/"+uid+"/vm/replace", vmPortForce); status != 409 {
				t.Fatalf("%d %v", status, out)
			}
			if p.owner(uid).Fences.ComputerRecovery != nil {
				t.Fatal("refused force recovery fenced the owner")
			}
		})
	}
}

func TestPostgresForcedVMRecoveryRetriesOnlyItsOwnFencedOperation(t *testing.T) {
	p := newVMAdmissionPort(t)
	ctx := t.Context()
	p.root("shared-a", nil)
	force := func(name string) (string, string) {
		t.Helper()
		uid, _ := p.parkedOwner(name, "stale", nil)
		status, body := p.call("/users/"+uid+"/vm/replace", vmPortForce)
		opID := asString(body["operationId"])
		if status != 202 || opID == "" {
			t.Fatalf("force recovery: %d %v", status, body)
		}
		fence := p.owner(uid).Fences.ComputerRecovery
		op, err := p.db.Journal.GetOperation(ctx, opID)
		p.check(err)
		want := map[string]any{"ownerUid": uid, "uid": uid, "action": "replace", "force": true, "expectedGatewayId": "gw-" + name, "expectedInstanceId": "i-" + name}
		if fence["operationId"] != opID || op == nil || !reflect.DeepEqual(op.Input, want) {
			t.Fatalf("fence %v operation %+v", fence, op)
		}
		return uid, opID
	}
	fail := func(opID string, patch placementRow) {
		t.Helper()
		row := placementRow{"status": "failed", "completedAt": 2}
		maps.Copy(row, patch)
		p.check(p.db.Journal.PatchOperation(ctx, opID, row, nil))
	}
	retry := func(uid string, want int) string {
		t.Helper()
		status, body := p.call("/users/"+uid+"/vm/replace", vmPortForce)
		if status != want {
			t.Fatalf("retry %s: %d %v", uid, status, body)
		}
		return asString(body["operationId"])
	}

	cleared, opID := force("cleared")
	fail(opID, nil)
	p.operation("pending-move", placementRow{"kind": "migrate-user", "status": "pending", "createdAt": 3, "inputUid": cleared, "input": placementRow{"uid": cleared}})
	p.check(p.db.Users.Patch(ctx, cleared, placementRow{"home": placementRow{"computer": platformstate.Clear}}, nil))
	if retry(cleared, 202) != opID {
		t.Fatal("retry changed the fenced operation")
	}
	if op, err := p.db.Journal.GetOperation(ctx, opID); err != nil || op.Status != "pending" {
		t.Fatalf("retry left %v %v", op, err)
	}

	changed, changedID := force("changed")
	op, err := p.db.Journal.GetOperation(ctx, changedID)
	p.check(err)
	input := maps.Clone(op.Input)
	input["expectedInstanceId"] = "other"
	fail(changedID, placementRow{"input": input})
	retry(changed, 409)
	if op, err := p.db.Journal.GetOperation(ctx, changedID); err != nil || op.Status != "failed" {
		t.Fatalf("changed operation was rearmed: %v %v", op, err)
	}

	expired, expiredID := force("expired")
	p.check(p.db.Journal.DeleteOperation(ctx, expiredID))
	if retry(expired, 202) != expiredID {
		t.Fatal("expired operation was recreated under another id")
	}
	if op, err := p.db.Journal.GetOperation(ctx, expiredID); err != nil || op == nil || op.Status != "pending" || op.Input["expectedInstanceId"] != "i-expired" || op.Input["expectedGatewayId"] != "gw-expired" {
		t.Fatalf("recreated %+v %v", op, err)
	}

	moved, movedID := force("moved")
	fail(movedID, nil)
	p.check(p.db.Gateways.PatchAssignment(ctx, "shared-a", moved, placementRow{"epoch": 2}, nil))
	retry(moved, 202)
	if fence := p.owner(moved).Fences.ComputerRecovery; fence["assignmentEpoch"] != float64(2) {
		t.Fatalf("fence kept the old serving epoch: %v", fence)
	}
}
