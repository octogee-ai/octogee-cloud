package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

var errFreshDispatch = errors.New("fresh restore dispatch no longer current")

type freshDispatch struct {
	authority RestoreAuthority
	workspace map[string]string
	scope     map[string]string
	requested *BrokerUserSnapshot
}

func parseFreshDispatch(env *SignedMigrationEnvelope, rawSnap map[string]any, gatewayID string) (freshDispatch, error) {
	d := freshDispatch{}
	snap := &BrokerUserSnapshot{}
	identityEnvelope, err := json.Marshal(rawSnap)
	if err != nil || json.Unmarshal(identityEnvelope, snap) != nil || snap.UID == "" || snap.UID != env.Parsed["uid"] || snap.Slug != env.Slug || snap.Status != "complete" || snap.RuntimeMutationFenced == nil || !*snap.RuntimeMutationFenced || snap.RuntimeReset != nil {
		return d, errFreshDispatch
	}
	a := snap.RestoreAuthority
	if a == nil || !a.FreshRuntimeStores || a.UID != snap.UID || a.Slug != snap.Slug || a.GatewayID != gatewayID || snap.GatewayID != gatewayID || a.MigrationID != env.MigrationID || a.Phase != "dispatched" || a.AttemptID == "" || a.AssignmentEpoch <= 0 || a.FromGatewayID == "" || a.OperationID == "" || a.ClaimStartedAt <= 0 || a.DispatchedAt <= 0 || a.DispatchClaimStartedAt <= 0 || !configCommit.MatchString(a.ExpectedSystemConfigCommit) || env.Parsed["expectedSystemConfigCommit"] != a.ExpectedSystemConfigCommit || env.Parsed["freshRuntimeStores"] != true {
		return d, errFreshDispatch
	}
	d.authority = *a
	raw, err := json.Marshal(env.Parsed["workspaceCommits"])
	if err != nil || json.Unmarshal(raw, &d.workspace) != nil {
		return d, errFreshDispatch
	}
	if !preflightSHA.MatchString(d.workspace["workspace"]) {
		return d, errFreshDispatch
	}
	if snap.RepoURL != "" {
		d.requested = snap
		d.scope, err = acknowledgedRepoScope(snap, d.workspace)
		if err != nil {
			return d, err
		}
	}
	return d, nil
}

func (d freshDispatch) valid(snap *BrokerUserSnapshot) bool {
	a := d.authority
	if snap == nil || snap.UID != a.UID || snap.Slug != a.Slug || snap.GatewayID != a.GatewayID || snap.Status != "complete" || snap.RuntimeReset != nil || snap.RuntimeMutationFenced == nil || !*snap.RuntimeMutationFenced || snap.RestoreAuthority == nil || *snap.RestoreAuthority != a || snap.RepoURL != d.requested.RepoURL {
		return false
	}
	scope, err := acknowledgedRepoScope(snap, d.workspace)
	return err == nil && maps.Equal(scope, d.scope) && (a.FreshRuntimeStores || disklessScope(snap, d.workspace))
}

func freshRoster(snap *BrokerUserSnapshot) ([]string, error) {
	ids := []string{"octogee-" + snap.Slug + "-coach"}
	for _, p := range snap.ProjectAgents {
		if !identity.IsValidProjectID(p.ProjectID) {
			return nil, errFreshDispatch
		}
		if !p.Active() {
			continue
		}
		ids = append(ids, "octogee-"+snap.Slug+"-proj-"+p.ProjectID+"-coach")
	}
	slices.Sort(ids)
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		return nil, errFreshDispatch
	}
	return ids, nil
}

// Use fixed step and check names only. Restore errors can include customer data.
func restoreFailureLine(step string, cause error) string {
	line := "[fresh-restore] failed step=" + step
	var named *storeRefusal
	if errors.As(cause, &named) {
		line += " reason=" + named.check
	}
	return line
}

