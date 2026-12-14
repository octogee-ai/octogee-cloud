package provisioner

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

func TestSharedPublicationRecovery(t *testing.T) {
	for _, scenario := range []string{"fresh", "pre-copy", "drift", "interruption", "replacement", "claimed", "uncertain"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			check := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			root, err := filepath.EvalSymlinks(t.TempDir())
			check(err)
			landing, err := os.MkdirTemp(root, ".migration-landing-")
			check(err)
			scope := transferScope{"mig", "alice", "final"}
			claim := transferClaim{custody: sourcetransferstage.IdentityCustody{MigrationID: "mig", GatewayID: "dst", UID: "u", PodUID: "p"}}
			claim.roster.Anchors = []fleetbroker.AgentAnchor{{AgentID: "octogee-alice-coach"}}
			m := &MigrationHTTPState{OpenClawDir: root, GatewayID: "dst", LookupEnv: func(string) string { return "p" }}
			const work = "customers/alice/data"
			const metadata = "git-metadata/alice/HEAD"
			const store = "agents/octogee-alice-coach/agent/data"
			write := func(dir, rel, v string) {
				t.Helper()
				file := filepath.Join(dir, rel)
				check(os.MkdirAll(filepath.Dir(file), 0700))
				check(os.WriteFile(file, []byte(v), 0600))
			}
			assert := func(rel, want string) {
				t.Helper()
				raw, err := os.ReadFile(filepath.Join(root, rel))
				if want == "" && errors.Is(err, os.ErrNotExist) {
					return
				}
				if err != nil || string(raw) != want {
					t.Fatalf("%s expected %s got %s (%v)", rel, want, raw, err)
				}
			}
			before := ""
			if scenario != "fresh" {
				before = "before"
				write(root, work, before)
				write(root, metadata, before)
				proof, err := m.preCopyReceipt(ctx, root, scope)
				check(err)
				file, err := publicationFile(root, scope.slug, "pre.json")
				check(err)
				check(writeReceipt(file, proof))
			}
			write(root, "customers/bob/data", "preserved")
			for _, rel := range []string{work, store, metadata} {
				write(landing, rel, "after")
			}
			if scenario == "drift" {
				write(root, work, "edited")
			}
			revoke := false
			current := func(ctx context.Context) error {
				if revoke {
					return staleSource
				}
				return ctx.Err()
			}
			tx, err := m.newPublication(ctx, scope, claim, landing, current)
			if scenario == "drift" {
				if err == nil {
					t.Fatal("replaced edited pre-copy")
				}
				assert(work, "edited")
				return
			}
			check(err)
			if scenario == "interruption" {
				calls := 0
				tx.current = func(context.Context) error {
					calls++
					if calls == 2 {
						return context.Canceled
					}
					return nil
				}
				if err := tx.install(ctx); !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
				assert(metadata, "after")
				assert(work, before)
			} else {
				check(tx.install(ctx))
				assert(work, "after")
				assert(store, "after")
			}
			if scenario == "replacement" {
				wrong := claim
				wrong.roster.Migration = &fleetbroker.AgentAnchorMigration{ClaimStartedAt: 10}
				if _, err := m.pendingPublication(ctx, scope, wrong, current); err == nil {
					t.Fatal("resumed after migration reclaim")
				}
				wrong = claim
				wrong.custody.PodUID = "replacement"
				if _, err := m.pendingPublication(ctx, scope, wrong, current); err == nil {
					t.Fatal("adopted foreign publication")
				}
				check(os.Rename(filepath.Join(root, "customers/alice"), filepath.Join(root, "moved")))
				write(root, work, "foreign")
				if err := tx.rollback(ctx); err == nil {
					t.Fatal("rolled over foreign workspace")
				}
				assert(work, "foreign")
				return
			}
			if scenario == "uncertain" {
				check(tx.mark("patching"))
			}
			resumed, err := m.pendingPublication(ctx, scope, claim, current)
			check(err)
			if scenario == "claimed" || scenario == "uncertain" {
				revoke = scenario == "claimed"
				if err := resumed.rollback(ctx); err == nil {
					t.Fatal("rolled back without current custody")
				}
				assert(work, "after")
				return
			}
			check(resumed.rollback(ctx))
			assert(work, before)
			assert(metadata, before)
			assert(store, "")
			assert("customers/bob/data", "preserved")
			if pending, err := m.pendingPublication(ctx, scope, claim, current); err != nil || pending != nil {
				t.Fatal(pending, err)
			}
		})
	}
}
