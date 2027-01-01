package migration

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/surge"
)

// SourceAuthority describes the single assignment whose stores are moving.
type SourceAuthority struct {
	Root       platformstate.GatewayRoot
	Assignment platformstate.GatewayAssignment
	User       platformstate.PlatformUserRecord
	Projects   []platformstate.WorkspaceProject
	Stores     []platformstate.AgentStoreRecord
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

func sharedGateway(r platformstate.GatewayRoot) bool {
	return r.GatewayClass == "shared" && r.OwnerUID == nil && r.BuilderSlug == nil && r.Allocation == nil
}

func liveRelease(r platformstate.GatewayRoot) bool {
	return r.RetirementClaim == nil && r.LiveRelease != nil && *r.LiveRelease == r.DesiredRelease && r.DesiredRelease >= 1
}

func isolatedOwner(r platformstate.GatewayRoot, uid, slug string) bool {
	// gateway_allocation_owner binds the claimant and nonempty lease to this owner.
	return r.GatewayClass == "isolated" && r.Allocation != nil &&
		r.OwnerUID != nil && *r.OwnerUID == uid && r.BuilderSlug != nil && *r.BuilderSlug == slug
}

func assignedUser(u *platformstate.PlatformUserRecord, slug string) bool {
	return u != nil && u.Slug != nil && *u.Slug == slug && u.Gateway != nil && u.OpenClaw.Status == "complete" && u.Fences.RestoreFence == nil
}

// Anchors also accepts a synthetic repair snapshot. It has none of the
// key, epoch or user guarantees of ReadMoveState's database reads.
func (a SourceAuthority) Anchors() ([]SourceAnchor, error) {
	r, row := a.Root, a.Assignment
	if r.GatewayID == "" || !sharedGateway(r) || !liveRelease(r) || r.DesiredStatus != "running" && r.DesiredStatus != "draining" {
		return nil, errors.New("shared source unavailable")
	}
	if !namePattern.MatchString(row.Slug) || row.Epoch < 0 || row.UID == "" || a.User.UID != row.UID || !assignedUser(&a.User, row.Slug) || a.Projects == nil ||
		row.State != "serving" || a.User.Fences.Migration != nil {
		return nil, errors.New("source recovery assignment is unavailable")
	}
	a.Stores = slices.DeleteFunc(slices.Clone(a.Stores), gatewayLocalStore)
	anchors, err := a.assignmentAnchors()
	if len(slices.CompactFunc(anchors, func(x, y SourceAnchor) bool { return x.AgentID == y.AgentID })) != len(anchors) {
		return nil, errors.New("source recovery PostgreSQL anchor ownership is ambiguous")
	}
	return anchors, err
}

// The migration broker returns only user agents. Gateway state, auxiliary
// families and the fallback route remain with the original runtime.
func gatewayLocalStore(row platformstate.AgentStoreRecord) bool {
	return row.Kind == "gateway-state" || row.Kind == "auxiliary" || row.Kind == "agent" && row.AgentID == "octogee-unmatched-route"
}

// ValidFallbackStore identifies the isolated gateway's built-in routing
// agent. Callers must also verify the owning gateway and lease generation.
func ValidFallbackStore(row platformstate.AgentStoreRecord) bool {
	return row.Kind == "agent" && row.AgentID == "octogee-unmatched-route" && row.Family == "" &&
		storeKey.MatchString(row.StoreID) && schemaName.MatchString(row.Schema) &&
		row.Schema != "public" && !strings.HasPrefix(row.Schema, "pg_")
}

// Placement already bound the owner, assignment and allocation. A Shared
// repair can only enter with a Shared root. Check the individual report here.
func (a *SourceAuthority) currentStore(row platformstate.AgentStoreRecord, archived map[string]bool) bool {
	if row.GatewayID == nil || row.Kind != "agent" {
		return false
	}
	assignment, alloc := a.Assignment, a.Root.Allocation
	epoch := row.AssignmentEpoch
	if alloc == nil {
		return *row.GatewayID == assignment.GatewayID && epoch != nil && *epoch == assignment.Epoch
	}
	// The isolated reporter stamps generation. A quiescing Shared receiver
	// can additionally acknowledge the same assignment epoch.
	if *row.GatewayID == assignment.GatewayID {
		return row.Generation != nil && *row.Generation == alloc.Generation && (epoch == nil || *epoch == assignment.Epoch)
	}
	// A dormant archive may still be pinned to the previous Shared assignment.
	// validMoveOwner bound the returning lease to this allocation.
	lease := a.User.ActivationLease
	return archived[row.AgentID] && lease["status"] == "returning" &&
		epoch != nil && *epoch == assignment.Epoch-1 && strings.HasPrefix(*row.GatewayID, "shared-") &&
		lease["sourceGatewayId"] == *row.GatewayID && lease["sourceAssignmentEpoch"] == float64(*epoch)
}

func ArchivedProject(p platformstate.WorkspaceProject) bool {
	return p.Status != nil && *p.Status == "archived" || p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived"
}

// The caller has bound one UID and slug. For persisted stores the primary
// key (uid, store_key) already makes the decoded agent IDs unique.
func (a SourceAuthority) assignmentAnchors() ([]SourceAnchor, error) {
	r, row, u := a.Root, a.Assignment, a.User
	if row.GatewayID != r.GatewayID || u.Gateway.GatewayID != r.GatewayID {
		return nil, errors.New("source recovery assignment is unavailable")
	}
	seenSchema, seenStore := map[string]bool{}, map[string]bool{}
	var out []SourceAnchor
	base := "octogee-" + row.Slug
	required := map[string]bool{base + "-coach": true}
	archived := map[string]bool{}
	for _, p := range a.Projects {
		if p.Agent == nil {
			continue
		}
		agent := base + "-proj-" + p.ProjectSlug + "-coach"
		if !ArchivedProject(p) {
			required[agent] = true
		} else if p.OwnerUID == row.UID && p.WorkspaceSlug == row.Slug {
			archived[agent] = true
		}
	}
	for _, s := range a.Stores {
		owned := s.AgentID == base+"-coach" || strings.HasPrefix(s.AgentID, base+"-proj-") && strings.HasSuffix(s.AgentID, "-coach") && namePattern.MatchString(s.AgentID)
		if !owned || !a.currentStore(s, archived) || !storeKey.MatchString(s.StoreID) || !schemaName.MatchString(s.Schema) {
			return nil, errors.New("source recovery PostgreSQL anchor custody changed")
		}
		if seenSchema[s.Schema] || seenStore[s.StoreID] {
			return nil, errors.New("source recovery PostgreSQL anchor ownership is ambiguous")
		}
		seenSchema[s.Schema], seenStore[s.StoreID] = true, true
		delete(required, s.AgentID)
		out = append(out, SourceAnchor{row.UID, row.Slug, row.Epoch, s.AgentID, s.StoreID, s.Schema})
	}
	if len(required) > 0 {
		return nil, errors.New("source recovery PostgreSQL roster is incomplete")
	}
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, nil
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

// CompareRuntimeProof admits matching launch or runtime measurements.
func CompareRuntimeProof(source, target string) error {
	if !fingerprint.MatchString(source) || !fingerprint.MatchString(target) {
		return errors.New("shared OpenClaw runtime or launch comparison unavailable")
	}
	if source != target {
		return ErrRuntimeDifferent
	}
	return nil
}

type SharedBuild struct {
	GatewayID, PodUID, ContainerID, Image, ObservedImage, OpenClawSourceSHA, RuntimeFingerprint, LaunchFingerprint string
}

func (b SharedBuild) verified() bool {
	ref := surge.ImmutableImage(b.Image)
	return b.GatewayID != "" && b.PodUID != "" && b.ContainerID != "" && ref != "" && ref == surge.ImmutableImage(b.ObservedImage) && commitSHA.MatchString(b.OpenClawSourceSHA)
}

type HandoffRequest struct {
	Diskless                                      bool   `json:"diskless,omitempty"`
	ReturnLease                                   string `json:"returnLease,omitempty"`
	ReturnInstance                                string `json:"returnInstance,omitempty"`
	BuilderLease                                  string `json:"builderLease,omitempty"`
	ClaimStartedAt                                int64
	FromRelease, ToRelease                        int
	UID, Slug, OperationID, MigrationID, From, To string
	Epoch                                         int
	Anchors                                       []SourceAnchor
}
