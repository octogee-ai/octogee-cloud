package controller

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

type transcriptScope struct {
	handoff migration.StoreHandoff
	admin   string
	bound   bool
}

func (r *rebuildRun) transcriptScope(ctx context.Context) (transcriptScope, error) {
	var scope transcriptScope
	err := r.tx(ctx, func(tx *platformstate.Store) error {
		if !r.automatic || r.phase != "holding" || r.dst == nil || r.dst.GatewayClass != "shared" {
			return errRebuildOwner
		}
		root, err := tx.Gateways.GetRoot(ctx, r.from)
		if err != nil {
			return err
		}
		if root == nil || root.GatewayClass != "shared" {
			return errRebuildOwner
		}
		src, err := resolveStore(*root, nil, r.d.env)
		if err != nil {
			return err
		}
		dst, err := resolveStore(*r.dst, nil, r.d.env)
		if err != nil {
			return err
		}
		if src.admin != dst.admin || src.scope != dst.scope || src.cell != dst.cell || src.cell != valueOr(value(r.u.AgentStoreShardID), defaultCell) {
			return errRebuildOwner
		}
		roster, ok := nestedMap(r.op.SourceRuntimeRecovery, "sharedSourceExclusionConfirmed")["excludedAgentIds"].([]any)
		if !ok || !sameAgentSet(roster, roster) {
			return errRebuildStores
		}
		rows, err := tx.AgentStores.List(ctx, r.uid)
		if err != nil {
			return err
		}
		if _, exists := r.op.RestoreAttempt["freshRuntimeStoreReceipt"]; exists {
			receipt := nestedMap(r.op.RestoreAttempt, "freshRuntimeStoreReceipt")
			// The target reserves stores for the agents it serves. The agent of
			// an archived project stays excluded at the source and unserved.
			served, _ := receipt["roster"].([]any)
			if receipt["podUid"] != nestedMap(r.op.Input, "plannedSharedRestore")["targetPodUid"] || !agentSubset(served, roster) || !slices.Contains(served, any("octogee-"+r.slug+"-coach")) || number(receipt["reservedAt"]) < number(r.op.RestoreAttempt["dispatchedAt"]) {
				return errRebuildStores
			}
			b, err := json.Marshal(receipt["sourceAnchors"])
			var archived []platformstate.AgentStoreRecord
			if err != nil || json.Unmarshal(b, &archived) != nil {
				return errRebuildStores
			}
			if _, scope.bound = receipt["anchors"]; scope.bound {
				if err := r.freshStores(ctx, tx); err != nil {
					return err
				}
			} else {
				for i := range rows {
					rows[i].Revision = ""
				}
				if !reflect.DeepEqual(rows, archived) {
					return errRebuildStores
				}
			}
			rows = archived
		}
		h := migration.StoreHandoff{Source: src.binding(), Target: dst.binding(), UID: r.uid, Slug: r.slug, Database: src.scope, Epoch: r.epoch}
		for _, a := range rows {
			if a.Kind != "agent" || !slices.Contains(roster, any(a.AgentID)) {
				continue
			}
			// Older isolated returns retained the Builder generation. It cannot
			// establish Shared ownership. Require the current Shared epoch when present.
			if value(a.GatewayID) != r.from || a.Generation != nil && (*a.Generation < 1 || a.AssignmentEpoch == nil) || a.AssignmentEpoch != nil && *a.AssignmentEpoch != r.epoch {
				return errors.New("Shared transcript source or epoch changed")
			}
			h.Anchors = append(h.Anchors, migration.SourceAnchor{UID: r.uid, Slug: r.slug, Epoch: r.epoch, AgentID: a.AgentID, StoreID: a.StoreID, Schema: a.Schema})
		}
		if len(h.Anchors) != len(roster) {
			return errors.New("Shared transcript inventory lacks an excluded agent")
		}
		slices.SortFunc(h.Anchors, func(a, b migration.SourceAnchor) int { return strings.Compare(a.Schema, b.Schema) })
		scope.handoff, scope.admin = h, src.admin
		return h.Validate()
	})
	return scope, err
}

func setTranscriptRead(ctx context.Context, scope transcriptScope, allow bool, check func() error) error {
	conn, err := connectAgentStore(ctx, scope.admin)
	if err != nil {
		return errors.New("transcript store unavailable")
	}
	defer conn.Close(ctx)
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error { return scope.handoff.TranscriptRead(ctx, tx, allow, check) })
}

// A replay after the broker has bound the new inventory only needs cleanup.
// Never advance the scheduler until the read window is closed.
func (r *rebuildRun) restoreWithHistory(ctx context.Context, body map[string]any) (ack map[string]any, err error) {
	if !r.automatic {
		return r.call(ctx, false, "resume-restore", body)
	}
	scope, err := r.transcriptScope(ctx)
	if err != nil {
		return nil, err
	}
	set := r.d.transcriptRead
	if set == nil {
		set = setTranscriptRead
	}
	change := func(ctx context.Context, allow bool) error {
		return set(ctx, scope, allow, func() error {
			now, e := r.transcriptScope(ctx)
			if e != nil {
				return e
			}
			if now.admin != scope.admin || !reflect.DeepEqual(now.handoff, scope.handoff) || allow && now.bound {
				return errRebuildOwner
			}
			return nil
		})
	}
	if scope.bound {
		if err = change(ctx, false); err != nil {
			return nil, err
		}
	} else {
		if err = change(ctx, true); err != nil {
			return nil, err
		}
		defer func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			if e := change(cleanup, false); e != nil {
				err = errors.Join(err, e)
			}
		}()
	}
	return r.call(ctx, false, "resume-restore", body)
}
