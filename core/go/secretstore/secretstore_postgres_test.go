package secretstore_test

import (
	"context"
	"os"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

const (
	pgGoldenB64Key       = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8="
	pgGoldenPrevB64Key   = "HyAeHRwbGhoZGBcWFRQTEhEQDw4NDAsKCQgHBgUEAwI="
	pgGoldenKeyID        = "630dcd2966c4336691125448bbb25b4ff412a49c732db2c8abc1b8581bd710dd"
	pgGoldenNodeCipherV1 = "aes256gcm:v1:oKGio6SlpqeoqaqriRFJ3h4rDnTIEZH20J8rh506EkworiCFQAHl/ncbs61SgHtm98UxBfNgBLxOh1d3sxoymo0YcU5s/3b7fVf1yGVm"
)

func TestPostgresSecretStoreEndToEnd(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	ctx := context.Background()
	settings, err := platformstate.SettingsFromOS()
	if err != nil {
		t.Fatalf("SettingsFromOS: %v", err)
	}
	pool, err := platformstate.NewPool(ctx, settings, "go-secretstore-test")
	if err != nil {
		t.Fatalf("NewPool: %v", err)
	}
	defer pool.Close()

	const schema = "secret_store_go_test"
	if _, err := pool.Exec(ctx, "DROP SCHEMA IF EXISTS "+schema+" CASCADE"); err != nil {
		t.Fatalf("drop schema: %v", err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), "DROP SCHEMA IF EXISTS "+schema+" CASCADE")
	}()
	if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema}); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	ring1, err := secretstore.NewKeyRing(pgGoldenB64Key)
	if err != nil {
		t.Fatal(err)
	}
	store1 := secretstore.NewPostgresSecretStore(pool, ring1, schema)

	if _, err := pool.Exec(ctx, "INSERT INTO "+schema+".runtime_secret_key (key_id) VALUES ($1) ON CONFLICT DO NOTHING", pgGoldenKeyID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO "+schema+".runtime_secrets (name, labels, last_version) VALUES ('db-pass', '{\"origin\":\"node\"}'::jsonb, 1)"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "INSERT INTO "+schema+".runtime_secret_versions (name, version, key_id, ciphertext) VALUES ('db-pass', 1, $1, $2)", pgGoldenKeyID, pgGoldenNodeCipherV1); err != nil {
		t.Fatal(err)
	}

	val, labels, err := store1.ReadSecretWithLabels(ctx, "db-pass", "latest")
	if err != nil || val != "s3cr3t-v1" || labels["origin"] != "node" {
		t.Fatalf("ReadSecretWithLabels node vector: val=%q labels=%v err=%v", val, labels, err)
	}

	for i := 1; i <= 7; i++ {
		if _, err := store1.WriteSecret(ctx, secretstore.SecretWrite{
			Name:   "rotating-sec",
			Value:  "val-" + string(rune('0'+i)),
			Labels: map[string]string{"step": "yes"},
		}); err != nil {
			t.Fatalf("WriteSecret %d: %v", i, err)
		}
	}
	exists, err := store1.SecretExists(ctx, "rotating-sec")
	if err != nil || !exists {
		t.Fatalf("SecretExists: %v err=%v", exists, err)
	}
	if _, err := store1.ReadSecret(ctx, "rotating-sec", "1"); !secretstore.IsSecretNotFound(err) {
		t.Fatalf("expected pruned version 1 to return SecretNotFoundError, got %v", err)
	}
	latestVal, err := store1.ReadSecret(ctx, "rotating-sec", "latest")
	if err != nil || latestVal != "val-7" {
		t.Fatalf("ReadSecret latest: %q err=%v", latestVal, err)
	}

	subRes, err := store1.AddSecretVersionKeepingLatest(ctx, "rotating-sec", "val-8")
	if err != nil || !subRes.OK || !subRes.Changed || subRes.Destroyed < 1 {
		t.Fatalf("AddSecretVersionKeepingLatest: %+v err=%v", subRes, err)
	}

	ring2, err := secretstore.NewKeyRing(pgGoldenPrevB64Key, pgGoldenB64Key)
	if err != nil {
		t.Fatal(err)
	}
	store2 := secretstore.NewPostgresSecretStore(pool, ring2, schema)
	rotated, err := store2.Rotate(ctx)
	if err != nil || rotated == 0 {
		t.Fatalf("Rotate: rotated=%d err=%v", rotated, err)
	}

	ringNewOnly, err := secretstore.NewKeyRing(pgGoldenPrevB64Key)
	if err != nil {
		t.Fatal(err)
	}
	storeNewOnly := secretstore.NewPostgresSecretStore(pool, ringNewOnly, schema)
	if v, err := storeNewOnly.ReadSecret(ctx, "db-pass", "latest"); err != nil || v != "s3cr3t-v1" {
		t.Fatalf("ReadSecret after rotation: %q err=%v", v, err)
	}

	gwSec, created, err := storeNewOnly.ProvisionGatewayAuthSecret(ctx, "gw-1", "sa@example.iam.gserviceaccount.com")
	if err != nil || !created || gwSec != "secrets/gateway-auth-token-gw-1" {
		t.Fatalf("ProvisionGatewayAuthSecret: %q created=%v err=%v", gwSec, created, err)
	}
	disabled, err := storeNewOnly.ArchiveSecret(ctx, "db-pass")
	if err != nil || disabled != 1 {
		t.Fatalf("ArchiveSecret: disabled=%d err=%v", disabled, err)
	}
	deleted, err := storeNewOnly.DeleteSecret(ctx, "db-pass")
	if err != nil || !deleted {
		t.Fatalf("DeleteSecret: deleted=%v err=%v", deleted, err)
	}
}
