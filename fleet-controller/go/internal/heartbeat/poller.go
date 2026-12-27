package heartbeat

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

const (
	DefaultEvictAfterStreak         = 2
	DefaultHeartbeatPollConcurrency = 32
	DefaultHeartbeatPollTimeoutMs   = 5000
)

var migrationIDRe = regexp.MustCompile(`^(?:mig|surge)-[A-Za-z0-9_-]{1,200}$`)

var coachMountRe = regexp.MustCompile(`^[a-f0-9]{64}$`)

type ConfiguredUserReport struct {
	State      string `json:"state"`
	Generation *int   `json:"generation"`
}

type OpenClawProcessReport struct {
	State       string  `json:"state"`
	MigrationID *string `json:"migrationId"`
}

type GatewayFleetState struct {
	EmptyRoster      bool                   `json:"-"`
	CoachMount       string                 `json:"coachMount,omitempty"`
	CoachConfirmedAt *int64                 `json:"coachConfirmedAt,omitempty"`
	Status           string                 `json:"status"`
	Version          string                 `json:"version,omitempty"`
	OpenClawVersion  string                 `json:"openclawVersion,omitempty"`
	StartedAt        *int64                 `json:"startedAt,omitempty"`
	Users            []string               `json:"users"`
	MigratingIn      []string               `json:"migratingIn,omitempty"`
	ConfiguredUser   *ConfiguredUserReport  `json:"configuredBuilder,omitempty"`
	OpenClawProcess  *OpenClawProcessReport `json:"openclawProcess,omitempty"`
}

type GatewayHeartbeatRecord struct {
	EmptyRoster      bool                   `json:"-"`
	CoachMount       string                 `json:"-"`
	CoachConfirmedAt *int64                 `json:"-"`
	HasAssignment    bool                   `json:"-"`
	Status           string                 `json:"status"`
	MountedCustomers []string               `json:"mountedCustomers"`
	ConfiguredUser   *ConfiguredUserReport  `json:"configuredBuilder,omitempty"`
	OpenClawProcess  *OpenClawProcessReport `json:"openclawProcess"`
	Version          string                 `json:"version,omitempty"`
	OpenClawVersion  string                 `json:"openclawVersion,omitempty"`
	StartedAt        *int64                 `json:"startedAt,omitempty"`
}

func ParseFleetStateResponse(raw []byte) *GatewayFleetState {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil
	}
	status, ok := m["status"].(string)
	if !ok || status == "" {
		return nil
	}
	customersRaw, ok := m["customers"].([]any)
	if !ok {
		return nil
	}
	users := make([]string, 0, len(customersRaw))
	for _, c := range customersRaw {
		if s, ok := c.(string); ok && s != "" {
			users = append(users, s)
		}
	}
	out := &GatewayFleetState{
		Status: status,
		Users:  users,
	}
	// Only omission of both fields identifies a legacy supervisor. Keep
	// the mount on cheap polls, but never infer a positive confirmation.
	marker, hasMount := m["coachMount"]
	confirmed, hasConfirmation := m["coachConfirmedAt"]
	if hasMount || hasConfirmation {
		mount, _ := marker.(string)
		if coachMountRe.MatchString(mount) {
			out.CoachMount = mount
		}
		at, _ := confirmed.(float64)
		if out.CoachMount == "" || at <= 0 || at > 9007199254740991 || at != float64(int64(at)) {
			at = 0
		}
		out.CoachConfirmedAt = new(int64(at))
	}
	if v, ok := m["version"].(string); ok && v != "" {
		out.Version = v
	}
	if v, ok := m["openclawVersion"].(string); ok && v != "" {
		out.OpenClawVersion = v
	}
	if sa, ok := m["startedAt"].(float64); ok {
		v := int64(sa)
		out.StartedAt = &v
	}
	if migRaw, ok := m["migratingIn"].([]any); ok {
		// Check the raw arrays. Parsing discards malformed entries and the
		// poller filters mounted customers against the current assignment.
		// Check the wire values before normalization can hide a conflicting
		// marker or truncate a malformed supervisor start timestamp.
		started, _ := m["startedAt"].(float64)
		out.EmptyRoster = len(customersRaw) == 0 && len(migRaw) == 0 && (!hasMount || marker == "") && !hasConfirmation &&
			started > 0 && started <= 9007199254740991 && started == float64(int64(started))
		for _, item := range migRaw {
			if s, ok := item.(string); ok {
				out.MigratingIn = append(out.MigratingIn, s)
			}
		}
	}
	if cb, exists := m["configuredBuilder"]; exists && cb != nil {
		out.ConfiguredUser = parseConfiguredUserReport(cb)
	}
	if op, exists := m["openclawProcess"]; exists && op != nil {
		out.OpenClawProcess = parseOpenClawProcessReport(op)
	}
	return out
}

