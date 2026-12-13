package metrics

import (
	"strings"
	"testing"
)

func TestRenderGitKeyGaugeBoundedLabels(t *testing.T) {
	m := New()
	m.Attempt("succeeded", "Converged")
	m.LeaseExpiredSeen(2)
	m.SetLeasesHeld(3)
	m.HostCall("chat", "ensureUser", "ok", 0.25)

	out := m.Render(WorkSnapshot{
		States: map[string]int64{
			"queued":   1,
			"running":  2,
			"retrying": 0,
			"parked":   0,
			"idle":     4,
		},
		GitKeys: []GitKeyRowCount{
			{Status: "False", Reason: "GitKeyNotOnHost", Count: 2},
			{Status: "Maybe", Reason: "user-supplied text", Count: 1},
		},
		OldestDueSeconds:     12.5,
		GenerationLagSeconds: 3.25,
	})

	for _, want := range []string{
		`provisioning_work{state="queued"} 1`,
		`provisioning_git_keys{status="False",reason="GitKeyNotOnHost"} 2`,
		`provisioning_git_keys{status="Unrecognized",reason="Unrecognized"} 1`,
		`provisioning_oldest_due_seconds 12.5`,
		`provisioning_generation_lag_seconds 3.25`,
		`provisioning_attempts_total{result="succeeded",reason="Converged"} 1`,
		`provisioning_lease_expired_total 2`,
		`provisioning_leases_held 3`,
		`provisioning_host_call_seconds_sum{host="chat",operation="ensureUser",status="ok"} 0.25`,
		`provisioning_host_call_seconds_count{host="chat",operation="ensureUser",status="ok"} 1`,
	} {
		if !strings.Contains(out, want) {
			t.Fatalf("metrics output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "user-supplied text") {
		t.Fatalf("metrics output leaked stored reason text:\n%s", out)
	}
}
