package migration

import (
	"context"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// CheckParkedRetirement rejects a detached guest before rebinding if it could
// not discharge the previous scheduler. Any replacement image needs its
// independent upgrade proof. Actual retirement still requires the running VM.
func CheckParkedRetirement(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord, target string) error {
	r := u.Fences.PendingNativeSchedulerRetirement
	if r == nil {
		return nil
	}
	prior, err := tx.Journal.GetOperation(ctx, retirementText(r, "returnOperationId"))
	if err != nil {
		return err
	}
	plan, err := retirementProof(u, u.Home.Computer, target, prior, nil, 0)
	if err != nil || plan.ImageID != "" {
		return errRetirement
	}
	return nil
}
