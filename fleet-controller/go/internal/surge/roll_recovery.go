package surge

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

const (
	CrashLoopEvictionBudget   = 3
	GatewayUnreachableAfterMs = int64(3 * 60_000)
)

type CrashLoopEvictionClaim struct {
	Allowed bool
	Count   int
	Budget  int
}

func CrashLoopEvictionDecision(record map[string]any, imageTag string) (allowed bool, count int) {
	spent := 0
	if record != nil {
		if tag, _ := record["imageTag"].(string); tag == imageTag {
			if c, ok := asInt(record["count"]); ok && c >= 0 {
				spent = c
			}
		}
	}
	if spent < CrashLoopEvictionBudget {
		return true, spent + 1
	}
	return false, spent
}

func ClaimCrashLoopEviction(ctx context.Context, store *platformstate.Store, gatewayID, imageTag string, pod SurgePod, nowMs int64) (CrashLoopEvictionClaim, error) {
	if store == nil {
		return CrashLoopEvictionClaim{}, errors.New("ClaimCrashLoopEviction requires platform state store")
	}
	var claim CrashLoopEvictionClaim
	err := store.Transaction(ctx, platformstate.TransactionOptions{Label: "surge-crashloop-eviction.claim"}, func(tx *platformstate.Store) error {
		rt, getErr := tx.FleetRegistry.Get(ctx, gatewayID)
		if getErr != nil {
			return getErr
		}
		var rec map[string]any
		if rt != nil {
			rec = rt.SurgeCrashLoopEvictions
		}
		allowed, count := CrashLoopEvictionDecision(rec, imageTag)
		claim = CrashLoopEvictionClaim{Allowed: allowed, Count: count, Budget: CrashLoopEvictionBudget}
		if allowed {
			return tx.FleetRegistry.Patch(ctx, gatewayID, map[string]any{
				"surgeCrashLoopEvictions": map[string]any{
					"imageTag": imageTag,
					"count":    count,
					"lastAt":   nowMs,
					"lastPod":  pod.Name,
				},
			}, nil)
		}
		return nil
	})
	return claim, err
}

func PruneSurgeOrphanAssignments(
	ctx context.Context,
	store *platformstate.Store,
	gatewayID string,
	assignments []SurgeAssignment,
	users map[string]string,
	liveRoster *SurgeLiveRoster,
	nowMs int64,
	logger *servicelogger.Logger,
) ([]SurgeAssignment, error) {
	if err := AssertSurgeAssignmentCoverage(assignments); err != nil {
		return nil, err
	}
	var retained []SurgeAssignment
	for _, a := range assignments {
		if slug, exists := users[a.UID]; exists && slug == a.Slug {
			retained = append(retained, a)
			continue
		}
		if store == nil {
			retained = append(retained, a)
			continue
		}
		opID := fmt.Sprintf("surge-prune-orphan-%s-%s-%d", gatewayID, a.UID, a.Epoch)
		removed := false
		err := store.Transaction(ctx, platformstate.TransactionOptions{Label: "surge-orphan-assignment.prune"}, func(tx *platformstate.Store) error {
			stored, err := tx.Gateways.GetAssignment(ctx, gatewayID, a.UID)
			if err != nil {
				return err
			}
			if stored == nil {
				removed = true
				return nil
			}
			owner, err := tx.Users.Get(ctx, a.UID)
			if err != nil {
				return err
			}
			if owner != nil && owner.Fences.RestoreFence != nil {
				return nil
			}
			if stored.Slug != a.Slug || stored.Epoch != a.Epoch {
				return nil
			}
			if owner != nil && owner.Gateway != nil && owner.Gateway.GatewayID == gatewayID && owner.Slug != nil && *owner.Slug == a.Slug {
				return nil
			}
			rt, err := tx.FleetRegistry.Get(ctx, gatewayID)
			if err != nil {
				return err
			}
			if !runtimeProvesAbsent(rt, liveRoster, gatewayID, a.Slug, nowMs) {
				return nil
			}
			if err := tx.Gateways.DeleteAssignment(ctx, gatewayID, a.UID, &platformstate.GatewayAssignmentFence{
				Epoch:     &stored.Epoch,
				UpdatedAt: &stored.UpdatedAt,
			}); err != nil {
				return err
			}
			if err := tx.Journal.CreateOperation(ctx, map[string]any{
				"id":             opID,
				"kind":           "deprovision-user",
				"status":         "succeeded",
				"createdAt":      nowMs,
				"startedAt":      nowMs,
				"completedAt":    nowMs,
				"lastProgressAt": nowMs,
				"input": map[string]any{
					"uid":       a.UID,
					"slug":      a.Slug,
					"gatewayId": gatewayID,
					"epoch":     a.Epoch,
					"reason":    "user-not-authoritative-runtime-unmounted",
				},
				"output": map[string]any{"assignmentDeleted": true},
				"steps":  []any{},
			}); err != nil {
				return err
			}
			removed = true
			return nil
		})
		if err != nil {
			return nil, err
		}
		if !removed {
			retained = append(retained, a)
			continue
		}
		if logger != nil {
			logger.Info("pruned orphan surge assignment", servicelogger.Fields{"gatewayId": gatewayID, "uid": a.UID, "slug": a.Slug})
		}
	}
	return retained, nil
}

