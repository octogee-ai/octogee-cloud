package edgeroutes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

const automationChannel = "abcdefghijklmnopqrstuvwxyz"

func automationJob(id string, edit func(map[string]any)) map[string]any {
	job := map[string]any{
		"id":               id,
		"name":             "Job " + id,
		"enabled":          true,
		"configRevision":   "rev-1",
		"agentId":          "octogee-alice-coach",
		"effectiveAgentId": "octogee-alice-coach",
		"sessionKey":       "agent:octogee-alice-coach:mattermost:channel:" + automationChannel,
		"sessionTarget":    "isolated",
		"payload":          map[string]any{"kind": "agentTurn", "text": "hello"},
		"schedule":         map[string]any{"kind": "cron", "expr": "0 * * * *"},
		"state":            map[string]any{},
	}
	if edit != nil {
		edit(job)
	}
	return job
}

type automationHarness struct {
	t        *testing.T
	mu       sync.Mutex
	jobs     []any
	revision func(call int) string
	get      func(id string) (any, error)
	listResp func(call int, offset int64) any
	calls    []string
	outcome  AutomationAuthOutcome
	authErr  error
	h        http.Handler
}

func newAutomationHarness(t *testing.T, jobs ...any) *automationHarness {
	a := &automationHarness{t: t, jobs: jobs, revision: func(int) string { return "snap-1" }}
	a.outcome = AutomationAuthOutcome{Kind: "authorized", Slug: "alice", GatewayID: "gw-alice", CoachChannelID: automationChannel}
	a.get = func(id string) (any, error) {
		for _, j := range a.jobs {
			if m, ok := j.(map[string]any); ok && m["id"] == id {
				return m, nil
			}
		}
		return nil, errors.New("missing")
	}
	listCalls := 0
	a.h = NewAutomationsHandler(AutomationsConfig{
		LocalGatewayID: func() string { return "gw-alice" },
		AuthorizeOwner: func(context.Context, string, string, string) (AutomationAuthOutcome, error) {
			return a.outcome, a.authErr
		},
		Invoke: func(_ context.Context, method string, params map[string]any) (any, error) {
			a.mu.Lock()
			a.calls = append(a.calls, method)
			a.mu.Unlock()
			switch method {
			case "cron.list":
				listCalls++
				offset, _ := params["offset"].(int64)
				if a.listResp != nil {
					return a.listResp(listCalls, offset), nil
				}
				return map[string]any{"jobs": a.jobs, "snapshotRevision": a.revision(listCalls), "total": json.Number(itoa(len(a.jobs))), "offset": json.Number("0"), "limit": json.Number("200"), "hasMore": false, "nextOffset": nil}, nil
			case "cron.status":
				return map[string]any{"enabled": true, "triggersEnabled": true}, nil
			case "cron.get":
				return a.get(params["id"].(string))
			}
			return nil, errors.New("unexpected native method " + method)
		},
	})
	return a
}

func itoa(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func (a *automationHarness) rpc(body string) (int, map[string]any) {
	a.t.Helper()
	req := WithGatewayID(httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(body)), "gw-alice")
	rec := httptest.NewRecorder()
	a.h.ServeHTTP(rec, req)
	var out map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &out)
	return rec.Code, out
}

func (a *automationHarness) nativeCalls() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.calls...)
}

func listedIDs(out map[string]any) []string {
	result, _ := out["result"].(map[string]any)
	jobs, _ := result["jobs"].([]any)
	ids := []string{}
	for _, j := range jobs {
		ids = append(ids, j.(map[string]any)["id"].(string))
	}
	sort.Strings(ids)
	return ids
}

