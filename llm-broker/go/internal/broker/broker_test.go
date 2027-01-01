package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

type pipeListener struct {
	conns     chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn, 64), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, errors.New("listener closed")
	}
}

func (l *pipeListener) Close() error {
	l.closeOnce.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func newPipeServer(handler http.Handler) (*http.Client, func()) {
	srv := &http.Server{Handler: handler}
	ln := newPipeListener()
	go func() { _ = srv.Serve(ln) }()
	cli := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				c1, c2 := net.Pipe()
				select {
				case ln.conns <- c2:
					return c1, nil
				case <-ln.closed:
					_ = c1.Close()
					_ = c2.Close()
					return nil, errors.New("listener closed")
				case <-ctx.Done():
					_ = c1.Close()
					_ = c2.Close()
					return nil, ctx.Err()
				}
			},
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return cli, func() {
		_ = srv.Close()
	}
}

func testBrokerEnv(
	t *testing.T,
	upstream http.Handler,
	configure func(state *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, ledger *pgstore.InMemoryUsageLedger, deps *AppDeps),
) (*BrokerHandler, *pgstore.InMemoryUsageLedger, *pgstore.InMemoryStateStore, func()) {
	t.Helper()
	upstreamCli, cleanup := newPipeServer(upstream)
	tokens := pgstore.NewInMemoryTokenStore()
	state := pgstore.NewInMemoryStateStore()
	ledger := pgstore.NewInMemoryUsageLedger()
	nowMs := int64(1700000000000)
	nowFn := func() int64 { return nowMs }

	owner := "u1"
	slug := "owner-one"
	gw := "gw1"
	tokens.PutToken("ogk_gw1_tok", model.ModelBrokerTokenRecord{
		GatewayID:  gw,
		Provider:   model.ProviderAnthropic,
		Purpose:    model.PurposeModel,
		OwnerUID:   &owner,
		SecretName: "agent-model-token",
	})
	state.Gateways[gw] = &model.GatewayAuthorization{
		GatewayID:    gw,
		GatewayClass: "isolated",
		OwnerUID:     &owner,
		BuilderSlug:  &slug,
	}
	state.Users[owner] = &model.PlatformUserRecord{
		UID:       owner,
		GatewayID: &gw,
		Slug:      &slug,
		AccountLifecycle: &model.AccountLifecycle{
			Status: "active",
		},
	}

	deps := AppDeps{
		Store:      pgstore.NewCachedTokenStore(tokens, 30000, 100, nowFn),
		UsageStore: NewLedgerUsageStore(ledger, nowFn),
		ProviderKeys: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic:  "plat-ant-key",
			model.ProviderOpenRouter: "plat-or-key",
			model.ProviderOpenAI:     "plat-oai-key",
			model.ProviderMeta:       "plat-meta-key",
		},
		ProviderUpstreamBaseURLs: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic:  "http://anthropic.pipe",
			model.ProviderOpenRouter: "http://openrouter.pipe",
			model.ProviderOpenAI:     "http://openai.pipe",
		},
		HTTPClient:    upstreamCli,
		Now:           nowFn,
		Rails:         PlatformRailRegistry(),
		OwnerResolver: NewOwnerResolver(state, 30000, 100, nowFn),
		GrantResolver: NewCachedOwnerGrantResolver(state, ledger, PlatformRailRegistry(), model.ModelBrokerTokenLimits{}, 30000, 100, nowFn, nil),
	}
	if configure != nil {
		configure(state, tokens, ledger, &deps)
	}
	h, err := NewBrokerHandler(deps)
	if err != nil {
		cleanup()
		t.Fatalf("NewBrokerHandler: %v", err)
	}
	return h, ledger, state, cleanup
}

