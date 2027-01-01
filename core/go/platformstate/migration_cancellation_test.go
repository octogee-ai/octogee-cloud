package platformstate

import "testing"

func TestDeferredMigrationCancellation(t *testing.T) {
	t.Parallel()
	op := OperationRecord{Kind: "migrate-user", ID: "op", Input: map[string]any{"uid": "u1", "fromGatewayId": "a", "toGatewayId": "b"}}
	op.UserMigrationV2 = map[string]any{"operationId": "op", "uid": "u1", "sourceGatewayId": "a", "targetGatewayId": "b"}
	for _, tc := range []struct {
		phase string
		want  bool
	}{{"copying", false}, {"sourceQuiesced", true}, {"targetVerified", true}, {"complete", true}} {
		op.UserMigrationV2["phase"] = tc.phase
		if op.MigrationCancellationDeferred() != tc.want {
			t.Error(tc.phase)
		}
	}
	op.UserMigrationV2["uid"] = "u2"
	if op.MigrationCancellationDeferred() {
		t.Fatal("foreign migration")
	}
	op.SchedulerHandoff = map[string]any{"uid": "u1", "fromGatewayId": "a", "toGatewayId": "b", "forwardRecovery": map[string]any{"phase": "source-flushed", "schemaVersion": 1, "sourceEpoch": float64(0)}}
	for _, tc := range []struct {
		claim string
		want  bool
	}{{"mig-op:scheduler:1:claim:2", true}, {"mig-op:scheduler:01:claim:2", false}, {"mig-wrong:scheduler:1:claim:2", false}} {
		op.SchedulerHandoff["migrationId"] = tc.claim
		if op.MigrationCancellationDeferred() != tc.want {
			t.Error(tc.claim)
		}
	}
	op.Input["durableRebuild"] = true
	op.SourceRuntimeRecovery = map[string]any{"savedAt": float64(400), "kind": "durable-rebuild"}
	if !op.MigrationCancellationDeferred() {
		t.Fatal("missing saved rebuild")
	}
}
