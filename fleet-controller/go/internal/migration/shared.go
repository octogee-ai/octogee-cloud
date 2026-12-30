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

func sharedGateway(r platformstate.GatewayRoot) bool {
	return r.GatewayClass == "shared" && r.OwnerUID == nil && r.BuilderSlug == nil && r.Allocation == nil
}

func liveRelease(r platformstate.GatewayRoot) bool {
	return r.RetirementClaim == nil && r.LiveRelease != nil && *r.LiveRelease == r.DesiredRelease && r.DesiredRelease >= 1
}

func isolatedOwner(r platformstate.GatewayRoot, uid, slug string) bool {
	a := r.Allocation
	return r.GatewayClass == "isolated" && a != nil && a.ClaimedByUID == uid && a.LeaseID != "" &&
		r.OwnerUID != nil && *r.OwnerUID == uid && r.BuilderSlug != nil && *r.BuilderSlug == slug
}

func assignedUser(u *platformstate.PlatformUserRecord, slug string) bool {
	return u != nil && u.Slug != nil && *u.Slug == slug && u.Gateway != nil && u.OpenClaw.Status == "complete" && u.Fences.RestoreFence == nil
}

func (a SourceAuthority) Anchors() ([]SourceAnchor, error) {
	r := a.Root
	if r.GatewayID == "" || !sharedGateway(r) || !liveRelease(r) || r.DesiredStatus != "running" && r.DesiredStatus != "draining" || len(a.Assignments) == 0 {
		return nil, errors.New("shared source unavailable")
	}
	return a.assignmentAnchors(true)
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
	if !isolatedOwner(root, a.UID, a.Slug) || alloc.Kind != "disposable-builder" || alloc.Generation < 1 {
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
			row.AgentID == "octogee-"+a.Slug+"-proj-"+project.ProjectSlug+"-coach" && ArchivedProject(project) {
			return true
		}
	}
	return false
}

func ArchivedProject(p platformstate.WorkspaceProject) bool {
	return p.Status != nil && *p.Status == "archived" || p.CommercialLifecycleStatus != nil && *p.CommercialLifecycleStatus == "archived"
}

func (a SourceAuthority) assignmentAnchors(complete bool) ([]SourceAnchor, error) {
	r := a.Root
	seenAgent, seenSchema, seenStore := map[string]bool{}, map[string]bool{}, map[string]bool{}
	var out []SourceAnchor
	for _, row := range a.Assignments {
		u := a.Users[row.UID]
		if row.GatewayID != r.GatewayID || row.State != "serving" || !namePattern.MatchString(row.Slug) || row.Epoch < 0 || row.UID == "" || u.UID != row.UID || !assignedUser(&u, row.Slug) || u.Gateway.GatewayID != r.GatewayID || u.Fences.Migration != nil {
			return nil, errors.New("source recovery assignment is unavailable")
		}
		base := "octogee-" + row.Slug
		required := map[string]bool{base + "-coach": true}
		projects, known := a.Projects[row.UID]
		if !known {
			return nil, errors.New("project roster unavailable")
		}
		for _, p := range projects {
			if complete && p.Agent != nil && !ArchivedProject(p) {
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