func TestHealthzAndCatalog(t *testing.T) {
	h, _, _, cleanup := testBrokerEnv(t, http.NotFoundHandler(), func(_ *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		owner := "u1"
		tokens.PutToken("ogk_gw1_emb", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenAI,
			Purpose:    model.PurposeEmbeddings,
			OwnerUID:   &owner,
			SecretName: "agent-embedding-token",
		})
		deps.ProviderKeys[model.ProviderMeta] = ""
	})
	defer cleanup()

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("healthz status = %d", rec.Code)
	}
	var hz map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &hz)
	provs, _ := hz["providers"].(map[string]any)
	if provs["anthropic"] != true || provs["meta"] != false || provs["vertex"] != false {
		t.Fatalf("unexpected healthz providers: %+v", provs)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
	req.Header.Set("Authorization", "Bearer bad-tok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on invalid catalog token, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
	req.Header.Set("Authorization", "Bearer ogk_gw1_emb")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on embeddings catalog token, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
	req.Header.Set("x-api-key", "ogk_gw1_tok")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 catalog, got %d (%s)", rec.Code, rec.Body.String())
	}
	var cat map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &cat)
	if cat["provider"] != "anthropic" || cat["providerCredentialConfigured"] != true {
		t.Fatalf("unexpected catalog response: %+v", cat)
	}

	for i := 0; i < 119; i++ {
		r := httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
		r.Header.Set("x-api-key", "ogk_gw1_tok")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("catalog call %d unexpected status %d", i, w.Code)
		}
	}
	rOver := httptest.NewRequest(http.MethodGet, "/v1/catalog", nil)
	rOver.Header.Set("x-api-key", "ogk_gw1_tok")
	wOver := httptest.NewRecorder()
	h.ServeHTTP(wOver, rOver)
	if wOver.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 on 121st catalog call, got %d", wOver.Code)
	}
}

func TestStreamingSSEFlushUsageAndDisconnectOverPipe(t *testing.T) {
	firstChunkSent := make(chan struct{})
	releaseSecondChunk := make(chan struct{})
	upstreamCancelled := make(chan struct{})

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/messages" && r.Header.Get("x-test-mode") == "" {
			if r.Header.Get("x-api-key") != "plat-ant-key" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			w.Header().Set("Transfer-Encoding", "chunked")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)

			_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_sse_1\",\"model\":\"claude-haiku-4-5\",\"usage\":{\"input_tokens\":100,\"cache_creation_input_tokens\":50,\"cache_creation\":{\"ephemeral_5m_input_tokens\":20,\"ephemeral_1h_input_tokens\":30},\"cache_read_input_tokens\":10}}}\n\n")
			if fl != nil {
				fl.Flush()
			}
			close(firstChunkSent)
			<-releaseSecondChunk
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"hello world\"}}\n\n")
			_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":25}}\n\n")
			if fl != nil {
				fl.Flush()
			}
			return
		}
		if r.URL.Path == "/v1/messages" {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			fl, _ := w.(http.Flusher)
			_, _ = io.WriteString(w, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"partial response chunk\"}}\n\n")
			if fl != nil {
				fl.Flush()
			}
			<-r.Context().Done()
			close(upstreamCancelled)
		}
	})

	var gotHeader string
	var abortMode atomic.Bool
	var gotAbortQuery string
	wrappedUpstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotHeader = r.Header.Get("anthropic-version")
		if abortMode.Load() {
			gotAbortQuery = r.URL.RawQuery
			r.Header.Set("x-test-mode", "abort")
		}
		upstream.ServeHTTP(w, r)
	})

	h, ledger, _, cleanup := testBrokerEnv(t, wrappedUpstream, nil)
	defer cleanup()

	brokerCli, cleanupBroker := newPipeServer(h)
	defer cleanupBroker()

	reqBody := `{"model":"claude-haiku-4-5","stream":true,"messages":[{"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral","ttl":"1h"}}]}]}`
	req, _ := http.NewRequest(http.MethodPost, "http://broker.pipe/v1/messages", strings.NewReader(reqBody))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("anthropic-version", "2023-06-01")

	resp, err := brokerCli.Do(req)
	if err != nil {
		t.Fatalf("Do streaming request: %v", err)
	}
	if resp.StatusCode != http.StatusOK || gotHeader != "2023-06-01" {
		t.Fatalf("unexpected response status=%d version=%q", resp.StatusCode, gotHeader)
	}
	if resp.Header.Get("Transfer-Encoding") != "" {
		t.Fatalf("expected forbidden header stripped, got %q", resp.Header.Get("Transfer-Encoding"))
	}

	<-firstChunkSent
	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil || !strings.Contains(firstLine, "message_start") {
		t.Fatalf("expected first SSE chunk streamed immediately before second chunk, got line=%q err=%v", firstLine, err)
	}
	close(releaseSecondChunk)
	rest, _ := io.ReadAll(reader)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), "hello world") {
		t.Fatalf("expected trailing SSE chunks, got %q", string(rest))
	}

	evPage, _ := ledger.ListUsageEvents(context.Background(), model.ListUsageEventsInput{AfterSeq: 0, Limit: 10})
	if len(evPage.Events) != 1 {
		t.Fatalf("expected 1 usage event, got %d", len(evPage.Events))
	}
	evMap := evPage.Events[0].Event
	usageMap, _ := evMap["usage"].(map[string]any)
	if usageMap["inputTokens"] != float64(100) || usageMap["outputTokens"] != float64(25) || usageMap["cacheCreationInputTokens"] != float64(50) || usageMap["cacheReadInputTokens"] != float64(10) {
		t.Fatalf("unexpected recorded usage tokens: %+v", usageMap)
	}
	pricingMap, _ := evMap["pricing"].(map[string]any)
	if pricingMap["cacheWriteTtl"] != "1h" {
		t.Fatalf("unexpected pricing metadata: %+v", pricingMap)
	}

	abortMode.Store(true)
	abortCtx, abortCancel := context.WithCancel(context.Background())
	abortReq, _ := http.NewRequestWithContext(abortCtx, http.MethodPost, "http://broker.pipe/v1/messages?abort=1", strings.NewReader(reqBody))
	abortReq.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	abortReq.Header.Set("Content-Type", "application/json")
	abortResp, err := brokerCli.Do(abortReq)
	if err != nil {
		t.Fatalf("Do abort request: %v", err)
	}
	buf := make([]byte, 256)
	_, _ = abortResp.Body.Read(buf)
	abortCancel()
	_ = abortResp.Body.Close()

	select {
	case <-upstreamCancelled:
	case <-time.After(3 * time.Second):
		t.Fatal("expected client disconnect to cancel upstream request context")
	}
	if gotAbortQuery != "" {
		t.Fatalf("expected unexpected upstream query params stripped, got %q", gotAbortQuery)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		evPage, _ = ledger.ListUsageEvents(context.Background(), model.ListUsageEventsInput{AfterSeq: 0, Limit: 10})
		if len(evPage.Events) == 2 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(evPage.Events) != 2 {
		t.Fatalf("expected aborted stream fallback metering event, got %d events", len(evPage.Events))
	}
	abortedEv := evPage.Events[1].Event
	abUsage, _ := abortedEv["usage"].(map[string]any)
	outTok, _ := abUsage["outputTokens"].(float64)
	inTok, _ := abUsage["inputTokens"].(float64)
	if outTok <= 0 || inTok <= 0 {
		t.Fatalf("expected non-zero fallback tokens for aborted stream, got %+v", abUsage)
	}
}

