package surge

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

type SurgePod struct {
	GatewayContainerID      string `json:"gatewayContainerId,omitempty"`
	EdgeContainerID         string `json:"edgeContainerId,omitempty"`
	EdgeImage               string `json:"edgeImage"`
	ObservedEdgeImage       string `json:"observedEdgeImage"`
	GatewayContainerRunning bool   `json:"gatewayContainerRunning"`
	ObservedGatewayImage    string `json:"observedGatewayImage"`
	UID                     string `json:"uid"`
	Name                    string `json:"name"`
	PodIP                   string `json:"podIP"`
	Image                   string `json:"image"`
	Ready                   bool   `json:"ready"`
	Terminating             bool   `json:"terminating"`
	CrashLooping            bool   `json:"crashLooping"`
}

type SurgePodSnapshot struct {
	Pods            []SurgePod `json:"pods"`
	ObservedPodUIDs []string   `json:"observedPodUids"`
}

type SurgePodHealth struct {
	boundToPod               bool
	StartedAt                int64             `json:"-"`
	HeldGeneration           int               `json:"-"`
	HeldMigrationID          string            `json:"-"`
	AttemptFencing           bool              `json:"rsyncAttemptFencing,omitempty"`
	Status                   string            `json:"status"`
	Version                  string            `json:"version"`
	FleetSignatureCapability string            `json:"fleetSignatureCapability"`
	HandoffReleased          bool              `json:"handoffReleased"`
	PrelaunchState           string            `json:"prelaunchState"`
	MountedCustomers         []string          `json:"mountedCustomers"`
	MigratingIn              []string          `json:"migratingIn,omitempty"`
	FinishedImports          map[string]string `json:"-"`
	TerminalTarget           *string           `json:"terminalTarget,omitempty"`
}

type SurgeAssignment struct {
	UID                        string         `json:"uid"`
	Slug                       string         `json:"slug"`
	State                      string         `json:"state"`
	Epoch                      int            `json:"epoch"`
	UpdatedAt                  int64          `json:"updatedAt"`
	UpdatedByOperationID       *string        `json:"updatedByOperationId"`
	SharedSurgeForwardRecovery map[string]any `json:"sharedSurgeForwardRecovery,omitempty"`
}

type SurgeLiveRoster struct {
	MountedCustomers []string `json:"mountedCustomers"`
}

func AssertSurgeAssignmentCoverage(assignments []SurgeAssignment) error {
	seenUIDs := make(map[string]struct{}, len(assignments))
	seenSlugs := make(map[string]struct{}, len(assignments))
	for _, a := range assignments {
		if a.UID == "" || a.Slug == "" {
			return errors.New("surge assignment missing uid or slug")
		}
		if _, dup := seenUIDs[a.UID]; dup {
			return fmt.Errorf("duplicate surge assignment uid %s", a.UID)
		}
		if _, dup := seenSlugs[a.Slug]; dup {
			return fmt.Errorf("duplicate surge assignment slug %s", a.Slug)
		}
		seenUIDs[a.UID] = struct{}{}
		seenSlugs[a.Slug] = struct{}{}
	}
	return nil
}

type SurgeUserTransferReq struct {
	ResumeFinal bool
	GatewayID   string
	Slug        string
	SourcePod   SurgePod
	TargetPod   SurgePod
	MigrationID string
}

type SurgeHandoffDeps struct {
	ReadAssignments func(ctx context.Context, gatewayID string) ([]SurgeAssignment, error)
	ListPods        func(ctx context.Context, gatewayID string) (SurgePodSnapshot, error)
	ReadPodHealth   func(ctx context.Context, pod SurgePod, gatewayID string) (*SurgePodHealth, error)
	Scheduler       func(ctx context.Context, req SchedulerMigrationReq) (*SchedulerMigrationResult, error)
	TransferUser    func(ctx context.Context, req SurgeUserTransferReq) error
	CompleteHandoff func(ctx context.Context, gatewayID string, targetPod SurgePod, migrationID string) error
	NewMigrationID  func(gatewayID string) string
}

type SurgeHandoffOutcome struct {
	GatewayID        string
	TargetPodUID     string
	MigrationID      string
	TransferredSlugs []string
}

func SelectSurgeSourceAndTarget(snapshot SurgePodSnapshot, desiredImage string) (source *SurgePod, target *SurgePod, err error) {
	var readySources []SurgePod
	var standbyTargets []SurgePod
	for _, p := range snapshot.Pods {
		if p.Terminating {
			continue
		}
		if p.Ready && !p.CrashLooping {
			readySources = append(readySources, p)
		} else if !p.Ready && !p.CrashLooping && (desiredImage == "" || p.Image == desiredImage) {
			standbyTargets = append(standbyTargets, p)
		}
	}
	if len(standbyTargets) != 1 || len(readySources) > 1 || len(readySources)+len(standbyTargets) != len(snapshot.Pods) {
		return nil, nil, errors.New("ambiguous or incomplete pod selection for surge handoff")
	}
	if len(readySources) > 0 {
		s := readySources[0]
		source = &s
	}
	t := standbyTargets[0]
	target = &t
	return source, target, nil
}