func parseConfiguredUserReport(v any) *ConfiguredUserReport {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if st, _ := m["state"].(string); st != "claimed" {
		return nil
	}
	var gen *int
	if rawGen, exists := m["generation"]; exists && rawGen != nil {
		if gf, ok := rawGen.(float64); ok && gf > 0 && gf == float64(int(gf)) {
			gi := int(gf)
			gen = &gi
		} else {
			return nil
		}
	}
	return &ConfiguredUserReport{State: "claimed", Generation: gen}
}

func parseOpenClawProcessReport(v any) *OpenClawProcessReport {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	st, _ := m["state"].(string)
	switch st {
	case "held", "hydrated", "starting", "serving", "unavailable":
	default:
		return nil
	}
	var migID *string
	if rawMig, exists := m["migrationId"]; exists && rawMig != nil {
		s, ok := rawMig.(string)
		if !ok || !migrationIDRe.MatchString(s) {
			return nil
		}
		migID = &s
	}
	return &OpenClawProcessReport{State: st, MigrationID: migID}
}

func IntersectMounted(present, assigned []string) []string {
	set := make(map[string]struct{}, len(assigned))
	for _, s := range assigned {
		set[s] = struct{}{}
	}
	var out []string
	for _, s := range present {
		if _, ok := set[s]; ok {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

func DepartedFromAssigned(present, assigned []string) []string {
	set := make(map[string]struct{}, len(assigned))
	for _, s := range assigned {
		set[s] = struct{}{}
	}
	var out []string
	for _, s := range present {
		if _, ok := set[s]; !ok {
			out = append(out, s)
		}
	}
	slices.Sort(out)
	return out
}

// ErrObservationSuperseded tells the poller that the guest snapshot lost a
// write race. It cannot confirm a departure, even if a revocation was saved.
// An unchanged, current observation deduplicated by the writer returns nil.
var ErrObservationSuperseded = errors.New("heartbeat observation superseded")

type PollerDeps struct {
	ListGatewayIDs       func(ctx context.Context) ([]string, error)
	FetchFleetState      func(ctx context.Context, gatewayID string) (*GatewayFleetState, error)
	ReadAssignedSlugs    func(ctx context.Context, gatewayIDs []string) (map[string][]string, error)
	WriteHeartbeat       func(ctx context.Context, gatewayID string, rec GatewayHeartbeatRecord) error
	OwnsEviction         func(ctx context.Context, gatewayID string) (bool, error)
	EvictSlug            func(ctx context.Context, gatewayID, slug string) error
	ListActiveMigrations func(ctx context.Context) ([]ActiveMigrationSource, error)
	EvictAfterStreak     int
	Concurrency          int
	Logger               *servicelogger.Logger
}

type ActiveMigrationSource struct {
	FromGatewayID string
	ToGatewayID   string
}

type Poller struct {
	deps     PollerDeps
	mu       sync.Mutex
	streaks  map[string]map[string]int
	inFlight map[string]bool
	wg       sync.WaitGroup
}

func NewPoller(deps PollerDeps) *Poller {
	if deps.EvictAfterStreak <= 0 {
		deps.EvictAfterStreak = DefaultEvictAfterStreak
	}
	if deps.Concurrency <= 0 {
		deps.Concurrency = DefaultHeartbeatPollConcurrency
	}
	return &Poller{
		deps:     deps,
		streaks:  map[string]map[string]int{},
		inFlight: map[string]bool{},
	}
}

func (p *Poller) WaitBackgroundEvictions() {
	p.wg.Wait()
}

func (p *Poller) PollOnce(ctx context.Context) error {
	gatewayIDs, err := p.deps.ListGatewayIDs(ctx)
	if err != nil {
		p.mu.Lock()
		clear(p.streaks)
		p.mu.Unlock()
		return err
	}
	p.mu.Lock()
	for id := range p.streaks {
		if !slices.Contains(gatewayIDs, id) {
			delete(p.streaks, id)
		}
	}
	p.mu.Unlock()
	movingGateways := map[string]bool{}
	unknownMigrations := false
	if p.deps.ListActiveMigrations != nil {
		if migrations, mErr := p.deps.ListActiveMigrations(ctx); mErr == nil {
			for _, m := range migrations {
				movingGateways[m.FromGatewayID] = true
				movingGateways[m.ToGatewayID] = true
			}
		} else {
			unknownMigrations = true
		}
	}

	// Keep fetching while completed replies are persisted. Close the channel
	// only after every fetch returns. The next tick replaces the registry snapshot.
	type reply struct {
		id    string
		state *GatewayFleetState
	}
	replies := make(chan reply, len(gatewayIDs))
	go func() {
		p.forEach(gatewayIDs, func(id string) {
			state, err := p.deps.FetchFleetState(ctx, id)
			if err != nil {
				state = nil
			}
			replies <- reply{id, state}
		})
		close(replies)
	}()

	// Read assignments after the corresponding replies, once per batch. A
	// prompt fleet still needs one query. A slow peer cannot keep extending
	// the window because it starts with the first good reply in each batch.
	const batchWindow = 50 * time.Millisecond
	var deadline <-chan time.Time
	var ready []string
	states := make(map[string]*GatewayFleetState)
	flush := func() {
		if len(ready) == 0 {
			return
		}
		assigned, err := p.deps.ReadAssignedSlugs(ctx, ready)
		if err != nil {
			if p.deps.Logger != nil {
				p.deps.Logger.Error("read assigned slugs failed", servicelogger.Fields{"gatewayIds": ready, "error": err.Error()})
			}
			// Break the streak only for gateways with unknown assignment.
			p.resetStreaks(ready...)
		} else {
			p.forEach(ready, func(id string) {
				p.applyObservation(ctx, id, states[id], assigned[id], unknownMigrations || movingGateways[id])
			})
		}
		clear(states)
		ready = nil
		deadline = nil
	}
	for {
		select {
		case r, ok := <-replies:
			if !ok {
				flush()
				return nil
			}
			if r.state == nil {
				p.resetStreaks(r.id)
				continue
			}
			if len(ready) == 0 {
				deadline = time.After(batchWindow)
			}
			ready = append(ready, r.id)
			states[r.id] = r.state
		case <-deadline:
			flush()
		}
	}
}

func (p *Poller) resetStreaks(ids ...string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, id := range ids {
		delete(p.streaks, id)
	}
}

func (p *Poller) forEach(gatewayIDs []string, fn func(id string)) {
	sem := make(chan struct{}, p.deps.Concurrency)
	var wg sync.WaitGroup
	for _, id := range gatewayIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fn(id)
		}()
	}
	wg.Wait()
}

func (p *Poller) applyObservation(ctx context.Context, gatewayID string, state *GatewayFleetState, assigned []string, migrationLocked bool) {
	// An interrupted or suppressed observation breaks the departure streak.
	confirmed := false
	defer func() {
		if !confirmed {
			p.resetStreaks(gatewayID)
		}
	}()
	if state == nil {
		return
	}
	mounted := IntersectMounted(state.Users, assigned)
	rec := GatewayHeartbeatRecord{
		EmptyRoster:      state.EmptyRoster,
		Status:           state.Status,
		HasAssignment:    len(assigned) > 0,
		CoachConfirmedAt: state.CoachConfirmedAt,
		CoachMount:       state.CoachMount,
		MountedCustomers: mounted,
		ConfiguredUser:   state.ConfiguredUser,
		OpenClawProcess:  state.OpenClawProcess,
		Version:          state.Version,
		OpenClawVersion:  state.OpenClawVersion,
		StartedAt:        state.StartedAt,
	}
	if err := p.deps.WriteHeartbeat(ctx, gatewayID, rec); err != nil {
		if p.deps.Logger != nil && !errors.Is(err, ErrObservationSuperseded) {
			p.deps.Logger.Error("write gateway heartbeat failed", servicelogger.Fields{"gatewayId": gatewayID, "error": err.Error()})
		}
		return
	}

	if migrationLocked || p.deps.EvictSlug == nil || state.Status != "ready" {
		return
	}
	owns := true
	if p.deps.OwnsEviction != nil {
		var ownErr error
		owns, ownErr = p.deps.OwnsEviction(ctx, gatewayID)
		if ownErr != nil || !owns {
			return
		}
	}

	migratingInSet := make(map[string]bool, len(state.MigratingIn))
	for _, s := range state.MigratingIn {
		migratingInSet[s] = true
	}
	departed := DepartedFromAssigned(state.Users, assigned)
	departedSet := make(map[string]bool, len(departed))
	for _, s := range departed {
		if !migratingInSet[s] {
			departedSet[s] = true
		}
	}
	if len(departedSet) == 0 {
		return
	}
	confirmed = true

	var toEvict []string
	p.mu.Lock()
	gwStreaks := p.streaks[gatewayID]
	if gwStreaks == nil {
		gwStreaks = map[string]int{}
		p.streaks[gatewayID] = gwStreaks
	}
	for slug := range gwStreaks {
		if !departedSet[slug] {
			delete(gwStreaks, slug)
		}
	}
	for slug := range departedSet {
		gwStreaks[slug]++
		if gwStreaks[slug] >= p.deps.EvictAfterStreak {
			key := gatewayID + "\x00" + slug
			if !p.inFlight[key] {
				p.inFlight[key] = true
				toEvict = append(toEvict, slug)
			}
		}
	}
	p.mu.Unlock()

	for _, slug := range toEvict {
		p.wg.Add(1)
		go func(s string) {
			defer p.wg.Done()
			key := gatewayID + "\x00" + s
			defer func() {
				p.mu.Lock()
				delete(p.inFlight, key)
				if m := p.streaks[gatewayID]; m != nil {
					delete(m, s)
				}
				p.mu.Unlock()
			}()
			if err := p.deps.EvictSlug(ctx, gatewayID, s); err != nil && ctx.Err() == nil && p.deps.Logger != nil {
				p.deps.Logger.Warn("isolated departure cleanup deferred", servicelogger.Fields{"gatewayId": gatewayID, "error": err.Error()})
			}
		}(slug)
	}
}
