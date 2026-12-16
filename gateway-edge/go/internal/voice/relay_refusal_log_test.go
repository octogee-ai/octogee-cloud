package voice

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestVoiceEventRelayLogsEachEventItRefuses(t *testing.T) {
	var logged []string
	relay, err := NewVoiceEventRelay("gateway-token", 30*time.Second, nil, func(msg string, fields map[string]any) {
		logged = append(logged, msg+" "+fmt.Sprint(fields))
	})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, remote, auth, body string
		status                   int
		want                     string
	}{
		{"too large", "127.0.0.1:1", "Bearer gateway-token", `{"schemaVersion":1,"agentId":"octogee-alice-coach","event":{"kind":"agent","runId":"run-1","stream":"tool","ts":1,"sessionKey":"sk-1","data":{"result":"` + strings.Repeat("x", 70*1024) + `"}}}`, http.StatusRequestEntityTooLarge, "voice relay refused an event map[error:body_too_large status:413]"},
		{"wrong credential", "127.0.0.1:1", "Bearer wrong", `{}`, http.StatusUnauthorized, "voice relay refused an event map[error:unauthorized status:401]"},
		{"malformed event", "127.0.0.1:1", "Bearer gateway-token", `{"schemaVersion":1,"agentId":"octogee-alice-coach","event":{"kind":"agent"}}`, http.StatusUnprocessableEntity, "voice relay refused an event map[error:invalid_event status:422]"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			logged = nil
			req := httptest.NewRequest(http.MethodPost, VoiceEventRelayPath, strings.NewReader(tc.body))
			req.RemoteAddr = tc.remote
			req.Header.Set("Authorization", tc.auth)
			rec := httptest.NewRecorder()
			relay.ServeHTTP(rec, req)
			if rec.Code != tc.status || len(logged) != 1 || logged[0] != tc.want {
				t.Fatalf("answered %d, logged %q", rec.Code, logged)
			}
		})
	}
}