func (h *SurgePodHealth) BoundStandby() bool {
	return h.boundToPod && !h.HandoffReleased && h.Status == "ready"
}

// StandbyImport binds an import receipt to a mounted, pinned user on
// the unreleased pod. The caller must also validate assignment custody.
func (h *SurgePodHealth) StandbyImport(slug, owner string) bool {
	return h.BoundStandby() && owner != "" &&
		h.FinishedImports[slug] == owner && slices.Contains(h.MountedCustomers, slug) && slices.Contains(h.MigratingIn, slug)
}

func OrchestrateSurgeHandoff(ctx context.Context, deps SurgeHandoffDeps, gatewayID, desiredImage string) (*SurgeHandoffOutcome, error) {
	if deps.ListPods == nil || deps.ReadPodHealth == nil || deps.ReadAssignments == nil || deps.CompleteHandoff == nil {
		return nil, errors.New("surge handoff missing required dependencies")
	}
	snapshot, err := deps.ListPods(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	source, target, err := SelectSurgeSourceAndTarget(snapshot, desiredImage)
	if err != nil {
		return nil, err
	}
	targetHealth, err := deps.ReadPodHealth(ctx, *target, gatewayID)
	if err != nil || targetHealth == nil {
		return nil, fmt.Errorf("target pod %s health unavailable: %w", target.Name, err)
	}
	if targetHealth.FleetSignatureCapability != "gateway-scoped" {
		return nil, fmt.Errorf("target pod %s lacks gateway-scoped signature capability", target.Name)
	}
	assignments, err := deps.ReadAssignments(ctx, gatewayID)
	if err != nil {
		return nil, err
	}
	if err := AssertSurgeAssignmentCoverage(assignments); err != nil {
		return nil, err
	}
	migID := fmt.Sprintf("surge-%s-%s", gatewayID, target.UID)
	if deps.NewMigrationID != nil && deps.NewMigrationID(gatewayID) != migID {
		return nil, errors.New("surge owner differs from observed target")
	}
	if target.UID == "" || target.CrashLooping || target.Terminating || target.Ready || len(snapshot.ObservedPodUIDs) != len(snapshot.Pods) || !slices.Contains(snapshot.ObservedPodUIDs, target.UID) {
		return nil, errors.New("target is not a unique standby")
	}
	if len(assignments) > 0 && (source == nil || deps.TransferUser == nil || deps.Scheduler == nil) {
		return nil, errors.New("cannot transfer assigned users without source, scheduler and transfer handler")
	}
	for _, a := range assignments {
		if a.State != "quiescing" || a.UpdatedByOperationID == nil || *a.UpdatedByOperationID != migID || a.UpdatedAt <= 0 || a.Epoch < 0 {
			return nil, errors.New("unverified assignment custody")
		}
	}
	var transferred []string
	for _, a := range assignments {
		// Staging precedes the forward marker and final import. Replaying
		// either step against a completed account can overwrite live state.
		resumeFinal := slices.Contains(targetHealth.MigratingIn, a.Slug)
		if resumeFinal {
			marker := a.SharedSurgeForwardRecovery
			if !targetHealth.BoundStandby() || marker["operationId"] != migID || marker["targetPodUid"] != target.UID || marker["receivingPodUid"] != target.UID {
				return nil, errors.New("unowned standby import")
			}
			if targetHealth.StandbyImport(a.Slug, migID) {
				continue
			}
		} else if err := stageScheduler(ctx, deps, gatewayID, a, *source, *target); err != nil {
			return nil, err
		}
		if err := deps.TransferUser(ctx, SurgeUserTransferReq{GatewayID: gatewayID, Slug: a.Slug, SourcePod: *source, TargetPod: *target, MigrationID: migID, ResumeFinal: resumeFinal}); err != nil {
			return nil, err
		}
		transferred = append(transferred, a.Slug)
	}
	for _, a := range assignments {
		if err := assertCustody(ctx, deps, gatewayID, a, *source, *target); err != nil {
			return nil, err
		}
	}
	if err := deps.CompleteHandoff(ctx, gatewayID, *target, migID); err != nil {
		return nil, err
	}
	return &SurgeHandoffOutcome{
		GatewayID:        gatewayID,
		TargetPodUID:     target.UID,
		MigrationID:      migID,
		TransferredSlugs: transferred,
	}, nil
}

func IsSameGatewaySurgeOwner(gatewayID string, owner *string) bool {
	if gatewayID == "" || owner == nil {
		return false
	}
	return strings.HasPrefix(*owner, "surge-"+gatewayID+"-")
}
