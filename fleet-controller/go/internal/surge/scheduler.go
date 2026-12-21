package surge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	slugRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
)

type SchedulerMigrationReq struct {
	GatewayID         string
	Slug              string
	Pod               SurgePod
	OperationID       string
	Phase             string
	ResolveAgentScope bool
	AgentIDs          []string
	Snapshot          *SchedulerSnapshot
}

type SchedulerSnapshot struct {
	Version        int      `json:"version"`
	OperationID    string   `json:"operationId"`
	AgentIDs       []string `json:"agentIds"`
	Jobs           []any    `json:"jobs"`
	Scratch        []any    `json:"scratch"`
	RetainedJobIDs []string `json:"retainedJobIds,omitempty"`
}

type SchedulerMigrationResult struct {
	OperationID string             `json:"operationId"`
	Phase       string             `json:"phase"`
	Drained     bool               `json:"drained"`
	AgentIDs    []string           `json:"agentIds"`
	Snapshot    *SchedulerSnapshot `json:"snapshot,omitempty"`
}

type SchedulerError struct {
	Status  int
	Code    string
	Message string
}

func (e *SchedulerError) Error() string {
	return fmt.Sprintf("scheduler error (HTTP %d, %s): %s", e.Status, e.Code, e.Message)
}

func SurgeSchedulerOperationID(gatewayID string, assignment SurgeAssignment, targetUID string) string {
	if original, ok := assignment.SharedSurgeForwardRecovery["targetPodUid"].(string); ok && original != "" {
		targetUID = original
	}
	raw, _ := json.Marshal([]any{gatewayID, targetUID, assignment.UID, assignment.Slug, assignment.Epoch, assignment.UpdatedAt})
	return fmt.Sprintf("surge-cron:%x", sha256.Sum256(raw))
}

func IsSurgeSchedulerAlreadyResumed(err error) bool {
	if err == nil {
		return false
	}
	if err.Error() == "Cron migration already resumed" {
		return true
	}
	var se *SchedulerError
	if errors.As(err, &se) {
		return se.Status == 500 && se.Code == "scheduler migration failed" && se.Message == "Cron migration already resumed"
	}
	return false
}

func IsSchedulerMissingOperation(err error) bool {
	if err == nil {
		return false
	}
	var se *SchedulerError
	if errors.As(err, &se) {
		return se.Status == 500 && se.Code == "scheduler migration failed" &&
			strings.Contains(se.Message, "Cron migration requires an exact nonempty agentIds scope")
	}
	return false
}

type SurgeSchedulerSourceRecoveryInput struct {
	GatewayID     string
	Assignment    SurgeAssignment
	SourcePod     SurgePod
	StandbyTarget *SurgePod
}

type SurgeSchedulerSourceRecoveryProof struct {
	SurgeSchedulerSourceRecoveryInput
	OperationID            string
	Phase                  string
	AgentIDs               []string
	ObservationFingerprint string
}

func formerTargetUID(in SurgeSchedulerSourceRecoveryInput) (string, error) {
	prefix := "surge-" + in.GatewayID + "-"
	if in.GatewayID == "" || in.Assignment.UpdatedByOperationID == nil {
		return "", errors.New("scheduler recovery owner is not an exact same-gateway surge")
	}
	owner := *in.Assignment.UpdatedByOperationID
	if !strings.HasPrefix(owner, prefix) || !uuidV4Re.MatchString(strings.TrimPrefix(owner, prefix)) {
		return "", errors.New("scheduler recovery owner is not an exact same-gateway surge")
	}
	return strings.TrimPrefix(owner, prefix), nil
}

func agentBelongsToSlug(agentID, slug string) bool {
	prefix := "octogee-" + slug + "-"
	return strings.HasPrefix(agentID, prefix) && len(agentID) > len(prefix)
}

func acknowledgementScope(res *SchedulerMigrationResult, operationID, phase, slug string) ([]string, error) {
	if res == nil || res.OperationID != operationID || res.Phase != phase || !res.Drained || len(res.AgentIDs) == 0 {
		return nil, fmt.Errorf("scheduler recovery %s acknowledgement invalid", phase)
	}
	coach := "octogee-" + slug + "-coach"
	hasCoach := false
	seen := make(map[string]struct{}, len(res.AgentIDs))
	for _, id := range res.AgentIDs {
		if _, dup := seen[id]; dup || !agentBelongsToSlug(id, slug) {
			return nil, fmt.Errorf("scheduler recovery %s scope invalid", phase)
		}
		seen[id] = struct{}{}
		if id == coach {
			hasCoach = true
		}
	}
	if !hasCoach {
		return nil, fmt.Errorf("scheduler recovery %s scope missing default coach agent", phase)
	}
	ids := slices.Clone(res.AgentIDs)
	slices.Sort(ids)
	return ids, nil
}

