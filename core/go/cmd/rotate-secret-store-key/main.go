// Command rotate-secret-store-key re-encrypts the selected deployment's PostgreSQL secret store.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/secretstore"
)

func main() {
	if err := run(context.Background(), os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) != 1 || args[0] != "--apply" {
		return errors.New("usage: npm run rotate-secret-store-key -- --apply")
	}
	if backend, set := os.LookupEnv("SECRET_STORE_BACKEND"); set && backend != "postgres" {
		return errors.New("key rotation requires the PostgreSQL secret store")
	}
	for _, name := range []string{"DEPLOYMENT_TARGET_ID", "SECRET_STORE_ROOT_KEY", "SECRET_STORE_PREVIOUS_ROOT_KEY"} {
		if os.Getenv(name) == "" {
			return fmt.Errorf("%s is required", name)
		}
	}
	keys, err := secretstore.NewKeyRing(os.Getenv("SECRET_STORE_ROOT_KEY"), os.Getenv("SECRET_STORE_PREVIOUS_ROOT_KEY"))
	if err != nil {
		return err
	}
	// Operator commands must use the selected platform settings even when the
	// calling shell also has a test DSN.
	env := map[string]string{}
	for _, pair := range os.Environ() {
		if strings.HasPrefix(pair, "PLATFORM_DB_") {
			name, value, _ := strings.Cut(pair, "=")
			env[name] = value
		}
	}
	settings, err := platformstate.SettingsFromEnv(env)
	if err != nil {
		return err
	}
	pool, err := platformstate.NewPool(ctx, settings, "runtime-secret-store")
	if err != nil {
		return err
	}
	defer pool.Close()
	return rotate(ctx, pool, platformstate.DefaultSchema, os.Getenv("DEPLOYMENT_TARGET_ID"), keys, out)
}

func rotate(ctx context.Context, pool *pgxpool.Pool, schema, target string, keys *secretstore.KeyRing, out io.Writer) error {
	if err := platformstate.AssertDeploymentTarget(ctx, pool, target, schema); err != nil {
		return err
	}
	count, err := secretstore.NewPostgresSecretStore(pool, keys, schema).Rotate(ctx)
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		TargetID string `json:"targetId"`
		Rotated  int    `json:"rotated"`
	}{target, count})
}
