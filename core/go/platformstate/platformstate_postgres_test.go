package platformstate

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

func openTestPool(t *testing.T, schema string) (*Store, func()) {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	settings, err := SettingsFromOS()
	if err != nil {
		t.Fatalf("SettingsFromOS: %v", err)
	}
	ctx := context.Background()
	pool, err := NewPool(ctx, settings, "go-core-postgres-test")
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		pool.Close()
		t.Fatalf("drop schema: %v", err)
	}
	if _, err := Migrate(ctx, pool, MigrateOptions{Schema: schema, DeploymentTargetID: "go-ci-target"}); err != nil {
		pool.Close()
		t.Fatalf("Migrate: %v", err)
	}
	enc, err := secretstore.NewRootKeyEncryptor("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")
	if err != nil {
		pool.Close()
		t.Fatalf("NewRootKeyEncryptor: %v", err)
	}
	store := NewStore(StoreOptions{
		Pool:      pool,
		Schema:    schema,
		Encryptor: enc,
	})
	cleanup := func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
		store.Close()
	}
	return store, cleanup
}

func TestPostgresPlatformStateEndToEnd(t *testing.T) {
	store, cleanup := openTestPool(t, "platform_state_go_test")
	defer cleanup()
	ctx := context.Background()

	watchSub, err := store.Watch(ctx, WatchRequest{
		Aggregate: "gateways",
		Filter:    map[string]any{},
	}, WatchOptions{
		PollInterval: 100 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Watch: %v", err)
	}
	defer watchSub.Close()

	select {
	case ev := <-watchSub.Events:
		if ev.Kind != WatchEventSnapshot {
			t.Fatalf("expected snapshot event, got %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for watch snapshot")
	}

	if err := store.Users.Create(ctx, NewUserRecord{UID: "u-go-1", CreatedAt: int64(1000)}); err != nil {
		t.Fatalf("Users.Create: %v", err)
	}
	if err := store.Users.Admit(ctx, "u-go-1", AdmitUserInput{
		Slug:                  "go-alice",
		Persona:               map[string]any{"name": "Alice"},
		CreatedAt:             int64(1000),
		ProvisioningStartedAt: int64(1001),
	}); err != nil {
		t.Fatalf("Users.Admit: %v", err)
	}
	if err := store.Users.Patch(ctx, "u-go-1", map[string]any{
		"mattermostUserId": "mm-u-1",
		"role":             "user",
	}, nil); err != nil {
		t.Fatalf("Users.Patch: %v", err)
	}
	uBySlug, err := store.Users.FindBySlug(ctx, "go-alice")
	if err != nil || uBySlug == nil || uBySlug.MattermostUserID == nil || *uBySlug.MattermostUserID != "mm-u-1" {
		t.Fatalf("FindBySlug: %+v err=%v", uBySlug, err)
	}
	uByMM, err := store.Users.FindByMattermostUserID(ctx, "mm-u-1")
	if err != nil || uByMM == nil || uByMM.UID != "u-go-1" {
		t.Fatalf("FindByMattermostUserID: %+v err=%v", uByMM, err)
	}

	if err := store.Gateways.CreateRoot(ctx, map[string]any{
		"gatewayId":           "shared-a",
		"createdAt":           int64(1000),
		"createdBy":           "op",
		"updatedAt":           int64(1000),
		"updatedBy":           "op",
		"latestRelease":       1,
		"desiredRelease":      1,
		"desiredStatus":       "running",
		"configSchemaVersion": 1,
		"gatewayClass":        "shared",
		"imageProfile":        "standard",
	}); err != nil {
		t.Fatalf("CreateRoot: %v", err)
	}
	if err := store.Gateways.CreateInitialRelease(ctx, GatewayRelease{
		GatewayID:   "shared-a",
		Release:     1,
		CreatedAt:   1000,
		CreatedBy:   "op",
		PayloadHash: "hash-1",
		Payload:     map[string]any{"v": 1},
	}); err != nil {
		t.Fatalf("CreateInitialRelease: %v", err)
	}
	gwRoot, err := store.Gateways.GetRoot(ctx, "shared-a")
	if err != nil || gwRoot == nil {
		t.Fatalf("GetRoot: %+v err=%v", gwRoot, err)
	}
	if err := store.Gateways.PutTurnCapabilityKey(ctx, "shared-a", "kid-1", "-----BEGIN PUBLIC KEY-----\ntest\n-----END PUBLIC KEY-----", 1005, gwRoot.Revision); err != nil {
		t.Fatalf("PutTurnCapabilityKey: %v", err)
	}
	gotTurnKey, err := store.Gateways.GetTurnCapabilityKey(ctx, "shared-a")
	if err != nil || gotTurnKey == nil || gotTurnKey.KID != "kid-1" || gotTurnKey.UpdatedAt != 1005 {
		t.Fatalf("GetTurnCapabilityKey: %+v err=%v", gotTurnKey, err)
	}
	nextRel, err := store.Gateways.AppendRelease(ctx, AppendGatewayReleaseInput{
		GatewayID:             "shared-a",
		ExpectedLatestRelease: 1,
		CreatedAt:             2000,
		CreatedBy:             "op",
		PayloadHash:           "hash-2",
		Payload:               map[string]any{"v": 2},
		Activate:              true,
		UpdatedBy:             "op",
	})
	if err != nil || nextRel != 2 {
		t.Fatalf("AppendRelease: rel=%d err=%v", nextRel, err)
	}

	select {
	case ev := <-watchSub.Events:
		if ev.Kind != WatchEventChanges || len(ev.Changes) == 0 || ev.Changes[0].Key != "shared-a" {
			t.Fatalf("expected watch change for shared-a, got %+v", ev)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for watch change notification")
	}

	if err := store.Transaction(ctx, TransactionOptions{Label: "assign-user"}, func(tx *Store) error {
		if err := tx.Gateways.CreateAssignment(ctx, GatewayAssignment{
			GatewayID: "shared-a",
			UID:       "u-go-1",
			Slug:      "go-alice",
			Source:    "onboarding",
			State:     "serving",
			Epoch:     1,
			CreatedAt: 2000,
			UpdatedAt: 2000,
		}); err != nil {
			return err
		}
		return tx.Users.SetGatewayMirror(ctx, "u-go-1", map[string]any{
			"gatewayId":         "shared-a",
			"gatewayAssignedAt": int64(2000),
		}, nil)
	}); err != nil {
		t.Fatalf("Transaction assign-user: %v", err)
	}

	if err := store.Secrets.Put(ctx, "u-go-1", UserSecret{
		Kind:          "builder-mattermost",
		SecretID:      "mattermost",
		PersonalToken: "mm-pat-secret-value",
	}); err != nil {
		t.Fatalf("Secrets.Put: %v", err)
	}
	sec, err := store.Secrets.Get(ctx, "u-go-1", "mattermost")
	if err != nil || sec == nil || sec.PersonalToken != "mm-pat-secret-value" {
		t.Fatalf("Secrets.Get: %+v err=%v", sec, err)
	}

	if err := store.Workspaces.Put(ctx, map[string]any{
		"slug":             "go-alice",
		"id":               "ws-1",
		"ownerUid":         "u-go-1",
		"ownerActive":      true,
		"mattermostTeamId": "mm-team-1",
	}); err != nil {
		t.Fatalf("Workspaces.Put: %v", err)
	}
	ws, err := store.Workspaces.FindByMattermostTeamID(ctx, "mm-team-1")
	if err != nil || ws == nil || ws.Slug != "go-alice" {
		t.Fatalf("FindByMattermostTeamID: %+v err=%v", ws, err)
	}

	if err := store.Config.PatchOrchestrator(ctx, map[string]any{"sizingProfiles": map[string]any{"std": map[string]any{"cpu": 2}}}, ""); err != nil {
		t.Fatal(err)
	}
	defaults, err := store.Config.GetOrchestrator(ctx)
	if err != nil || defaults == nil || defaults.SharedGatewayAutoscaling == nil || !defaults.SharedGatewayAutoscaling.Enabled || defaults.SharedGatewayAutoscaling.BuildersPerGateway != 10 {
		t.Fatalf("missing default shared capacity: %+v err=%v", defaults, err)
	}
	if err := store.Config.PatchOrchestrator(ctx, map[string]any{
		"sharedGatewayAutoscaling": map[string]any{"enabled": false, "buildersPerGateway": 8},
	}, defaults.Revision); err != nil {
		t.Fatalf("PatchOrchestrator: %v", err)
	}
	orch, err := store.Config.GetOrchestrator(ctx)
	if err != nil || orch == nil || orch.SharedGatewayAutoscaling == nil || orch.SharedGatewayAutoscaling.Enabled || orch.SharedGatewayAutoscaling.BuildersPerGateway != 8 || orch.SizingProfiles["std"] == nil {
		t.Fatalf("GetOrchestrator: %+v err=%v", orch, err)
	}

	opID, err := store.Journal.EnqueueOperation(ctx, map[string]any{
		"kind":      "add-gateway",
		"status":    "pending",
		"createdBy": "op",
		"createdAt": int64(1000),
		"input":     map[string]any{"gatewayId": "shared-a", "userSlug": "go-alice"},
		"expireAt":  int64(500),
	})
	if err != nil {
		t.Fatalf("EnqueueOperation: %v", err)
	}
	op, err := store.Journal.GetOperation(ctx, opID)
	if err != nil || op == nil || op.Input["userSlug"] != "go-alice" {
		t.Fatalf("GetOperation: %+v err=%v", op, err)
	}

	sweep, err := store.SweepExpired(ctx, 1000, 10)
	if err != nil || sweep.Operations != 1 {
		t.Fatalf("SweepExpired: %+v err=%v", sweep, err)
	}
}

func TestPostgresGatewayDeleteCascadesTurnCapabilityKey(t *testing.T) {
	t.Parallel()
	store, cleanup := openTestPool(t, "platform_state_turn_key_cascade_test")
	defer cleanup()
	ctx := context.Background()

	const gatewayID = "shared-reuse"
	createGateway := func(createdAt int64) string {
		t.Helper()
		if err := store.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId":           gatewayID,
			"createdAt":           createdAt,
			"createdBy":           "op",
			"updatedAt":           createdAt,
			"updatedBy":           "op",
			"latestRelease":       1,
			"desiredRelease":      1,
			"desiredStatus":       "running",
			"configSchemaVersion": 1,
			"gatewayClass":        "shared",
			"imageProfile":        "standard",
		}); err != nil {
			t.Fatalf("CreateRoot(%d): %v", createdAt, err)
		}
		root, err := store.Gateways.GetRoot(ctx, gatewayID)
		if err != nil || root == nil {
			t.Fatalf("GetRoot(%d): %+v err=%v", createdAt, root, err)
		}
		return root.Revision
	}

	var malformed *MalformedRecordError
	if err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-orphan", "pem", 900, ""); !errors.As(err, &malformed) {
		t.Fatalf("expected MalformedRecordError without a gateway revision, got %v", err)
	}
	err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-orphan", "-----BEGIN PUBLIC KEY-----\norphan\n-----END PUBLIC KEY-----", 900, "1")
	var missing *MissingRecordError
	if !errors.As(err, &missing) {
		t.Fatalf("expected MissingRecordError inserting key without gateway row, got %v", err)
	}

	oldRev := createGateway(1000)
	if err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-old", "-----BEGIN PUBLIC KEY-----\nold\n-----END PUBLIC KEY-----", 1005, oldRev); err != nil {
		t.Fatalf("PutTurnCapabilityKey(old): %v", err)
	}
	got, err := store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil || got == nil || got.KID != "kid-old" {
		t.Fatalf("GetTurnCapabilityKey(old) = %+v, err=%v", got, err)
	}

	if err := store.Gateways.DeleteRoot(ctx, gatewayID, nil); err != nil {
		t.Fatalf("DeleteRoot: %v", err)
	}
	got, err = store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil || got != nil {
		t.Fatalf("expected turn capability key to cascade-delete with gateway, got %+v err=%v", got, err)
	}

	newRev := createGateway(2000)
	if newRev == oldRev {
		t.Fatalf("expected distinct gateway revision after recreate, both were %q", newRev)
	}
	got, err = store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil || got != nil {
		t.Fatalf("expected reused gateway ID to start without predecessor key, got %+v err=%v", got, err)
	}

	// Delayed publication carrying the predecessor gateway's revision must be rejected.
	err = store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-old-delayed", "-----BEGIN PUBLIC KEY-----\ndelayed\n-----END PUBLIC KEY-----", 2001, oldRev)
	var fenceErr *FenceMismatchError
	if !errors.As(err, &fenceErr) || fenceErr.Fence != "revision" || fenceErr.Expected != oldRev || fenceErr.Actual != newRev {
		t.Fatalf("expected FenceMismatchError on delayed predecessor publication, got %v", err)
	}
	got, err = store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil || got != nil {
		t.Fatalf("expected replacement gateway to remain without key after rejected delayed write, got %+v err=%v", got, err)
	}

	if err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-new", "-----BEGIN PUBLIC KEY-----\nnew\n-----END PUBLIC KEY-----", 2005, newRev); err != nil {
		t.Fatalf("PutTurnCapabilityKey(new): %v", err)
	}
	got, err = store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil || got == nil || got.KID != "kid-new" {
		t.Fatalf("GetTurnCapabilityKey(new) = %+v, err=%v", got, err)
	}

	// Key rotation under the same gateway revision advances updatedAt and rejects older replays.
	if err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-rotated", "-----BEGIN PUBLIC KEY-----\nrotated\n-----END PUBLIC KEY-----", 3000, newRev); err != nil {
		t.Fatalf("PutTurnCapabilityKey(rotated): %v", err)
	}
	var staleErr *FenceMismatchError
	if err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-new", "-----BEGIN PUBLIC KEY-----\nnew\n-----END PUBLIC KEY-----", 2005, newRev); !errors.As(err, &staleErr) || staleErr.Fence != "updatedAt" || staleErr.Expected != int64(2005) || staleErr.Actual != int64(3000) {
		t.Fatalf("expected FenceMismatchError(updatedAt) replaying older key after rotation, got %v", err)
	}
	if err := store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "kid-rotated", "-----BEGIN PUBLIC KEY-----\nrotated\n-----END PUBLIC KEY-----", 2500, newRev); err != nil {
		t.Fatalf("expected idempotent replay of identical rotated key to succeed, got %v", err)
	}
	got, err = store.Gateways.GetTurnCapabilityKey(ctx, gatewayID)
	if err != nil || got == nil || got.KID != "kid-rotated" || got.UpdatedAt != 3000 {
		t.Fatalf("GetTurnCapabilityKey(after replay) = %+v, err=%v", got, err)
	}
}

