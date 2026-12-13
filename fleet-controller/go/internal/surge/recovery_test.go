package surge

import (
	"context"
	"testing"
)

func TestUnsafeSurgeCannotReleaseTarget(t *testing.T) {
	pods := []SurgePod{{UID: "source", Image: "old", Ready: true}, {UID: "target", Image: "new"}}
	for _, tc := range []struct {
		name  string
		pods  []SurgePod
		state string
	}{
		{"missing transfer", pods, "serving"}, {"no source", pods[1:], "serving"}, {"uncertain custody", pods, "quiescing"}, {"ambiguous target", append(pods, SurgePod{UID: "target2", Image: "new"}), "serving"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := OrchestrateSurgeHandoff(context.Background(), SurgeHandoffDeps{
				ListPods: func(context.Context, string) (SurgePodSnapshot, error) { return SurgePodSnapshot{Pods: tc.pods}, nil },
				ReadAssignments: func(context.Context, string) ([]SurgeAssignment, error) {
					return []SurgeAssignment{{UID: "uid", Slug: "slug", State: tc.state}}, nil
				},
				ReadPodHealth: func(context.Context, SurgePod, string) (*SurgePodHealth, error) {
					return &SurgePodHealth{FleetSignatureCapability: "gateway-scoped"}, nil
				},
				CompleteHandoff: func(context.Context, string, SurgePod, string) error {
					t.Fatal("released target without custody")
					return nil
				},
			}, "shared", "new")
			if err == nil {
				t.Fatal("unsafe transfer was admitted")
			}
		})
	}
}
