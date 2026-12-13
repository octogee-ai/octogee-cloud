package store_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/url"
	"os"
	"strconv"
	"testing"
	"time"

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
	if err != nil || from != 0 || to != 5 {
		t.Fatalf("Migrate failed: from=%d to=%d err=%v", from, to, err)
	}
	defer func() {
		_, _ = db.Pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS "go_integration_test" CASCADE`)
	}()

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
	rawSpec, _ := json.Marshal(list.Items[0])
	if len(rawSpec) == 0 {
		t.Fatalf("empty JSON")
	}
}
