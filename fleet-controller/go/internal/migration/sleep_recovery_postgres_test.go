package migration

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresBuilderSourcePoolCapacity(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}
	settings, err := platformstate.SettingsFromEnv(map[string]string{"OCTOGEE_TEST_POSTGRES_DSN": dsn})
	if err != nil {
		t.Fatal(err)
	}
	settings.PoolMax = 2
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, err := platformstate.NewPool(ctx, settings, "builder-pool-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	w := TransferWorker{DB: platformstate.NewStore(platformstate.StoreOptions{Pool: pool})}
	err = withBuilderSource(ctx, w, HandoffRequest{UID: "one"}, func(ctx context.Context) error {
		// The outer worker still needs a connection to commit the restore.
		other := withBuilderSource(ctx, w, HandoffRequest{UID: "two"}, func(context.Context) error {
			return errors.New("last connection reserved by a second lock holder")
		})
		if !errors.Is(other, ErrWakePending) {
			return other
		}
		return pool.Ping(ctx)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := withBuilderSource(ctx, w, HandoffRequest{UID: "two"}, pool.Ping); err != nil {
		t.Fatal(err)
	}
}
