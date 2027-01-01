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

type storeHandoffMode int

const (
	storeRehearsal storeHandoffMode = iota
	storeTransfer
	storeRollback
)

func (d *deploymentReconciler) resolveHandoff(ctx context.Context, in migration.HandoffRequest, mode storeHandoffMode) (migration.StoreHandoff, string, error) {
	var h migration.StoreHandoff
	var admin string
	var verifyReplaced func() error
	label := "migration-transfer.store-authority"
	if mode == storeRollback {
		label = "migration-transfer.rollback-store-authority"
	}
	err := d.store.Transaction(ctx, platformstate.TransactionOptions{ReadOnly: true, Label: label}, func(tx *platformstate.Store) error {
		state, err := migration.ReadStoreHandoff(ctx, tx, in, d.now().UnixMilli(), mode == storeRollback)
		if err != nil {
			return err
		}
		h = migration.StoreHandoff{UID: in.UID, Slug: in.Slug, Epoch: in.Epoch, Anchors: state.Request.Anchors}
		// Both endpoints resolve the user's shard from the same configuration.
		for _, pair := range []struct {
			root    *platformstate.GatewayRoot
			binding *migration.OwnerBinding
		}{{&state.Source, &h.Source}, {&state.Target, &h.Target}} {
			store, err := resolveStore(*pair.root, &state.User, d.env)
			if err != nil {
				return err
			}
			admin, h.Database = store.admin, store.scope
			*pair.binding = store.binding()
			pair.binding.RetiredLogins, err = retiredBuilderLogins(ctx, tx, store, pair.root)
			if err != nil {
				return err
			}
		}
		// Only the physical grant reverses. The source still owns the assignment.
		if mode == storeRollback {
			h.Source, h.Target = h.Target, h.Source
		} else {
			verifyReplaced, err = d.replacedStore(ctx, tx, state, &h, admin)
			if err != nil {
				return err
			}
		}
		return h.Validate()
	})
	if err == nil && verifyReplaced != nil {
		err = verifyReplaced()
	}
	return h, admin, err
}

func (d *deploymentReconciler) prepareStores(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) ([]migration.SourceAnchor, error) {
	return d.runStoreHandoff(ctx, in, checkClaim, storeTransfer)
}

func (d *deploymentReconciler) rehearseStores(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) error {
	_, err := d.runStoreHandoff(ctx, in, checkClaim, storeRehearsal)
	return err
}

func (d *deploymentReconciler) revertStores(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error) error {
	_, err := d.runStoreHandoff(ctx, in, checkClaim, storeRollback)
	return err
}

func (d *deploymentReconciler) runStoreHandoff(ctx context.Context, in migration.HandoffRequest, checkClaim func(context.Context) error, mode storeHandoffMode) ([]migration.SourceAnchor, error) {
	if checkClaim == nil {
		return nil, errors.New("transfer lease missing")
	}
	if d.storeHandoff != nil {
		return d.storeHandoff(ctx, in, checkClaim, mode)
	}
	dry := mode == storeRehearsal
	limit, lockWait := 90*time.Second, d.rehearsalLockWait
	if lockWait == 0 {
		lockWait = migration.RehearsalLockWait
	}
	if dry {
		// Source, target, user and possibly a replaced Builder.
		limit += 3 * lockWait
		if in.ReturnInstance != "" {
			limit += lockWait
		}
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if err := checkClaim(ctx); err != nil {
		return nil, err
	}
	h, admin, err := d.resolveHandoff(ctx, in, mode)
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
		current, dsn, err := d.resolveHandoff(ctx, in, mode)
		if err != nil {
			return err
		}
		if admin != dsn || !reflect.DeepEqual(h, current) {
			if mode == storeRollback {
				return errors.New("store binding changed during rollback transfer")
			}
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
	if err != nil && !errors.Is(err, rollback) {
		return nil, err
	}
	return h.Anchors, nil
}
