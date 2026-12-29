package controller

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// keptHome leaves the owner a detached home disk. Their computer is gone, and
// the gateway that should have taken over the disk never got one.
func keptHome(t *testing.T) *rebuiltAccount {
	f := newRebuiltAccount(t)
	f.neverLive()
	f.patchGuest(closingRow{"vm": platformstate.Clear, "vmInstance": platformstate.Clear, "vmHome": platformstate.Clear, "vmBootRecovery": platformstate.Clear})
	f.fleet.gone = []string{f.vm.state.ID}
	return f
}

func TestPostgresClosingAccountErasesAHomeWithoutAComputer(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		before func(*rebuiltAccount)
		erased []string
	}{
		"the disk is still there": {before: func(*rebuiltAccount) {}, erased: []string{"1240"}},
		"the provider's answer was lost": {before: func(f *rebuiltAccount) {
			f.fleet.after = func(string) error {
				f.fleet.after = nil
				return errors.New("provider response lost")
			}
		}, erased: []string{"1240"}},
		"a rebuild replaced an earlier computer": {before: func(f *rebuiltAccount) { f.replaced("a", "122", "87", false) }, erased: []string{"87", "1240"}},
		"the disk is gone too":                   {before: func(f *rebuiltAccount) { f.ownerHome(closingRow{"homeDisk": platformstate.Clear}) }},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := keptHome(t)
			tc.before(f)
			f.close()
			f.retireShared()
			if status, err := f.until(f.plan.SuspensionOperationID, time.Hour); status != "succeeded" || len(f.fleet.erased) > 0 {
				t.Fatalf("suspension %s, erased disks %v: %v", status, f.fleet.erased, err)
			}
			if _, err := f.until(f.plan.ErasureOperationID, time.Hour); len(f.fleet.erased) > 0 {
				t.Fatalf("erased %v before the deadline: %v", f.fleet.erased, err)
			}
			f.now = f.plan.EraseAfter
			if status, err := f.until(f.plan.ErasureOperationID, time.Hour); status != "succeeded" || !slices.Equal(f.fleet.erased, tc.erased) {
				t.Fatalf("erasure %s, erased disks %v: %v", status, f.fleet.erased, err)
			}
		})
	}
}

func TestPostgresErasureKeepsAHomeItCannotProve(t *testing.T) {
	t.Parallel()
	for name, change := range map[string]func(*rebuiltAccount){
		"another computer of the owner exists": (*rebuiltAccount).unknown,
		"the disk is moving": func(f *rebuiltAccount) {
			f.ownerHome(closingRow{"homeMigration": closingRow{"phase": "copying", "id": "move"}})
		},
		"the disk is in an archive": func(f *rebuiltAccount) {
			f.ownerHome(closingRow{"homeArchive": closingRow{"phase": "restored", "targetGatewayId": f.id}})
		},
		"the disk has no source": func(f *rebuiltAccount) {
			f.ownerHome(closingRow{"homeDisk": closingRow{"id": "1240", "zone": "zone", "source": nil}})
		},
	} {
		for when, late := range map[string]bool{" before the suspension": false, " before the erasure": true} {
			t.Run(name+when, func(t *testing.T) {
				t.Parallel()
				f := keptHome(t)
				if !late {
					change(f)
				}
				f.close()
				f.retireShared()
				status, err := f.until(f.plan.SuspensionOperationID, time.Hour)
				if late {
					if status != "succeeded" {
						t.Fatalf("suspension %s: %v", status, err)
					}
					change(f)
					f.now = f.plan.EraseAfter
					status, err = f.until(f.plan.ErasureOperationID, time.Hour)
				}
				if status == "succeeded" || err == nil || len(f.fleet.erased) > 0 {
					t.Fatalf("%s, erased disks %v: %v", status, f.fleet.erased, err)
				}
			})
		}
	}
}
