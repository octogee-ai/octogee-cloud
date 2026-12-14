package migration

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type NativeVMReturnPlan struct {
	OperationID       string
	UID               string
	Slug              string
	SourceVMGatewayID string
	TargetSharedID    string
	ParkVM            bool
	CheckpointHold    bool
	ReleaseReason     string
}

func ShouldHoldNativeReturn(user *platformstate.PlatformUserRecord, gateway *platformstate.GatewayRoot) bool {
	if user == nil || gateway == nil {
		return false
	}
	if user.Fences.RestoreFence != nil {
		return true
	}
	if user.Fences.PendingNativeSchedulerRetirement != nil {
		return true
	}
	return gateway.RuntimeRestartFence != nil
}

func PlanNativeVMReturn(
	opID string,
	user *platformstate.PlatformUserRecord,
	vmGateway *platformstate.GatewayRoot,
	targetSharedID string,
) (*NativeVMReturnPlan, error) {
	if user == nil || vmGateway == nil || targetSharedID == "" {
		return nil, errors.New("PlanNativeVMReturn requires user, vmGateway, and targetSharedID")
	}
	if vmGateway.GatewayClass != "isolated" {
		return nil, fmt.Errorf("gateway %s is not isolated VM source", vmGateway.GatewayID)
	}
	slug := ""
	if user.Slug != nil {
		slug = *user.Slug
	}
	hold := ShouldHoldNativeReturn(user, vmGateway)
	return &NativeVMReturnPlan{
		OperationID:       opID,
		UID:               user.UID,
		Slug:              slug,
		SourceVMGatewayID: vmGateway.GatewayID,
		TargetSharedID:    targetSharedID,
		ParkVM:            !hold,
		CheckpointHold:    hold,
		ReleaseReason:     "return-to-shared",
	}, nil
}

type NativeSchedulerRetirementReceipt struct {
	OperationID string   `json:"operationId"`
	GatewayID   string   `json:"gatewayId"`
	Slug        string   `json:"slug"`
	AgentIDs    []string `json:"agentIds"`
	Drained     bool     `json:"drained"`
	CompletedAt int64    `json:"completedAt"`
}

func VerifyNativeReturnSourceRecoveryProof(receipt NativeSchedulerRetirementReceipt, expectedOpID, expectedGW, slug string) error {
	if receipt.OperationID != expectedOpID || receipt.GatewayID != expectedGW || receipt.Slug != slug || !receipt.Drained {
		return errors.New("native return source recovery proof mismatch")
	}
	coach := "octogee-" + slug + "-coach"
	if !slices.Contains(receipt.AgentIDs, coach) {
		return errors.New("native return proof missing coach agent")
	}
	return nil
}

func SettleNativeSchedulerRetirement(ctx context.Context, store *platformstate.Store, uid string, receipt NativeSchedulerRetirementReceipt) error {
	if store == nil {
		return errors.New("store is required")
	}
	return store.Transaction(ctx, platformstate.TransactionOptions{Label: "native-scheduler-retirement.settle"}, func(tx *platformstate.Store) error {
		user, err := tx.Users.Get(ctx, uid)
		if err != nil {
			return err
		}
		if user == nil {
			return fmt.Errorf("user %s not found", uid)
		}
		slug := ""
		if user.Slug != nil {
			slug = *user.Slug
		}
		if err := VerifyNativeReturnSourceRecoveryProof(receipt, receipt.OperationID, receipt.GatewayID, slug); err != nil {
			return err
		}
		if user.Fences.PendingNativeSchedulerRetirement != nil {
			return tx.Users.SetFence(ctx, uid, "pendingNativeSchedulerRetirement", platformstate.Clear, user.Fences.PendingNativeSchedulerRetirement)
		}
		return nil
	})
}