func TestAutomationsListOnlyJobsTheTenantExplicitlyOwns(t *testing.T) {
	ownerSession := "agent:octogee-alice-coach:mattermost:channel:" + automationChannel
	jobs := []any{
		automationJob("tenant-agent-turn", nil),
		automationJob("explicit-owner", func(j map[string]any) {
			j["owner"] = map[string]any{"agentId": "octogee-alice-coach", "accountId": "alice-coach", "sessionKey": ownerSession}
			j["scheduledToolPolicy"] = map[string]any{"version": json.Number("1"), "mode": "account", "ownerAccountId": "alice-coach", "ownerSessionKey": ownerSession}
		}),
		automationJob("ownerless-system-event", func(j map[string]any) { j["payload"] = map[string]any{"kind": "systemEvent", "text": "x"} }),
		automationJob("ownerless-by-target-only", func(j map[string]any) { delete(j, "agentId"); delete(j, "sessionKey") }),
		automationJob("foreign-stamped", func(j map[string]any) {
			j["owner"] = map[string]any{"agentId": "octogee-bob-coach", "accountId": "bob-coach", "sessionKey": "agent:octogee-bob-coach:mattermost:channel:" + automationChannel}
		}),
		automationJob("foreign-account-policy", func(j map[string]any) {
			j["scheduledToolPolicy"] = map[string]any{"version": json.Number("1"), "mode": "account", "ownerAccountId": "bob-coach", "ownerSessionKey": ownerSession}
		}),
		automationJob("owner-policy-other-session", func(j map[string]any) {
			j["owner"] = map[string]any{"agentId": "octogee-alice-coach", "accountId": "alice-coach", "sessionKey": ownerSession}
			j["scheduledToolPolicy"] = map[string]any{"version": json.Number("1"), "mode": "account", "ownerAccountId": "alice-coach", "ownerSessionKey": "agent:octogee-alice-coach:other"}
		}),
		automationJob("retired-projection-name", func(j map[string]any) {
			j["name"] = "octogee-alice-coach dreaming"
			j["agentId"], j["effectiveAgentId"], j["sessionKey"] = "main", "main", "agent:main:main"
		}),
		automationJob("protected-command", func(j map[string]any) { j["payload"] = map[string]any{"kind": "command", "command": "id"} }),
		automationJob("foreign-execution-session", func(j map[string]any) { j["sessionKey"] = "agent:octogee-bob-coach:main" }),
	}
	a := newAutomationHarness(t, jobs...)
	code, out := a.rpc(`{"method":"cron.list","params":{}}`)
	if got := listedIDs(out); code != 200 || strings.Join(got, ",") != "explicit-owner,tenant-agent-turn" {
		t.Fatalf("%d listed %v", code, got)
	}
	if code, out := a.rpc(`{"method":"cron.status"}`); code != 200 || out["result"].(map[string]any)["jobs"] != float64(2) {
		t.Fatalf("status counts foreign rows: %d %v", code, out)
	}
	for _, id := range []string{"ownerless-system-event", "foreign-stamped", "foreign-account-policy", "retired-projection-name"} {
		if code, out := a.rpc(`{"method":"cron.get","params":{"id":"` + id + `"}}`); code != http.StatusNotFound {
			t.Errorf("get %s: %d %v", id, code, out)
		}
	}
}

func TestAutomationsRefuseMalformedOrChangingNativeInventory(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*automationHarness)
		code  int
		err   string
	}{
		{"a job without a revision", func(a *automationHarness) {
			a.jobs = []any{automationJob("a", func(j map[string]any) { delete(j, "configRevision") })}
		}, http.StatusBadGateway, "invalid_native_automation_inventory"},
		{"a duplicated job", func(a *automationHarness) { a.jobs = []any{automationJob("a", nil), automationJob("a", nil)} }, http.StatusBadGateway, "invalid_native_automation_inventory"},
		{"a page that is not an object", func(a *automationHarness) { a.listResp = func(int, int64) any { return []any{} } }, http.StatusBadGateway, "invalid_native_automation_inventory"},
		{"a page without a snapshot revision", func(a *automationHarness) {
			a.listResp = func(int, int64) any {
				return map[string]any{"jobs": []any{}, "total": json.Number("0"), "offset": json.Number("0"), "limit": json.Number("200"), "hasMore": false, "nextOffset": nil}
			}
		}, http.StatusBadGateway, "invalid_native_automation_inventory"},
		{"a snapshot that changes between pages", func(a *automationHarness) {
			a.listResp = func(call int, offset int64) any {
				if offset == 0 {
					return map[string]any{"jobs": []any{automationJob("a", nil)}, "snapshotRevision": "snap-" + itoa(call), "total": json.Number("2"), "offset": json.Number("0"), "limit": json.Number("1"), "hasMore": true, "nextOffset": json.Number("1")}
				}
				return map[string]any{"jobs": []any{automationJob("b", nil)}, "snapshotRevision": "snap-" + itoa(call), "total": json.Number("2"), "offset": json.Number("1"), "limit": json.Number("1"), "hasMore": false, "nextOffset": nil}
			}
		}, http.StatusConflict, "automation_inventory_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAutomationHarness(t)
			tc.setup(a)
			for _, body := range []string{`{"method":"cron.list","params":{}}`, `{"method":"cron.status"}`} {
				if code, out := a.rpc(body); code != tc.code || out["error"] != tc.err || out["result"] != nil {
					t.Errorf("%s: %d %v", body, code, out)
				}
			}
		})
	}
}

