package migration

import (
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestOnlyAutomaticBuilderMayDeferReturnCleanup(t *testing.T) {
	var m moveSession
	m.Request.ReturnLease = "builder-lease"
	m.Operation.ID = "return"
	m.Operation.Input = map[string]any{"source": "builder-activation-lease"}
	m.User.ActivationLease = platformstate.UserActivationLease{"status": "returning", "returnOperationId": "return"}
	if !m.CanStopReturn() {
		t.Fatal("automatic Builder return declined")
	}
	for _, change := range []func(*moveSession){
		func(s *moveSession) { s.User.OpenClaw.ManagedBy = "operator" },
		func(s *moveSession) { s.Request.ReturnLease = "operator-reuse" },
		func(s *moveSession) { s.Operation.Input = nil },
		func(s *moveSession) { s.Operation.ID = "other" },
	} {
		candidate := m
		change(&candidate)
		if candidate.CanStopReturn() {
			t.Fatal("admitted an operator move or mismatched return")
		}
	}
}