func TestBufferedMeteringRequiresExactKeys(t *testing.T) {
	for _, tc := range []struct {
		name, body, upstreamID string
		input, output          float64
	}{
		{"missing", `{"usage":{}}`, "", 7, 3},
		{"unrelated field", `{"Usage":{"input_tokens":42}}`, "", 7, 8},
		{"unrelated null", `{"id":"good","ID":"other","usage":{"input_tokens":5},"Usage":null}`, "good", 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, ledger, _, cleanup := testBrokerEnv(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, tc.body)
			}), nil)
			defer cleanup()
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
			req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Body.String() != tc.body {
				t.Fatalf("buffered passthrough changed, status %d", rec.Code)
			}
			page, err := ledger.ListUsageEvents(t.Context(), model.ListUsageEventsInput{Limit: 2})
			if err != nil || len(page.Events) != 1 {
				t.Fatalf("got %d usage events, want 1, err=%v", len(page.Events), err)
			}
			e := page.Events[0].Event
			usage := e["usage"].(map[string]any)
			if e["upstreamId"] != nil && e["upstreamId"] != tc.upstreamID || usage["inputTokens"] != tc.input || usage["outputTokens"] != tc.output {
				t.Fatalf("wrong buffered attribution: %+v", e)
			}
		})
	}
}

