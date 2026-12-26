// Package openshellpool records Shared OpenShell workspace placement and cleanup.
// It has no execution API. A trusted controller must serialize Apply calls,
// supply the clock and persist ObservedAt even when a command is rejected.
// The worker must independently reject stale generations and expired leases.
package openshellpool

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"regexp"
	"time"
)

const LeaseDuration = 2 * time.Minute

var (
	ErrInvalid  = errors.New("invalid pool command or evidence")
	ErrConflict = errors.New("pool operation conflicts with recorded state")
	ErrCapacity = errors.New("no eligible capacity")
	ErrStale    = errors.New("stale placement or lease")

	identifier = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	label      = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
	gateway    = regexp.MustCompile(`^shared-[a-z0-9]{1,56}$`)
)

// Resources is a post-headroom worker budget or an all-inclusive reservation.
// A reservation covers the supervisor, helpers and retained workspace too.
type Resources struct {
	MilliCPU  int64 `json:"milliCPU"`
	MemoryMiB int64 `json:"memoryMiB"`
	Tasks     int64 `json:"tasks"`
	DiskMiB   int64 `json:"diskMiB"`
	Inodes    int64 `json:"inodes"`
	Slots     int64 `json:"slots"`
}

func (r Resources) valid() bool {
	return r.MilliCPU > 0 && r.MemoryMiB > 0 && r.Tasks > 0 && r.DiskMiB > 0 && r.Inodes > 0 && r.Slots > 0
}

func (r Resources) fits(free Resources) bool {
	return r.MilliCPU <= free.MilliCPU && r.MemoryMiB <= free.MemoryMiB && r.Tasks <= free.Tasks &&
		r.DiskMiB <= free.DiskMiB && r.Inodes <= free.Inodes && r.Slots <= free.Slots
}

func (r Resources) add(q Resources, sign int64) Resources {
	return Resources{
		MilliCPU: r.MilliCPU + sign*q.MilliCPU, MemoryMiB: r.MemoryMiB + sign*q.MemoryMiB, Tasks: r.Tasks + sign*q.Tasks,
		DiskMiB: r.DiskMiB + sign*q.DiskMiB, Inodes: r.Inodes + sign*q.Inodes, Slots: r.Slots + sign*q.Slots,
	}
}

type Command struct {
	FleetClaim     string    `json:"fleetClaim,omitempty"`
	FleetBinding   string    `json:"fleetBinding,omitempty"`
	ExpectedConfig uint64    `json:"expectedConfig,omitempty"`
	Op             string    `json:"op"`
	WorkerID       string    `json:"workerId,omitempty"`
	Realm          string    `json:"realm,omitempty"`
	Region         string    `json:"region,omitempty"`
	PlacementID    string    `json:"placementId,omitempty"`
	TenantID       string    `json:"tenantId,omitempty"`
	BuilderID      string    `json:"builderId,omitempty"`
	GatewayID      string    `json:"gatewayId,omitempty"`
	AgentID        string    `json:"agentId,omitempty"`
	Epoch          uint64    `json:"epoch,omitempty"`
	Resources      Resources `json:"resources"`
	WorkspaceID    string    `json:"workspaceId,omitempty"`
	ExpiresAt      time.Time `json:"expiresAt,omitzero"`
	Receipt        *Receipt  `json:"receipt,omitempty"`
}

type Worker struct {
	WorkerID string    `json:"workerId"`
	Realm    string    `json:"realm"`
	Region   string    `json:"region"`
	Capacity Resources `json:"capacity"`
	Used     Resources `json:"used"`
	Draining bool      `json:"draining"`
	Retired  bool      `json:"retired"`
}

type Placement struct {
	FleetBinding      string    `json:"fleetBinding,omitempty"`
	RemovalGeneration uint64    `json:"removalGeneration,omitempty"`
	PlacementID       string    `json:"placementId"`
	WorkerID          string    `json:"workerId"`
	Realm             string    `json:"realm"`
	Region            string    `json:"region"`
	TenantID          string    `json:"tenantId"`
	BuilderID         string    `json:"builderId"`
	GatewayID         string    `json:"gatewayId"`
	AgentID           string    `json:"agentId"`
	Epoch             uint64    `json:"epoch"`
	Resources         Resources `json:"resources"`
	WorkspaceName     string    `json:"workspaceName"`
	WorkspaceID       string    `json:"workspaceId,omitempty"`
	Phase             string    `json:"phase"`
	ReservedAt        time.Time `json:"reservedAt"`
	ExpiresAt         time.Time `json:"expiresAt"`
	ConfirmedAt       time.Time `json:"confirmedAt,omitzero"`
	FencedAt          time.Time `json:"fencedAt,omitzero"`
	Receipt           *Receipt  `json:"receipt,omitempty"`
}

