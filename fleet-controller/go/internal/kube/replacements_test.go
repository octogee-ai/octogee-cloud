package kube

import (
	"testing"
	"time"
)

func TestReplacementAtLoss(t *testing.T) {
	const now = 1_000_000_000
	tracker := NewPodReplacementTracker(0)
	pod := GatewayPodDiagnostic{UID: strPtr("a"), Name: "pod-a", NodeName: strPtr("node"), ReplicaSetUID: strPtr("rs"), InstanceID: strPtr("111")}
	initial := GatewayPodDiagnostics{Pods: []GatewayPodDiagnostic{pod}, TotalPods: 1}
	previous, h, losses := tracker.Reconcile(nil, nil, initial, now-1000)
	if len(previous) != 1 || previous[0].UID != "a" || h != nil || len(losses) > 0 {
		t.Fatalf("initial history %v %v", previous, h)
	}
	for _, tc := range []struct {
		name             string
		diag             GatewayPodDiagnostics
		retained, losses int
	}{
		{"no observation", GatewayPodDiagnostics{Status: PodStatusUnknown}, 1, 0},
		{"missing identity", GatewayPodDiagnostics{Pods: []GatewayPodDiagnostic{{Name: "bad"}}}, 1, 0},
		{"incomplete list", GatewayPodDiagnostics{TotalPods: 1, ReplicaSets: []GatewayReplicaSetSummary{}}, 1, 0},
		{"replicas unreadable", GatewayPodDiagnostics{}, 1, 0},
		{"deleted generation", GatewayPodDiagnostics{ReplicaSets: []GatewayReplicaSetSummary{}}, 0, 0},
		{"paused", GatewayPodDiagnostics{ReplicaSets: []GatewayReplicaSetSummary{{UID: "rs", ObservedReplicas: 1}}}, 0, 0},
		{"pod list behind", GatewayPodDiagnostics{ReplicaSets: []GatewayReplicaSetSummary{{UID: "rs", DesiredReplicas: 1, ObservedReplicas: 1}}}, 1, 0},
		{"lost without successor", GatewayPodDiagnostics{ReplicaSets: []GatewayReplicaSetSummary{{UID: "rs", DesiredReplicas: 1}}}, 0, 1},
		{"replacement", GatewayPodDiagnostics{Pods: []GatewayPodDiagnostic{{UID: strPtr("b"), ReplicaSetUID: strPtr("rs")}}, TotalPods: 1, ReplicaSets: []GatewayReplicaSetSummary{{UID: "rs", DesiredReplicas: 1, ObservedReplicas: 1}}}, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := &GatewayPodReplacements{RecentAt: []int64{now - int64(7*24*time.Hour/time.Millisecond), now - 42}, Total: 4}
			next, history, gone := tracker.Reconcile(previous, old, tc.diag, now)
			if len(next) != tc.retained || len(gone) != tc.losses || history.Total != 4+tc.losses {
				t.Fatalf("retained %v, lost %v, history %+v", next, gone, history)
			}
			if len(gone) > 0 && (*history.LastVacatedPodUID != "a" || *history.LastVacatedInstanceID != "111" || len(history.RecentAt) != 2 || history.RecentAt[0] != now-42) {
				t.Fatalf("vacated %+v", history)
			}
			_, again, repeat := tracker.Reconcile(next, history, tc.diag, now+10)
			if len(repeat) > 0 || again.Total != history.Total {
				t.Fatal("counted a loss twice")
			}
		})
	}
}

func TestReplacementWindowKeepsNewestAndBoundsStorage(t *testing.T) {
	old := &GatewayPodReplacements{RecentAt: make([]int64, 4096)}
	for i := range old.RecentAt {
		old.RecentAt[i] = int64(i)
	}
	previous := []GatewayPodPlacement{{UID: "first", ReplicaSetUID: strPtr("rs")}, {UID: "last", ReplicaSetUID: strPtr("rs")}}
	diag := GatewayPodDiagnostics{ReplicaSets: []GatewayReplicaSetSummary{{UID: "rs", DesiredReplicas: 2}}}
	_, next, _ := NewPodReplacementTracker(0).Reconcile(previous, old, diag, 5000)
	if cap(next.RecentAt) > MaxRecentPodReplacements || len(next.RecentAt) != MaxRecentPodReplacements || next.RecentAt[0] != 4096-MaxRecentPodReplacements+2 || next.RecentAt[MaxRecentPodReplacements-1] != 5000 || next.Total != 2 || *next.LastVacatedPodUID != "last" || old.RecentAt[4095] != 4095 {
		t.Fatalf("unexpected replacement history %+v", next)
	}
}
