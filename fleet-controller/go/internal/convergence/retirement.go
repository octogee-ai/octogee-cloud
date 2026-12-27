package convergence

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

var sharedPoolSlotIDRe = regexp.MustCompile(`^shared-(?:pool-)?[0-9a-z-]+$`)

func IsSharedPoolSlotID(gatewayID string) bool {
	return sharedPoolSlotIDRe.MatchString(gatewayID)
}

type DefaultRetirementUninstallPolicy struct{}

func (DefaultRetirementUninstallPolicy) RequiresWorker(gw platformstate.GatewayRoot) bool {
	return gw.GatewayClass == "shared" || (gw.Profile != nil && *gw.Profile == "isolated") || gw.GatewayClass == "isolated"
}

type GatewayGitKeyReleaser interface {
	ReleaseGatewayGitKeys(ctx context.Context, gatewayID string) (proof map[string]any, keptReason string, err error)
}

type RetirementSweepDeps struct {
	Store         *platformstate.Store
	GitKeys       GatewayGitKeyReleaser
	IsReapedError func(errMsg string) bool
	IsDrainError  func(errMsg, gatewayID string) bool
	Logger        *servicelogger.Logger
}

type retiredSlotVerdict string

const (
	verdictDelete retiredSlotVerdict = "delete"
	verdictRearm  retiredSlotVerdict = "rearm"
	verdictSkip   retiredSlotVerdict = "skip"
)

func classifyRetiredSlot(
	gatewayID string,
	root *platformstate.GatewayRoot,
	op *platformstate.OperationRecord,
	runtimeExists bool,
	unreferenced bool,
	isReaped func(string) bool,
	isDrain func(string, string) bool,
) retiredSlotVerdict {
	if root == nil || root.DesiredStatus != "retired" || root.GatewayClass != "shared" || op == nil || op.Kind != "retire-gateway" {
		return verdictSkip
	}
	var rootVer any
	if root.RetirementClaim != nil {
		rootVer = root.RetirementClaim["version"]
	}
	var opVer any
	if op.Input != nil {
		opVer = op.Input["retirementClaimVersion"]
	}
	if rootVer == nil || opVer == nil || fmt.Sprint(rootVer) != fmt.Sprint(opVer) {
		return verdictSkip
	}
	if op.Status == "failed" && op.Error != nil {
		errText := *op.Error
		retryable := helm.IsRetryableUninstallFailure(errText)
		if isReaped != nil && isReaped(errText) {
			retryable = true
		}
		if isDrain != nil && isDrain(errText, gatewayID) {
			retryable = true
		}
		if retryable {
			return verdictRearm
		}
	}
	if op.Status == "succeeded" && !runtimeExists && unreferenced {
		return verdictDelete
	}
	return verdictSkip
}

