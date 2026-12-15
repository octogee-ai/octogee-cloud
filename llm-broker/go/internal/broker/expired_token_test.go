package broker

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/model"
	"github.com/octogee-ai/octogee-cloud/llm-broker/go/internal/pgstore"
)

type deletableTokenRows struct {
	*pgstore.InMemoryTokenStore
	deleted atomic.Bool
}

func (d *deletableTokenRows) LookupTokenRaw(ctx context.Context, tokenHash string) (*model.ModelBrokerTokenRecord, error) {
	if d.deleted.Load() {
		return nil, nil
	}
	return d.InMemoryTokenStore.LookupTokenRaw(ctx, tokenHash)
}

func TestStreamThatOutlivesItsTokenCompletesAfterTheExpiredRowIsDeleted(t *testing.T) {
	const start = int64(1_700_000_000_000)
	var clock atomic.Int64
	clock.Store(start)
	now := func() int64 { return clock.Load() }

	firstChunkSent := make(chan struct{})
	release := make(chan struct{})
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"model\":\"claude-haiku-4-5\",\"usage\":{\"input_tokens\":10}}}\n\n")
		w.(http.Flusher).Flush()
		close(firstChunkSent)
		<-release
		_, _ = io.WriteString(w, "event: message_delta\ndata: {\"type\":\"message_delta\",\"usage\":{\"output_tokens\":5}}\n\n")
	})

	rows := &deletableTokenRows{InMemoryTokenStore: pgstore.NewInMemoryTokenStore()}
	owner, expiresAt := "u1", start+1000
	rows.PutToken("ogk_expiring", model.ModelBrokerTokenRecord{
		GatewayID: "gw1", Provider: model.ProviderAnthropic, Purpose: model.PurposeModel,
		OwnerUID: &owner, SecretName: "agent-model-token", ExpiresAt: &expiresAt,
	})
	h, ledger, _, cleanup := testBrokerEnv(t, upstream, func(_ *pgstore.InMemoryStateStore, _ *pgstore.InMemoryTokenStore, _ *pgstore.InMemoryUsageLedger, deps *AppDeps) {
		deps.Store = pgstore.NewCachedTokenStore(rows, 30000, 100, now)
		deps.Now = now
	})
	defer cleanup()
	cli, closeBroker := newPipeServer(h)
	defer closeBroker()
	send := func() *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, "http://broker.pipe/v1/messages", strings.NewReader(`{"model":"claude-haiku-4-5","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer ogk_expiring")
		req.Header.Set("Content-Type", "application/json")
		resp, err := cli.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	refusal := func() string {
		t.Helper()
		resp := send()
		defer resp.Body.Close()
		var body struct {
			Error string `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status %d, want 401", resp.StatusCode)
		}
		return body.Error
	}

	resp := send()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stream status %d", resp.StatusCode)
	}
	<-firstChunkSent
	reader := bufio.NewReader(resp.Body)
	if line, _ := reader.ReadString('\n'); !strings.Contains(line, "message_start") {
		t.Fatalf("first chunk %q", line)
	}
	clock.Store(start + 2000)
	rows.deleted.Store(true)
	close(release)
	rest, _ := io.ReadAll(reader)
	_ = resp.Body.Close()
	if !strings.Contains(string(rest), "message_delta") {
		t.Fatalf("stream did not complete: %q", rest)
	}
	page, _ := ledger.ListUsageEvents(context.Background(), model.ListUsageEventsInput{Limit: 10})
	if len(page.Events) != 1 || page.Events[0].Event["brokerTokenHash"] != pgstore.HashBrokerToken("ogk_expiring") {
		t.Fatalf("usage events %+v, want one metered to the deleted token", page.Events)
	}

	if got := refusal(); got != "invalid broker token" {
		t.Fatalf("a deleted expired token was refused with %q", got)
	}
	rows.deleted.Store(false)
	if got := refusal(); got != "broker token expired" {
		t.Fatalf("a kept expired token was refused with %q", got)
	}
}
