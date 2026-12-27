package brokers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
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

func openBrokerTestStore(t *testing.T, tracer pgx.QueryTracer) (*pgxpool.Pool, *platformstate.Store, string) {
	t.Helper()
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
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
	cfg.ConnConfig.Tracer = tracer
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	must(err)
	schema := fmt.Sprintf("agent_model_token_test_%d", time.Now().UnixNano())
	_, err = platformstate.Migrate(t.Context(), pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"})
	must(err)
	t.Cleanup(func() {
		_, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		pool.Close()
		must(err)
	})
	return pool, platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema}), schema
}

func TestPostgresAgentModelTokenResolution(t *testing.T) {
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	counter := &statementCounter{}
	pool, db, schema := openBrokerTestStore(t, counter)
	tokens := &PlatformStateTokenStore{Store: db}

	now := time.UnixMilli(1_700_000_000_000)
	day := int64(86400)
	seed := func(gatewayID string, issuedAt time.Time) string {
		issued, err := tokens.IssueToken(ctx, IssueModelTokenInput{
			GatewayID: gatewayID, OwnerUID: "u1", Provider: "anthropic", Purpose: "model",
			SecretName: agentCredentialSecretName(gatewayID, "u1", "anthropic", "model"),
			TTLSeconds: &day, NowMs: issuedAt.UnixMilli(),
		})
		must(err)
		return issued.Record.TokenHash
	}
	expiredElsewhere := seed("gw2", now.Add(-48*time.Hour))
	liveElsewhere := seed("gw2", now.Add(-time.Hour))
	expiredHere := seed("gw1", now.Add(-25*time.Hour))
	otherProcess := seed("gw1", now.Add(-time.Hour))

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
	exists := func(tokenHash string) bool {
		t.Helper()
		var n int
		must(pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".model_broker_tokens WHERE token_hash = $1", tokenHash).Scan(&n))
		return n == 1
	}
	validForBroker := func(tokenHash string) bool {
		t.Helper()
		var n int
		must(pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".model_broker_tokens WHERE token_hash = $1 AND NOT revoked AND (expires_at IS NULL OR expires_at > $2)", tokenHash, now.UnixMilli()).Scan(&n))
		return n == 1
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
	if n := countTokens("gw1"); n != 2 {
		t.Fatalf("gw1 holds %d tokens after 20 resolutions, want the issued one and the other process's", n)
	}
	if !revoked(liveElsewhere) {
		t.Fatal("the owner's live token on gw2 was not revoked")
	}
	if exists(expiredElsewhere) || exists(expiredHere) {
		t.Fatal("the owner's expired tokens were kept")
	}
	if !validForBroker(otherProcess) {
		t.Fatal("issuing removed or invalidated a live token of the same owner and gateway")
	}

	now = now.Add(61 * time.Second)
	if value, _, _ := resolve(); value == first {
		t.Fatal("resolution after the cache window reused the first token")
	}
	if n := countTokens("gw1"); n != 3 {
		t.Fatalf("gw1 holds %d tokens after the cache window, want 3", n)
	}

	for i := 1; i <= 20; i++ {
		now = now.Add(25 * time.Hour)
		_, statements, _ := resolve()
		if statements != 5 {
			t.Fatalf("issue %d ran %d statements, want 5", i, statements)
		}
		if n := countTokens("gw1") + countTokens("gw2"); n != 1 {
			t.Fatalf("after issue %d a day apart the owner holds %d tokens, want 1", i, n)
		}
	}
}

func TestPostgresAgentModelTokensForEveryAgentOfOneUser(t *testing.T) {
	_, db, _ := openBrokerTestStore(t, nil)
	ctx := t.Context()
	tokens := &PlatformStateTokenStore{Store: db}
	now := time.UnixMilli(1_700_000_000_000)
	expired := int64(60)
	for i := range 40 {
		if _, err := tokens.IssueToken(ctx, IssueModelTokenInput{GatewayID: "gw2", OwnerUID: "u1", Provider: "anthropic", Purpose: "model",
			SecretName: fmt.Sprintf("old-%d", i), TTLSeconds: &expired, NowMs: now.Add(-time.Hour).UnixMilli()}); err != nil {
			t.Fatal(err)
		}
	}
	agents := []string{"octogee-alice-coach"}
	for i := range 21 {
		agents = append(agents, fmt.Sprintf("octogee-alice-proj-p%d-coach", i))
	}
	slug, assignedAt := "alice", int64(1000)
	user := &platformstate.PlatformUserRecord{UID: "u1", Slug: &slug, Gateway: &platformstate.IsolatedGatewayMirror{GatewayID: "gw1", GatewayAssignedAt: &assignedAt}, OpenClaw: platformstate.UserOpenClawState{Status: "complete", AgentID: agents[0]}, Agents: platformstate.UserAgentRoster{AgentIDs: agents}}
	handler := NewByokBrokerHandler(ByokBrokerDeps{
		Store:      &mockBrokerAllStore{users: map[string]*platformstate.PlatformUserRecord{"u1": user}, roots: map[string]*platformstate.GatewayRoot{}},
		TokenStore: tokens,
		Now:        func() time.Time { return now },
	})
	gwCtx := middleware.WithBoundTenant(ctx, middleware.BoundTenant{Kind: "gateway", GatewayID: "gw1", OwnerUID: "u1", PodName: "octogee-gateway-gw1-aa", PodUID: "p1"})
	codes := make([]int, len(agents))
	var wg sync.WaitGroup
	for i, agent := range agents {
		wg.Go(func() {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/agent-model-token", strings.NewReader(`{"agentId":"`+agent+`","provider":"anthropic"}`)).WithContext(gwCtx))
			codes[i] = rec.Code
		})
	}
	wg.Wait()
	for i, code := range codes {
		if code != http.StatusOK {
			t.Errorf("%s was refused a model key: %d", agents[i], code)
		}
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