// Receipt is attested by an authenticated cleaner, never by a gateway or tenant.
// Quiesced requires a backend fence against late creates. Complete covers all
// inventory pages, resources, membership and retained artifacts in this realm.
type Receipt struct {
	RemovalGeneration uint64    `json:"removalGeneration,omitempty"`
	ID                string    `json:"id"`
	WorkerID          string    `json:"workerId"`
	Realm             string    `json:"realm"`
	PlacementID       string    `json:"placementId"`
	Epoch             uint64    `json:"epoch"`
	WorkspaceName     string    `json:"workspaceName"`
	WorkspaceID       string    `json:"workspaceId,omitempty"`
	VerifiedAt        time.Time `json:"verifiedAt"`
	AdminScope        bool      `json:"adminScope"`
	Complete          bool      `json:"complete"`
	Absent            bool      `json:"absent"`
	Quiesced          bool      `json:"quiesced"`
}

type Result struct {
	FleetVacant    bool       `json:"fleetVacant,omitempty"`
	FleetClaim     string     `json:"fleetClaim,omitempty"`
	FleetScope     string     `json:"fleetScope,omitempty"`
	ConfigRevision uint64     `json:"configRevision,omitempty"`
	Placement      *Placement `json:"placement,omitempty"`
	Worker         *Worker    `json:"worker,omitempty"`
	Fenced         int        `json:"fenced"`
}

// State is a single transactional unit. The placement history and latest
// generation index must survive restarts, moves, and backend retirement.
// Only leased placements participate in expiry sweeps.
type State struct {
	ConfigRevision uint64               `json:"configRevision,omitempty"`
	Revision       uint64               `json:"revision"`
	ObservedAt     time.Time            `json:"observedAt,omitzero"`
	UpdatedAt      time.Time            `json:"updatedAt,omitzero"`
	TenantLimit    Resources            `json:"tenantLimit"`
	TenantUsed     map[string]Resources `json:"tenantUsed"`
	Workers        map[string]Worker    `json:"workers"`
	Placements     map[string]Placement `json:"placements"`
	Latest         map[string]string    `json:"latest"`
	Leased         map[string]bool      `json:"leased"`
}

// Apply processes an authenticated controller command at the supplied UTC time.
// Rejections and replays advance only the clock watermark. A rollback must
// never revive a lease observed expired since the last successful mutation.
func (s *State) Apply(c Command, now time.Time) (Result, error) {
	now = now.UTC()
	if now.IsZero() || now.Before(s.UpdatedAt) || now.Before(s.ObservedAt) || now.Year() >= 9999 {
		return Result{}, ErrStale
	}
	s.ObservedAt = now
	switch c.Op {
	case "configure":
		if !c.Resources.valid() {
			return Result{}, ErrInvalid
		}
		if s.TenantLimit != c.Resources {
			if c.ExpectedConfig != s.ConfigRevision {
				return Result{}, ErrStale
			}
			if s.Revision == 0 {
				s.Workers = make(map[string]Worker)
				s.Placements = make(map[string]Placement)
				s.TenantUsed = make(map[string]Resources)
				s.Latest = make(map[string]string)
				s.Leased = make(map[string]bool)
			}
			s.ConfigRevision++
			s.TenantLimit = c.Resources
			s.changed(now)
		}
		return Result{ConfigRevision: s.ConfigRevision}, nil
	case "register", "drain", "retire":
		return s.worker(c, now)
	case "reserve":
		return s.reserve(c, now)
	case "admit", "confirm", "renew", "release", "verify":
		return s.transition(c, now)
	case "sweep":
		n := s.fence(now, "")
		if n > 0 {
			s.changed(now)
		}
		return Result{Fenced: n}, nil
	default:
		return Result{}, ErrInvalid
	}
}

func (s *State) changed(now time.Time) { s.UpdatedAt = now; s.Revision++ }

// ValidWorkerID ensures route configuration and registration use the same identity grammar.
func ValidWorkerID(id string) bool { return identifier.MatchString(id) }

