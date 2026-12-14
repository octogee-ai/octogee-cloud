package migration

import (
	"context"
	"maps"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type fixtureRecord = map[string]any
type history = platformstate.OperationRecord

func pointerTo[T any](v T) *T { return &v }

func parked(from, to, image string, at int64) history {
	return history{Kind: "prewarm-gateway", Status: "succeeded", InputUID: pointerTo("u"), GatewayID: pointerTo("old"),
		Input:     fixtureRecord{"uid": "u", "gatewayId": "old", "sourceSha": strings.Repeat("a", 40), "generation": float64(1), "bootImageId": image},
		CreatedAt: at - 1, StartedAt: pointerTo(at), FirstStartedAt: pointerTo(at), CompletedAt: pointerTo(at + 2),
		Steps:  []any{fixtureRecord{"name": "verify-prewarmed-computer", "status": "done", "detail": "instance=" + to + " bootImage=" + image, "completedAt": float64(at + 1)}},
		Output: fixtureRecord{"prewarmState": "parked", "previousInstanceId": from, "instanceId": to, "bootImageId": image}}
}
func gap(from, to, image string, at int64) history {
	op := parked(from, to, image, at)
	op.Steps = nil
	op.StartedAt = pointerTo(at + 3)
	op.CompletedAt = pointerTo(at + 4)
	op.Output = fixtureRecord{"prewarmState": "ineligible"}
	return op
}
func retirementFixture() (platformstate.PlatformUserRecord, history, fixtureRecord) {
	r := fixtureRecord{"uid": "u", "slug": "alice", "sourceGatewayId": "old", "sharedGatewayId": "shared-b", "instanceId": "100", "instanceName": "vm", "zone": "z", "homeDiskId": "101", "homeDiskSource": "old-disk", "migrationId": "prior-scheduler", "returnOperationId": "builder-return-old-g1", "cutoverCommittedAt": float64(9), "completedAt": float64(10)}
	op := history{ID: "builder-return-old-g1", InputUID: pointerTo("u"), Kind: "migrate-user", Status: "succeeded", CutoverCommittedAt: pointerTo(int64(9)), CompletedAt: pointerTo(int64(11)), Input: fixtureRecord{"uid": "u", "fromGatewayId": "old", "toGatewayId": "shared-b"}, Output: fixtureRecord{"nativeSourcePark": fixtureRecord{"parked": "suspended"}}}
	op.SchedulerHandoff = maps.Clone(op.Input)
	op.SchedulerHandoff["slug"] = "alice"
	op.SchedulerHandoff["migrationId"] = "prior-scheduler"
	image := fixtureRecord{"id": "409", "name": "pinned", "project": "fixture", "homeId": "101", "homeAdmission": true, "previous": fixtureRecord{"id": "408"}, "operationId": "boot-old-200-409", "sourceComputer": fixtureRecord{"instanceId": "200", "name": "vm", "zone": "z", "gatewayId": "old"}}
	u := platformstate.PlatformUserRecord{UID: "u", Slug: pointerTo("alice"), Fences: platformstate.UserFences{PendingNativeSchedulerRetirement: r}, Home: platformstate.UserHomeState{HomeDisk: fixtureRecord{"id": "101", "source": "old-disk", "bootImage": image}}, ActivationLease: platformstate.UserActivationLease{"leaseId": "lease", "generation": float64(2), "targetGatewayId": "next", "status": "activating"}}
	return u, op, image
}

func TestRetirementCustody(t *testing.T) {
	for _, kind := range []string{"archive", "source", "generation", "restored-instance", "legacy", "multiple", "inherited", "foreign-receipt", "historical", "missing", "ambiguous", "foreign", "wrong-generation", "time", "image", "unfinished", "empty", "unverified", "interrupted", "duplicate-gap", "intermediate", "duplicate-middle", "unconfirmed", "wrong-return", "wrong-owner"} {
		t.Run(kind, func(t *testing.T) {
			u, prior, image := retirementFixture()
			r := u.Fences.PendingNativeSchedulerRetirement
			vm := fixtureRecord{"instanceName": "vm", "zone": "z", "instanceId": "201"}
			ops := []history{parked("100", "200", "408", 12), parked("200", "201", "409", 16)}
			accepted := false
			var want *compute.BootReplacementWindow
			switch kind {
			case "archive", "source", "generation", "restored-instance":
				accepted = kind == "archive"
				vm["instanceName"] = "restored-vm"
				u.Home.HomeDisk = fixtureRecord{"id": "102", "source": "new-disk"}
				snapshot := fixtureRecord{"sourceDisk": "old-disk", "sourceDiskId": "101"}
				u.Home.HomeArchive = fixtureRecord{"gatewayId": "old", "phase": "restored", "leaseId": "lease", "targetGatewayId": "next", "generation": float64(2), "snapshot": snapshot, "nativeSchedulerRetirement": maps.Clone(r), "restoredInstanceId": "201", "restoredDisk": fixtureRecord{"id": "102", "source": "new-disk", "zone": "z"}}
				if kind == "source" {
					snapshot["sourceDiskId"] = "unknown"
				}
				if kind == "generation" {
					u.ActivationLease["generation"] = float64(3)
				}
				if kind == "restored-instance" {
					vm["instanceId"] = "202"
				}
			case "legacy":
				accepted = true
				image["sourceComputer"].(fixtureRecord)["instanceId"] = "100"
			case "multiple":
				accepted = true
				image["nativeSchedulerRetirement"] = maps.Clone(r)
			case "inherited":
				accepted = true
				image["legacySchedulerRetirement"] = maps.Clone(r)
			case "foreign-receipt":
				image["nativeSchedulerRetirement"] = fixtureRecord{"migrationId": "another"}
			case "historical":
				accepted = true
			case "missing":
				ops = ops[1:]
			case "ambiguous":
				ops = append(ops, parked("100", "400", "419", 12))
			case "foreign":
				ops[1].Input["uid"] = "other"
			case "wrong-generation":
				ops[1].Input["generation"] = float64(2)
			case "time":
				ops[1].StartedAt = pointerTo(int64(10))
			case "image":
				ops[1].Input["bootImageId"] = "123"
			case "unfinished":
				ops[1].Status = "running"
			case "empty":
				ops = nil
			case "unverified":
				ops[1].Steps = nil
			case "interrupted":
				accepted = true
				ops[1] = gap("200", "201", "409", 16)
				want = &compute.BootReplacementWindow{InstanceName: "vm", Zone: "z", PreviousInstanceID: "200", InstanceID: "201", StartedAt: 16, EndedAt: 19}
			case "duplicate-gap":
				ops[1] = gap("200", "201", "409", 16)
				ops = append(ops, gap("200", "201", "409", 24))
				ops[2].CompletedAt = nil
			case "intermediate", "duplicate-middle", "unconfirmed":
				ops = []history{parked("100", "150", "405", 12), gap("150", "175", "406", 20), parked("175", "175", "406", 25), parked("175", "200", "408", 28), parked("200", "201", "409", 32)}
				if kind == "duplicate-middle" {
					ops = append(ops, gap("150", "175", "406", 21))
					ops[5].StartedAt = nil
				} else if kind == "unconfirmed" {
					ops[2].Steps = nil
				} else {
					accepted = true
					want = &compute.BootReplacementWindow{InstanceName: "vm", Zone: "z", PreviousInstanceID: "150", InstanceID: "175", StartedAt: 20, EndedAt: 23}
				}
			case "wrong-return":
				prior.SchedulerHandoff["migrationId"] = "wrong"
			case "wrong-owner":
				u.UID = "other"
			}
			plan, err := retirementProof(u, vm, "next", &prior, ops, 60)
			if (err == nil) != accepted {
				t.Fatalf("expected admission %v, error %v", accepted, err)
			}
			if accepted && (plan.Window == nil) != (want == nil) || want != nil && *plan.Window != *want {
				t.Fatal("wrong provider window")
			}
		})
	}
}

type proofVM struct {
	compute.VmClient
	instance  compute.VmDescription
	disks     compute.GuestDisks
	confirmed bool
}

func (v *proofVM) Get(context.Context, string, string) (*compute.VmDescription, error) {
	return &v.instance, nil
}
func (v *proofVM) VerifiedGuestDisks(context.Context, compute.VmDescription, string, string) (compute.GuestDisks, error) {
	return v.disks, nil
}
func (v *proofVM) ReadImage(context.Context, string, string) (*compute.BootImageConfig, error) {
	return &compute.BootImageConfig{Image: "pinned", ID: "409", HomeAdmission: true, Status: "READY"}, nil
}
func (v *proofVM) VerifyBootReplacement(context.Context, compute.BootReplacementWindow) (bool, error) {
	return v.confirmed, nil
}

func TestRetireOriginalScheduler(t *testing.T) {
	for _, kind := range []string{"success", "disk", "image", "missing-provider-proof", "wrong-instance", "undrained", "wrong-ack", "wrong-phase", "replaced-after", "changed-claim"} {
		t.Run(kind, func(t *testing.T) {
			u, prior, _ := retirementFixture()
			plan, err := retirementProof(u, fixtureRecord{"instanceName": "vm", "zone": "z", "instanceId": "201"}, "next", &prior, []history{parked("100", "200", "408", 12), gap("200", "201", "409", 16)}, 60)
			if err != nil {
				t.Fatal(err)
			}
			vm := &proofVM{confirmed: true, instance: compute.VmDescription{ID: "201", Zone: "z", Name: "vm", Status: "RUNNING", InternalIP: "10.0.0.2", Metadata: map[string]string{"gateway-id": "next", "octogee-owner-uid": "u"}}, disks: compute.GuestDisks{Home: maps.Clone(u.Home.HomeDisk), BootImageID: "409", BootImageName: "pinned"}}
			call := true
			switch kind {
			case "disk":
				vm.disks.Home["id"] = "808"
				call = false
			case "image":
				vm.disks.BootImageID = "808"
				call = false
			case "missing-provider-proof":
				vm.confirmed = false
				call = false
			case "wrong-instance":
				vm.instance.ID = "202"
				call = false
			case "changed-claim":
				call = false
			}
			calls := 0
			pod := surge.SurgePod{UID: compute.GatewayVMPodName("next", "201"), PodIP: "10.0.0.2"}
			err = plan.retire(t.Context(), vm, pod, func(context.Context) error {
				if kind == "changed-claim" {
					return errRetirement
				}
				return nil
			}, func(_ context.Context, in surge.SchedulerMigrationReq) (*surge.SchedulerMigrationResult, error) {
				calls++
				if in.GatewayID != "next" || in.Slug != "alice" || in.Phase != "retire" || in.OperationID != "prior-scheduler" || in.Pod.UID != pod.UID {
					t.Fatal("wrong prior migration")
				}
				result := &surge.SchedulerMigrationResult{Phase: "retire", OperationID: "prior-scheduler", Drained: kind != "undrained", AgentIDs: []string{"alice"}}
				if kind == "wrong-ack" {
					result.OperationID = "another"
				}
				if kind == "wrong-phase" {
					result.Phase = "hold"
				}
				if kind == "replaced-after" {
					vm.disks.Home["id"] = "808"
				}
				return result, nil
			})
			if (err == nil) != (kind == "success") || (calls == 1) != call {
				t.Fatalf("unexpected result calls=%d err=%v", calls, err)
			}
		})
	}
}
