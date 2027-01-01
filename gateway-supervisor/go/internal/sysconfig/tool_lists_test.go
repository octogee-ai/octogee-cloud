package sysconfig

import (
	"slices"
	"strings"
	"testing"
)

func TestSupervisorToolListBoundariesStayDisjoint(t *testing.T) {
	t.Parallel()
	coachAllowed := SharedCoachAllowedTools()
	wantCoachAllowed := slices.Concat(SharedCoachCoreTools(), UserWorkflowTools())
	if !slices.Equal(coachAllowed, wantCoachAllowed) {
		t.Errorf("SharedCoachAllowedTools = %v, want %v", coachAllowed, wantCoachAllowed)
	}
	if got := SharedUnknownAgentAllowedTools(); !slices.Equal(got, []string{"session_status"}) {
		t.Errorf("SharedUnknownAgentAllowedTools = %v, want [session_status]", got)
	}

	deniedCode := UserCodeDeniedTools()
	for _, tool := range UserStructuredAvailableTools() {
		if slices.Contains(deniedCode, tool) {
			t.Errorf("structured tool %q appears in UserCodeDeniedTools", tool)
		}
	}

	projAllowed := ProjectAgentAllowedTools()
	projDenied := ProjectAgentDeniedTools()
	for _, tool := range projAllowed {
		if slices.Contains(projDenied, tool) {
			t.Errorf("project agent tool %q is both allowed and denied", tool)
		}
	}
	for _, tool := range ProductivityToolNames() {
		if !strings.HasPrefix(tool, "octogee_google_") && !strings.HasPrefix(tool, "octogee_obsidian_") {
			t.Errorf("unexpected productivity tool prefix: %q", tool)
		}
		if !slices.Contains(projDenied, tool) {
			t.Errorf("productivity tool %q is missing from ProjectAgentDeniedTools", tool)
		}
	}
}
