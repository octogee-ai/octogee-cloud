package adminapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type pageSource func(context.Context, string, string, int, string) ([]any, string, error)

func (p pageSource) List(ctx context.Context, filter, order string, n int, token string) ([]any, string, error) {
	return p(ctx, filter, order, n, token)
}
func logsHandler(source LogEntriesSource) http.HandlerFunc {
	handler := handleAdminLogs(&ServerDeps{Namespace: "fixture-ns", LogsSource: source, Now: func() time.Time { return time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC) }})
	return func(w http.ResponseWriter, r *http.Request) {
		handler(w, r.WithContext(WithActor(r.Context(), ActorInfo{IsAdmin: true, verifiedBearer: true})))
	}
}

func TestAdminLogsValidation(t *testing.T) {
	for _, query := range []string{"unknown=1", "service=a&service=b", "gateway=bad%22", "service=", "level=loud", "user=a+b", "migration=x%22", "follow=yes", "since=2m", "follow=false&since=0s", "follow=false&since=9999999999999999999999d", "level=%zz"} {
		w := httptest.NewRecorder()
		logsHandler(nil)(w, httptest.NewRequest("GET", "/logs?"+query, nil))
		if w.Code != 400 {
			t.Errorf("accepted %s: %d", query, w.Code)
		}
	}
	w := httptest.NewRecorder()
	logsHandler(nil)(w, httptest.NewRequest("GET", "/logs", nil))
	if w.Code != 503 {
		t.Fatal(w.Code)
	}
}

func TestAdminLogsHistory(t *testing.T) {
	calls := 0
	source := pageSource(func(_ context.Context, filter, order string, n int, token string) ([]any, string, error) {
		calls++
		for _, part := range []string{`resource.labels.namespace_name="fixture-ns"`, `"ai.octogee.namespace"="fixture-ns"`, `jsonPayload.gatewayId="gw-a"`, `"ai.octogee.gateway-id"="gw-a"`, `"migration:1_a"`, `timestamp>="2026-11-10T10:00:00.000Z"`} {
			if !strings.Contains(filter, part) {
				t.Errorf("missing scope %s", part)
			}
		}
		if order != "timestamp desc" || n != 1000 {
			t.Fatal(order, n)
		}
		if calls == 1 {
			row := func(service, slug string, level float64) any {
				return map[string]any{"timestamp": "2026-11-10T11:59:58.222222222Z", "resource": map[string]any{"type": "k8s_container", "labels": map[string]any{"pod_name": "controller-a"}}, "jsonPayload": map[string]any{"service": service, "builderSlug": slug, "msg": "\x1b[32m2026-11-10T11:59:58Z waiting\x1b[0m", "level": level, "status": 503.0, "category": "startup"}}
			}
			return []any{row("glm-controller", "ada", 50), row("api", "ada", 50), row("glm-controller", "other", 50), row("glm-controller", "ada", 20)}, "p2", nil
		}
		if calls != 2 || token != "p2" {
			t.Fatal("unexpected page")
		}
		return []any{map[string]any{"timestamp": "2026-11-10T11:59:01Z", "resource": map[string]any{"type": "gce_instance", "labels": map[string]any{"instance_id": "123"}}, "jsonPayload": map[string]any{"message": `{"msg":"gateway ready","severity":"warn"}`, "container": map[string]any{"metadata": map[string]any{"ai.octogee.container": "octogee-gateway", "ai.octogee.gateway-id": "gw-a", "ai.octogee.builder-slug": "ada"}}}}}, "", nil
	})
	w := httptest.NewRecorder()
	logsHandler(source)(w, httptest.NewRequest("GET", "/logs?follow=false&since=2h&service=glm-controller,gateway&user=ada,bob&gateway=gw-a&migration=migration:1_a&level=warn", nil))
	lines := strings.Split(strings.TrimSpace(w.Body.String()), "\n")
	if w.Code != 200 || len(lines) != 2 || w.Header().Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("bad history %d %v", w.Code, lines)
	}
	for i, want := range []map[string]string{
		{"message": "gateway ready", "severity": "WARNING", "service": "gateway", "instance": "123", "gatewayId": "gw-a", "user": "ada"},
		{"message": "waiting", "severity": "ERROR", "service": "cowboy", "instance": "controller-a", "timestamp": "2026-11-10T11:59:58.222Z"},
	} {
		var got map[string]any
		if json.Unmarshal([]byte(lines[i]), &got) != nil {
			t.Fatal("not JSON")
		}
		for k, v := range want {
			if got[k] != v {
				t.Errorf("%s=%v want %s", k, got[k], v)
			}
		}
		details, ok := got["details"].(map[string]any)
		if !ok || len(details) != i || i == 1 && details["status"] != 503.0 {
			t.Errorf("bad details %v", details)
		}
	}
}

