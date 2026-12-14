package migration

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

type SourceAuthority struct {
	Root        platformstate.GatewayRoot
	Assignments []platformstate.GatewayAssignment
	Users       map[string]platformstate.PlatformUserRecord
	Projects    map[string][]platformstate.WorkspaceProject
	Stores      map[string][]platformstate.AgentStoreRecord
}
type SourceAnchor struct {
	UID     string `json:"uid"`
	Slug    string `json:"slug"`
	Epoch   int    `json:"assignmentEpoch"`
	AgentID string `json:"agentId"`
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

var storeKey = regexp.MustCompile("^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$")
var schemaName = regexp.MustCompile("^[a-z_][a-z0-9_]{0,62}$")
var namePattern = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")
var fingerprint = regexp.MustCompile("^[a-f0-9]{64}$")
var commitSHA = regexp.MustCompile("^[a-f0-9]{40}$")

func (a SourceAuthority) Anchors() ([]SourceAnchor, error) {
	r := a.Root
	if r.GatewayID == "" || r.GatewayClass != "shared" || r.OwnerUID != nil || r.BuilderSlug != nil || r.Allocation != nil || r.RetirementClaim != nil || r.DesiredStatus != "running" && r.DesiredStatus != "draining" || r.LiveRelease == nil || *r.LiveRelease < 1 || *r.LiveRelease != r.DesiredRelease || len(a.Assignments) == 0 {
		return nil, errors.New("shared source unavailable")
	}
	return a.assignmentAnchors()
}

// The migration broker returns only user agents. Gateway state, auxiliary
// families and the fallback route remain with the original runtime.
func gatewayLocalStore(row platformstate.AgentStoreRecord) bool {
	return row.Kind == "gateway-state" || row.Kind == "auxiliary" || row.Kind == "agent" && row.AgentID == "octogee-unmatched-route"
}

// The ordinary isolated reporter stamps the allocation generation. A
// quiescing Shared receiver can additionally record the same source epoch
// when acknowledging the exact store before cutover.
func sourceStoreCurrent(root platformstate.GatewayRoot, user platformstate.PlatformUserRecord, a platformstate.GatewayAssignment, projects []platformstate.WorkspaceProject, row platformstate.AgentStoreRecord) bool {
	if row.GatewayID == nil || row.Kind != "agent" || root.GatewayID != a.GatewayID || user.UID != a.UID {
		return false
	}
	alloc := root.Allocation
	if root.GatewayClass == "shared" && alloc == nil {
		return *row.GatewayID == a.GatewayID && row.AssignmentEpoch != nil && *row.AssignmentEpoch == a.Epoch
	}
	if root.GatewayClass != "isolated" || alloc == nil || alloc.Kind != "disposable-builder" ||
		alloc.Generation < 1 || alloc.ClaimedByUID != a.UID || alloc.LeaseID == "" ||
		root.OwnerUID == nil || *root.OwnerUID != a.UID || root.BuilderSlug == nil || *root.BuilderSlug != a.Slug {
		return false
	}
	if *row.GatewayID == a.GatewayID {
		return row.Generation != nil && *row.Generation == alloc.Generation && (row.AssignmentEpoch == nil || *row.AssignmentEpoch == a.Epoch)
	}
	// An archived project may have slept through a prior Shared-to-Builder
	// activation. Require the immediately preceding assignment pinned by that
	// same lease, plus the broker's owner/configuration and archive checks.
	lease := user.ActivationLease
	if row.AssignmentEpoch == nil || *row.AssignmentEpoch < 0 || *row.AssignmentEpoch != a.Epoch-1 || !strings.HasPrefix(*row.GatewayID, "shared-") ||
		lease["sourceGatewayId"] != *row.GatewayID || lease["sourceAssignmentEpoch"] != float64(*row.AssignmentEpoch) ||
		lease["targetGatewayId"] != a.GatewayID || lease["generation"] != float64(alloc.Generation) || lease["leaseId"] != alloc.LeaseID || lease["status"] != "returning" {
		return false
	}
	for _, project := range projects {
		if project.OwnerUID == a.UID && project.WorkspaceSlug == a.Slug && project.Agent != nil &&
			row.AgentID == "octogee-"+a.Slug+"-proj-"+project.ProjectSlug+"-coach" && archivedProject(project) {
			return true
		}
	}
	return false
}

func archivedProject(p platformstate.WorkspaceProject) bool {
	return p.Status != nil && *p.Status == "archived" || p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived"
}

func (a SourceAuthority) assignmentAnchors() ([]SourceAnchor, error) {
	r := a.Root
	seenAgent, seenSchema, seenStore := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var out []SourceAnchor
	for _, row := range a.Assignments {
		u, ok := a.Users[row.UID]
		if !ok || row.GatewayID != r.GatewayID || row.State != "serving" || !namePattern.MatchString(row.Slug) || row.Epoch < 0 || row.UID == "" || u.UID != row.UID || u.Slug == nil || *u.Slug != row.Slug || u.Gateway == nil || u.Gateway.GatewayID != r.GatewayID || u.OpenClaw.Status != "complete" || u.Fences.Migration != nil || u.Fences.RestoreFence != nil || u.Fences.SourceTransferFence != nil {
			return nil, errors.New("source recovery assignment is unavailable")
		}
		base := "octogee-" + row.Slug
		required := map[string]bool{base + "-coach": true}
		projects, known := a.Projects[row.UID]
		if !known {
			return nil, errors.New("project roster unavailable")
		}
		for _, p := range projects {
			if p.Agent != nil && !archivedProject(p) {
				required[base+"-proj-"+p.ProjectSlug+"-coach"] = true
			}
		}
		for _, s := range a.Stores[row.UID] {
			if gatewayLocalStore(s) {
				continue
			}
			owned := s.AgentID == base+"-coach" || strings.HasPrefix(s.AgentID, base+"-proj-") && strings.HasSuffix(s.AgentID, "-coach") && namePattern.MatchString(s.AgentID)
			if !owned || !sourceStoreCurrent(r, u, row, projects, s) || !storeKey.MatchString(s.StoreID) || !schemaName.MatchString(s.Schema) {
				return nil, errors.New("source recovery PostgreSQL anchor custody changed")
			}
			if seenAgent[s.AgentID] || seenSchema[s.Schema] || seenStore[s.StoreID] {
				return nil, errors.New("source recovery PostgreSQL anchor ownership is ambiguous")
			}
			seenAgent[s.AgentID], seenSchema[s.Schema], seenStore[s.StoreID] = true, true, true
			delete(required, s.AgentID)
			out = append(out, SourceAnchor{row.UID, row.Slug, row.Epoch, s.AgentID, s.StoreID, s.Schema})
		}
		if len(required) > 0 {
			return nil, errors.New("source recovery PostgreSQL roster is incomplete")
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
}

func ReadSourceAuthority(ctx context.Context, tx *platformstate.Store, gatewayID string) (SourceAuthority, error) {
	var a SourceAuthority
	root, err := tx.Gateways.GetRoot(ctx, gatewayID)
	if err != nil {
		return a, err
	}
	if root == nil {
		return a, errors.New("source gateway missing")
	}
	a.Root = *root
	a.Assignments, err = tx.Gateways.ListAssignments(ctx, gatewayID, 0)
	if err != nil {
		return a, err
	}
	uids := make([]string, len(a.Assignments))
	for i, row := range a.Assignments {
		uids[i] = row.UID
	}
	a.Users, err = tx.Users.GetMany(ctx, uids)
	if err != nil {
		return a, err
	}
	if len(a.Users) != len(a.Assignments) {
		return a, errors.New("source user missing or ambiguous")
	}
	a.Stores = map[string][]platformstate.AgentStoreRecord{}
	a.Projects = map[string][]platformstate.WorkspaceProject{}
	for _, row := range a.Assignments {
		a.Stores[row.UID], err = tx.AgentStores.List(ctx, row.UID)
		if err != nil {
			return a, err
		}
		a.Projects[row.UID], err = tx.Workspaces.ListProjects(ctx, row.Slug)
		if err != nil {
			return a, err
		}
	}
	_, err = a.Anchors()
	return a, err
}

type RepairProof struct {
	AttemptID, PodUID, GatewayImageID, EdgeImageID, BootID, ReleaseKey string
	VerifiedAgents                                                     []string
	StartedAt, CompletedAt                                             int64
	Healthy                                                            bool
}
type SharedRepair struct {
	Authority                                  SourceAuthority
	AttemptID, PodUID, GatewayImage, EdgeImage string
}
type RepairActions interface {
	Discover(context.Context, SharedRepair) ([]string, error)
	Reserve(context.Context, SharedRepair, []SourceAnchor) error
	CheckClaim(context.Context, SharedRepair, []SourceAnchor) error
	PauseDeployment(context.Context, SharedRepair, bool) error
	PatchOriginalPod(context.Context, SharedRepair) error
	ObserveInstalled(context.Context, SharedRepair) (RepairProof, error)
	VerifyDoctor(context.Context, SharedRepair, RepairProof) (RepairProof, error)
	ManagementHealth(context.Context, SharedRepair, RepairProof) (RepairProof, error)
	CommitRepair(context.Context, SharedRepair, RepairProof) error
}

func RecoverSharedSource(ctx context.Context, in SharedRepair, ops RepairActions) error {
	anchors, err := in.Authority.Anchors()
	if err != nil {
		return err
	}
	expected := surge.ImmutableImage(in.GatewayImage)
	edge := surge.ImmutableImage(in.EdgeImage)
	if in.AttemptID == "" || in.PodUID == "" || expected == "" || edge == "" || expected == edge {
		return errors.New("invalid repair target")
	}
	ids, err := ops.Discover(ctx, in)
	if err != nil {
		return err
	}
	slices.Sort(ids)
	want := make([]string, len(anchors))
	for i, a := range anchors {
		want[i] = a.AgentID
	}
	if !slices.Equal(want, ids) {
		return errors.New("source pod roster changed")
	}
	if err := ops.Reserve(ctx, in, anchors); err != nil {
		return err
	}
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ops.CheckClaim(ctx, in, anchors)
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.PauseDeployment(ctx, in, true); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.PatchOriginalPod(ctx, in); err != nil {
		return err
	}
	proof, err := ops.ObserveInstalled(ctx, in)
	if err != nil {
		return err
	}
	installed := func(p RepairProof) bool {
		return p.PodUID == in.PodUID && surge.ImmutableImage(p.GatewayImageID) == expected && surge.ImmutableImage(p.EdgeImageID) == edge
	}
	if !installed(proof) {
		return errors.New("repaired image not observed on original pod")
	}
	if err := check(); err != nil {
		return err
	}
	doctor, err := ops.VerifyDoctor(ctx, in, proof)
	if err != nil {
		return err
	}
	if !installed(doctor) || doctor.AttemptID != in.AttemptID || doctor.ReleaseKey == "" || doctor.StartedAt < 1 || doctor.CompletedAt < doctor.StartedAt || !slices.Equal(doctor.VerifiedAgents, want) {
		return errors.New("source Doctor verification failed")
	}
	healthy, err := ops.ManagementHealth(ctx, in, doctor)
	if err != nil {
		return err
	}
	if !healthy.Healthy || healthy.BootID == "" {
		return errors.New("repaired management health unavailable")
	}
	doctor.Healthy = true
	doctor.BootID = healthy.BootID
	if !reflect.DeepEqual(healthy, doctor) {
		return errors.New("repair proof changed")
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.PauseDeployment(ctx, in, false); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return ops.CommitRepair(ctx, in, healthy)
}

var ErrRuntimeBudget = errors.New("OCI runtime comparison exceeds its budget")

func CheckComparisonLayers(sizes []int64) error {
	if len(sizes) > 160 {
		return ErrRuntimeBudget
	}
	var total int64
	for _, n := range sizes {
		if n < 0 || n > 48<<20 {
			return ErrRuntimeBudget
		}
		total += n
		if total > 96<<20 {
			return ErrRuntimeBudget
		}
	}
	return nil
}

type SharedBuild struct {
	GatewayID, PodUID, ContainerID, Image, ObservedImage, OpenClawSourceSHA, RuntimeFingerprint, LaunchFingerprint string
}

func (b SharedBuild) verified() bool {
	ref := surge.ImmutableImage(b.Image)
	return b.GatewayID != "" && b.PodUID != "" && b.ContainerID != "" && ref != "" && ref == surge.ImmutableImage(b.ObservedImage) && commitSHA.MatchString(b.OpenClawSourceSHA) && fingerprint.MatchString(b.RuntimeFingerprint) && fingerprint.MatchString(b.LaunchFingerprint)
}

type HandoffRequest struct {
	ReturnLease                                   string `json:"returnLease,omitempty"`
	ReturnInstance                                string `json:"returnInstance,omitempty"`
	BuilderLease                                  string `json:"builderLease,omitempty"`
	ClaimStartedAt                                int64
	FromRelease, ToRelease                        int
	UID, Slug, OperationID, MigrationID, From, To string
	Epoch                                         int
	Anchors                                       []SourceAnchor
}
type HandoffActions interface {
	VerifyPair(context.Context, HandoffRequest) (SharedBuild, SharedBuild, error)
	CheckClaim(context.Context, HandoffRequest) error
	Quiesce(context.Context, HandoffRequest) error
	Snapshot(context.Context, HandoffRequest) (platformstate.ScheduleTransfer, error)
	Persist(context.Context, platformstate.ScheduleTransfer) error
	RemoveSchedules(context.Context, HandoffRequest, []string) error
	TransferHistory(context.Context, HandoffRequest) ([]SourceAnchor, error)
	CommitCutover(context.Context, HandoffRequest) error
	RestoreSchedules(context.Context, platformstate.ScheduleTransfer) error
	UnmountSource(context.Context, HandoffRequest) error
}

func RunSharedHandoff(ctx context.Context, in HandoffRequest, ops HandoffActions) error {
	if in.UID == "" || in.Slug == "" || in.OperationID == "" || in.MigrationID == "" || in.From == in.To || in.Epoch < 0 || len(in.Anchors) == 0 {
		return errors.New("invalid handoff identity")
	}
	owned := map[string]bool{}
	for _, anchor := range in.Anchors {
		if anchor.UID != in.UID || anchor.Slug != in.Slug || anchor.Epoch != in.Epoch || anchor.AgentID == "" || owned[anchor.AgentID] {
			return errors.New("invalid handoff anchor")
		}
		owned[anchor.AgentID] = true
	}
	source, target, err := ops.VerifyPair(ctx, in)
	if err != nil {
		return err
	}
	if !source.verified() || !target.verified() || source.PodUID == target.PodUID || source.ContainerID == target.ContainerID || source.GatewayID != in.From || target.GatewayID != in.To || source.OpenClawSourceSHA != target.OpenClawSourceSHA || source.LaunchFingerprint != target.LaunchFingerprint || source.RuntimeFingerprint != target.RuntimeFingerprint {
		return errors.New("Shared runtime comparison is unavailable")
	}
	check := func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		return ops.CheckClaim(ctx, in)
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.Quiesce(ctx, in); err != nil {
		return err
	}
	snap, err := ops.Snapshot(ctx, in)
	if err != nil {
		return err
	}
	if snap.UID != in.UID || snap.MigrationID != in.MigrationID || snap.Slug != in.Slug || snap.SourceGatewayID != in.From || snap.TargetGatewayID != in.To || snap.SnapshotAt < 1 || snap.Records == nil || snap.Skipped == nil || len(snap.Skipped) > 0 || snap.NativeExport != nil {
		return errors.New("incomplete scheduler export")
	}
	var ids []string
	jobs := map[string]bool{}
	for _, item := range snap.Records {
		m, _ := item.(map[string]any)
		id, _ := m["sourceJobId"].(string)
		agent, _ := m["agentId"].(string)
		if id == "" || jobs[id] || !owned[agent] || m["job"] == nil {
			return fmt.Errorf("invalid scheduler snapshot for %s", in.Slug)
		}
		jobs[id] = true
		ids = append(ids, id)
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.Persist(ctx, snap); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if len(ids) > 0 {
		if err := ops.RemoveSchedules(ctx, in, ids); err != nil {
			return err
		}
	}
	if err := check(); err != nil {
		return err
	}
	installed, err := ops.TransferHistory(ctx, in)
	if err != nil {
		return err
	}
	if !slices.Equal(in.Anchors, installed) {
		return errors.New("agent store changed during transfer")
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.CommitCutover(ctx, in); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	if err := ops.RestoreSchedules(ctx, snap); err != nil {
		return err
	}
	if err := check(); err != nil {
		return err
	}
	return ops.UnmountSource(ctx, in)
}