func (s *State) worker(c Command, now time.Time) (Result, error) {
	if !ValidWorkerID(c.WorkerID) || !identifier.MatchString(c.Realm) {
		return Result{}, ErrInvalid
	}
	w, ok := s.Workers[c.WorkerID]
	if c.Op == "register" {
		if !c.Resources.valid() || !identifier.MatchString(c.Region) {
			return Result{}, ErrInvalid
		}
		if !s.TenantLimit.valid() {
			return Result{}, ErrConflict
		}
		if ok {
			if w.Realm != c.Realm || w.Region != c.Region || w.Capacity != c.Resources || w.Draining {
				return Result{}, ErrConflict
			}
			return Result{Worker: &w}, nil
		}
		w = Worker{WorkerID: c.WorkerID, Realm: c.Realm, Region: c.Region, Capacity: c.Resources}
		s.Workers[c.WorkerID] = w
		s.changed(now)
		return Result{Worker: &w}, nil
	}
	if !ok || w.Realm != c.Realm {
		return Result{}, ErrStale
	}
	var fenced int
	if c.Op == "retire" {
		if !w.Draining || w.Used != (Resources{}) {
			return Result{}, ErrConflict
		}
		if w.Retired {
			return Result{Worker: &w}, nil
		}
		w.Retired = true
	} else {
		if w.Draining {
			return Result{Worker: &w}, nil
		}
		w.Draining = true
		fenced = s.fence(now, w.WorkerID)
	}
	s.Workers[w.WorkerID] = w
	s.changed(now)
	return Result{Worker: &w, Fenced: fenced}, nil
}

// fence closes admission immediately but retains every resource reservation
// through cleanup. Expiry alone never proves an uncertain create was absent.
func (s *State) fence(now time.Time, workerID string) int {
	n := 0
	for id := range s.Leased {
		p := s.Placements[id]
		if workerID != "" && p.WorkerID != workerID || workerID == "" && now.Before(p.ExpiresAt) {
			continue
		}
		p.Phase = "fenced"
		p.FencedAt = now
		s.Placements[id] = p
		delete(s.Leased, id)
		n++
	}
	return n
}

// pick packs retained slots to leave idle workers available for scale-down.
// Subtract before comparing to avoid overflow. Ties never rely on map order.
func (s *State) pick(region string, need Resources) (Worker, bool) {
	var best Worker
	for _, w := range s.Workers {
		if w.Draining || w.Retired || w.Region != region || !need.fits(w.Capacity.add(w.Used, -1)) {
			continue
		}
		if best.WorkerID == "" || w.Used.Slots > best.Used.Slots || w.Used.Slots == best.Used.Slots && w.WorkerID < best.WorkerID {
			best = w
		}
	}
	return best, best.WorkerID != ""
}

// WorkspaceName follows the existing Shared gateway policy and controller
// erasure contract. Validate the requesting agent before using the name.
func WorkspaceName(agentID string) string {
	digest := sha256.Sum256([]byte(agentID))
	return "ocw-" + hex.EncodeToString(digest[:8])[:15]
}

func (s *State) reserve(c Command, now time.Time) (Result, error) {
	if !label.MatchString(c.PlacementID) || c.Epoch == 0 || c.Epoch > math.MaxInt64 || !identifier.MatchString(c.TenantID) ||
		!identifier.MatchString(c.BuilderID) || !identifier.MatchString(c.AgentID) || !gateway.MatchString(c.GatewayID) ||
		!identifier.MatchString(c.Region) || !c.Resources.valid() || c.Resources.Slots != 1 || c.WorkerID != "" || c.Realm != "" || c.WorkspaceID != "" {
		return Result{}, ErrInvalid
	}
	if p, ok := s.Placements[c.PlacementID]; ok {
		if p.TenantID != c.TenantID || p.AgentID != c.AgentID || p.BuilderID != c.BuilderID || p.GatewayID != c.GatewayID ||
			p.Epoch != c.Epoch || p.Region != c.Region || p.Resources != c.Resources || p.FleetBinding != c.FleetBinding {
			return Result{}, ErrConflict
		}
		if !s.Leased[c.PlacementID] || !now.Before(p.ExpiresAt) {
			return Result{}, ErrStale
		}
		return Result{Placement: &p}, nil
	}
	name := WorkspaceName(c.AgentID)
	if previous, ok := s.Latest[name]; ok {
		prior := s.Placements[previous]
		if prior.AgentID != c.AgentID || prior.Phase != "verified" {
			return Result{}, ErrConflict
		}
		if prior.Epoch >= c.Epoch {
			return Result{}, ErrStale
		}
	}
	used := s.TenantUsed[c.TenantID]
	if !c.Resources.fits(s.TenantLimit.add(used, -1)) {
		return Result{}, ErrCapacity
	}
	w, ok := s.pick(c.Region, c.Resources)
	if !ok {
		return Result{}, ErrCapacity
	}
	p := Placement{FleetBinding: c.FleetBinding, PlacementID: c.PlacementID, WorkerID: w.WorkerID, Realm: w.Realm, Region: w.Region, Epoch: c.Epoch,
		TenantID: c.TenantID, BuilderID: c.BuilderID, AgentID: c.AgentID, GatewayID: c.GatewayID,
		WorkspaceName: name, Phase: "reserved", Resources: c.Resources, ReservedAt: now, ExpiresAt: now.Add(LeaseDuration)}
	// No provider may observe a held reservation until the fleet first
	// pins this exact epoch, worker and realm outside the pool database.
	if c.FleetBinding != "" {
		p.Phase = "held"
	}
	w.Used = w.Used.add(c.Resources, 1)
	s.Workers[w.WorkerID] = w
	s.TenantUsed[c.TenantID] = used.add(c.Resources, 1)
	s.Placements[p.PlacementID] = p
	s.Leased[p.PlacementID] = true
	s.Latest[name] = p.PlacementID
	s.changed(now)
	return Result{Placement: &p}, nil
}