func TestBufferedBodyCapTimeoutAndUpstreamErrorRedaction(t *testing.T) {
	var logMu sync.Mutex
	var logs []string

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == "secret-error-529" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(529)
			_, _ = io.WriteString(w, `{"error":"sensitive upstream payload should not be logged"}`)
			return
		}
		if body["model"] == "slow-upstream" {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"msg_buf_1","model":"claude-haiku-4-5","usage":{"input_tokens":12,"output_tokens":8}}`)
	})

	h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		deps.BodyLimitBytes = 256
		deps.UpstreamHeaderTimeoutMs = 60
		deps.Log = func(msg string, fields map[string]any) {
			b, _ := json.Marshal(map[string]any{"msg": msg, "fields": fields})
			logMu.Lock()
			logs = append(logs, string(b))
			logMu.Unlock()
		}
	})
	defer cleanup()

	bigBody := fmt.Sprintf(`{"model":"claude-haiku-4-5","pad":"%s"}`, strings.Repeat("a", 300))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(bigBody))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"secret-error-529"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 529 {
		t.Fatalf("expected passthrough status 529, got %d", rec.Code)
	}
	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if strings.Contains(joined, "sensitive upstream payload") {
		t.Fatalf("upstream error body leaked into logs: %s", joined)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"slow-upstream"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusGatewayTimeout {
		t.Fatalf("expected 504 on upstream header timeout, got %d (%s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 buffered response, got %d", rec.Code)
	}
	evPage, _ := ledger.ListUsageEvents(context.Background(), model.ListUsageEventsInput{AfterSeq: 0, Limit: 10})
	if len(evPage.Events) != 1 || evPage.Events[0].Event["upstreamId"] != "msg_buf_1" {
		t.Fatalf("unexpected buffered usage event: %+v", evPage.Events)
	}
}

func TestHouseModelRoutingVertexMetaAndEmbeddings(t *testing.T) {
	var sawVertexRawPredict atomic.Bool
	var sawOpenRouterBody map[string]any

	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/chat/completions":
			_ = json.NewDecoder(r.Body).Decode(&sawOpenRouterBody)
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"or_1\",\"model\":\"z-ai/glm-5.2\",\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":200,\"cost\":0.0123}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case strings.Contains(r.URL.Path, ":rawPredict"):
			sawVertexRawPredict.Store(true)
			if r.Header.Get("Authorization") != "Bearer vertex-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"vtx_1","model":"claude-haiku-4-5@20251001","usage":{"input_tokens":100,"output_tokens":50}}`)
		case strings.HasSuffix(r.URL.Path, "/endpoints/openapi/chat/completions"):
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"id\":\"vtx_gem_1\",\"model\":\"google/gemini-3.1-flash-lite\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}],\"usage\":{\"prompt_tokens\":200,\"completion_tokens\":10}}\n\n")
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		case r.URL.Path == "/v1/responses":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, `{"id":"resp_1","model":"muse-ember-1.0","usage":{"input_tokens":50,"output_tokens":20}}`)
		case r.URL.Path == "/v1/embeddings":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, embeddingsUpstreamBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	h, ledger, state, cleanup := testBrokerEnv(t, upstream, func(state *pgstore.InMemoryStateStore, tokens *pgstore.InMemoryTokenStore, ledger *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		owner := "u1"
		tokens.PutToken("ogk_gw1_or", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenRouter,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-model-token",
		})
		tokens.PutToken("ogk_gw1_vtx", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderVertex,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-model-token",
		})
		tokens.PutToken("ogk_gw1_meta", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderMeta,
			Purpose:    model.PurposeModel,
			OwnerUID:   &owner,
			SecretName: "agent-model-token",
		})
		tokens.PutToken("ogk_gw1_emb", model.ModelBrokerTokenRecord{
			GatewayID:  "gw1",
			Provider:   model.ProviderOpenAI,
			Purpose:    model.PurposeEmbeddings,
			OwnerUID:   &owner,
			SecretName: "agent-embedding-token",
		})
		state.PlatformModels = &model.PlatformModelConfig{
			FreeTierModelRef: "platform-openrouter/z-ai/glm-5.2",
		}
		deps.RequireHouseModelProvider = true
		deps.ResolveHouseModel = NewCachedHouseModelResolver(state, 60000, deps.Now, nil).Resolve
		deps.Vertex = &VertexBrokerConfig{
			VertexProviderConfig: VertexProviderConfig{
				ProjectID: "p-vtx",
				Location:  "global",
				BaseURL:   "http://vertex.pipe",
				Prices: VertexModelPriceTable{
					"claude-haiku-4-5@20251001": VertexModelPrice{
						VertexModelRates: VertexModelRates{
							InputPerMTok:  1.0,
							OutputPerMTok: 5.0,
						},
					},
					"google/gemini-3.1-flash-lite": VertexModelPrice{
						VertexModelRates: VertexModelRates{
							InputPerMTok:  0.1,
							OutputPerMTok: 0.4,
						},
					},
				},
			},
			AccessToken: func(context.Context) (string, error) {
				return "vertex-tok", nil
			},
		}
		_, _ = ledger.PutOwnerGrant(context.Background(), owner, model.OwnerModelBrokerGrant{
			Rail: SpendWindowRailID,
			Limits: model.ModelBrokerTokenLimits{
				SpendWindowUsd:    float64Ptr(10),
				SpendWeekUsd:      float64Ptr(50),
				RequestsPerMinute: float64Ptr(60),
			},
			Policy: model.ModelBrokerTokenPolicy{
				FreeTier:      true,
				HouseFallback: false,
			},
		}, deps.Now())
	})
	defer cleanup()

	_ = state

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4-6"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 when freeTier points to openrouter while using anthropic token, got %d (%s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"anthropic/claude-opus-4-6","stream":true}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_or")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 openrouter house model call, got %d (%s)", rec.Code, rec.Body.String())
	}
	if sawOpenRouterBody["model"] != "z-ai/glm-5.2" {
		t.Fatalf("expected substituted house model z-ai/glm-5.2, got %v", sawOpenRouterBody["model"])
	}

	_, _ = ledger.PutOwnerGrant(context.Background(), "u1", model.OwnerModelBrokerGrant{
		Rail: OperatorRailID,
		Policy: model.ModelBrokerTokenPolicy{
			FreeTier:      false,
			HouseFallback: false,
		},
	}, h.now())
	h.deps.GrantResolver.InvalidateOwner("u1")

	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_vtx")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !sawVertexRawPredict.Load() {
		t.Fatalf("expected 200 Vertex rawPredict, got %d (%s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gemini-3.1-flash-lite","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_vtx")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"choices"`) {
		t.Fatalf("expected 200 Vertex Gemini translated SSE, got %d (%s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer ogk_gw1_vtx")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "claude-haiku-4-5") {
		t.Fatalf("expected 200 synthetic Vertex /v1/models, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"muse-ember-1.0","previous_response_id":"resp_prev"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_meta")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 stateful Meta request rejected, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"wrong-model","input":"hello"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_emb")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 unsupported embedding model, got %d", rec.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/embeddings", strings.NewReader(`{"model":"text-embedding-3-small","input":"hello"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_emb")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 OpenAI embedding call, got %d (%s)", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != embeddingsUpstreamBody {
		t.Fatalf("embeddings response was not forwarded unchanged: %s", rec.Body.String())
	}
	evPage, _ := ledger.ListUsageEvents(context.Background(), model.ListUsageEventsInput{AfterSeq: 0, Limit: 100})
	embeddingEvent := evPage.Events[len(evPage.Events)-1].Event
	embeddingUsage, _ := embeddingEvent["usage"].(map[string]any)
	if embeddingEvent["provider"] != "openai" || embeddingEvent["model"] != "text-embedding-3-small" ||
		embeddingEvent["totalTokens"] != float64(24) || embeddingUsage["inputTokens"] != float64(24) || embeddingUsage["outputTokens"] != float64(0) ||
		embeddingEvent["costUsd"] != 4.800000000000001e-07 || embeddingEvent["usageKind"] != "embedding" {
		t.Fatalf("unexpected embeddings usage event: %+v", embeddingEvent)
	}
}

