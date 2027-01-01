package store_test

import (
	"context"
	"crypto/rand"
	"errors"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/apierr"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/config"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/hosts"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/logger"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/metrics"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/resources"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/store"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/types"
	"github.com/octogee-ai/octogee-cloud/provisioning-service/go/internal/worker"
)

func dbSettingsFromTestDSN(t *testing.T, rawDSN string) config.DatabaseSettings {
	t.Helper()
	parsed, err := url.Parse(rawDSN)
	if err != nil {
		t.Fatalf("parse OCTOGEE_TEST_POSTGRES_DSN: %v", err)
	}
	host := parsed.Query().Get("host")
	if host == "" {
		host = parsed.Hostname()
	}
	port := 5432
	if parsed.Port() != "" {
		port, _ = strconv.Atoi(parsed.Port())
	}
	pw, _ := parsed.User.Password()
	if pw == "" {
		pw = "unused"
	}
	return config.DatabaseSettings{
		Host:     host,
		Port:     port,
		Database: parsed.Path[1:],
		User:     parsed.User.Username(),
		Password: pw,
		SSLMode:  config.SSLModeDisable,
		PoolMax:  10,
	}
}

func TestPostgresIntegrationLifecycle(t *testing.T) {
	dsn := os.Getenv("OCTOGEE_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("OCTOGEE_TEST_POSTGRES_DSN not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	settings := dbSettingsFromTestDSN(t, dsn)
	log := logger.NewWithWriters("test", logger.LevelError, os.Stdout, os.Stderr)
	db, err := store.OpenDatabase(ctx, settings, "go_integration_test", log)
	if err != nil {
		t.Fatalf("OpenDatabase failed: %v", err)
	}
	defer db.Close()

	_, _ = db.Pool.Exec(ctx, `DROP SCHEMA IF EXISTS "go_integration_test" CASCADE`)
	from, to, err := db.Migrate(ctx)
	if err != nil || from != 0 || to != 6 {
		t.Fatalf("Migrate failed: from=%d to=%d err=%v", from, to, err)
	}
	defer func() {
		_, _ = db.Pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS "go_integration_test" CASCADE`)
	}()

	// Return to the version 5 shape, with a tombstone that release wrote.
	if _, err := db.Pool.Exec(ctx, `ALTER TABLE "go_integration_test"."deleted_sources" DROP COLUMN deleted_at;
		INSERT INTO "go_integration_test"."deleted_sources" (uid, source_revision) VALUES ('u-old', 7);
		UPDATE "go_integration_test"."schema_version" SET version = 5`); err != nil {
		t.Fatal(err)
	}
	if from, to, err := db.Migrate(ctx); err != nil || from != 5 || to != 6 {
		t.Fatalf("Migrate failed: from=%d to=%d err=%v", from, to, err)
	}
	var tombstones, indexes int
	if err := db.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM "go_integration_test"."deleted_sources" WHERE uid = 'u-old' AND source_revision = 7 AND deleted_at <= now()),
		(SELECT count(*) FROM pg_indexes WHERE schemaname = 'go_integration_test' AND indexname = 'deleted_sources_deleted_at')`).Scan(&tombstones, &indexes); err != nil || tombstones != 1 || indexes != 1 {
		t.Fatalf("after migration: tombstones=%d indexes=%d err=%v", tombstones, indexes, err)
	}

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	credStore, err := store.NewPostgresCredentialStore(db, key)
	if err != nil {
		t.Fatal(err)
	}
	provStore := store.NewProvisioningStore(db, time.Hour)
	queue := worker.NewWorkQueue(db, worker.QueueOptions{Holder: "replica-test", Log: log})
	notifier := store.NewChangeNotifier(db, log)
	if err := notifier.Start(ctx); err != nil {
		t.Fatalf("ChangeNotifier.Start failed: %v", err)
	}
	defer notifier.Stop()

	spec := types.UserProvisioningSpec{
		Slug:        "lin",
		DisplayName: types.DisplayName{First: "Lin", Last: "Wu"},
		Email:       "lin@example.com",
		Chat:        types.ChatSpec{TeamDisplayName: "Lin", DefaultAgent: types.DefaultAgentSpec{Enabled: true}},
		Git:         types.GitSpec{Repositories: []string{"workspace"}, SystemConfigRepository: true},
		AgentIDs:    []string{"main"},
	}

	outcome, created, err := provStore.Put(ctx, "u1", spec, 1, nil)
	if err != nil || outcome != "created" || created.Generation != 1 {
		t.Fatalf("Put failed: outcome=%s err=%v", outcome, err)
	}

	claims, err := queue.Claim(ctx, 4)
	if err != nil || len(claims) != 1 || claims[0].UID != "u1" {
		t.Fatalf("Claim failed: %+v err=%v", claims, err)
	}

	chat := hosts.NewFakeChatHost()
	git := hosts.NewFakeGitHost()
	m := metrics.New()
	res, err := worker.RunAttempt(worker.AttemptDependencies{
		DB: db, Queue: queue, Credentials: credStore, Chat: chat, Git: git, Metrics: m, Log: log,
	}, claims[0])
	if err != nil || res.State != "idle" {
		t.Fatalf("RunAttempt failed: %+v err=%v", res, err)
	}

	cred, err := credStore.Read(ctx, "u1", "user-chat-token")
	if err != nil || cred == nil || cred.Value == "" {
		t.Fatalf("expected issued user-chat-token, got %+v err=%v", cred, err)
	}

	holder, _ := resources.ParseGitKeyHolder("gw-1/pod-a")
	pubKey := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA gw-1"
	kOutcome, _, err := provStore.PutGitKey(ctx, "u1", holder, types.GitKeySpec{PublicKey: pubKey})
	if err != nil || kOutcome != "created" {
		t.Fatalf("PutGitKey failed: %s err=%v", kOutcome, err)
	}

	list, err := provStore.List(ctx, types.UserProvisioningListQuery{Limit: 10})
	if err != nil || len(list.Items) != 1 {
		t.Fatalf("List failed: %+v err=%v", list, err)
	}

	// Regression: deleting a user at revision 7, aging deleted_at well past change_log retention, and running
	// PruneChangeLog MUST preserve the deleted_sources tombstone so a stale/replayed lower-revision Put is still rejected!
	erasedSpec := types.UserProvisioningSpec{
		Slug:        "erased",
		DisplayName: types.DisplayName{First: "Erased", Last: "User"},
		Email:       "erased@example.com",
		Chat:        types.ChatSpec{TeamDisplayName: "Erased"},
	}
	if _, _, err := provStore.Put(ctx, "u-erased", erasedSpec, 7, nil); err != nil {
		t.Fatalf("Put u-erased rev 7 failed: %v", err)
	}
	if err := provStore.Delete(ctx, "u-erased", 7); err != nil {
		t.Fatalf("Delete u-erased rev 7 failed: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE "go_integration_test"."deleted_sources" SET deleted_at = now() - interval '365 days' WHERE uid = 'u-erased'`); err != nil {
		t.Fatalf("age deleted_sources failed: %v", err)
	}
	if _, err := db.Pool.Exec(ctx, `UPDATE "go_integration_test"."version_log" SET written_at = now() - interval '48 hours'`); err != nil {
		t.Fatalf("age version_log failed: %v", err)
	}
	if pruned, err := provStore.PruneChangeLog(ctx); err != nil || pruned == 0 {
		t.Fatalf("PruneChangeLog failed: pruned=%d err=%v", pruned, err)
	}
	if pruned, err := provStore.PruneChangeLog(ctx); err != nil || pruned != 0 {
		t.Fatalf("PruneChangeLog with nothing to prune: pruned=%d err=%v", pruned, err)
	}
	for _, staleRev := range []int64{6, 7} {
		_, _, err := provStore.Put(ctx, "u-erased", erasedSpec, staleRev, nil)
		var apiErr *apierr.APIError
		if !errors.As(err, &apiErr) || apiErr.Status != 409 || apiErr.Code != "stale-source-revision" {
			t.Fatalf("expected 409 stale-source-revision for u-erased rev %d after PruneChangeLog, got %v", staleRev, err)
		}
	}

	if err := provStore.Delete(ctx, "u-unseen", 3); err != nil {
		t.Fatalf("deleting a user that was never stored: %v", err)
	}
	var announced int
	if err := db.Pool.QueryRow(ctx, `SELECT count(*) FROM "go_integration_test"."deletions" WHERE uid = 'u-unseen'`).Scan(&announced); err != nil || announced != 0 {
		t.Fatalf("deleting a user that was never stored announced %d deletions, err=%v", announced, err)
	}
	var late *apierr.APIError
	if _, _, err := provStore.Put(ctx, "u-unseen", erasedSpec, 2, nil); !errors.As(err, &late) || late.Status != 409 || late.Code != "stale-source-revision" {
		t.Fatalf("a create older than the deletion returned %v, want 409 stale-source-revision", err)
	}
}
