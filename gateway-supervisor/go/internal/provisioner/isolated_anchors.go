package provisioner

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"
	"weak"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

type servingAnchorStatCacheEntry struct {
	statDigest    [32]byte
	payloadDigest [32]byte
}

var (
	servingAnchorStatCacheMu sync.Mutex
	servingAnchorStatCache   = map[weak.Pointer[LifecycleService]]servingAnchorStatCacheEntry{}
)

func lookupServingAnchorStatCache(l *LifecycleService) (servingAnchorStatCacheEntry, bool) {
	servingAnchorStatCacheMu.Lock()
	defer servingAnchorStatCacheMu.Unlock()
	entry, ok := servingAnchorStatCache[weak.Make(l)]
	return entry, ok
}

func storeServingAnchorStatCache(l *LifecycleService, statDigest, payloadDigest [32]byte) {
	wp := weak.Make(l)
	servingAnchorStatCacheMu.Lock()
	_, existed := servingAnchorStatCache[wp]
	servingAnchorStatCache[wp] = servingAnchorStatCacheEntry{
		statDigest:    statDigest,
		payloadDigest: payloadDigest,
	}
	servingAnchorStatCacheMu.Unlock()
	if !existed {
		runtime.AddCleanup(l, func(key weak.Pointer[LifecycleService]) {
			servingAnchorStatCacheMu.Lock()
			delete(servingAnchorStatCache, key)
			servingAnchorStatCacheMu.Unlock()
		}, wp)
	}
}

func hashAnchorFileStat(h interface{ Write([]byte) (int, error) }, label, path string) error {
	_, _ = h.Write([]byte(label))
	_, _ = h.Write([]byte{0})
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_, _ = h.Write([]byte{0})
			return nil
		}
		return err
	}
	_, _ = h.Write([]byte{1})
	var buf [40]byte
	binary.BigEndian.PutUint64(buf[0:8], uint64(info.Mode()))
	binary.BigEndian.PutUint64(buf[8:16], uint64(info.Size()))
	binary.BigEndian.PutUint64(buf[16:24], uint64(info.ModTime().UnixNano()))
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		binary.BigEndian.PutUint64(buf[24:32], uint64(st.Dev))
		binary.BigEndian.PutUint64(buf[32:40], uint64(st.Ino))
	}
	_, _ = h.Write(buf[:])
	return nil
}

func servingAnchorLocalStatDigest(root, uid, slug string, epoch int64, state string, ids []string) ([32]byte, error) {
	h := sha256.New()
	var hdr [8]byte
	binary.BigEndian.PutUint64(hdr[:], uint64(epoch))
	_, _ = h.Write([]byte(uid))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(slug))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(state))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(hdr[:])
	for _, id := range ids {
		if err := hashAnchorFileStat(h, "agent:"+id, runtimerestore.AgentStorePath(root, id)); err != nil {
			return [32]byte{}, err
		}
	}
	if err := hashAnchorFileStat(h, "state", runtimerestore.LocalStateStorePath(root)); err != nil {
		return [32]byte{}, err
	}
	for _, family := range runtimerestore.AuxiliaryFamilies {
		auxPath, err := runtimerestore.AuxiliaryStorePath(root, family)
		if err != nil {
			return [32]byte{}, err
		}
		if err := hashAnchorFileStat(h, "aux:"+family, auxPath); err != nil {
			return [32]byte{}, err
		}
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, nil
}