const embeddingsUpstreamBody = `{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.0023064255,-0.009327292,0.015797347]},{"object":"embedding","index":1,"embedding":[-0.0069746673,0.0076122168,-0.010382852]}],"model":"text-embedding-3-small","usage":{"prompt_tokens":24,"total_tokens":24}}`

func TestOwnerAccessBYOKDoubleCheckAndConcurrencyRails(t *testing.T) {
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/webhook/interrupt" {
			if r.Header.Get("x-k8s-sa-token") != "sa-webhook-tok" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"m1","model":"claude-haiku-4-5","usage":{"input_tokens":10,"output_tokens":10}}`)
	})

	tokFile := filepath.Join(t.TempDir(), "sa-token")
	_ = os.WriteFile(tokFile, []byte("sa-webhook-tok\n"), 0o600)

	var secretCalls atomic.Int32
	var stateRef *pgstore.InMemoryStateStore
	var webhookHits atomic.Int32

	h, ledger, state, cleanup := testBrokerEnv(t, upstream, func(state *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		stateRef = state
		owner := "u1"
		slug := "owner-one"
		gw := "gw1"
		state.ModelCredentials[owner] = &model.ModelCredentialRecord{
			Active:     true,
			Provider:   "anthropic",
			Mode:       "api_key",
			SecretName: "byok-" + slug + "-anthropic",
		}
		readSec := func(_ context.Context, name string, _ string) (string, error) {
			n := secretCalls.Add(1)
			if n == 2 {
				stateRef.Gateways[gw] = &model.GatewayAuthorization{
					GatewayID:    gw,
					GatewayClass: "isolated",
					OwnerUID:     &owner,
					BuilderSlug:  strPtr("other-slug"),
				}
			}
			if name != "byok-owner-one-anthropic" {
				return "", errors.New("unexpected secret")
			}
			return "byok-secret-key", nil
		}
		deps.ProviderKeyResolver = NewProviderKeyResolver(state, deps.ProviderKeys, readSec, 0, 100, deps.Now)
		deps.OnBudgetInterruption = func(uid string, reason model.FundedBudgetInterruption) error {
			webhookHits.Add(1)
			wh := BudgetInterruptionWebhookHandler(func(k string) string {
				if k == "LLM_BROKER_BUDGET_INTERRUPTION_WEBHOOK_URL" {
					return "http://webhook.pipe/webhook/interrupt"
				}
				return ""
			}, deps.HTTPClient, tokFile)
			return wh(uid, reason)
		}
	})
	defer cleanup()

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid BYOK secret, got %d (%s)", rec.Code, rec.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503 when BYOK gateway slug changed before secret resolution finished, got %d", rec.Code)
	}

	slug := "owner-one"
	owner := "u1"
	gw := "gw1"
	state.Gateways[gw] = &model.GatewayAuthorization{
		GatewayID:    gw,
		GatewayClass: "isolated",
		OwnerUID:     &owner,
		BuilderSlug:  &slug,
	}
	state.ModelCredentials[owner] = &model.ModelCredentialRecord{Active: false}
	state.Users[owner] = &model.PlatformUserRecord{
		UID:       owner,
		GatewayID: &gw,
		Slug:      &slug,
		AccountLifecycle: &model.AccountLifecycle{
			Status: "suspended",
		},
	}
	h.deps.OwnerResolver.ClearCache()
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for suspended user, got %d", rec.Code)
	}

	state.Users[owner] = &model.PlatformUserRecord{
		UID:       owner,
		GatewayID: &gw,
		Slug:      &slug,
		AccountLifecycle: &model.AccountLifecycle{
			Status: "active",
		},
	}
	h.deps.OwnerResolver.ClearCache()

	nowMs := h.now()
	_, _ = ledger.PutOwnerGrant(context.Background(), owner, model.OwnerModelBrokerGrant{
		Rail: PrepaidBalanceRailID,
	}, nowMs)
	h.deps.GrantResolver.InvalidateOwner(owner)
	req = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5"}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPaymentRequired {
		t.Fatalf("expected 402 when prepaid_balance has 0 balance, got %d (%s)", rec.Code, rec.Body.String())
	}

	_, _ = ledger.UpsertFundedBudget(context.Background(), model.UpsertFundedBudgetInput{
		LedgerKey:   "fb-u1",
		OwnerUID:    owner,
		Binding:     map[string]any{"grantId": "g-conc"},
		ExpiresAtMs: nowMs + 86400000,
		NowMs:       nowMs,
	})
	_, _ = ledger.PutOwnerGrant(context.Background(), owner, model.OwnerModelBrokerGrant{
		Rail: FundedBudgetRailID,
		FundedBudget: &model.FundedBudget{
			LedgerKey:           "fb-u1",
			OwnerUID:            owner,
			CapUsd:              0.03,
			HardCapUsd:          0.10,
			NextCapIncreaseAtMs: int64Ptr(nowMs + 60000),
			ExpiresAtMs:         nowMs + 86400000,
			LedgerBinding:       map[string]any{"grantId": "g-conc"},
		},
	}, nowMs)
	h.deps.GrantResolver.InvalidateOwner(owner)

	var wg sync.WaitGroup
	var okCount, denied402Count atomic.Int32
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","max_tokens":4096}`))
			r.Header.Set("Authorization", "Bearer ogk_gw1_tok")
			r.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code == http.StatusOK {
				okCount.Add(1)
			} else if w.Code == http.StatusPaymentRequired {
				denied402Count.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() == 0 || denied402Count.Load() == 0 {
		t.Fatalf("expected concurrent funded_budget cap enforcement to admit some and deny others with 402: ok=%d 402=%d", okCount.Load(), denied402Count.Load())
	}
	if webhookHits.Load() == 0 {
		t.Fatal("expected budget interruption webhook to fire when funded budget hit cap")
	}
}

