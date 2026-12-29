package adminapi

import (
	"context"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func ConfirmedSchedulerRetirement(ctx context.Context, tx *platformstate.Store, u platformstate.PlatformUserRecord) (bool, error) {
	return migration.ConfirmedSchedulerRetirement(ctx, tx, u)
}