func assertRecoveryCustody(ctx context.Context, deps SurgeHandoffDeps, in SurgeSchedulerSourceRecoveryInput) (string, error) {
	rows, err := deps.ReadAssignments(ctx, in.GatewayID)
	if err != nil {
		return "", err
	}
	if err := AssertSurgeAssignmentCoverage(rows); err != nil {
		return "", err
	}
	var current *SurgeAssignment
	for i := range rows {
		if rows[i].UID == in.Assignment.UID {
			current = &rows[i]
			break
		}
	}
	if current == nil || !slugRe.MatchString(in.Assignment.Slug) || in.Assignment.State != "quiescing" ||
		current.Slug != in.Assignment.Slug || current.Epoch != in.Assignment.Epoch ||
		current.State != in.Assignment.State || current.UpdatedAt != in.Assignment.UpdatedAt || current.UpdatedAt <= 0 ||
		current.UpdatedByOperationID == nil || in.Assignment.UpdatedByOperationID == nil || *current.UpdatedByOperationID != *in.Assignment.UpdatedByOperationID {
		return "", errors.New("scheduler recovery assignment custody changed")
	}
	snap, err := deps.ListPods(ctx, in.GatewayID)
	if err != nil {
		return "", err
	}
	expectedCount := 1
	if in.StandbyTarget != nil {
		expectedCount = 2
	}
	if len(snap.Pods) != expectedCount || len(snap.ObservedPodUIDs) != expectedCount {
		return "", errors.New("scheduler recovery physical custody projection changed")
	}
	var src *SurgePod
	for i := range snap.Pods {
		if snap.Pods[i].UID == in.SourcePod.UID {
			src = &snap.Pods[i]
			break
		}
	}
	if src == nil || !src.Ready || src.Terminating || src.CrashLooping || src.PodIP != in.SourcePod.PodIP {
		return "", errors.New("scheduler recovery physical custody changed")
	}
	srcHealth, err := deps.ReadPodHealth(ctx, *src, in.GatewayID)
	if err != nil || srcHealth == nil || srcHealth.Status != "ready" || !srcHealth.HandoffReleased || srcHealth.FleetSignatureCapability != "gateway-scoped" {
		return "", errors.New("scheduler recovery source is not ready")
	}
	b, _ := json.Marshal(map[string]any{
		"assignments": rows,
		"snapshot":    snap,
		"health":      srcHealth,
	})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

func RecoverAbandonedSurgeSchedulerSource(ctx context.Context, deps SurgeHandoffDeps, in SurgeSchedulerSourceRecoveryInput) (*SurgeSchedulerSourceRecoveryProof, error) {
	if deps.Scheduler == nil {
		return nil, errors.New("Shared surge scheduler transport unavailable")
	}
	targetUID, err := formerTargetUID(in)
	if err != nil {
		return nil, err
	}
	opID := SurgeSchedulerOperationID(in.GatewayID, in.Assignment, targetUID)
	fp, err := assertRecoveryCustody(ctx, deps, in)
	if err != nil {
		return nil, err
	}
	call := func(phase string) (*SchedulerMigrationResult, error) {
		curFP, checkErr := assertRecoveryCustody(ctx, deps, in)
		if checkErr != nil {
			return nil, checkErr
		}
		if curFP != fp {
			return nil, errors.New("scheduler recovery observation custody changed")
		}
		res, callErr := deps.Scheduler(ctx, SchedulerMigrationReq{
			GatewayID:   in.GatewayID,
			Slug:        in.Assignment.Slug,
			Pod:         in.SourcePod,
			OperationID: opID,
			Phase:       phase,
		})
		if callErr != nil {
			return nil, callErr
		}
		curFP, checkErr = assertRecoveryCustody(ctx, deps, in)
		if checkErr != nil || curFP != fp {
			return nil, errors.New("scheduler recovery observation custody changed")
		}
		return res, nil
	}

	var exportedScope []string
	if targetUID != in.SourcePod.UID {
		exported, expErr := call("export")
		if expErr != nil && !IsSurgeSchedulerAlreadyResumed(expErr) {
			return nil, expErr
		}
		if exported != nil {
			scope, scopeErr := acknowledgementScope(exported, opID, "export", in.Assignment.Slug)
			if scopeErr != nil {
				return nil, scopeErr
			}
			if exported.Snapshot == nil || exported.Snapshot.Version != 1 || exported.Snapshot.OperationID != opID {
				return nil, errors.New("scheduler recovery export snapshot invalid")
			}
			exportedScope = scope
		}
	}
	phase := "resume"
	if targetUID == in.SourcePod.UID {
		phase = "activate"
	}
	res, err := call(phase)
	if err != nil {
		return nil, err
	}
	agentIDs, err := acknowledgementScope(res, opID, phase, in.Assignment.Slug)
	if err != nil {
		return nil, err
	}
	if len(exportedScope) > 0 && !slices.Equal(exportedScope, agentIDs) {
		return nil, errors.New("scheduler recovery resume scope changed")
	}
	return &SurgeSchedulerSourceRecoveryProof{
		SurgeSchedulerSourceRecoveryInput: in,
		OperationID:                       opID,
		Phase:                             phase,
		AgentIDs:                          agentIDs,
		ObservationFingerprint:            fp,
	}, nil
}

func assertCustody(ctx context.Context, deps SurgeHandoffDeps, gatewayID string, a SurgeAssignment, source, target SurgePod) error {
	rows, err := deps.ReadAssignments(ctx, gatewayID)
	if err != nil {
		return err
	}
	if err := AssertSurgeAssignmentCoverage(rows); err != nil {
		return err
	}
	if !slices.ContainsFunc(rows, func(v SurgeAssignment) bool {
		return v.UID == a.UID && v.Slug == a.Slug && v.State == "quiescing" && v.Epoch == a.Epoch && v.UpdatedAt == a.UpdatedAt && v.UpdatedByOperationID != nil && *v.UpdatedByOperationID == *a.UpdatedByOperationID && SurgeSchedulerOperationID(gatewayID, v, target.UID) == SurgeSchedulerOperationID(gatewayID, a, target.UID)
	}) {
		return errors.New("scheduler assignment custody changed")
	}
	snap, err := deps.ListPods(ctx, gatewayID)
	if err != nil {
		return err
	}
	if source.UID == target.UID || len(snap.Pods) != 2 || len(snap.ObservedPodUIDs) != 2 {
		return errors.New("unexpected pod count")
	}
	for _, p := range []SurgePod{source, target} {
		if p.UID == "" || p.CrashLooping || p.Terminating || !slices.Contains(snap.ObservedPodUIDs, p.UID) || !slices.Contains(snap.Pods, p) {
			return errors.New("scheduler pod custody changed")
		}
	}
	return nil
}
func stageScheduler(ctx context.Context, deps SurgeHandoffDeps, id string, a SurgeAssignment, source, target SurgePod) error {
	op := SurgeSchedulerOperationID(id, a, target.UID)
	if err := assertCustody(ctx, deps, id, a, source, target); err != nil {
		return err
	}
	exported, err := deps.Scheduler(ctx, SchedulerMigrationReq{GatewayID: id, Slug: a.Slug, Pod: source, OperationID: op, Phase: "export", ResolveAgentScope: a.SharedSurgeForwardRecovery == nil})
	if err != nil {
		return err
	}
	ids, err := acknowledgementScope(exported, op, "export", a.Slug)
	if err != nil {
		return err
	}
	s := exported.Snapshot
	if s == nil || s.Version != 1 || s.OperationID != op || s.Jobs == nil || s.Scratch == nil || len(s.RetainedJobIDs) > 0 {
		return errors.New("full scheduler snapshot required")
	}
	scope := slices.Clone(s.AgentIDs)
	slices.Sort(scope)
	if !slices.Equal(scope, ids) {
		return errors.New("scheduler snapshot scope changed")
	}
	if err := assertCustody(ctx, deps, id, a, source, target); err != nil {
		return err
	}
	staged, err := deps.Scheduler(ctx, SchedulerMigrationReq{GatewayID: id, Slug: a.Slug, Pod: target, OperationID: op, Phase: "stage", AgentIDs: exported.AgentIDs, Snapshot: s})
	if err != nil {
		return err
	}
	if _, err := acknowledgementScope(staged, op, "stage", a.Slug); err != nil {
		return err
	}
	if !slices.Equal(staged.AgentIDs, exported.AgentIDs) {
		return errors.New("scheduler stage scope changed")
	}
	return assertCustody(ctx, deps, id, a, source, target)
}

func (c *SurgeRuntimeClient) StageScheduler(ctx context.Context, target SurgePod, id, slug, op string, agentIDs []string, snapshot map[string]any) error {
	if len(agentIDs) == 0 || snapshot == nil {
		return errors.New("scheduler stage snapshot required")
	}
	if snapshot["operationId"] != op {
		return errors.New("scheduler stage snapshot operation changed")
	}
	want := slices.Clone(agentIDs)
	slices.Sort(want)
	var out SchedulerMigrationResult
	_, err := c.signedPost(ctx, target, id, "/scheduler/"+id, op, map[string]any{
		"phase":       "stage",
		"migrationId": op,
		"slug":        slug,
		"agentIds":    agentIDs,
		"snapshot":    snapshot,
	}, &out)
	if err != nil {
		return err
	}
	got, err := acknowledgementScope(&out, op, "stage", slug)
	if err != nil || !slices.Equal(want, got) {
		return errors.New("native scheduler stage scope changed")
	}
	return nil
}

func (c *SurgeRuntimeClient) ActivateScheduler(ctx context.Context, target SurgePod, id, slug, op string) error {
	ack, err := c.CallSchedulerMigration(ctx, SchedulerMigrationReq{GatewayID: id, Slug: slug, OperationID: op, Phase: "activate", Pod: target})
	if err != nil {
		return err
	}
	_, err = acknowledgementScope(ack, op, "activate", slug)
	return err
}