func (m *MigrationHTTPState) restoreDispatched(ctx context.Context, d freshDispatch) (map[string]any, error) {
	l := m.Lifecycle
	a := d.authority
	fail := func(step string, cause error) (map[string]any, error) {
		if a.FreshRuntimeStores && m.Log != nil {
			m.Log(restoreFailureLine(step, cause))
		}
		return nil, cause
	}
	if l == nil || l.Broker == nil || l.Broker.Base == nil || m.Runtime == nil || m.Runtime != l.Runtime || l.ConfigCache == nil || l.RPC == nil || m.LookupEnv == nil || l.Isolated && !l.IsConfiguredUser(a.Slug) {
		return fail("validate-runtime", errFreshDispatch)
	}
	if l.Isolated {
		m.freshMu.Lock()
		defer m.freshMu.Unlock()
	}
	l.mu.Lock()
	if l.inFlightUIDs[a.UID] || l.inFlightSlugs[a.Slug] {
		l.mu.Unlock()
		return fail("acquire-user", errFreshDispatch)
	}
	if l.inFlightUIDs == nil {
		l.inFlightUIDs = make(map[string]bool)
	}
	if l.inFlightSlugs == nil {
		l.inFlightSlugs = make(map[string]bool)
	}
	l.inFlightUIDs[a.UID] = true
	l.inFlightSlugs[a.Slug] = true
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.inFlightUIDs, a.UID)
		delete(l.inFlightSlugs, a.Slug)
		l.mu.Unlock()
	}()
	if !l.Isolated {
		l.Runtime.BeginSlugProvisioning(a.Slug)
		defer l.Runtime.FinishSlugProvisioning(a.Slug)
	}
	mounted := slices.Contains(m.Runtime.MountedUsers(), a.Slug)
	pod := m.LookupEnv("POD_UID")
	if pod == "" {
		return fail("resolve-pod", errFreshDispatch)
	}
	snap, err := l.Broker.UserSnapshot(ctx, a.UID)
	if err != nil || snap == nil {
		return fail("read-snapshot", errFreshDispatch)
	}
	if d.requested == nil {
		d.requested = snap
		d.scope, err = acknowledgedRepoScope(snap, d.workspace)
	}
	if err != nil || !d.valid(snap) || snap.CoachToken == "" {
		return fail("validate-snapshot", errFreshDispatch)
	}
	ids, err := freshRoster(snap)
	if err != nil {
		return fail("validate-roster", err)
	}
	current := func() error {
		if m.LookupEnv("POD_UID") != pod || mounted != slices.Contains(m.Runtime.MountedUsers(), a.Slug) || !mounted && !m.hasQuietTargetImportState(a.Slug) {
			return errFreshDispatch
		}
		latest, err := l.Broker.UserSnapshot(ctx, a.UID)
		if err != nil || !d.valid(latest) || latest.CoachToken != snap.CoachToken || !reflect.DeepEqual(latest.ProjectAgents, snap.ProjectAgents) || !reflect.DeepEqual(latest.Channels, snap.Channels) || !reflect.DeepEqual(latest.CustomerMMUserID, snap.CustomerMMUserID) || !reflect.DeepEqual(latest.CoachMMUserID, snap.CoachMMUserID) {
			return errFreshDispatch
		}
		return nil
	}
	if err = current(); err != nil {
		return fail("verify-target", err)
	}
	if !a.FreshRuntimeStores {
		if l.Isolated || mounted && !HasMountedMarker(l.CustomersDir, a.Slug) {
			return nil, errFreshDispatch
		}
		if err = l.restoreCommittedWorkspace(ctx, snap, d.workspace, current); err != nil {
			return nil, err
		}
		if err = verifyRestoredConversation(ctx, snap, m.LookupEnv("MM_URL")); err != nil {
			return nil, err
		}
		if err = current(); err != nil {
			return nil, err
		}
		err = func() error {
			if err := m.lockConfig(ctx); err != nil {
				return err
			}
			defer m.unlockConfig()
			if mounted {
				if err := l.registerSharedAgents(ctx, snap, nil, ids, current); err != nil {
					return err
				}
				return clearMigratingInPin(l.CustomersDir, a.Slug)
			}
			if err := l.applyRuntimeMountConfigPatch(ctx, snap, current); err != nil {
				return err
			}
			if err := current(); err != nil {
				return err
			}
			if err := WriteMountedMarker(l.CustomersDir, a.Slug); err != nil {
				return err
			}
			if err := clearMigratingInPin(l.CustomersDir, a.Slug); err != nil {
				return err
			}
			l.SeedSnapshot(snap)
			l.recordApplied(a.Slug, SnapshotConfigFingerprint(snap))
			l.Runtime.MarkMounted(a.Slug)
			mounted = true
			return nil
		}()
		if err != nil {
			return nil, err
		}
		if err = current(); err != nil {
			return nil, err
		}
		return map[string]any{"migrationId": a.MigrationID, "slug": a.Slug, "restored": true}, nil
	}
	stores := freshStores{root: runtimerestore.OpenClawStateRoot(m.LookupEnv), isolated: l.Isolated, authority: a, ids: ids, broker: l.Broker.Base, ops: runtimerestore.NodeAnchorOps{LookupEnv: m.LookupEnv}, current: current}
	var omissions []sysconfig.ConfigProjectionOmission
	var replayRevision string
	if mounted {
		if !HasMountedMarker(l.CustomersDir, a.Slug) || stores.retainMarker(false) != nil {
			return fail("verify-replay", errFreshDispatch)
		}
		replayRevision = a.ExpectedSystemConfigCommit
		if l.Isolated {
			omissions, err = sysconfig.ReadDurableConfigProjectionOmissions(l.OpenClawDir, a.Slug, replayRevision)
		} else {
			omissions, err = sysconfig.ReadConfigRestoreOmissions(l.OpenClawDir, a.MigrationID, a.Slug, replayRevision)
		}
		if err != nil {
			return fail("read-omissions", err)
		}
	} else if l.Isolated {
		if _, err = sysconfiglease.DisableSystemConfigWatch(ctx, l.OpenClawDir, a.Slug, sysconfiglease.WatchFenceOptions{RuntimeProjection: true}); err != nil {
			return fail("disable-config-watch", err)
		}
	}
	if l.Isolated {
		if err = m.permitFreshRestoreTarget(ctx, a.MigrationID, a.Slug, pod, replayRevision); err != nil {
			return fail("permit-target", err)
		}
	}
	if err = current(); err != nil {
		return fail("verify-reservation", err)
	}
	if !mounted {
		if err = WriteMigratingInPin(l.CustomersDir, a.Slug, time.Now().UnixMilli()); err != nil {
			return fail("pin-import", err)
		}
	}
	if err = l.restoreCommittedWorkspace(ctx, snap, d.workspace, current); err != nil {
		return fail("restore-workspace", err)
	}
	if err = stores.prepare(ctx); err != nil {
		return fail("prepare-stores", err)
	}
	if mounted {
		if !stores.bound {
			return fail("verify-bound-stores", errFreshStore)
		}
	} else if l.Isolated {
		if err = l.applyRuntimeMountConfigPatch(ctx, snap, current); err != nil {
			return fail("apply-mount-config", err)
		}
		omissions, err = l.restorePreferences(ctx, a, ids, current)
		if err != nil {
			return fail("restore-preferences", err)
		}
	} else {
		opts := sysconfig.AuditOptions{OpenClawDir: l.OpenClawDir, Broker: l.Gitea, LookupEnv: l.LookupEnv}
		desired, err := sysconfig.ReadRestorePreferences(a.Slug, a.ExpectedSystemConfigCommit, false, opts)
		if err != nil {
			return fail("restore-preferences", err)
		}
		step, configErr := func() (string, error) {
			if err := m.lockConfig(ctx); err != nil {
				return "apply-mount-config", err
			}
			defer m.unlockConfig()
			if err := l.applyRuntimeMountConfigPatch(ctx, snap, current); err != nil {
				return "apply-mount-config", err
			}
			var prefErr error
			omissions, prefErr = l.applyRestorePreferences(ctx, a, ids, desired, current)
			if prefErr != nil {
				return "restore-preferences", prefErr
			}
			return "", nil
		}()
		if configErr != nil {
			return fail(step, configErr)
		}
	}
	if err = current(); err != nil {
		return fail("verify-projection", err)
	}
	if err = verifyRestoredConversation(ctx, snap, m.LookupEnv("MM_URL")); err != nil {
		return fail("verify-conversation", err)
	}
	if !mounted {
		if err = stores.report(ctx); err != nil {
			return fail("report-stores", err)
		}
		if err = current(); err != nil {
			return fail("verify-receipt", err)
		}
		if err = WriteMountedMarker(l.CustomersDir, a.Slug); err != nil {
			return fail("write-mount-marker", err)
		}
		l.SeedSnapshot(snap)
		l.recordApplied(a.Slug, SnapshotConfigFingerprint(snap))
		l.Runtime.MarkMounted(a.Slug)
		mounted = true
	}
	if err = current(); err != nil {
		return fail("verify-mount", err)
	}
	if l.Isolated {
		if err = m.completeFreshBuilderProjection(a.UID, a.Slug, a.ExpectedSystemConfigCommit); err != nil {
			return fail("complete-projection", err)
		}
	}
	if err = current(); err != nil {
		return fail("verify-completion", err)
	}
	if omissions == nil {
		omissions = []sysconfig.ConfigProjectionOmission{}
	}
	return map[string]any{"migrationId": a.MigrationID, "slug": a.Slug, "restored": true, "configOmissions": omissions, "steps": []string{"verify-restored-workspace", "verify-restored-config", "verify-restored-conversation", "verify-agent-anchors"}}, nil
}
