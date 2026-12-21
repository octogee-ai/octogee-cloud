package migration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type AgentStoreEraser func(ctx context.Context, target PostgresAgentStoreTarget) error

func EraseAgentStores(ctx context.Context, targets []PostgresAgentStoreTarget, eraser AgentStoreEraser) (int, error) {
	if len(targets) == 0 {
		return 0, nil
	}
	if eraser == nil {
		return 0, errors.New("agent store eraser callback is required")
	}
	erased := 0
	for _, t := range targets {
		if err := eraser(ctx, t); err != nil {
			return erased, fmt.Errorf("erase agent store %s (%s): %w", t.StoreID, t.Schema, err)
		}
		erased++
	}
	return erased, nil
}

type DeletionVerificationResult struct {
	DeletionID       string `json:"deletionId"`
	UserAbsent       bool   `json:"userAbsent"`
	AssignmentsEmpty bool   `json:"assignmentsEmpty"`
	AgentStoresEmpty bool   `json:"agentStoresEmpty"`
	Verified         bool   `json:"verified"`
	OwnerDigest      string `json:"ownerDigest"`
}

func VerifyCustomerDeletion(ctx context.Context, store *platformstate.Store, deletionID, uid string) (*DeletionVerificationResult, error) {
	if store == nil || deletionID == "" || uid == "" {
		return nil, errors.New("VerifyCustomerDeletion requires store, deletionID, and uid")
	}
	user, err := store.Users.Get(ctx, uid)
	if err != nil {
		return nil, err
	}
	assigns, err := store.Gateways.ListAssignmentsForUID(ctx, uid)
	if err != nil {
		return nil, err
	}
	stores, err := store.AgentStores.List(ctx, uid)
	if err != nil {
		return nil, err
	}
	digestBytes := sha256.Sum256([]byte(uid))
	res := &DeletionVerificationResult{
		DeletionID:       deletionID,
		UserAbsent:       user == nil,
		AssignmentsEmpty: len(assigns) == 0,
		AgentStoresEmpty: len(stores) == 0,
		OwnerDigest:      hex.EncodeToString(digestBytes[:]),
	}
	res.Verified = res.UserAbsent && res.AssignmentsEmpty && res.AgentStoresEmpty
	return res, nil
}

func BuildAnonymousArchiveRecord(deletionID string, verification DeletionVerificationResult, nowMs int64) platformstate.AnonymousOperationalArchive {
	return platformstate.AnonymousOperationalArchive{
		ID:         deletionID,
		ArchivedAt: nowMs,
		Record: map[string]any{
			"deletionId":  deletionID,
			"ownerDigest": verification.OwnerDigest,
			"verified":    verification.Verified,
			"archivedAt":  nowMs,
		},
	}
}

type DeprovisionUserDeps struct {
	UnmountFromGateway       func(ctx context.Context, gatewayID, slug string) error
	EraseAgentStores         func(ctx context.Context, targets []PostgresAgentStoreTarget) error
	RetireNativeVM           func(ctx context.Context, gatewayID string) error
	PurgeOpenShellWorkspaces func(ctx context.Context, agentIDs []string) error
}

type DeprovisionUserInput struct {
	UID               string
	Slug              string
	GatewayID         string
	IsNativeVM        bool
	AgentIDs          []string
	AgentStoreTargets []PostgresAgentStoreTarget
}

func ExecuteUserDeprovision(ctx context.Context, store *platformstate.Store, deps DeprovisionUserDeps, in DeprovisionUserInput) error {
	if in.UID == "" {
		return errors.New("ExecuteUserDeprovision requires uid")
	}
	if in.GatewayID != "" && in.Slug != "" && deps.UnmountFromGateway != nil {
		if err := deps.UnmountFromGateway(ctx, in.GatewayID, in.Slug); err != nil {
			return err
		}
	}
	if in.IsNativeVM && in.GatewayID != "" && deps.RetireNativeVM != nil {
		if err := deps.RetireNativeVM(ctx, in.GatewayID); err != nil {
			return err
		}
	}
	if len(in.AgentStoreTargets) > 0 && deps.EraseAgentStores != nil {
		if err := deps.EraseAgentStores(ctx, in.AgentStoreTargets); err != nil {
			return err
		}
	}
	if deps.PurgeOpenShellWorkspaces != nil {
		agentIDs := in.AgentIDs
		if len(agentIDs) == 0 && in.Slug != "" {
			agentIDs = DeriveUserOpenShellAgentIDs(in.Slug, nil)
		}
		if len(agentIDs) > 0 {
			if err := deps.PurgeOpenShellWorkspaces(ctx, agentIDs); err != nil {
				return err
			}
		}
	}
	if store != nil && in.GatewayID != "" {
		if err := store.Gateways.DeleteAssignment(ctx, in.GatewayID, in.UID, nil); err != nil {
			return err
		}
	}
	return nil
}
