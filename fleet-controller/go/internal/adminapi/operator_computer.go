package adminapi

import (
	"context"
	"errors"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

// DetachedOperatorComputer additionally requires the prior scheduler handoff
// to match the parked computer before an operator can request its rebind.
func DetachedOperatorComputer(ctx context.Context, tx *platformstate.Store, u *platformstate.PlatformUserRecord) error {
	refusal := errors.New("operator computer has no matching return record")
	if u == nil || u.OpenClaw.ManagedBy != "operator" || !u.Admitted || u.Home.Computer == nil || u.Home.HomeArchive != nil || len(u.Home.HomeErasure) != 0 {
		return refusal
	}
	r, c := u.Fences.PendingNativeSchedulerRetirement, u.Home.Computer
	if r == nil || r["sourceGatewayId"] != c["gatewayId"] || r["instanceId"] != c["instanceId"] || r["instanceName"] != c["instanceName"] || r["zone"] != c["zone"] {
		return refusal
	}
	if err := DetachedComputer(ctx, tx, u); err != nil {
		return err
	}
	ok, err := ConfirmedSchedulerRetirement(ctx, tx, *u)
	if err != nil {
		return err
	}
	if !ok {
		return refusal
	}
	return nil
}
