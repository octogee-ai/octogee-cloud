package controller

import (
	"context"
	"errors"
	"reflect"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

func (s gatewayStore) binding() migration.OwnerBinding {
	owner := storeRole("shared", s.scope+":"+s.id)
	if s.uid != "" {
		owner = storeRole("builder", s.scope+":"+s.uid)
	}
	return migration.OwnerBinding{Gateway: s.id, Login: s.login(), Owner: owner}
}
func (d *deploymentReconciler) resolveHandoff(ctx context.Context, in migration.HandoffRequest) (migration.StoreHandoff, string, error) {
	var h migration.StoreHandoff
	var admin string
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration-transfer.store-authority"}, func(tx *platformstate.Store) error {
		state, err := migration.ReadSharedCutover(ctx, tx, in)
		if err != nil {
			return err
		}
		if _, _, err = migration.PlanSharedCutover(in, state, d.now().UnixMilli()); err != nil {
			return err
		}
		source, err := resolveStore(state.Source, &state.User, d.env)
		if err != nil {
			return err
		}
		target, err := resolveStore(state.Target, &state.User, d.env)
		if err != nil {
			return err
		}
		if source.cell != target.cell || source.admin != target.admin || source.scope != target.scope {
			return errors.New("agent store cell changed")
		}
		admin = source.admin
		h = migration.StoreHandoff{Source: source.binding(), Target: target.binding(), UID: in.UID, Slug: in.Slug, Database: source.scope, Epoch: in.Epoch, Anchors: in.Anchors}
		for _, pair := range []struct {
			store   gatewayStore
			binding *migration.OwnerBinding
		}{{source, &h.Source}, {target, &h.Target}} {
			if pair.store.uid == "" {
				continue
			}
			if pair.store.uid != in.UID {
				return errors.New("builder handoff owner changed")
			}
			retired, err := retiredBuilderLogins(ctx, tx, pair.store, in.Slug)
			if err != nil {
				return err
			}
			pair.binding.RetiredLogins = retired
		}
		return h.Validate()
	})
	return h, admin, err
}

func (d *deploymentReconciler) prepareStores(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) ([]migration.SourceAnchor, error) {
	return d.runStoreHandoff(ctx, in, checkClaim, false)
}
func (d *deploymentReconciler) runStoreHandoff(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error, dry bool) ([]migration.SourceAnchor, error) {
	if checkClaim == nil {
		return nil, errors.New("transfer lease missing")
	}
	if d.storeHandoff != nil {
		return d.storeHandoff(ctx, in, checkClaim, dry)
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := checkClaim(ctx); err != nil {
		return nil, err
	}
	h, admin, err := d.resolveHandoff(ctx, in)
	if err != nil {
		return nil, err
	}
	catalog, err := migration.LoadCatalog("/app/fleet-controller/agent-store-routines.json")
	if err != nil {
		return nil, err
	}
	conn, err := connectAgentStore(ctx, admin)
	if err != nil {
		return nil, errors.New("store administration unavailable")
	}
	defer conn.Close(ctx)
	rollback := errors.New("handoff preflight rollback")
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		err := h.Transfer(ctx, tx, catalog, func() error {
			if err := checkClaim(ctx); err != nil {
				return err
			}
			current, dsn, err := d.resolveHandoff(ctx, in)
			if err != nil {
				return err
			}
			if admin != dsn || !reflect.DeepEqual(h, current) {
				return errors.New("store binding changed during transfer")
			}
			return nil
		})
		if err == nil && dry {
			return rollback
		}
		return err
	})
	if dry && errors.Is(err, rollback) {
		return h.Anchors, nil
	}
	if err != nil {
		return nil, err
	}
	return h.Anchors, nil
}
