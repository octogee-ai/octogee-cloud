package adminapi

import (
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestValidRetryParentAndRollbackScheduleAcceptTimedSteps(t *testing.T) {
	from, to := "shared-source", "shared-target"
	uid, slug := "u-sample", "sample"
	a := platformstate.GatewayAssignment{UID: uid, Slug: slug, GatewayID: from, Epoch: 2}
	opID := SharedDrainMove(a, to, 0).ID
	origin, actor := "automatic", placementActor
	errMsg := rollbackComplete
	rolledBack := true
	attempts := 1
	started, flushAt, savedAt, failedAt, schedAt, completed := int64(1000), int64(1200), int64(1400), int64(1700), int64(1900), int64(2200)

	preSavedSteps := []any{
		map[string]any{"name": "resume-source-scheduler", "status": "done", "startedAt": failedAt, "completedAt": schedAt},
		map[string]any{"name": "resume-source-ingress", "status": "done", "startedAt": schedAt, "completedAt": completed},
	}
	base := platformstate.OperationRecord{
		ID:          opID,
		Kind:        "migrate-user",
		Status:      "failed",
		Origin:      &origin,
		CreatedBy:   &actor,
		InputUID:    &uid,
		GatewayID:   &to,
		StartedAt:   &started,
		CompletedAt: &completed,
		Attempts:    &attempts,
		RolledBack:  &rolledBack,
		Error:       &errMsg,
		Input: map[string]any{
			"source":              placementSource,
			"uid":                 uid,
			"userSlug":            slug,
			"fromGatewayId":       from,
			"toGatewayId":         to,
			"expectedSourceEpoch": a.Epoch,
			"durableRebuild":      true,
			"sourcePodUid":        "pod-src-1",
			"plannedSharedRestore": map[string]any{
				"targetPodUid":  "pod-dst-1",
				"targetPodName": "shared-target-0",
			},
		},
		Steps: preSavedSteps,
		AttemptHistory: []any{
			map[string]any{
				"attempt":        1,
				"startedAt":      started,
				"completedAt":    completed,
				"classification": "terminal",
				"error":          rollbackComplete,
				"steps":          preSavedSteps,
			},
		},
		SourceRuntimeRecovery: map[string]any{"sharedSourceRollback": "complete"},
	}

	if !validRetryParent(base) {
		t.Fatal("pre-saved rollback with startedAt/completedAt rejected by validRetryParent")
	}
	if !rollbackSchedule(base, nil) {
		t.Fatal("pre-saved rollback with nil transfer rejected by rollbackSchedule")
	}
	if len(base.Steps) != 2 || !reflect.DeepEqual(base.Steps, rebuildMap(base.AttemptHistory[len(base.AttemptHistory)-1])["steps"]) {
		t.Fatalf("expected 2 matching steps for pre-repair compatibility, got %+v", base.Steps)
	}

	postSavedSteps := []any{
		map[string]any{"name": "save-schedules", "status": "done", "startedAt": started, "completedAt": flushAt},
		map[string]any{"name": "save-source", "status": "done", "startedAt": flushAt, "completedAt": savedAt},
		map[string]any{"name": "preflight-target", "status": "failed", "startedAt": savedAt, "completedAt": failedAt},
		map[string]any{"name": "resume-source-scheduler", "status": "done", "startedAt": failedAt, "completedAt": schedAt},
		map[string]any{"name": "resume-source-ingress", "status": "done", "startedAt": schedAt, "completedAt": completed},
	}
	postSaved := base
	postSaved.Steps = postSavedSteps
	postSaved.AttemptHistory = []any{
		map[string]any{
			"attempt":        1,
			"startedAt":      started,
			"completedAt":    completed,
			"classification": "terminal",
			"error":          rollbackComplete,
			"steps":          postSavedSteps,
		},
	}
	postSaved.SourceRuntimeRecovery = map[string]any{
		"kind":                       "durable-rebuild",
		"sharedSourceRollback":       "complete",
		"sourceEpoch":                a.Epoch,
		"expectedSystemConfigCommit": strings.Repeat("a", 40),
		"workspaceCommits":           map[string]any{"workspace": strings.Repeat("b", 40)},
		"flushStartedAt":             flushAt,
		"savedAt":                    savedAt,
	}
	transfer := &platformstate.ScheduleTransfer{
		MigrationID:     "mig-" + opID,
		Slug:            slug,
		SourceGatewayID: from,
		TargetGatewayID: to,
		SnapshotAt:      savedAt,
		Records:         []any{},
		Skipped:         []any{},
		NativeExport: map[string]any{
			"agentIds": []any{"octogee-" + slug + "-coach"},
			"snapshot": map[string]any{
				"version":     1,
				"operationId": "mig-" + opID,
				"agentIds":    []any{"octogee-" + slug + "-coach"},
				"jobs":        []any{},
				"scratch":     []any{},
			},
		},
	}
	if !validRetryParent(postSaved) {
		t.Fatal("post-saved rollback rejected by validRetryParent")
	}
	if !rollbackSchedule(postSaved, transfer) {
		t.Fatal("post-saved rollback with timed steps rejected by rollbackSchedule")
	}

	for name, c := range map[string]struct {
		pod, plannedPod any
		revision        string
		checkedAt       int64
		want            bool
	}{
		"complete":                  {"pod-dst-1", "pod-dst-1", strings.Repeat("a", 40), savedAt + 100, true},
		"another pod":               {"pod-dst-2", "pod-dst-1", strings.Repeat("a", 40), savedAt + 100, false},
		"no pod":                    {nil, nil, strings.Repeat("a", 40), savedAt + 100, false},
		"empty pod":                 {"", "", strings.Repeat("a", 40), savedAt + 100, false},
		"another revision":          {"pod-dst-1", "pod-dst-1", strings.Repeat("c", 40), savedAt + 100, false},
		"checked before the save":   {"pod-dst-1", "pod-dst-1", strings.Repeat("a", 40), savedAt - 100, false},
		"checked after the failure": {"pod-dst-1", "pod-dst-1", strings.Repeat("a", 40), failedAt + 100, false},
	} {
		prepared := postSaved
		prepared.Input = maps.Clone(postSaved.Input)
		prepared.Input["plannedSharedRestore"] = map[string]any{"targetPodUid": c.plannedPod, "targetPodName": "shared-target-0"}
		prepared.SourceRuntimeRecovery = maps.Clone(postSaved.SourceRuntimeRecovery)
		prepared.SourceRuntimeRecovery["targetPreflight"] = map[string]any{"targetPodUid": c.pod, "configRevision": c.revision}
		hist := maps.Clone(postSaved.AttemptHistory[0].(map[string]any))
		hist["steps"] = slices.Replace(slices.Clone(postSavedSteps), 2, 3,
			any(map[string]any{"name": "preflight-target", "status": "done", "startedAt": savedAt, "completedAt": c.checkedAt}),
			any(map[string]any{"name": "prepare-source-exclusion", "status": "failed", "startedAt": c.checkedAt, "completedAt": failedAt}))
		prepared.AttemptHistory = []any{hist}
		if got := rollbackSchedule(prepared, transfer); got != c.want {
			t.Errorf("rollback from prepared, %s: accepted=%v, want %v", name, got, c.want)
		}
	}

	for _, badName := range []string{"exclude-source", "restore-target"} {
		bad := postSaved
		badSteps := append(slices.Clone(postSavedSteps), map[string]any{"name": badName, "status": "done", "startedAt": failedAt, "completedAt": failedAt})
		hist := maps.Clone(postSaved.AttemptHistory[0].(map[string]any))
		hist["steps"] = badSteps
		bad.AttemptHistory = []any{hist}
		if validRetryParent(bad) {
			t.Fatalf("validRetryParent accepted forbidden step %q", badName)
		}
	}
}
