package edgeroutes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func busyResponse(t *testing.T, err error) map[string]string {
	t.Helper()
	w := httptest.NewRecorder()
	writeExportError(w, err)
	var body map[string]string
	if w.Code != http.StatusTooManyRequests || json.Unmarshal(w.Body.Bytes(), &body) != nil || body["error"] != "export_busy" {
		t.Fatalf("busy export answered %d %s", w.Code, w.Body.String())
	}
	return body
}

func TestExportLimiterAllowsOneExportPerUserAndWaitsForAGatewaySlot(t *testing.T) {
	ctx := context.Background()
	limiter := newExportLimiter(2, 300*time.Millisecond)
	releaseAlice, err := limiter.acquire(ctx, "alice")
	if err != nil {
		t.Fatal("first user refused", err)
	}
	releaseBob, err := limiter.acquire(ctx, "bob")
	if err != nil {
		t.Fatal("second user refused while a slot was free", err)
	}

	start := time.Now()
	_, err = limiter.acquire(ctx, "alice")
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("a user's second export waited instead of being refused")
	}
	perUser := busyResponse(t, err)["message"]

	freed := time.AfterFunc(100*time.Millisecond, releaseAlice)
	defer freed.Stop()
	releaseCarol, err := limiter.acquire(ctx, "carol")
	if err != nil {
		t.Fatal("waiting user refused after a slot freed", err)
	}

	start = time.Now()
	_, err = limiter.acquire(ctx, "dave")
	if waited := time.Since(start); waited < 300*time.Millisecond {
		t.Fatal("full gateway refused without waiting", waited)
	}
	global := busyResponse(t, err)["message"]
	if perUser == global || perUser == "" || global == "" {
		t.Fatal("per-user and gateway refusals are not distinguishable", perUser, global)
	}

	releaseBob()
	releaseDave, err := limiter.acquire(ctx, "dave")
	if err != nil {
		t.Fatal("refused user still counted as exporting", err)
	}
	releaseAlice, err = limiter.acquire(ctx, "alice")
	if err == nil {
		releaseAlice()
		t.Fatal("third export admitted past the gateway cap")
	}
	releaseCarol()
	releaseDave()
	releaseAlice, err = limiter.acquire(ctx, "alice")
	if err != nil {
		t.Fatal("released user still counted as exporting", err)
	}
	releaseAlice()
}

func TestExportPreviewAndApplyHoldTheUsersExport(t *testing.T) {
	rt := exportFixture(t, t.TempDir(), func(r *http.Request) (*http.Response, error) {
		switch r.Method + " " + r.URL.Path {
		case "POST /internal/agent-imports/exports/authorize":
			return exportResponse(200, map[string]any{"uid": "u", "slug": "alice", "gatewayId": "shared-a", "agentId": "octogee-alice-coach"})
		case "GET /internal/agent-imports/exports/records/export-held":
			record := map[string]any{"kind": "authored-agent-export", "id": "export-held", "uid": "u", "status": "previewed"}
			payload := map[string]any{}
			for _, k := range []string{"kind", "id", "uid", "slug", "gatewayId", "source", "destination", "changes", "sourceDigest", "assetIdentity", "createdAt"} {
				payload[k] = record[k]
			}
			hash, _ := ExportDigest(payload)
			record["approvalHash"] = hash
			return exportResponse(200, record)
		}
		t.Errorf("export work started while the user's export was held: %s %s", r.Method, r.URL.Path)
		return exportResponse(500, nil)
	})
	release, err := rt.limiter.acquire(context.Background(), "u")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	_, err = rt.Preview(t.Context(), "octogee-alice-coach", "author", "sample")
	busyResponse(t, err)
	payload := map[string]any{}
	for _, k := range []string{"kind", "id", "uid", "slug", "gatewayId", "source", "destination", "changes", "sourceDigest", "assetIdentity", "createdAt"} {
		payload[k] = map[string]any{"kind": "authored-agent-export", "id": "export-held", "uid": "u"}[k]
	}
	hash, _ := ExportDigest(payload)
	_, err = rt.Apply(t.Context(), "export-held", hash)
	busyResponse(t, err)
}
