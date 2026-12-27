package adminapi

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestRollbackReasonLimitCountsCharactersAsTypeScript(t *testing.T) {
	id := "rebuild-" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, reason string
		refused      bool
	}{
		{"500 CJK characters", strings.Repeat("あ", 500), false},
		{"501 CJK characters", strings.Repeat("あ", 501), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(map[string]any{"reason": tc.reason, "plan": map[string]any{
				"operationId": id, "uid": "user-1", "sourceGatewayId": "shared-a", "targetGatewayId": "shared-b",
				"sourceAssignmentEpoch": 1, "targetAssignmentEpoch": 2, "parkedAt": 3,
			}})
			req := httptest.NewRequest("POST", "/operations/"+id+"/rollback-durable-rebuild?dryRun=true", strings.NewReader(string(body)))
			req.SetPathValue("id", id)
			req = req.WithContext(WithActor(req.Context(), ActorInfo{UID: "operator"}))
			rec := httptest.NewRecorder()
			handleRollbackRebuild(&ServerDeps{Store: &platformstate.Store{}})(rec, req)
			refused := rec.Code == 400 && strings.Contains(rec.Body.String(), "An exact rollback plan and reason are required")
			if refused != tc.refused {
				t.Fatalf("rollback = %d %s, want refused=%v", rec.Code, rec.Body, tc.refused)
			}
		})
	}
}