func float64Ptr(v float64) *float64 { return &v }
func int64Ptr(v int64) *int64       { return &v }

func TestFixedWindowRateLimiterBoundsBucketsWithO1Eviction(t *testing.T) {
	nowMs := int64(1_700_000_000_000)
	lim := NewFixedWindowRateLimiter(60_000, 1, func() int64 { return nowMs })

	// Exhaust key-0 in the current window.
	if allowed, _, _ := lim.CheckAndIncrement("key-0"); !allowed {
		t.Fatal("expected first call for key-0 to be allowed")
	}
	if limited, _ := lim.IsLimited("key-0"); !limited {
		t.Fatal("expected key-0 to be limited after hitting limit=1")
	}

	// Insert 65,536 more distinct keys in the SAME window to exceed maxBuckets=65536.
	for i := 1; i <= 65536; i++ {
		key := fmt.Sprintf("key-%d", i)
		if allowed, _, _ := lim.CheckAndIncrement(key); !allowed {
			t.Fatalf("expected first call for %s to be allowed", key)
		}
	}

	// key-0 must have been evicted when the 65,537th active key entered, while key-65536 remains tracked & limited.
	if limited, _ := lim.IsLimited("key-0"); limited {
		t.Fatal("expected oldest key-0 to be evicted once maxBuckets (65536) was exceeded")
	}
	if limited, _ := lim.IsLimited("key-65536"); !limited {
		t.Fatal("expected most recent key-65536 to remain tracked and limited")
	}
}

