package voice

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

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/publicroutes"
)

func TestPostgresVoiceTicketCapsPerCallerAndPurpose(t *testing.T) {
	if os.Getenv("OCTOGEE_TEST_POSTGRES_DSN") == "" {
		t.Skip("requires disposable PostgreSQL")
	}
	ctx := t.Context()
	settings, err := platformstate.SettingsFromOS()
	if err != nil {
		t.Fatal(err)
	}
	pool, err := platformstate.NewPool(ctx, settings, "go-voice-ticket-caps-test")
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	schema := fmt.Sprintf("voice_ticket_caps_%d", time.Now().UnixNano())
	if _, err := platformstate.Migrate(ctx, pool, platformstate.MigrateOptions{Schema: schema, DeploymentTargetID: "fixture"}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := pool.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error(err)
		}
	}()
	db := platformstate.NewStore(platformstate.StoreOptions{Pool: pool, Schema: schema})
	const hour = int64(time.Hour / time.Millisecond)
	start := time.UnixMilli(1_700_000_000_000)
	var clock atomic.Int64
	clock.Store(start.UnixMilli())
	channel, root := strings.Repeat("c", 26), strings.Repeat("r", 26)
	h := NewPublicVoiceHandler(VoiceRoutesDeps{
		Store:         &PlatformStateVoiceStore{Store: db},
		FeaturePolicy: publicroutes.NewFeaturePolicy(publicroutes.NewStaticFeatureFlagProvider([]publicroutes.FeatureFlagKey{flagVoiceTalk}), time.Second, nil),
		APIPublicURL:  "https://api.example.com",
		Now:           func() time.Time { return time.UnixMilli(clock.Load()) },
		VerifyToken: func(_ context.Context, token string) (middleware.AuthUser, error) {
			return middleware.AuthUser{UID: token}, nil
		},
		ResolveConversation: func(_ context.Context, uid, channelID, _ string) (*VoiceChannelScope, error) {
			return &VoiceChannelScope{GatewayID: "gw-1", WorkspaceSlug: "alice", OwnerUID: uid, ChannelID: channelID, ThreadRootPostID: root, SessionKey: "agent:octogee-alice-coach:mattermost:channel:" + channelID}, nil
		},
	})
	mint := func(uid string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/ticket", strings.NewReader(`{"channelId":"`+channel+`"}`))
		req.Header.Set("Authorization", "Bearer "+uid)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	errorCode := func(rec *httptest.ResponseRecorder) string {
		var body struct{ Error string }
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return body.Error
	}
	countLive := func(uid string) int {
		var n int
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+schema+".gateway_tickets WHERE uid=$1 AND access_grant->>'purpose'='voice-ws' AND expires_at>$2", uid, clock.Load()).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	seedMints := func(uid, purpose string, n int) {
		for i := range n {
			at := clock.Load() - int64(i) - 1
			if _, err := pool.Exec(ctx, "INSERT INTO "+schema+".gateway_ticket_mint_log(id,uid,purpose,minted_at,expires_at) VALUES ($1,$2,$3,$4,$5)", fmt.Sprintf("%s-%s-%d-%d", uid, purpose, clock.Load(), i), uid, purpose, at, at+hour); err != nil {
				t.Fatal(err)
			}
		}
	}

	t.Run("five live voice tickets per caller", func(t *testing.T) {
		for i := range 5 {
			if rec := mint("cap-u1"); rec.Code != http.StatusOK {
				t.Fatalf("mint %d = %d %s", i+1, rec.Code, rec.Body.String())
			}
		}
		if rec := mint("cap-u1"); rec.Code != http.StatusTooManyRequests || errorCode(rec) != "too_many_voice_tickets" {
			t.Fatalf("sixth live mint = %d %s", rec.Code, rec.Body.String())
		}
		if rec := mint("cap-u2"); rec.Code != http.StatusOK {
			t.Fatalf("another caller = %d %s", rec.Code, rec.Body.String())
		}
		clock.Add(int64(voiceTicketTTL/time.Millisecond) + 1)
		if rec := mint("cap-u1"); rec.Code != http.StatusOK {
			t.Fatalf("mint after the live tickets expired = %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("hourly mint quota per caller and purpose", func(t *testing.T) {
		seedMints("quota-u1", "voice-ws", 119)
		seedMints("quota-u2", "openclaw-ws", 200)
		if _, err := pool.Exec(ctx, "INSERT INTO "+schema+".gateway_tickets(ticket_id,uid,gateway_id,expires_at,access_grant) SELECT 'live-'||g,'quota-u2','gw-1',$1,'{\"purpose\":\"openclaw-ws\"}'::jsonb FROM generate_series(1,6) g", clock.Load()+60_000); err != nil {
			t.Fatal(err)
		}
		if rec := mint("quota-u1"); rec.Code != http.StatusOK {
			t.Fatalf("mint 120 = %d %s", rec.Code, rec.Body.String())
		}
		rec := mint("quota-u1")
		if rec.Code != http.StatusTooManyRequests || errorCode(rec) != "voice_ticket_quota_exceeded" || rec.Header().Get("Retry-After") != "300" {
			t.Fatalf("mint 121 = %d %s Retry-After %q", rec.Code, rec.Body.String(), rec.Header().Get("Retry-After"))
		}
		if rec := mint("quota-u2"); rec.Code != http.StatusOK {
			t.Fatalf("another purpose's tickets and mints counted toward voice: %d %s", rec.Code, rec.Body.String())
		}
		clock.Add(hour)
		if rec := mint("quota-u1"); rec.Code != http.StatusOK {
			t.Fatalf("mint after the hour passed = %d %s", rec.Code, rec.Body.String())
		}
	})

	t.Run("cap holds under concurrent mints", func(t *testing.T) {
		var wg sync.WaitGroup
		var ok, limited atomic.Int32
		for range 7 {
			wg.Go(func() {
				switch mint("race-u1").Code {
				case http.StatusOK:
					ok.Add(1)
				case http.StatusTooManyRequests:
					limited.Add(1)
				}
			})
		}
		wg.Wait()
		if ok.Load() != 5 || limited.Load() != 2 || countLive("race-u1") != 5 {
			t.Fatalf("concurrent mints: %d admitted, %d limited, %d live", ok.Load(), limited.Load(), countLive("race-u1"))
		}
	})
}
