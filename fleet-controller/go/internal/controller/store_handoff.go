package controller

import (
	"context"
	"errors"
	"path/filepath"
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
		if err = migration.CheckStoreHandoff(in, state, d.now().UnixMilli()); err != nil {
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

func (d *deploymentReconciler) rehearseStores(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) error {
	_, err := d.runStoreHandoff(ctx, in, checkClaim, true)
	return err
}

func (d *deploymentReconciler) runStoreHandoff(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error, dry bool) ([]migration.SourceAnchor, error) {
	if checkClaim == nil {
		return nil, errors.New("transfer lease missing")
	}
	if d.storeHandoff != nil {
		return d.storeHandoff(ctx, in, checkClaim, dry)
	}
	limit, lockWait := 90*time.Second, d.rehearsalLockWait
	if lockWait == 0 {
		lockWait = migration.RehearsalLockWait
	}
	if dry {
		// Two gateway locks and one user lock.
		limit += 3 * lockWait
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := checkClaim(ctx); err != nil {
		return nil, err
	}
	h, admin, err := d.resolveHandoff(ctx, in)
	if err != nil {
		return nil, err
	}
	catalog, err := migration.LoadCatalog(filepath.Join(d.routinesDir, "agent-store-routines.json"))
	if err != nil {
		return nil, err
	}
	conn, err := connectAgentStore(ctx, admin)
	if err != nil {
		return nil, errors.New("store administration unavailable")
	}
	defer conn.Close(ctx)
	rollback := errors.New("handoff preflight rollback")
	assertCurrent := func() error {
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
	}
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if !dry {
			return h.Transfer(ctx, tx, catalog, assertCurrent)
		}
		if err := h.Rehearse(ctx, tx, catalog, lockWait, assertCurrent); err != nil {
			return err
		}
		return rollback
	})
	if dry && errors.Is(err, rollback) {
		return h.Anchors, nil
	}
	if err != nil {
		return nil, err
	}
	return h.Anchors, nil
}

func (d *deploymentReconciler) resolveRollbackHandoff(ctx context.Context, in migration.HandoffRequest) (migration.StoreHandoff, string, error) {
	var h migration.StoreHandoff
	var admin string
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: "migration-transfer.rollback-store-authority"}, func(tx *platformstate.Store) error {
		state, err := migration.ReadSharedCutover(ctx, tx, in)
		if err != nil {
			return err
		}
		anchors, err := migration.CheckRollbackStoreHandoff(in, state, d.now().UnixMilli())
		if err != nil {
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
		// Transfer ownership back from Target (which may have received grants during
		// an uncommitted final transfer) to Source (which still owns the assignment).
		h = migration.StoreHandoff{Source: target.binding(), Target: source.binding(), UID: in.UID, Slug: in.Slug, Database: source.scope, Epoch: in.Epoch, Anchors: anchors}
		for _, pair := range []struct {
			store   gatewayStore
			binding *migration.OwnerBinding
		}{{target, &h.Source}, {source, &h.Target}} {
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

func (d *deploymentReconciler) revertStores(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) error {
	if checkClaim == nil {
		return errors.New("transfer lease missing")
	}
	if d.revertStoreHandoff != nil {
		return d.revertStoreHandoff(ctx, in, checkClaim)
	}
	if d.storeHandoff != nil {
		return checkClaim(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	defer cancel()
	if err := checkClaim(ctx); err != nil {
		return err
	}
	h, admin, err := d.resolveRollbackHandoff(ctx, in)
	if err != nil {
		return err
	}
	catalog, err := migration.LoadCatalog(filepath.Join(d.routinesDir, "agent-store-routines.json"))
	if err != nil {
		return err
	}
	conn, err := connectAgentStore(ctx, admin)
	if err != nil {
		return errors.New("store administration unavailable")
	}
	defer conn.Close(ctx)
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		return h.Transfer(ctx, tx, catalog, func() error {
			if err := checkClaim(ctx); err != nil {
				return err
			}
			current, dsn, err := d.resolveRollbackHandoff(ctx, in)
			if err != nil {
				return err
			}
			if admin != dsn || !reflect.DeepEqual(h, current) {
				return errors.New("store binding changed during rollback transfer")
			}
			return nil
		})
	})
}