func TestLogHistoryLimitAndPartialFailure(t *testing.T) {
	for _, scenario := range []string{"error", "entries", "pages"} {
		calls := 0
		source := pageSource(func(_ context.Context, _ string, _ string, n int, _ string) ([]any, string, error) {
			calls++
			if scenario == "error" && calls == 2 {
				return nil, "", errors.New("fixture upstream error")
			}
			if calls > 20 {
				t.Fatal("page limit")
			}
			var entries []any
			if scenario != "pages" {
				for i := 0; i < n-1; i++ {
					entries = append(entries, map[string]any{"timestamp": "2026-11-10T11:59:01Z"})
				}
			}
			return entries, "more", nil
		})
		w := httptest.NewRecorder()
		logsHandler(source)(w, httptest.NewRequest("GET", "/logs?follow=false", nil))
		if scenario == "error" {
			if w.Code != 500 || strings.Contains(w.Body.String(), "fixture") || strings.Contains(w.Body.String(), "timestamp") {
				t.Fatal("leaked partial history or error")
			}
			continue
		}
		if !strings.Contains(w.Body.String(), `"truncated":true`) || scenario == "pages" && calls != 20 || scenario == "entries" && strings.Count(w.Body.String(), "\n") != 1001 {
			t.Errorf("%s was not truncated", scenario)
		}
	}
}

func TestLogsFollow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		calls := 0
		first := map[string]any{"insertId": "1", "timestamp": "2026-11-10T11:59:55Z", "receiveTimestamp": "2026-11-10T12:00:01Z", "textPayload": "first"}
		second := map[string]any{"timestamp": "2026-11-10T11:59:56Z", "textPayload": "second"}
		started := time.Now()
		source := pageSource(func(_ context.Context, filter, order string, n int, token string) ([]any, string, error) {
			calls++
			if order != "timestamp asc" || n != 1000 {
				t.Fatal("bad follow request")
			}
			switch calls {
			case 1, 2:
				if !strings.Contains(filter, `receiveTimestamp>="2026-11-10T11:59:50.000Z"`) || time.Since(started) != 0 {
					t.Fatal("changed filter between pages")
				}
				if calls == 1 {
					return []any{first}, "more", nil
				}
				if token != "more" {
					t.Fatal("lost page")
				}
				return []any{second}, "", nil
			case 3:
				if !strings.Contains(filter, `receiveTimestamp>="2026-11-10T11:59:51.000Z"`) || time.Since(started) != 5*time.Second {
					t.Fatal("unexpected overlap or interval")
				}
				return []any{first, second}, "", nil
			default:
				cancel()
				return nil, "", ctx.Err()
			}
		})
		w := httptest.NewRecorder()
		logsHandler(source)(w, httptest.NewRequestWithContext(ctx, "GET", "/logs", nil))
		if calls != 4 || !w.Flushed || strings.Count(w.Body.String(), "\n") != 2 || !strings.Contains(w.Body.String(), "second") {
			t.Fatal(w.Body.String())
		}
	})
}

func TestLogsStreamFailure(t *testing.T) {
	calls := 0
	source := pageSource(func(context.Context, string, string, int, string) ([]any, string, error) {
		calls++
		if calls == 1 {
			return nil, "next", nil
		}
		return nil, "", errors.New("quota")
	})
	w := httptest.NewRecorder()
	defer func() {
		if recover() != http.ErrAbortHandler || !w.Flushed || w.Body.Len() != 0 {
			t.Fatal("expected aborted stream")
		}
	}()
	logsHandler(source)(w, httptest.NewRequest("GET", "/logs", nil))
}
