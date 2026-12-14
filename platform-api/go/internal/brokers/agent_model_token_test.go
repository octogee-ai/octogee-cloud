package brokers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
)

type statementCounter struct {
	statements atomic.Int64
	rows       atomic.Int64
}

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}

func (c *statementCounter) TraceQueryEnd(_ context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	c.statements.Add(1)
	if data.CommandTag.Select() {
		c.rows.Add(data.CommandTag.RowsAffected())
	}
}

func TestPostgresAgentModelTokenResolution(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	settings, err := platformstate.SettingsFromOS()
	must(err)
	cfg, err := settings.PoolConfig("go-agent-model-token-test")
	must(err)
	counter := &statementCounter{}
	cfg.ConnConfig.Tracer = counter
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	must(err)
	defer pool.Close()
	schema := fmt.Sprintf("agent_model_token_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	must(err)
	defer func() { _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); must(err) }()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	tokens := &PlatformStateTokenStore{Store: db}

	now := time.UnixMilli(1_700_000_000_000)
	day := int64(86400)
	seed := func(gatewayID string, issuedAt time.Time) string {
		issued, err := tokens.IssueToken(ctx, IssueModelTokenInput{
			GatewayID: gatewayID, OwnerUID: "u1", Provider: "anthropic", Purpose: "model",
			SecretName: "agent-model-token-" + gatewayID, PointerKey: "agent-model-token:" + gatewayID,
			PreservePreviousOnReissue: true, TTLSeconds: &day, NowMs: issuedAt.UnixMilli(),
		})
		must(err)
		return issued.Record.TokenHash
	}
	expiredElsewhere := seed("gw2", now.Add(-48*time.Hour))
	liveElsewhere := seed("gw2", now.Add(-time.Hour))

	slug := "alice"
	assignedAt := int64(1000)
	user := &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1", GatewayAssignedAt: &assignedAt}, OpenClaw: platformstate.UserOpenClawState{Status: "complete", AgentID: "octogee-alice-coach"}}
	handler := NewByokBrokerHandler(ByokBrokerDeps{
		Store:      &mockBrokerAllStore{users: map[string]*platformstate.PlatformUserRecord{"u1": user}, roots: map[string]*platformstate.GatewayRoot{}},
		TokenStore: tokens,
		Now:        func() time.Time { return now },
	})
	gwCtx := middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-aa", PodUID: "p1"})
	resolve := func() (string, int64, int64) {
		t.Helper()
		statements, rows := counter.statements.Load(), counter.rows.Load()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-model-token", strings.NewReader(`{"agentId":"octogee-alice-coach","provider":"anthropic","purpose":"chat"}`)).WithContext(gwCtx))
		if rec.Code != http.StatusOK {
			t.Fatalf("agent-model-token: %d %s", rec.Code, rec.Body.String())
		}
		var body struct {
			Value string `json:"value"`
		}
		must(json.Unmarshal(rec.Body.Bytes(), &body))
		return body.Value, counter.statements.Load() - statements, counter.rows.Load() - rows
	}
	countTokens := func(gatewayID string) int {
		t.Helper()
		var n int
		must(pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".model_broker_tokens WHERE gateway_id = $1", gatewayID).Scan(&n))
		return n
	}
	revoked := func(tokenHash string) bool {
		t.Helper()
		var r bool
		must(pool.QueryRow(ctx, "SELECT revoked FROM "+schema+".model_broker_tokens WHERE token_hash = $1", tokenHash).Scan(&r))
		return r
	}

	first, firstStatements, firstRows := resolve()
	t.Logf("first resolution: %d statements, %d rows read", firstStatements, firstRows)
	if firstRows != 0 {
		t.Errorf("first resolution read %d rows, want 0", firstRows)
	}
	for i := 2; i <= 20; i++ {
		value, statements, rows := resolve()
		if value != first || statements != 0 || rows != 0 {
			t.Fatalf("resolution %d: same token %v, %d statements, %d rows read; want the cached token and no statements", i, value == first, statements, rows)
		}
	}
	if n := countTokens("gw1"); n != 1 {
		t.Fatalf("gw1 holds %d tokens after 20 resolutions, want 1", n)
	}
	if !revoked(liveElsewhere) {
		t.Fatal("the owner's live token on gw2 was not revoked")
	}
	if revoked(expiredElsewhere) {
		t.Fatal("the owner's expired token on gw2 was rewritten")
	}

	now = now.Add(61 * time.Second)
	if value, _, _ := resolve(); value == first {
		t.Fatal("resolution after the cache window reused the first token")
	}
	if n := countTokens("gw1"); n != 2 {
		t.Fatalf("gw1 holds %d tokens after the cache window, want 2", n)
	}
}

func TestAgentTokenCoordinatorCachesOnlyUnexpiredSuccesses(t *testing.T) {
	now := time.UnixMilli(1_700_000_000_000)
	coord := &agentTokenCoordinator{now: func() time.Time { return now }}
	calls := 0
	issue := func(err error, expiresAt int64) func() (map[string]any, error) {
		return func() (map[string]any, error) {
			calls++
			if err != nil {
				return nil, err
			}
			return map[string]any{"value": fmt.Sprint(calls), "expiresAt": &expiresAt}, nil
		}
	}
	if _, err := coord.run("failed", issue(context.Canceled, 0)); err == nil {
		t.Fatal("want the issue error")
	}
	if res, err := coord.run("failed", issue(nil, now.Add(time.Hour).UnixMilli())); err != nil || res["value"] != "2" {
		t.Fatalf("a failed issue was cached: %v %v", res, err)
	}
	coord.run("short", issue(nil, now.Add(30*time.Second).UnixMilli()))
	now = now.Add(29 * time.Second)
	if res, _ := coord.run("short", issue(nil, now.Add(time.Hour).UnixMilli())); res["value"] != "4" {
		t.Fatalf("a token within a second of expiry was served from cache: %v", res)
	}
}
