package convergence

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type SharedGatewayCandidate struct {
	GatewayID     string
	Status        string
	DesiredStatus string
	Ready         bool
	AssignedCount int
	StartedAt     int64
}

func SelectHealthiestSharedGateway(candidates []SharedGatewayCandidate, excludeGatewayID string) (*SharedGatewayCandidate, error) {
	eligible := make([]SharedGatewayCandidate, 0, len(candidates))
	for _, c := range candidates {
		if c.GatewayID == "" || c.GatewayID == excludeGatewayID {
			continue
		}
		if c.DesiredStatus != "" && c.DesiredStatus != "running" {
			continue
		}
		if c.Status == "unreachable" || c.Status == "draining" || c.Status == "retired" {
			continue
		}
		if !c.Ready {
			continue
		}
		eligible = append(eligible, c)
	}
	if len(eligible) == 0 {
		return nil, errors.New("no healthy running shared gateway available")
	}
	sort.Slice(eligible, func(i, j int) bool {
		a, b := eligible[i], eligible[j]
		if a.AssignedCount != b.AssignedCount {
			return a.AssignedCount < b.AssignedCount
		}
		if a.StartedAt != b.StartedAt {
			return a.StartedAt > b.StartedAt
		}
		return a.GatewayID < b.GatewayID
	})
	best := eligible[0]
	return &best, nil
}

type RevertUserToSharedInput struct {
	UID            string
	Slug           string
	TargetSharedID string
	OperationID    string
	NowMs          int64
}

func RevertUserToShared(ctx context.Context, store *platformstate.Store, in RevertUserToSharedInput) error {
	if store == nil || in.UID == "" || in.TargetSharedID == "" {
		return errors.New("RevertUserToShared requires store, uid, and targetSharedId")
	}
	return store.Transaction(ctx, platformstate.TransactionOptions{Label: "desired-placement.revert-to-shared"}, func(tx *platformstate.Store) error {
		user, err := tx.Users.Get(ctx, in.UID)
		if err != nil {
			return err
		}
		if user == nil {
			return fmt.Errorf("user %s not found", in.UID)
		}
		targetRoot, err := tx.Gateways.GetRoot(ctx, in.TargetSharedID)
		if err != nil {
			return err
		}
		if targetRoot == nil || targetRoot.GatewayClass != "shared" || targetRoot.DesiredStatus != "running" {
			return fmt.Errorf("target shared gateway %s is not eligible", in.TargetSharedID)
		}
		existing, err := tx.Gateways.GetAssignment(ctx, in.TargetSharedID, in.UID)
		if err != nil {
			return err
		}
		if existing == nil {
			slug := in.Slug
			if slug == "" && user.Slug != nil {
				slug = *user.Slug
			}
			opID := in.OperationID
			if opID == "" {
				opID = "revert-" + in.UID
			}
			err = tx.Gateways.CreateAssignment(ctx, platformstate.GatewayAssignment{
				GatewayID:            in.TargetSharedID,
				UID:                  in.UID,
				Slug:                 slug,
				Source:               "revert-to-shared",
				State:                "serving",
				Epoch:                1,
				CreatedAt:            in.NowMs,
				UpdatedAt:            in.NowMs,
				UpdatedByOperationID: &opID,
			})
			if err != nil {
				return err
			}
		}
		return tx.Users.SetGatewayMirror(ctx, in.UID, map[string]any{
			"gatewayId":         in.TargetSharedID,
			"gatewayAssignedAt": in.NowMs,
			"gatewayProfile":    "standard",
		}, &platformstate.UserFence{Revision: user.Revision})
	})
}

type SharedPoolScaleDecision struct {
	TargetCount  int
	CurrentCount int
	Delta        int
	DrainedSlots []string
}

func PlanSharedPoolScale(totalUsers, buildersPerGateway int, candidates []SharedGatewayCandidate) SharedPoolScaleDecision {
	if buildersPerGateway <= 0 {
		buildersPerGateway = 10
	}
	target := (totalUsers + buildersPerGateway - 1) / buildersPerGateway
	if target < 1 && totalUsers > 0 {
		target = 1
	}
	running := 0
	var drained []string
	for _, c := range candidates {
		if c.DesiredStatus == "running" {
			running++
		}
		if c.DesiredStatus == "draining" && c.AssignedCount == 0 {
			drained = append(drained, c.GatewayID)
		}
	}
	sort.Strings(drained)
	return SharedPoolScaleDecision{
		TargetCount:  target,
		CurrentCount: running,
		Delta:        target - running,
		DrainedSlots: drained,
	}
}
