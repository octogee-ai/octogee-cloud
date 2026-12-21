package surge

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestNativeStagePersistsSnapshot(t *testing.T) {
	privPEM, _ := testKeyPair(t)
	agent := "octogee-alice-coach"
	rawSnap := map[string]any{
		"version":        1,
		"operationId":    "op-1",
		"agentIds":       []any{agent},
		"jobs":           []any{map[string]any{"id": "j1", "agentId": agent}},
		"scratch":        []any{},
		"retainedJobIds": []any{"r1"},
		"extraMeta":      "keep-me",
	}
	client := &SurgeRuntimeClient{
		PrivateKey: privPEM,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			var body map[string]any
			_ = json.Unmarshal(raw, &body)
			rec := httptest.NewRecorder()
			phase, _ := body["phase"].(string)
			opID, _ := body["migrationId"].(string)
			rsp := map[string]any{"operationId": opID, "phase": phase, "drained": true, "agentIds": []any{agent}}
			switch phase {
			case "stage-requester":
				rsp["stageRequesterProfileId"] = "profile-1"
				rsp["agentIds"] = []any{}
			case "export":
				rsp["snapshot"] = rawSnap
			}
			_ = json.NewEncoder(rec).Encode(rsp)
			return rec.Result(), nil
		}),
	}
	src := MoveEndpoint{GatewayID: "iso-1", Slug: "alice", MigrationID: "mig-1", Pod: SurgePod{UID: "p-src", PodIP: "10.0.0.1"}}
	dst := MoveEndpoint{GatewayID: "shared-1", Slug: "alice", MigrationID: "mig-1", Pod: SurgePod{UID: "p-dst", PodIP: "10.0.0.2"}}
	proof, err := client.NativeStage(context.Background(), src, dst, "op-1", func(context.Context) error { return nil })
	if err != nil {
		t.Fatalf("NativeStage failed: %v", err)
	}
	gotSnap, ok := proof["snapshot"].(map[string]any)
	if !ok || gotSnap == nil {
		t.Fatalf("expected NativeStage to persist snapshot in proof, got %+v", proof)
	}
	if gotSnap["extraMeta"] != "keep-me" || gotSnap["operationId"] != "op-1" {
		t.Fatalf("expected raw snapshot fields preserved, got %+v", gotSnap)
	}
}

func TestIsSchedulerMissingOperation(t *testing.T) {
	if !IsSchedulerMissingOperation(&SchedulerError{
		Status:  500,
		Code:    "scheduler migration failed",
		Message: "Cron migration requires an exact nonempty agentIds scope",
	}) {
		t.Fatal("expected exact OpenClaw missing-operation error to match")
	}
	if IsSchedulerMissingOperation(&SchedulerError{
		Status:  500,
		Code:    "scheduler migration failed",
		Message: "Cron migration target job conflict",
	}) {
		t.Fatal("expected unrelated conflict error not to match")
	}
	if IsSchedulerMissingOperation(&SchedulerError{
		Status:  400,
		Code:    "invalid_request",
		Message: "Cron migration requires an exact nonempty agentIds scope",
	}) {
		t.Fatal("expected non-500 error not to match")
	}
	if IsSchedulerMissingOperation(nil) {
		t.Fatal("expected nil not to match")
	}
}

func TestStageSchedulerValidatesScopeAndOperation(t *testing.T) {
	privPEM, _ := testKeyPair(t)
	agent := "octogee-alice-coach"
	target := SurgePod{UID: "p-dst", PodIP: "10.0.0.2"}
	snap := map[string]any{
		"version":     1,
		"operationId": "op-stage",
		"agentIds":    []any{agent},
		"jobs":        []any{},
		"scratch":     []any{},
		"extraMeta":   "keep",
	}
	var gotBody map[string]any
	rspAgents := []any{agent}
	rspOp := "op-stage"
	client := &SurgeRuntimeClient{
		PrivateKey: privPEM,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			_ = json.Unmarshal(raw, &gotBody)
			rec := httptest.NewRecorder()
			_ = json.NewEncoder(rec).Encode(map[string]any{
				"operationId": rspOp,
				"phase":       "stage",
				"drained":     true,
				"agentIds":    rspAgents,
			})
			return rec.Result(), nil
		}),
	}
	if err := client.StageScheduler(context.Background(), target, "shared-1", "alice", "op-stage", []string{agent}, snap); err != nil {
		t.Fatalf("StageScheduler failed: %v", err)
	}
	if gotBody["phase"] != "stage" || gotBody["migrationId"] != "op-stage" || gotBody["slug"] != "alice" {
		t.Fatalf("unexpected stage request body: %+v", gotBody)
	}
	gotSnap, _ := gotBody["snapshot"].(map[string]any)
	if gotSnap["extraMeta"] != "keep" {
		t.Fatalf("expected raw snapshot preserved in stage request, got %+v", gotSnap)
	}
	if err := client.StageScheduler(context.Background(), target, "shared-1", "alice", "other-op", []string{agent}, snap); err == nil {
		t.Fatal("expected mismatched snapshot operationId to fail")
	}
	rspAgents = []any{"octogee-alice-other"}
	if err := client.StageScheduler(context.Background(), target, "shared-1", "alice", "op-stage", []string{agent}, snap); err == nil {
		t.Fatal("expected mismatched stage ack scope to fail")
	}
	rspAgents = []any{agent}
	rspOp = "wrong-op"
	if err := client.StageScheduler(context.Background(), target, "shared-1", "alice", "op-stage", []string{agent}, snap); err == nil {
		t.Fatal("expected mismatched stage ack operationId to fail")
	}
}
