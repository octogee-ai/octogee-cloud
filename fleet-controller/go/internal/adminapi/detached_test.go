package adminapi

import (
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresDetachedComputerHomeCheckpoint(t *testing.T) {
	type rec = map[string]any
	ctx := t.Context()
	db := postgresAdminFixture(t)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	const uid, slug, prior, instance = "u-cp", "cp", "gw-old-cp", "819"
	disk := rec{"id": "818", "name": "cp-home", "zone": "zone", "projectId": "project", "source": "projects/project/zones/zone/disks/cp-home", "sizeGb": 10}
	computer := rec{"gatewayId": prior, "instanceName": "cp-vm", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": rec{"outcome": "stale"}}
	validCheckpoint := func() rec {
		return rec{
			"name":           "20261221T010203Z.tar.gz",
			"generation":     "9007199254740995",
			"size":           2048,
			"sha256":         strings.Repeat("a", 64),
			"instanceId":     instance,
			"completedAt":    1700000000000,
			"writerProtocol": 2,
			"coverage":       "builder-home-v2",
		}
	}
	check(db.Users.Create(ctx, platformstate.NewUserRecord{UID: uid, CreatedAt: 1}))
	check(db.Users.Admit(ctx, uid, platformstate.AdmitUserInput{Slug: slug, CreatedAt: 1, ProvisioningStartedAt: 2}))

	run := func(home rec) error {
		t.Helper()
		check(db.Users.Patch(ctx, uid, rec{"home": home}, nil))
		u, err := db.Users.Get(ctx, uid)
		check(err)
		return DetachedComputer(ctx, db, u)
	}

	t.Run("accepts", func(t *testing.T) {
		cpV3 := validCheckpoint()
		cpV3["writerProtocol"] = 3
		cpMinimal := validCheckpoint()
		delete(cpMinimal, "writerProtocol")
		delete(cpMinimal, "coverage")

		for _, tc := range []struct {
			name string
			cp   any
		}{
			{"nil", nil},
			{"builder-home-v2-protocol-2", validCheckpoint()},
			{"builder-home-v2-protocol-3", cpV3},
			{"optional-fields-omitted", cpMinimal},
		} {
			t.Run(tc.name, func(t *testing.T) {
				home := rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": tc.cp}
				if tc.cp == nil {
					home["homeCheckpoint"] = platformstate.Clear
				}
				if err := run(home); err != nil {
					t.Fatalf("expected detached computer to be accepted: %v", err)
				}
			})
		}
	})

	t.Run("refuses", func(t *testing.T) {
		mutate := func(fn func(rec)) rec {
			cp := validCheckpoint()
			fn(cp)
			return cp
		}
		badCases := []struct {
			name string
			home func() rec
		}{
			{"empty-checkpoint", func() rec { return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": rec{}} }},
			{"mismatched-instance-id", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["instanceId"] = "999" })}
			}},
			{"missing-instance-id", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { delete(cp, "instanceId") })}
			}},
			{"non-numeric-instance-id", func() rec {
				return rec{
					"homeDisk":       disk,
					"computer":       rec{"gatewayId": prior, "instanceName": "cp-vm", "instanceId": "vm-abc", "zone": "zone", "parkedAt": 1, "checkpoint": rec{"outcome": "stale"}},
					"homeCheckpoint": mutate(func(cp rec) { cp["instanceId"] = "vm-abc" }),
				}
			}},
			{"missing-generation", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { delete(cp, "generation") })}
			}},
			{"zero-generation", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["generation"] = "0" })}
			}},
			{"numeric-generation", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["generation"] = 42 })}
			}},
			{"malformed-name", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["name"] = "../escape.tar.gz" })}
			}},
			{"malformed-sha256-short", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["sha256"] = strings.Repeat("a", 63) })}
			}},
			{"malformed-sha256-upper", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["sha256"] = strings.Repeat("A", 64) })}
			}},
			{"zero-size", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["size"] = 0 })}
			}},
			{"negative-size", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["size"] = -1 })}
			}},
			{"oversized", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["size"] = (4 << 30) + 1 })}
			}},
			{"missing-size", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { delete(cp, "size") })}
			}},
			{"negative-completed-at", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["completedAt"] = -1 })}
			}},
			{"missing-completed-at", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { delete(cp, "completedAt") })}
			}},
			{"string-completed-at", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["completedAt"] = "100" })}
			}},
			{"bad-coverage", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["coverage"] = "other" })}
			}},
			{"bad-writer-protocol-1", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["writerProtocol"] = 1 })}
			}},
			{"bad-writer-protocol-4", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["writerProtocol"] = 4 })}
			}},
			{"bad-writer-protocol-string", func() rec {
				return rec{"homeDisk": disk, "computer": computer, "homeCheckpoint": mutate(func(cp rec) { cp["writerProtocol"] = "2" })}
			}},
			{"computer-disposable", func() rec {
				return rec{
					"homeDisk":       disk,
					"computer":       rec{"gatewayId": prior, "instanceName": "cp-vm", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": rec{"outcome": "stale"}, "disposable": true},
					"homeCheckpoint": validCheckpoint(),
				}
			}},
			{"computer-home-checkpoint", func() rec {
				return rec{
					"homeDisk":       disk,
					"computer":       rec{"gatewayId": prior, "instanceName": "cp-vm", "instanceId": instance, "zone": "zone", "parkedAt": 1, "checkpoint": rec{"outcome": "stale"}, "homeCheckpoint": validCheckpoint()},
					"homeCheckpoint": validCheckpoint(),
				}
			}},
			{"missing-home-disk", func() rec {
				return rec{"homeDisk": platformstate.Clear, "computer": computer, "homeCheckpoint": validCheckpoint()}
			}},
		}
		for _, tc := range badCases {
			t.Run(tc.name, func(t *testing.T) {
				if err := run(tc.home()); err == nil {
					t.Fatalf("expected detached computer %s to be refused", tc.name)
				}
			})
		}
	})
}