func TestNon2xxUpstreamErrorScrubsResolvedProviderAPIKey(t *testing.T) {
	secretAPIKey := "fixture-provider-" + strings.Repeat("z", 16)
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"error":{"message":"Incorrect API key provided: `+secretAPIKey+`. Check your account."}}`)
	})
	h, _, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		deps.ProviderKeys[model.ProviderAnthropic] = secretAPIKey
	})
	defer cleanup()

	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 status forwarded, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretAPIKey) {
		t.Fatalf("upstream API key leaked in forwarded non-2xx error body: %s", rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "Incorrect API key provided:") {
		t.Fatalf("expected non-secret error message preserved, got: %s", rec.Body.String())
	}
}

func TestPrometheusMetricsEndpointExposesRequestsErrorsAndDurations(t *testing.T) {
	var failUpstream atomic.Bool
	upstream := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if failUpstream.Load() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":"overloaded"}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"id":"m1","model":"unknown-future-claude-99","usage":{"input_tokens":10,"output_tokens":5}}`)
	})

	h, _, _, cleanup := testBrokerEnv(t, upstream, nil)
	defer cleanup()

	// 1. Successful request (with unknown pricing model -> triggers OnMeteringError).
	reqOk := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"unknown-future-claude-99","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	reqOk.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	reqOk.Header.Set("Content-Type", "application/json")
	recOk := httptest.NewRecorder()
	h.ServeHTTP(recOk, reqOk)
	if recOk.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", recOk.Code)
	}

	// 2. Upstream 503 error.
	failUpstream.Store(true)
	reqErr := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
	reqErr.Header.Set("Authorization", "Bearer ogk_gw1_tok")
	reqErr.Header.Set("Content-Type", "application/json")
	recErr := httptest.NewRecorder()
	h.ServeHTTP(recErr, reqErr)
	if recErr.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", recErr.Code)
	}

	// 2b. Unrecognized / XSS-shaped method and path must map strictly to closed-set constants.
	xssReq := httptest.NewRequest("GET", "/evil-script-path", nil)
	xssReq.Method = "<script>alert(1)</script>"
	xssRec := httptest.NewRecorder()
	h.ServeHTTP(xssRec, xssReq)
	if xssRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("expected X-Content-Type-Options=nosniff on broker response, got %q", xssRec.Header().Get("X-Content-Type-Options"))
	}

	// 3. Scrape GET /metrics.
	mReq := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	mRec := httptest.NewRecorder()
	h.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200 (%s)", mRec.Code, mRec.Body.String())
	}
	if gotCT := mRec.Header().Get("Content-Type"); gotCT != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("unexpected /metrics Content-Type: %q", gotCT)
	}
	if gotNosniff := mRec.Header().Get("X-Content-Type-Options"); gotNosniff != "nosniff" {
		t.Fatalf("expected /metrics X-Content-Type-Options=nosniff, got %q", gotNosniff)
	}
	body := mRec.Body.String()
	for _, forbidden := range []string{"<script>", "evil-script-path"} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("/metrics reflected untrusted label content %q:\n%s", forbidden, body)
		}
	}
	for _, want := range []string{
		"# TYPE llm_broker_requests_total counter",
		`llm_broker_requests_total{route="other",method="OTHER",status_class="4xx"} 1`,
		"# TYPE llm_broker_metering_errors_total counter",
		"llm_broker_metering_errors_total 1",
		"# TYPE llm_broker_upstream_errors_total counter",
		`llm_broker_upstream_errors_total{provider="anthropic",reason="http_5xx"} 1`,
		"# TYPE llm_broker_request_duration_seconds histogram",
		"llm_broker_request_duration_seconds_bucket{",
		"llm_broker_request_duration_seconds_count{",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("/metrics output missing %q:\n%s", want, body)
		}
	}
}

