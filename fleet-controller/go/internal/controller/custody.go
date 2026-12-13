package controller

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type sharedSession struct {
	db     *platformstate.Store
	root   platformstate.GatewayRoot
	target string
	rows   []platformstate.GatewayAssignment
	now    func() time.Time
}

func (s *sharedSession) owner() string { return "surge-" + s.root.GatewayID + "-" + s.target }
func (s *sharedSession) marker() map[string]any {
	return map[string]any{"operationId": s.owner(), "targetPodUid": s.target, "receivingPodUid": s.target}
}
func (s *sharedSession) owns(a platformstate.GatewayAssignment) bool {
	return a.State == "quiescing" && value(a.UpdatedByOperationID) == s.owner() && a.UpdatedAt > 0 && (a.SharedSurgeForwardRecovery == nil || reflect.DeepEqual(a.SharedSurgeForwardRecovery, s.marker()))
}
func (s *sharedSession) check(ctx context.Context) error { return s.change(ctx, "check", "") }
func (s *sharedSession) change(ctx context.Context, action, slug string) error {
	if s.target == "" || len(s.rows) == 0 {
		return errors.New("missing shared surge custody")
	}
	var next []platformstate.GatewayAssignment
	err := s.db.Transaction(ctx, platformstate.TransactionOptions{Label: "surge." + action, ReadOnly: action == "check"}, func(tx *platformstate.Store) error {
		root, err := tx.Gateways.GetRoot(ctx, s.root.GatewayID)
		if err != nil {
			return err
		}
		if root == nil || root.Revision != s.root.Revision || root.GatewayClass != "shared" || root.RuntimeRestartFence != nil || root.RetirementClaim != nil || root.DesiredStatus != "running" && root.DesiredStatus != "draining" {
			return errors.New("gateway changed during surge")
		}
		rows, err := tx.Gateways.ListAssignments(ctx, root.GatewayID, 0)
		if err != nil {
			return err
		}
		if len(rows) != len(s.rows) {
			return errors.New("assignment count changed during surge")
		}
		uids := make([]string, len(rows))
		for i, a := range rows {
			uids[i] = a.UID
		}
		users, err := tx.Users.GetMany(ctx, uids)
		if err != nil {
			return err
		}
		changed := false
		for i, a := range rows {
			expected := s.rows[i]
			if a.UID != expected.UID || a.Slug != expected.Slug || a.Epoch != expected.Epoch || a.Epoch < 1 || a.Revision != expected.Revision {
				return errors.New("assignment changed during surge")
			}
			u, found := users[a.UID]
			if !found || value(u.Slug) != a.Slug || u.Gateway == nil || u.Gateway.GatewayID != root.GatewayID || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil || u.Fences.ComputerRecovery != nil || u.OpenClaw.Status != "complete" {
				return errors.New("surge user custody unavailable")
			}
			owned := s.owns(a) && u.Fences.Migration["operationId"] == s.owner() && u.Fences.Migration["state"] == "moving"
			if !owned && (action != "reserve" || a.State != "serving" || a.SharedSurgeForwardRecovery != nil || u.Fences.Migration != nil) {
				return errors.New("unexpected migration owner")
			}
			clock := max(s.now().UnixMilli(), a.UpdatedAt+1)
			patch := map[string]any{}
			switch action {
			case "check":
				continue
			case "reserve":
				if owned {
					continue
				}
				patch["state"] = "quiescing"
				patch["updatedAt"] = clock
				patch["updatedByOperationId"] = s.owner()
				if err := tx.Users.SetFence(ctx, a.UID, "migration", map[string]any{"operationId": s.owner(), "startedAt": clock, "state": "moving"}, "absent"); err != nil {
					return err
				}
			case "forward":
				if a.Slug != slug {
					continue
				}
				changed = true
				if a.SharedSurgeForwardRecovery != nil {
					continue
				}
				patch["sharedSurgeForwardRecovery"] = s.marker()
			case "activate":
				if a.SharedSurgeForwardRecovery == nil {
					return errors.New("cannot activate before forward receipt")
				}
				patch["state"] = "serving"
				patch["updatedAt"] = clock
				patch["sharedSurgeForwardRecovery"] = platformstate.Clear
				if err := tx.Users.SetFence(ctx, a.UID, "migration", platformstate.Clear, u.Fences.Migration); err != nil {
					return err
				}
			default:
				return errors.New("unknown surge transition")
			}
			if err := tx.Gateways.PatchAssignment(ctx, root.GatewayID, a.UID, patch, &platformstate.GatewayAssignmentFence{Revision: a.Revision, Epoch: &a.Epoch, UpdatedAt: &a.UpdatedAt, States: []string{a.State}}); err != nil {
				return err
			}
			changed = true
		}
		if !changed && action == "forward" {
			return errors.New("surge assignment missing")
		}
		if !changed {
			next = rows
			return nil
		}
		next = nil
		return nil
	})
	if err != nil {
		return err
	}
	if next == nil {
		next, err = s.db.Gateways.ListAssignments(ctx, s.root.GatewayID, 0)
		if err != nil {
			return err
		}
		if len(next) != len(s.rows) {
			return errors.New("surge roster changed after commit")
		}
		for i, a := range next {
			before := s.rows[i]
			if a.UID != before.UID || a.Slug != before.Slug || a.Epoch != before.Epoch || value(a.UpdatedByOperationID) != s.owner() {
				return errors.New("surge identity changed after commit")
			}
			if action == "activate" {
				if a.State != "serving" || a.UpdatedAt <= before.UpdatedAt || a.SharedSurgeForwardRecovery != nil {
					return errors.New("activation receipt missing")
				}
			} else if !s.owns(a) || action == "forward" && a.Slug == slug && a.SharedSurgeForwardRecovery == nil {
				return errors.New("surge custody changed after commit")
			}
		}
	}
	s.rows = next
	return nil
}
func (s *sharedSession) assignments(ctx context.Context, id string) ([]surge.SurgeAssignment, error) {
	if id != s.root.GatewayID {
		return nil, errors.New("mismatched surge gateway")
	}
	if err := s.check(ctx); err != nil {
		return nil, err
	}
	out := make([]surge.SurgeAssignment, len(s.rows))
	for i, a := range s.rows {
		out[i] = surge.SurgeAssignment{UID: a.UID, Slug: a.Slug, State: a.State, Epoch: a.Epoch, UpdatedAt: a.UpdatedAt, UpdatedByOperationID: a.UpdatedByOperationID, SharedSurgeForwardRecovery: a.SharedSurgeForwardRecovery}
	}
	return out, nil
}
func (s *sharedSession) exactRoster(slugs []string) bool {
	want := make([]string, len(s.rows))
	for i, a := range s.rows {
		want[i] = a.Slug
	}
	got := slices.Clone(slugs)
	slices.Sort(want)
	slices.Sort(got)
	return slices.Equal(want, got)
}
