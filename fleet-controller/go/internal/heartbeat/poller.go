package heartbeat

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

const (
	DefaultEvictAfterStreak         = 2
	DefaultHeartbeatPollConcurrency = 32
	DefaultHeartbeatPollTimeoutMs   = 5000
)

var migrationIDRe = regexp.MustCompile(`^(?:mig|surge)-[A-Za-z0-9_-]{1,200}$`)

type ConfiguredUserReport struct {
	State      string `json:"state"`
	Generation *int   `json:"generation"`
}

type OpenClawProcessReport struct {
	State       string  `json:"state"`
	MigrationID *string `json:"migrationId"`
}

type GatewayFleetState struct {
	Status          string                 `json:"status"`
	Version         string                 `json:"version,omitempty"`
	OpenClawVersion string                 `json:"openclawVersion,omitempty"`
	StartedAt       *int64                 `json:"startedAt,omitempty"`
	Users           []string               `json:"users"`
	MigratingIn     []string               `json:"migratingIn,omitempty"`
	ConfiguredUser  *ConfiguredUserReport  `json:"configuredBuilder,omitempty"`
	OpenClawProcess *OpenClawProcessReport `json:"openclawProcess,omitempty"`
}

type GatewayHeartbeatRecord struct {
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

type PollerDeps struct {
	ListGatewayIDs       func(ctx context.Context) ([]string, error)
	FetchFleetState      func(ctx context.Context, gatewayID string) (*GatewayFleetState, error)
	ReadAssignedSlugs    func(ctx context.Context, gatewayIDs []string) (map[string][]string, error)
	WriteHeartbeat       func(ctx context.Context, gatewayID string, rec GatewayHeartbeatRecord) error
	OnUnreachable        func(ctx context.Context, gatewayID string)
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

	states := make([]*GatewayFleetState, len(gatewayIDs))
	var reachable []string
	p.forEach(gatewayIDs, func(i int, id string) {
		state, err := p.deps.FetchFleetState(ctx, id)
		if err != nil || state == nil {
			if p.deps.OnUnreachable != nil {
				p.deps.OnUnreachable(ctx, id)
			}
			return
		}
		states[i] = state
	})
	for i, state := range states {
		if state != nil {
			reachable = append(reachable, gatewayIDs[i])
		}
	}
	var assigned map[string][]string
	if len(reachable) > 0 {
		assigned, err = p.deps.ReadAssignedSlugs(ctx, reachable)
		if err != nil {
			if p.deps.Logger != nil {
				p.deps.Logger.Error("read assigned slugs failed", servicelogger.Fields{"gatewayIds": reachable, "error": err.Error()})
			}
			p.mu.Lock()
			clear(p.streaks)
			p.mu.Unlock()
			return nil
		}
	}
	p.forEach(gatewayIDs, func(i int, id string) {
		p.applyObservation(ctx, id, states[i], assigned[id], unknownMigrations || movingGateways[id])
	})
	return nil
}

func (p *Poller) forEach(gatewayIDs []string, fn func(i int, id string)) {
	sem := make(chan struct{}, p.deps.Concurrency)
	var wg sync.WaitGroup
	for i, id := range gatewayIDs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			fn(i, id)
		}()
	}
	wg.Wait()
}

func (p *Poller) applyObservation(ctx context.Context, gatewayID string, state *GatewayFleetState, assigned []string, migrationLocked bool) {
	// An interrupted or suppressed observation breaks the departure streak.
	confirmed := false
	defer func() {
		if !confirmed {
			p.mu.Lock()
			delete(p.streaks, gatewayID)
			p.mu.Unlock()
		}
	}()
	if state == nil {
		return
	}
	mounted := IntersectMounted(state.Users, assigned)
	rec := GatewayHeartbeatRecord{
		Status:           state.Status,
		MountedCustomers: mounted,
		ConfiguredUser:   state.ConfiguredUser,
		OpenClawProcess:  state.OpenClawProcess,
		Version:          state.Version,
		OpenClawVersion:  state.OpenClawVersion,
		StartedAt:        state.StartedAt,
	}
	if err := p.deps.WriteHeartbeat(ctx, gatewayID, rec); err != nil {
		if p.deps.Logger != nil {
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

type StoredHeartbeatSummary struct {
	Status           string   `json:"status"`
	MountedCustomers []string `json:"mountedCustomers"`
	Version          string   `json:"version"`
	OpenClawVersion  string   `json:"openclawVersion"`
	StartedAt        *int64   `json:"startedAt"`
	LastHeartbeatAt  *int64   `json:"lastHeartbeatAt"`
}

func HeartbeatReportIsRedundant(prev *StoredHeartbeatSummary, next GatewayHeartbeatRecord, nowMs int64, refreshIntervalMs int64) bool {
	if prev == nil {
		return false
	}
	if prev.Status != next.Status || prev.Version != next.Version || prev.OpenClawVersion != next.OpenClawVersion {
		return false
	}
	if !int64PtrEqual(prev.StartedAt, next.StartedAt) {
		return false
	}
	prevMounted := slices.Clone(prev.MountedCustomers)
	nextMounted := slices.Clone(next.MountedCustomers)
	slices.Sort(prevMounted)
	slices.Sort(nextMounted)
	if !slices.Equal(prevMounted, nextMounted) {
		return false
	}
	if prev.LastHeartbeatAt == nil {
		return false
	}
	if refreshIntervalMs > 0 && nowMs-*prev.LastHeartbeatAt >= refreshIntervalMs {
		return false
	}
	return true
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func ShouldRelocateOnHeartbeat(gatewayStatus string, lastHeartbeatAtMs, nowMs, unreachableAfterMs int64, activeMigration bool) bool {
	if activeMigration || unreachableAfterMs <= 0 {
		return false
	}
	if strings.EqualFold(gatewayStatus, "unreachable") {
		return true
	}
	if lastHeartbeatAtMs <= 0 {
		return false
	}
	return nowMs-lastHeartbeatAtMs >= unreachableAfterMs
}