// A retained pod must prove its stores against a prior report, never against
// values it publishes itself during recovery. Report only after cutover.
func (l *LifecycleService) reportServingAnchors(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	slug := l.BuilderSlug
	l.mu.Lock()
	desired, snapshot := l.desiredUsers[slug], l.snapshotsBySlug[slug]
	l.mu.Unlock()
	if !l.IsConfiguredUser(slug) || !desired.EnsureAllowed || validateMount(snapshot, desired.UID, slug, l.GatewayID) != nil ||
		snapshot.Status != "complete" || snapshot.RuntimeMutationFenced == nil || snapshot.RuntimeReset != nil {
		return nil
	}
	owner, err := l.isolatedServingClaim(desired.UID, slug)
	if err != nil {
		return err
	}
	root, ops := runtimerestore.OpenClawStateRoot(l.LookupEnv), l.mountAnchorOps
	raw, err := os.ReadFile(l.OpenClawConfig)
	if err != nil {
		return err
	}
	var config map[string]any
	if err := json.Unmarshal(raw, &config); err != nil {
		return err
	}
	ids := runtimerestore.AgentIDsFromConfig(config)
	if !slices.Contains(ids, "octogee-"+slug+"-coach") {
		return errRefuseStage
	}
	for _, id := range ids {
		if id != SafeDefaultAgentID && !sysconfig.AgentIDBelongsToConfigOwner(id, slug) {
			return errRefuseStage
		}
		if err := runtimerestore.AssertUserStorePath(root, runtimerestore.AgentStorePath(root, id)); err != nil {
			return err
		}
	}
	if err := runtimerestore.AssertUserStorePath(root, runtimerestore.LocalStateStorePath(root)); err != nil {
		return err
	}
	roster, err := l.Broker.Base.AssignmentRoster(ctx)
	if err != nil {
		return err
	}
	if len(roster) != 1 || roster[0].UID != desired.UID || roster[0].State != "serving" || roster[0].RestorePending {
		return staleSource
	}
	statDigest, err := servingAnchorLocalStatDigest(root, desired.UID, slug, roster[0].Epoch, roster[0].State, ids)
	if err != nil {
		return err
	}
	l.mu.Lock()
	reportedDigest := l.reportedAnchors
	l.mu.Unlock()
	if reportedDigest != ([32]byte{}) {
		if cached, ok := lookupServingAnchorStatCache(l); ok && cached.statDigest == statDigest && cached.payloadDigest == reportedDigest {
			return nil
		}
	}

	agents, err := runtimerestore.ReadLocalAgentAnchors(ctx, ops, root, ids)
	if err != nil {
		return err
	}
	// The safe router may not have opened an agent store yet.
	if len(agents) != len(ids) && (len(agents) != len(ids)-1 || !slices.Contains(ids, SafeDefaultAgentID) || slices.ContainsFunc(agents, func(a fleetbroker.AgentAnchor) bool { return a.AgentID == SafeDefaultAgentID })) {
		return errRefuseStage
	}
	state, err := runtimerestore.ReadLocalGatewayStateAnchor(ctx, ops, root)
	if err != nil || state == nil {
		return errRefuseStage
	}
	aux, err := runtimerestore.ReadLocalAuxiliaryAnchors(ctx, ops, root)
	if err != nil {
		return err
	}
	input := fleetbroker.ReportAgentAnchorsInput{
		SupportsRemovedProjectAgentIDs: true,
		UID:                            desired.UID,
		Slug:                           slug,
		ConfiguredAgentIDs:             ids,
		Anchors:                        agents,
		State:                          state,
		Auxiliary:                      aux,
		AssignmentEpoch:                &roster[0].Epoch,
		AssignmentState:                roster[0].State,
	}
	wire, err := json.Marshal(input)
	if err != nil {
		return err
	}
	digest := sha256.Sum256(wire)
	l.mu.Lock()
	reported := digest == l.reportedAnchors
	l.mu.Unlock()
	if reported {
		storeServingAnchorStatCache(l, statDigest, digest)
		return nil
	}

	if err := runtimerestore.VerifyGatewayStateAnchorInPostgres(ctx, ops, *state); err != nil {
		return err
	}
	for _, a := range agents {
		if err := runtimerestore.VerifyAgentAnchorInPostgres(ctx, ops, a); err != nil {
			return err
		}
	}
	for _, a := range aux {
		if err := runtimerestore.VerifyAuxiliaryAnchorInPostgres(ctx, ops, a); err != nil {
			return err
		}
	}
	if err := l.confirmServingClaim(ctx, owner); err != nil {
		return err
	}
	// An ordinary report retires absent active agent records. A stale or
	// partially written local roster must never authorize such a deletion.
	recorded, err := l.Broker.Base.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{UID: desired.UID, Slug: slug})
	if err != nil {
		return err
	}
	for _, a := range recorded.Anchors {
		if !slices.Contains(ids, a.AgentID) {
			parsed := identity.ParseAgentID(a.AgentID)
			if parsed.Kind != identity.AgentKindProject || parsed.Username != slug || !slices.Contains(snapshot.ArchivedProjectIDs, parsed.Project) {
				return errRefuseStage
			}
		}
	}
	if err := l.checkServingProcess(slug); err != nil {
		return err
	}
	input.ProjectStoreBirths, err = l.projectStoreBirths(ctx, root, snapshot, agents, recorded.Anchors)
	if err != nil {
		return err
	}
	if err := l.Broker.Base.ReportAgentAnchors(ctx, input); err != nil {
		return err
	}
	l.mu.Lock()
	l.reportedAnchors = digest
	l.mu.Unlock()
	storeServingAnchorStatCache(l, statDigest, digest)
	return nil
}

func (l *LifecycleService) isolatedServingClaim(uid, slug string) (*identity.UserClaimRecord, error) {
	owner, err := identity.ReadUserClaim(l.OpenClawDir, l.GatewayID)
	if err != nil || owner == nil || owner.OwnerUID != uid || owner.BuilderSlug != slug || owner.OverlayAppliedAt == nil {
		return nil, staleSource
	}
	if owner.LeaseID == nil || owner.Generation == nil || *owner.Generation <= 0 || *owner.LeaseID == "" {
		return nil, staleSource
	}
	return owner, nil
}

func (l *LifecycleService) confirmServingClaim(ctx context.Context, owner *identity.UserClaimRecord) error {
	id, err := l.Broker.Base.BuilderIdentity(ctx, fleetbroker.BuilderIdentityOptions{NativeBoot: true})
	if err != nil || id == nil || id.State != "claimed" || id.BootMode != "normal" || id.OwnerUID != owner.OwnerUID || id.BuilderSlug != owner.BuilderSlug ||
		id.Generation == nil || id.LeaseID == nil || *owner.Generation != *id.Generation || *owner.LeaseID != *id.LeaseID {
		return staleSource
	}
	return nil
}

func (l *LifecycleService) checkServingProcess(slug string) error {
	gate, err := l.ProcessGate.Read()
	if err != nil || gate == nil || gate.PodUID == "" || gate.PodUID != l.LookupEnv("POD_UID") || gate.Role != "normal" || gate.Phase != "running" || gate.Mode != "permitted" || !HasMountedMarker(l.CustomersDir, slug) {
		return staleSource
	}
	return nil
}