func (s *State) transition(c Command, now time.Time) (Result, error) {
	p, ok := s.Placements[c.PlacementID]
	if !ok || (c.Op == "renew" || c.Op == "release" || c.Op == "admit" || c.FleetBinding != "") && p.FleetBinding != c.FleetBinding || p.WorkerID != c.WorkerID || p.Realm != c.Realm || p.Epoch != c.Epoch ||
		c.TenantID != "" && c.TenantID != p.TenantID || c.BuilderID != "" && c.BuilderID != p.BuilderID ||
		c.AgentID != "" && c.AgentID != p.AgentID || c.GatewayID != "" && c.GatewayID != p.GatewayID ||
		c.Region != "" && c.Region != p.Region || c.Op != "confirm" && c.WorkspaceID != "" && c.WorkspaceID != p.WorkspaceID {
		return Result{}, ErrStale
	}
	if c.Op == "confirm" || c.Op == "renew" || c.Op == "admit" {
		if !s.Leased[c.PlacementID] || !now.Before(p.ExpiresAt) {
			return Result{}, ErrStale
		}
	}
	result := Result{Placement: &p}
	switch c.Op {
	case "admit":
		if p.Phase != "held" || p.FleetBinding == "" {
			return Result{}, ErrStale
		}
		p.Phase = "reserved"
	case "confirm":
		if p.Phase == "held" {
			return Result{}, ErrStale
		}
		if !identifier.MatchString(c.WorkspaceID) {
			return Result{}, ErrInvalid
		}
		if p.Phase == "active" {
			if p.WorkspaceID != c.WorkspaceID {
				return Result{}, ErrConflict
			}
			return result, nil
		}
		p.WorkspaceID = c.WorkspaceID
		p.ConfirmedAt = now
		p.Phase = "active"
	case "renew":
		expiry := now.Add(LeaseDuration)
		if p.Phase != "active" || !c.ExpiresAt.Equal(p.ExpiresAt) || !expiry.After(p.ExpiresAt) {
			return Result{}, ErrStale
		}
		p.ExpiresAt = expiry
	case "release":
		if p.Phase == "verified" {
			return Result{}, ErrStale
		}
		if p.Phase == "fenced" {
			return result, nil
		}
		p.Phase = "fenced"
		p.FencedAt = now
		delete(s.Leased, c.PlacementID)
		result.Fenced = 1
	case "verify":
		if c.Receipt == nil {
			return Result{}, ErrInvalid
		}
		proof := *c.Receipt
		if proof.RemovalGeneration != p.RemovalGeneration || proof.RemovalGeneration > math.MaxInt64 {
			return Result{}, ErrConflict
		}
		proof.VerifiedAt = proof.VerifiedAt.Round(0).UTC()
		if p.Phase == "verified" {
			if p.Receipt == nil || *p.Receipt != proof {
				return Result{}, ErrConflict
			}
			p.Receipt = &proof
			return result, nil
		}
		if p.Phase != "fenced" {
			return Result{}, ErrConflict
		}
		if !identifier.MatchString(proof.ID) || proof.WorkerID != p.WorkerID || proof.Realm != p.Realm ||
			proof.PlacementID != p.PlacementID || proof.Epoch != p.Epoch || proof.WorkspaceName != p.WorkspaceName ||
			proof.WorkspaceID != p.WorkspaceID || proof.VerifiedAt.Before(p.FencedAt) || proof.VerifiedAt.After(now) ||
			!proof.AdminScope || !proof.Absent || !proof.Complete || !proof.Quiesced {
			return Result{}, ErrInvalid
		}
		w := s.Workers[p.WorkerID]
		used := s.TenantUsed[p.TenantID]
		if !p.Resources.fits(w.Used) || !p.Resources.fits(used) {
			return Result{}, ErrConflict
		}
		w.Used = w.Used.add(p.Resources, -1)
		s.Workers[w.WorkerID] = w
		used = used.add(p.Resources, -1)
		if used.Slots == 0 {
			delete(s.TenantUsed, p.TenantID)
		} else {
			s.TenantUsed[p.TenantID] = used
		}
		p.Phase = "verified"
		p.Receipt = &proof
	}
	s.Placements[p.PlacementID] = p
	s.changed(now)
	if p.Receipt != nil {
		proof := *p.Receipt
		p.Receipt = &proof
	}
	return result, nil
}
