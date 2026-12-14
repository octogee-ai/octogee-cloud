package connections

import (
	"context"
	"errors"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func validFlow(f map[string]any, id, uid, kind string, now int64) bool {
	expiry, _ := f["expireAt"].(int64)
	return f["connectorId"] == id && f["kind"] == kind && f["uid"] == uid && f["consumedAt"] == nil && expiry > now
}
func consume(ctx context.Context, tx *platformstate.Store, nonce, id, uid, kind, outcome string, now int64) (map[string]any, error) {
	f, err := tx.Users.GetConnectFlow(ctx, nonce)
	if err != nil {
		return nil, err
	}
	if !validFlow(f, id, uid, kind, now) {
		return nil, errors.New("invalid connector flow")
	}
	patch := map[string]any{"consumedAt": now}
	if outcome != "" {
		patch["outcome"] = outcome
	}
	return f, tx.Users.PatchConnectFlow(ctx, nonce, patch)
}