func SweepRetiredSharedGateways(ctx context.Context, deps RetirementSweepDeps) (deleted []string, rearmed []string, err error) {
	if deps.Store == nil {
		return nil, nil, errors.New("retirement sweep requires platform state store")
	}
	roots, err := deps.Store.Gateways.ListRoots(ctx, platformstate.GatewayRootFilter{GatewayClass: "shared"})
	if err != nil {
		return nil, nil, err
	}
	for _, candidate := range roots {
		if candidate.DesiredStatus != "retired" || !IsSharedPoolSlotID(candidate.GatewayID) {
			continue
		}
		var claimOpID string
		var revision string
		var verdict retiredSlotVerdict
		assess := func(tx *platformstate.Store, commit bool) error {
			verdict = verdictSkip
			claimOpID = ""
			root, getErr := tx.Gateways.GetRoot(ctx, candidate.GatewayID)
			if getErr != nil || root == nil {
				verdict = verdictSkip
				return getErr
			}
			if root.RetirementClaim != nil {
				claimOpID, _ = root.RetirementClaim["operationId"].(string)
			}
			if root.RetirementVersion == nil || *root.RetirementVersion < 1 || fmt.Sprint(root.RetirementClaim["version"]) != fmt.Sprint(*root.RetirementVersion) || commit && root.Revision != revision {
				return nil
			}
			revision = root.Revision
			if claimOpID == "" {
				verdict = verdictSkip
				return nil
			}
			op, opErr := tx.Journal.GetOperation(ctx, claimOpID)
			if opErr != nil {
				return opErr
			}
			if op == nil || op.Input["gatewayId"] != candidate.GatewayID {
				return nil
			}
			rt, rtErr := tx.FleetRegistry.Get(ctx, candidate.GatewayID)
			if rtErr != nil {
				return rtErr
			}
			emptyAssign, empErr := tx.Gateways.IsEmpty(ctx, candidate.GatewayID)
			if empErr != nil {
				return empErr
			}
			users, uErr := tx.Users.ListByGateway(ctx, candidate.GatewayID, platformstate.IsolatedGatewayFilter{Limit: 1})
			if uErr != nil {
				return uErr
			}
			verdict = classifyRetiredSlot(
				candidate.GatewayID,
				root,
				op,
				rt != nil,
				emptyAssign && len(users) == 0,
				deps.IsReapedError,
				deps.IsDrainError,
			)
			if commit {
				if verdict != verdictDelete {
					return nil
				}
				if tx.SleepState != nil {
					if err := tx.SleepState.DeleteRow(ctx, candidate.GatewayID); err != nil {
						return err
					}
				}
				return tx.Gateways.DeleteRoot(ctx, candidate.GatewayID, &platformstate.GatewayRootFence{Revision: root.Revision, DesiredStatuses: []string{"retired"}, HasRetirementVersion: true, RetirementVersion: root.RetirementVersion})
			}
			if verdict == verdictRearm {
				return tx.Journal.PatchOperation(ctx, claimOpID, RearmRetirementPatch(), &platformstate.OperationFence{Revision: op.Revision, Statuses: []string{"failed"}})
			}
			return nil
		}
		err := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-pool-scaler.retired-slot"}, func(tx *platformstate.Store) error { return assess(tx, false) })
		if err != nil {
			return deleted, rearmed, err
		}
		if verdict == verdictRearm {
			rearmed = append(rearmed, candidate.GatewayID)
			continue
		}
		if verdict != verdictDelete {
			continue
		}
		if deps.GitKeys != nil {
			proof, kept, gkErr := deps.GitKeys.ReleaseGatewayGitKeys(ctx, candidate.GatewayID)
			if gkErr != nil || kept != "" || proof["gatewayId"] != candidate.GatewayID {
				if deps.Logger != nil {
					deps.Logger.Warn("kept retired shared slot", servicelogger.Fields{"gatewayId": candidate.GatewayID, "reason": kept})
				}
				continue
			}
		}
		delErr := deps.Store.Transaction(ctx, platformstate.TransactionOptions{Label: "shared-pool-scaler.delete-slot"}, func(tx *platformstate.Store) error { return assess(tx, true) })
		if delErr != nil {
			if strings.Contains(strings.ToLower(delErr.Error()), "fence") {
				continue
			}
			return deleted, rearmed, delErr
		}
		if verdict == verdictDelete {
			deleted = append(deleted, candidate.GatewayID)
		}
	}
	return deleted, rearmed, nil
}

func RetireRebuildSourceGateway(ctx context.Context, runner helm.Runner, namespace, sourceGatewayID string) error {
	if runner == nil {
		return errors.New("helm runner is required")
	}
	return runner.RemoveInstance(ctx, namespace, sourceGatewayID)
}

func IsRetirementDrain(msg, id string) bool {
	return msg == "gateway store retirement failed: gateway sessions still active" ||
		id != "" && msg == "agent-store credential retirement failed (records preserved for retry): Agent-store Gateway "+id+" still has database sessions"
}

func RearmRetirementPatch() map[string]any {
	return map[string]any{"status": "pending", "startedAt": platformstate.Clear, "completedAt": platformstate.Clear, "steps": []any{}, "error": platformstate.Clear, "lastProgressAt": platformstate.Clear, "expireAt": platformstate.Clear}
}
