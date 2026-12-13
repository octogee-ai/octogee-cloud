package rollroster

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func makeFakeJWT(uid string) string {
	payload, _ := json.Marshal(map[string]string{"user_id": uid})
	return "eyJhbGciOiJub25lIn0." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func TestRollRosterFailClosedAndQuiescing(t *testing.T) {
	var deliverDocs func([]RosterEntry)
	var deliverErr func(error)
	reconnects := 0

	store := NewStore(StoreOptions{
		Subscribe: func(onDocs func([]RosterEntry), onError func(error)) func() {
			deliverDocs = onDocs
			deliverErr = onError
			return func() {}
		},
		ScheduleReconnect: func(attempt int, retry func()) {
			reconnects++
		},
	})
	defer store.Stop()

	handler := HTTPMiddleware(GateOptions{
		Store:          store,
		GatewayID:      "gw-1",
		SelfRevisionID: "gw-1",
	}, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))

	rec := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/g/gw-1/workspace/git", nil)
	req.Header.Set("Authorization", "Bearer "+makeFakeJWT("u1"))
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" {
		t.Fatalf("expected 503 while roster loading, got %d", rec.Code)
	}

	deliverDocs([]RosterEntry{
		{UID: "u1", State: StateServing, Epoch: 1},
		{UID: "u2", State: StateQuiescing, Epoch: 2},
	})

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for serving user, got %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	req2 := httptest.NewRequest("GET", "/api/g/gw-1/workspace/git", nil)
	req2.Header.Set("Authorization", "Bearer "+makeFakeJWT("u2"))
	handler.ServeHTTP(rec, req2)
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), WorkspaceMovingCode) {
		t.Fatalf("expected 503 workspace-moving for quiescing user, got %d body=%s", rec.Code, rec.Body.String())
	}

	deliverErr(errors.New("poll failed"))
	if store.Loaded() || reconnects != 1 {
		t.Fatalf("expected store detached and reconnect scheduled, loaded=%v reconnects=%d", store.Loaded(), reconnects)
	}

	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected fail-closed 503 after error, got %d", rec.Code)
	}
}

func TestMMRosterVerdictAndBrokerRead(t *testing.T) {
	var hits atomic.Int32
	client := &http.Client{
		Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			hits.Add(1)
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"assignments": []map[string]any{
					{"uid": "u1", "state": "serving", "epoch": 1},
					{"uid": "u2", "state": "migrating", "epoch": 3},
				},
			})
			return rec.Result(), nil
		}),
	}

	store := NewStore(StoreOptions{
		Subscribe: CreateBrokerSubscription(BrokerOptions{
			BrokerURL:    "http://localhost:3001",
			GatewayID:    "gw-1",
			RevisionID:   "gw-1",
			PollInterval: 50 * time.Millisecond,
			Client:       client,
		}),
	})
	defer store.Stop()

	deadline := time.Now().Add(2 * time.Second)
	for !store.Loaded() && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !store.Loaded() || hits.Load() == 0 {
		t.Fatalf("expected broker poll to populate roster")
	}

	gate := NewUpgradeGate(GateOptions{
		Store:          store,
		GatewayID:      "gw-1",
		SelfRevisionID: "gw-1",
	})
	v, err := MMRosterVerdictFor(context.Background(), gate, "mm-u2", func(ctx context.Context, mmID string) (string, bool, error) {
		return "u2", true, nil
	})
	if err != nil || v.Allow || v.Reason != "customer-quiescing" {
		t.Fatalf("expected refusal for migrating user, got v=%+v err=%v", v, err)
	}
	v, err = MMRosterVerdictFor(context.Background(), gate, "mm-missing", func(ctx context.Context, mmID string) (string, bool, error) {
		return "", false, nil
	})
	if err != nil || v.Allow || v.Reason != "identity-unmapped" {
		t.Fatalf("expected identity-unmapped refusal, got v=%+v err=%v", v, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}
