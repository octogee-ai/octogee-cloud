package publishgatewaytoken

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func envLookup(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestPublishSkipsMissingConfig(t *testing.T) {
	for _, tc := range []struct {
		name string
		env  map[string]string
		want string
	}{
		{"no-token", map[string]string{"GCP_PROJECT_ID": "p", "GATEWAY_ID": "gw-1"}, "OPENCLAW_GATEWAY_TOKEN unset"},
		{"no-project", map[string]string{"OPENCLAW_GATEWAY_TOKEN": "tok", "GATEWAY_ID": "gw-1"}, "GCP_PROJECT_ID unset"},
		{"bad-gateway-id", map[string]string{"OPENCLAW_GATEWAY_TOKEN": "tok", "GCP_PROJECT_ID": "p", "GATEWAY_ID": "GW_BAD"}, "GATEWAY_ID missing or invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs []string
			code := Publish(context.Background(), Options{
				Getenv: envLookup(tc.env),
				Log:    func(m string) { logs = append(logs, m) },
			})
			if code != ExitOK {
				t.Fatalf("code = %d, want 0", code)
			}
			if len(logs) != 1 || !strings.Contains(logs[0], tc.want) {
				t.Fatalf("logs = %v, want substring %q", logs, tc.want)
			}
		})
	}
}

func TestPublishAddsVersionAndPrunesKeepingMinimumTwo(t *testing.T) {
	var calls []string
	var destroyed []string
	var addedPayload string
	hc := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls = append(calls, req.Method+" "+req.URL.Path)
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/projects/p1/secrets/gateway-auth-token-gw-1":
				return jsonResponse(200, `{"name":"projects/p1/secrets/gateway-auth-token-gw-1"}`), nil
			case req.Method == http.MethodPost && req.URL.Path == "/v1/projects/p1/secrets/gateway-auth-token-gw-1:addVersion":
				raw, _ := io.ReadAll(req.Body)
				var body struct {
					Payload struct {
						Data string `json:"data"`
					} `json:"payload"`
				}
				_ = json.Unmarshal(raw, &body)
				decoded, _ := base64.StdEncoding.DecodeString(body.Payload.Data)
				addedPayload = string(decoded)
				return jsonResponse(200, `{"name":"projects/p1/secrets/gateway-auth-token-gw-1/versions/5","state":"ENABLED"}`), nil
			case req.Method == http.MethodGet && req.URL.Path == "/v1/projects/p1/secrets/gateway-auth-token-gw-1/versions":
				return jsonResponse(200, `{"versions":[
					{"name":"projects/p1/secrets/gateway-auth-token-gw-1/versions/1","state":"DESTROYED"},
					{"name":"projects/p1/secrets/gateway-auth-token-gw-1/versions/2","state":"ENABLED"},
					{"name":"projects/p1/secrets/gateway-auth-token-gw-1/versions/3","state":1},
					{"name":"projects/p1/secrets/gateway-auth-token-gw-1/versions/4","state":"ENABLED"},
					{"name":"projects/p1/secrets/gateway-auth-token-gw-1/versions/5","state":"ENABLED"}
				]}`), nil
			case req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, ":destroy"):
				destroyed = append(destroyed, req.URL.Path)
				return jsonResponse(200, `{}`), nil
			default:
				return jsonResponse(500, `{}`), nil
			}
		}),
	}
	var logs []string
	code := Publish(context.Background(), Options{
		HTTPClient:    hc,
		TokenProvider: func(context.Context) (string, error) { return "tok-bearer", nil },
		Getenv: envLookup(map[string]string{
			"OPENCLAW_GATEWAY_TOKEN":      "secret-token-value",
			"GOOGLE_CLOUD_PROJECT":        "p1",
			"GATEWAY_ID":                  "gw-1",
			"GATEWAY_TOKEN_KEEP_VERSIONS": "1",
		}),
		Log: func(m string) { logs = append(logs, m) },
	})
	if code != ExitOK {
		t.Fatalf("code = %d, logs=%v", code, logs)
	}
	if addedPayload != "secret-token-value" {
		t.Fatalf("addedPayload = %q", addedPayload)
	}
	if len(destroyed) != 2 ||
		destroyed[0] != "/v1/projects/p1/secrets/gateway-auth-token-gw-1/versions/3:destroy" ||
		destroyed[1] != "/v1/projects/p1/secrets/gateway-auth-token-gw-1/versions/2:destroy" {
		t.Fatalf("destroyed = %v", destroyed)
	}
}

func TestPublishClassifiesSetupIncompleteAndTransientErrors(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   int
	}{
		{404, ExitSetupIncomplete},
		{403, ExitSetupIncomplete},
		{401, ExitSetupIncomplete},
		{503, ExitTransient},
	} {
		hc := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				return jsonResponse(tc.status, `{"error":"err"}`), nil
			}),
		}
		code := Publish(context.Background(), Options{
			HTTPClient:    hc,
			TokenProvider: func(context.Context) (string, error) { return "tok", nil },
			Getenv: envLookup(map[string]string{
				"OPENCLAW_GATEWAY_TOKEN": "tok",
				"GCP_PROJECT_ID":         "p1",
				"GATEWAY_ID":             "gw-1",
			}),
			Log: func(string) {},
		})
		if code != tc.want {
			t.Fatalf("status=%d code=%d want=%d", tc.status, code, tc.want)
		}
	}
}