func TestBuildUpstreamCallFiltersQueryParams(t *testing.T) {
	h, err := NewBrokerHandler(AppDeps{
		ProviderUpstreamBaseURLs: map[model.ModelBrokerProvider]string{
			model.ProviderAnthropic: "https://api.anthropic.com",
		},
	})
	if err != nil {
		t.Fatalf("NewBrokerHandler: %v", err)
	}
	record := model.ModelBrokerTokenRecord{Provider: model.ProviderAnthropic}
	key := ProviderKey{APIKey: "test-key", Source: KeySourcePlatform}
	body := []byte(`{"model":"claude-haiku-4-5","messages":[]}`)

	cases := []struct {
		rawQuery string
		wantURL  string
	}{
		{"", "https://api.anthropic.com/v1/messages"},
		{"foo=bar&api_key=leak", "https://api.anthropic.com/v1/messages"},
		{"alt=sse", "https://api.anthropic.com/v1/messages?alt=sse"},
		{"alt=sse&foo=bar&api-version=2024-10-21", "https://api.anthropic.com/v1/messages?alt=sse"},
		{"alt=json", "https://api.anthropic.com/v1/messages"},
		{"alt=sse&alt=json", "https://api.anthropic.com/v1/messages"},
		{"alt=%ZZ", "https://api.anthropic.com/v1/messages"},
	}
	for _, tc := range cases {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		req.URL.RawQuery = tc.rawQuery
		call, err := h.buildUpstreamCall(req, record, key, body)
		if err != nil {
			t.Fatalf("query %q: unexpected err: %v", tc.rawQuery, err)
		}
		if call.URL != tc.wantURL {
			t.Errorf("query %q: got URL %q, want %q", tc.rawQuery, call.URL, tc.wantURL)
		}
	}
}