func runtimeProvesAbsent(rt *platformstate.FleetRegistryRecord, liveRoster *SurgeLiveRoster, gatewayID, slug string, nowMs int64) bool {
	if liveRoster != nil {
		return !slices.Contains(liveRoster.MountedCustomers, slug)
	}
	if rt == nil || rt.GatewayID != gatewayID || rt.Heartbeat == nil {
		return false
	}
	hb := rt.Heartbeat
	if status, _ := hb["status"].(string); status != "ready" {
		return false
	}
	mountedRaw, ok := hb["mountedCustomers"].([]any)
	if !ok {
		return false
	}
	for _, item := range mountedRaw {
		if s, _ := item.(string); s == slug {
			return false
		}
	}
	lastAt, ok := asInt64(hb["lastHeartbeatAt"])
	if !ok || lastAt > nowMs {
		return false
	}
	return nowMs-lastAt <= GatewayUnreachableAfterMs
}

type UserActivationRollRecovery struct {
	OperationID     string
	MigrationID     string
	UID             string
	Slug            string
	SourceGatewayID string
	SourceEpoch     int
	TargetGatewayID string
	LeaseID         string
	Generation      int
	LiveRelease     int
	DesiredRelease  int
}

type UserActivationRollRecoveryRecords struct {
	Gateway          platformstate.GatewayRoot
	Operation        platformstate.OperationRecord
	User             *platformstate.PlatformUserRecord
	SourceRoot       *platformstate.GatewayRoot
	SourceAssignment *platformstate.GatewayAssignment
	TargetOccupied   bool
}

func UserActivateOperationID(gatewayID string, generation int) string {
	return fmt.Sprintf("builder-activate-%s-g%d", gatewayID, generation)
}

func QualifyUserActivationRollRecovery(in UserActivationRollRecoveryRecords) *UserActivationRollRecovery {
	if in.User == nil || in.SourceRoot == nil || in.SourceAssignment == nil || in.TargetOccupied {
		return nil
	}
	lease := in.User.ActivationLease
	gen, genOK := asInt(lease["generation"])
	leaseID, _ := lease["leaseId"].(string)
	if !genOK || gen <= 0 || leaseID == "" {
		return nil
	}
	expectedOpID := UserActivateOperationID(in.Gateway.GatewayID, gen)
	if in.Operation.ID != expectedOpID || in.Operation.Kind != "migrate-user" {
		return nil
	}
	if in.Operation.Status != "pending" || in.Operation.StartedAt != nil {
		return nil
	}
	if in.Operation.CancellationRequestedAt != nil || in.Operation.CutoverCommittedAt != nil ||
		in.Operation.UserMigrationV2 != nil || in.Operation.SourceTransferExecution != nil {
		return nil
	}
	uid, _ := in.Operation.Input["uid"].(string)
	slug, _ := in.Operation.Input["userSlug"].(string)
	fromGW, _ := in.Operation.Input["fromGatewayId"].(string)
	toGW, _ := in.Operation.Input["toGatewayId"].(string)
	if uid == "" || slug == "" || fromGW == "" || toGW != in.Gateway.GatewayID || fromGW == toGW {
		return nil
	}
	if in.Gateway.DesiredStatus != "running" || in.Gateway.GatewayClass != "isolated" ||
		in.Gateway.LiveRelease == nil || *in.Gateway.LiveRelease <= 0 || in.Gateway.DesiredRelease <= *in.Gateway.LiveRelease {
		return nil
	}
	if in.User.Gateway == nil || in.User.Gateway.GatewayID != fromGW || in.User.Slug == nil || *in.User.Slug != slug {
		return nil
	}
	if in.SourceAssignment.UID != uid || in.SourceAssignment.GatewayID != fromGW ||
		in.SourceAssignment.State != "quiescing" || in.SourceAssignment.UpdatedByOperationID == nil ||
		*in.SourceAssignment.UpdatedByOperationID != in.Operation.ID {
		return nil
	}
	migID, _ := in.Operation.SchedulerHandoff["migrationId"].(string)
	if migID == "" {
		return nil
	}
	return &UserActivationRollRecovery{
		OperationID:     in.Operation.ID,
		MigrationID:     migID,
		UID:             uid,
		Slug:            slug,
		SourceGatewayID: fromGW,
		SourceEpoch:     in.SourceAssignment.Epoch,
		TargetGatewayID: in.Gateway.GatewayID,
		LeaseID:         leaseID,
		Generation:      gen,
		LiveRelease:     *in.Gateway.LiveRelease,
		DesiredRelease:  in.Gateway.DesiredRelease,
	}
}

func asInt(v any) (int, bool) {
	switch t := v.(type) {
	case int:
		return t, true
	case int64:
		return int(t), true
	case float64:
		if t == float64(int(t)) {
			return int(t), true
		}
	}
	return 0, false
}

func asInt64(v any) (int64, bool) {
	switch t := v.(type) {
	case int:
		return int64(t), true
	case int64:
		return t, true
	case float64:
		return int64(t), true
	}
	return 0, false
}