func TestAutomationsRefuseForeignSelectorsMutationsAndUnknownRequestsBeforeNative(t *testing.T) {
	for _, tc := range []struct {
		body, err string
		code      int
	}{
		{`{"method":"cron.list","params":{"agentId":"octogee-bob-coach"}}`, "invalid_automation_scope", 400},
		{`{"method":"cron.runs","params":{"agentId":"octogee-bob-coach"}}`, "invalid_automation_scope", 400},
		{`{"method":"cron.runs","params":{"scope":"gateway"}}`, "invalid_automation_scope", 400},
		{`{"method":"cron.list","params":{"includeDeliveryPreviews":true}}`, "automation_delivery_previews_unavailable", 400},
		{`{"method":"cron.add","params":{"name":"x"}}`, "automation_read_only", 403},
		{`{"method":"cron.update","params":{"id":"tenant"}}`, "automation_read_only", 403},
		{`{"method":"cron.run","params":{"id":"tenant"}}`, "automation_read_only", 403},
		{`{"method":"cron.remove","params":{"id":"tenant"}}`, "automation_read_only", 403},
		{`{"method":"cron.wake","params":{}}`, "unsupported_automation_operation", 400},
		{`{"method":"config.patch","params":{}}`, "unsupported_automation_operation", 400},
		{`{"method":"cron.list","params":{},"agentId":"octogee-bob-coach"}`, "invalid_automation_request", 400},
		{`{"method":"cron.get","params":{"id":"tenant","agentId":"octogee-bob-coach"}}`, "invalid_automation_request", 400},
	} {
		a := newAutomationHarness(t, automationJob("tenant", nil))
		if code, out := a.rpc(tc.body); code != tc.code || out["error"] != tc.err || len(a.nativeCalls()) != 0 {
			t.Errorf("%s: %d %v native=%v", tc.body, code, out, a.nativeCalls())
		}
	}
}

func TestAutomationGetRefusesAJobWhoseOwnerOrDefinitionChangedSinceInventory(t *testing.T) {
	for _, tc := range []struct {
		name   string
		native map[string]any
	}{
		{"a new owner", automationJob("tenant", func(j map[string]any) {
			j["owner"] = map[string]any{"agentId": "octogee-bob-coach", "accountId": "bob-coach", "sessionKey": "agent:octogee-bob-coach:mattermost:channel:" + automationChannel}
		})},
		{"a new definition", automationJob("tenant", func(j map[string]any) { j["configRevision"] = "rev-2" })},
		{"a protected payload", automationJob("tenant", func(j map[string]any) { j["payload"] = map[string]any{"kind": "script"} })},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAutomationHarness(t, automationJob("tenant", nil))
			a.get = func(string) (any, error) { return tc.native, nil }
			if code, out := a.rpc(`{"method":"cron.get","params":{"id":"tenant"}}`); code != http.StatusConflict || out["error"] != "automation_inventory_changed" || out["result"] != nil {
				t.Fatalf("%d %v", code, out)
			}
		})
	}
}

func TestAutomationsAnswerOnlyAnAuthorizedOwnerOnThisGateway(t *testing.T) {
	for _, tc := range []struct {
		name    string
		gateway string
		outcome AutomationAuthOutcome
		authErr error
		code    int
	}{
		{"another gateway's path", "gw-other", AutomationAuthOutcome{Kind: "authorized", Slug: "alice", GatewayID: "gw-alice"}, nil, 404},
		{"an unauthenticated caller", "gw-alice", AutomationAuthOutcome{Kind: "unauthenticated"}, nil, 401},
		{"a caller without the gateway", "gw-alice", AutomationAuthOutcome{Kind: "not_found"}, nil, 404},
		{"a forbidden caller", "gw-alice", AutomationAuthOutcome{Kind: "forbidden"}, nil, 403},
		{"a coach channel not ready", "gw-alice", AutomationAuthOutcome{Kind: "coach_channel_not_ready"}, nil, 409},
		{"an unavailable broker", "gw-alice", AutomationAuthOutcome{}, errors.New("down"), 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAutomationHarness(t, automationJob("tenant", nil))
			a.outcome, a.authErr = tc.outcome, tc.authErr
			req := WithGatewayID(httptest.NewRequest(http.MethodPost, "/rpc", strings.NewReader(`{"method":"cron.list","params":{}}`)), tc.gateway)
			rec := httptest.NewRecorder()
			a.h.ServeHTTP(rec, req)
			if rec.Code != tc.code || strings.Contains(rec.Body.String(), "tenant") || len(a.nativeCalls()) != 0 {
				t.Fatalf("%d %s native=%v", rec.Code, rec.Body, a.nativeCalls())
			}
		})
	}
}
