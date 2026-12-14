package artifacts

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPostgresPendingDeletionExcludesArtifactClaims(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	check(err)
	pool, err := platformstate.NewPool(ctx, settings, "artifact-claims")
	check(err)
	defer pool.Close()
	schema := fmt.Sprintf("claim_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	check(err)
	defer func() { _, err := pool.Exec(ctx, "DROP SCHEMA "+schema+" CASCADE"); check(err) }()
	store := NewPostgresArtifactJobStore(pool, schema)
	for _, uid := range []string{"u1", "u10"} {
		_, err := store.CreateIfAbsent(ctx, ArtifactJob{ArtifactID: uid, OwnerUID: uid, WorkspaceSlug: "shared", WorkspaceOwnerUID: "owner", Status: "queued", CreatedAt: "1", UpdatedAt: "1"})
		check(err)
	}
	eligible := func(want ...string) {
		t.Helper()
		ids, err := store.FindClaimable(ctx, "2", 2)
		check(err)
		if !slices.Equal(ids, want) {
			t.Fatalf("claimable %q, want %q", ids, want)
		}
	}
	eligible("u1", "u10")
	_, err = pool.Exec(ctx, `INSERT INTO `+store.deletionTable()+`(deletion_id,version,uid,status,requested_by,requested_at,erase_after,erasure_operation_id,suspension_operation_id)
 VALUES ('d',1,'u1','suspending','operator',1,2,'erase','suspend')`)
	check(err)
	eligible("u10")
	claim := func(j *ArtifactJob) (ArtifactJob, error) {
		next := *j
		next.Status = "processing"
		next.Attempt++
		next.Lease = &ArtifactLease{ExpiresAt: "1"}
		return next, nil
	}
	if _, err := store.Transact(ctx, "u1", claim); !errors.Is(err, errNotClaimable) {
		t.Fatalf("claim after suspension: %v", err)
	}
	_, err = store.Transact(ctx, "u10", claim)
	check(err)
	eligible("u10")
	_, err = pool.Exec(ctx, "UPDATE "+store.deletionTable()+" SET status='verified'")
	check(err)
	eligible("u1", "u10")
}