func TestPostgresTurnCapabilityKeyWritesRace(t *testing.T) {
	t.Parallel()
	const gatewayID = "shared-race"
	// Each case leaves the repository's write waiting for a key the holder owns.
	race := func(t *testing.T, schema, hold string, updatedAt int64) (store *Store, holder pgx.Tx, written chan error) {
		t.Helper()
		store, cleanup := openTestPool(t, schema)
		t.Cleanup(cleanup)
		ctx := t.Context()
		if err := store.Gateways.CreateRoot(ctx, map[string]any{
			"gatewayId": gatewayID, "createdAt": int64(1000), "createdBy": "op", "updatedAt": int64(1000), "updatedBy": "op",
			"latestRelease": 1, "desiredRelease": 1, "desiredStatus": "running",
			"configSchemaVersion": 1, "gatewayClass": "shared", "imageProfile": "standard",
		}); err != nil {
			t.Fatal(err)
		}
		root, err := store.Gateways.GetRoot(ctx, gatewayID)
		if err != nil || root == nil {
			t.Fatal(root, err)
		}
		holder, err = store.Pool().Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = holder.Rollback(context.Background()) })
		if _, err := holder.Exec(ctx, Qualify(hold, schema)); err != nil {
			t.Fatal(err)
		}
		written = make(chan error, 1)
		go func() {
			written <- store.Gateways.PutTurnCapabilityKey(ctx, gatewayID, "second", "pem-2", updatedAt, root.Revision)
		}()
		deadline := time.Now().Add(20 * time.Second)
		for waiting := 0; waiting == 0; time.Sleep(5 * time.Millisecond) {
			if err := store.Pool().QueryRow(ctx, "SELECT count(*) FROM pg_stat_activity WHERE wait_event_type = 'Lock' AND query LIKE '%'||$1||'%'", schema).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if time.Now().After(deadline) {
				t.Fatal("the key write never waited")
			}
		}
		return store, holder, written
	}
	const insertFirst = `INSERT INTO $schema.gateway_turn_capability_keys (gateway_id, kid, public_key_pem, updated_at) VALUES ('shared-race', 'first', 'pem-1', 5000)`

	t.Run("the gateway cannot change during a key write", func(t *testing.T) {
		t.Parallel()
		// The write has read the gateway but not yet stored a key that
		// would hold it through the foreign key.
		store, holder, written := race(t, "platform_state_turn_key_lock_test", "LOCK TABLE $schema.gateway_turn_capability_keys IN ACCESS EXCLUSIVE MODE", 6000)
		if _, err := store.Pool().Exec(t.Context(), Qualify("SELECT 1 FROM $schema.gateways FOR NO KEY UPDATE NOWAIT", store.Schema())); SQLState(err) != "55P03" {
			t.Errorf("the gateway was free during a key write: %v", err)
		}
		if err := holder.Rollback(t.Context()); err != nil {
			t.Fatal(err)
		}
		if err := <-written; err != nil {
			t.Fatal(err)
		}
	})
	t.Run("an older first key does not replace a newer one", func(t *testing.T) {
		t.Parallel()
		store, holder, written := race(t, "platform_state_turn_key_first_test", insertFirst, 4000)
		if err := holder.Commit(t.Context()); err != nil {
			t.Fatal(err)
		}
		var stale *FenceMismatchError
		if err := <-written; !errors.As(err, &stale) || stale.Fence != "updatedAt" {
			t.Errorf("expected FenceMismatchError(updatedAt), got %v", err)
		}
		if got, err := store.Gateways.GetTurnCapabilityKey(t.Context(), gatewayID); err != nil || got == nil || got.KID != "first" || got.UpdatedAt != 5000 {
			t.Fatalf("stored key = %+v, err=%v", got, err)
		}
	})
}
