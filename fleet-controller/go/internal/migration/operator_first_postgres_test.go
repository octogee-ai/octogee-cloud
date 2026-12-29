package migration

import (
	"maps"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

func TestPostgresFirstOperatorVM(t *testing.T) {
	f := builderCutoverDB(t)
	type row = map[string]any
	for _, tc := range []struct {
		stage string
		kept  bool
	}{{"queued", false}, {"preparing", false}, {"quiesced", false}, {"queued", true}, {"preparing", true}, {"quiesced", true}} {
		stage, name := tc.stage, tc.stage
		if tc.kept {
			name += " on a kept home"
		}
		t.Run(name, func(t *testing.T) {
			var proof, instance row
			c := f.build(t, "activate", "operator-isolated", "", func(c *builderCutoverCase, s *builderCutoverSpec) {
				c.pod = compute.GatewayVMPodName(c.iso, c.instance)
				s.Output["targetPodUid"], s.Ack["targetPodUid"] = c.pod, c.pod
				proof = row{"operationId": s.OpID, "sourceEpoch": 3, "sourceGatewayId": c.shared, "leaseId": s.AllocLease,
					"instanceId": c.instance, "bootImageId": "1001", "bootDiskId": "1002", "homeDiskId": "1003", "homeDiskSource": "home"}
				if tc.kept {
					proof["replacedInstanceId"] = "1077"
				}
				instance = row{"ownerUid": c.uid, "builderSlug": c.slug, "gatewayId": c.iso, "replicas": 1, "firstOperatorHome": proof}
				s.Registry = row{"gatewayId": c.iso, "release": 1, "lifecycle": "serving", "createdAt": 901, "runtime": "gce-vm", "helm": row{}, "heartbeat": row{}, "lastError": row{},
					"vm": row{"instanceName": "guest", "instanceId": c.instance, "zone": "z", "status": "RUNNING"}, "vmInstance": instance}
			})
			c.sql("UPDATE $schema.operations SET created_at=100 WHERE id=$1", c.in.OperationID)
			home := row{"id": "1003", "source": "home"}
			stored := row{"homeDisk": home}
			if tc.kept {
				// A replacement deleted the previous computer. First boot put a
				// new one on the same disk, for this lease only.
				kept := maps.Clone(home)
				kept["bootImage"] = row{"id": "1001", "name": "image", "homeId": "1003", "bootDeletedAt": 90, "sourceComputer": row{"gatewayId": "earlier", "instanceId": "1077"}}
				stored["homeDisk"] = kept
				stored["homeMigration"] = row{"phase": "complete", "preparedFor": row{"leaseId": c.in.BuilderLease, "generation": 1, "sizingKey": "small"}}
			}
			f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": stored}, nil))
			c.stageTo(stage)
			s := c.readAccepts(t)
			if tc.kept {
				// Losing both records must not turn a retained checkout into a new home.
				clear := row{"homeDisk": platformstate.Clear, "homeMigration": platformstate.Clear}
				f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": clear}, nil))
				f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": row{"homeDisk": home}}, nil))
				c.readRefuses(t, "first operator guest proof changed")
				f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": stored}, nil))
				s = c.readAccepts(t)
			}
			got := s.operatorRebind()
			if stage == "queued" {
				if got != nil {
					t.Fatal("unclaimed move authorized a checkout")
				}
				return
			}
			if got == nil || got.UID != c.uid || got.SourceEpoch != 3 || got.ClaimStartedAt != 1000 || got.SourceGatewayID != c.shared ||
				got.TargetPodUID != c.pod || got.LeaseID != c.in.BuilderLease || got.Generation != 0 || got.ReturnMigrationID != "" {
				t.Fatal("missing or incorrect first VM transfer proof")
			}
			vm := &proofVM{instance: compute.VmDescription{ID: c.instance, Zone: "z", Name: "guest", Status: "RUNNING", InternalIP: "10.0.0.4", Metadata: map[string]string{"gateway-id": c.iso, "octogee-owner-uid": c.uid}},
				disks: compute.GuestDisks{Home: home, BootDiskID: "1002", BootImageID: "1001"}}
			pod := surge.SurgePod{UID: c.pod, PodIP: vm.instance.InternalIP}
			f.check(s.first.verify(f.ctx, vm, s.Request, pod))
			vm.disks.BootDiskID = "1004"
			if s.first.verify(f.ctx, vm, s.Request, pod) == nil {
				t.Fatal("replaced boot disk admitted")
			}
			for k, v := range (row{"operationId": "other", "sourceEpoch": nil, "sourceGatewayId": "other", "leaseId": "other", "instanceId": "1099", "homeDiskId": "1099", "homeDiskSource": "other"}) {
				bad := maps.Clone(proof)
				bad[k] = v
				instance["firstOperatorHome"] = bad
				c.registry(row{"vmInstance": instance})
				c.readRefuses(t, "first operator guest proof changed")
			}
			instance["firstOperatorHome"] = proof
			cp := row{"instanceId": c.instance, "completedAt": 950}
			c.registry(row{"vmInstance": instance, "vmHome": row{"lastCheckpoint": cp}})
			f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": row{"homeCheckpoint": cp}}, nil))
			c.readAccepts(t)
			cp["instanceId"] = "88"
			f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": row{"homeCheckpoint": cp}}, nil))
			c.readRefuses(t, "first operator guest proof changed")
			cp["instanceId"] = c.instance
			f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": row{"homeCheckpoint": cp}}, nil))
			for _, bad := range []row{
				{"homeMigration": row{"phase": "complete", "preparedFor": row{"leaseId": "operator-other"}}},
				{"homeMigration": row{"phase": "copying"}},
				{"homeDisk": row{"bootImage": row{"sourceComputer": row{"instanceId": "1078"}}}},
				{"homeDisk": row{"bootImage": row{"id": "1098"}}},
				{"homeDisk": row{"bootImage": row{"id": "1001", "homeId": "1098"}}},
				{"homeDisk": row{"bootImage": row{"homeId": "1003", "sourceComputer": row{"instanceId": c.instance}}}},
			} {
				f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": bad}, nil))
				c.readRefuses(t, "first operator guest proof changed")
				f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": row{"homeDisk": platformstate.Clear, "homeMigration": platformstate.Clear}}, nil))
				f.check(f.db.Users.Patch(f.ctx, c.uid, row{"home": stored}, nil))
				c.readAccepts(t)
			}
		})
	}
}
