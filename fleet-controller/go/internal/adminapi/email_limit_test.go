package adminapi

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNewAccountEmailLimitCountsCharactersAsTypeScript(t *testing.T) {
	for _, tc := range []struct {
		name, email string
		status      int
	}{
		{"254 characters with an accented local part", strings.Repeat("é", 242) + "@example.com", 501},
		{"255 characters with an accented local part", strings.Repeat("é", 243) + "@example.com", 400},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"name": "alice", "email": tc.email})
			rec := httptest.NewRecorder()
			handleCreateUserAccount(&ServerDeps{})(rec, httptest.NewRequest("POST", "/users/accounts", strings.NewReader(string(body))))
			if rec.Code != tc.status {
				t.Fatalf("create account = %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
		})
	}
}
