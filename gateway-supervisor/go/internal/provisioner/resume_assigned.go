package provisioner

import (
	"context"
	"errors"
	"os"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/mmsecrets"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

func (m *MigrationHTTPState) servingUser(ctx context.Context, slug string) (*BrokerUserSnapshot, int64, error) {
	if m.Lifecycle == nil || m.Lifecycle.Broker == nil || m.Lifecycle.Broker.Base == nil {
		return nil, 0, errFresh
	}
	b := m.Lifecycle.Broker
	uid, e := b.Base.UIDForSlug(ctx, slug)
	if e != nil || uid == "" {
		return nil, 0, errFresh
	}
	if m.Lifecycle.Isolated {
		owner, e := m.freshClaim(slug)
		if e != nil || owner.OwnerUID != uid {
			return nil, 0, errFresh
		}
	}
	u, e := b.UserSnapshot(ctx, uid)
	if e != nil || u == nil || u.UID != uid || u.Slug != slug || u.GatewayID != m.GatewayID || u.Status != "complete" || u.RuntimeMutationFenced == nil || *u.RuntimeMutationFenced || u.RestoreAuthority != nil || u.RuntimeReset != nil {
		return nil, 0, errFresh
	}
	rows, e := b.Base.AssignmentRoster(ctx)
	if e != nil {
		return nil, 0, e
	}
	for _, r := range rows {
		if r.UID == uid && r.State == "serving" && !r.RestorePending {
			return u, r.Epoch, nil
		}
	}
	return nil, 0, errFresh
}

const quiescedAccountsFile = "quiesced-accounts.json"

func (m *MigrationHTTPState) closeUserChannels(ctx context.Context, slug string) error {
	if m.RPC == nil {
		return errFresh
	}
	file, closed, err := m.quiescedAccounts(slug)
	if err != nil {
		return err
	}
	if closed == nil {
		closed = map[string]any{}
	}
	cfg, err := m.RPC.ConfigGet(ctx)
	if err != nil {
		return err
	}
	for id, raw := range mattermostAccounts(cfg.Config) {
		_, recorded := closed[id]
		if enabled, set := asMap(raw)["enabled"]; ownedAccount(id, slug) && !recorded && (!set || enabled != false) {
			closed[id] = enabled
		}
	}
	if err := writeReceipt(file, closed); err != nil {
		return err
	}
	if err := m.patchUserAccounts(ctx, slug, closed, func(any) any { return false }); err != nil {
		return err
	}
	return m.setUserChannels(ctx, slug, false, nil)
}

func (m *MigrationHTTPState) quiescedAccounts(slug string) (string, map[string]any, error) {
	file, err := publicationFile(m.OpenClawDir, slug, quiescedAccountsFile)
	if err != nil {
		return "", nil, err
	}
	var closed map[string]any
	if err := readReceipt(file, &closed); err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", nil, err
	}
	return file, closed, nil
}

func (m *MigrationHTTPState) reopenUserChannels(ctx context.Context, slug string) error {
	file, closed, err := m.quiescedAccounts(slug)
	if err != nil || closed == nil {
		return err
	}
	if err := m.patchUserAccounts(ctx, slug, closed, func(prior any) any { return prior }); err != nil {
		return err
	}
	return os.Remove(file)
}

func (m *MigrationHTTPState) patchUserAccounts(ctx context.Context, slug string, ids map[string]any, enabled func(any) any) error {
	if len(ids) == 0 {
		return nil
	}
	if m.Lifecycle != nil && m.Lifecycle.ConfigCache != nil {
		m.Lifecycle.ConfigCache.Invalidate()
		defer m.Lifecycle.ConfigCache.Invalidate()
	}
	_, err := ApplyConfigPatch(ctx, ApplyConfigPatchArgs{SkipIfAlreadyApplied: true, LogPrefix: "[channels:" + slug + "]", BuildPatch: func(raw any) (any, error) {
		present := mattermostAccounts(raw)
		accounts := map[string]any{}
		for id, prior := range ids {
			if _, ok := present[id]; ok {
				accounts[id] = map[string]any{"enabled": enabled(prior)}
			}
		}
		return map[string]any{"channels": map[string]any{"mattermost": map[string]any{"accounts": accounts}}}, nil
	}}, ApplyConfigPatchOptions{RPC: m.RPC, Log: m.Log, TotalDeadline: ConfigPatchDeadline})
	return err
}

func ownedAccount(id, slug string) bool {
	return id == slug+"-coach" || strings.HasPrefix(id, slug+"-proj-")
}
func mattermostAccounts(config any) map[string]any {
	return asMap(asMap(asMap(asMap(config)["channels"])["mattermost"])["accounts"])
}
func (m *MigrationHTTPState) setUserChannels(ctx context.Context, slug string, start bool, expected map[string]any) error {
	if m.RPC == nil {
		return errFresh
	}
	cfg, err := m.RPC.ConfigGet(ctx)
	if err != nil {
		return err
	}
	if expected != nil && (cfg.ConfigRevisionHash == "" || cfg.ConfigRevisionHash != cfg.AppliedConfigHash || !mergePatchValueAlreadyApplied(cfg.Config, expected)) {
		return errUnconfirmed
	}
	for id := range mattermostAccounts(cfg.Config) {
		if !ownedAccount(id, slug) {
			continue
		}
		if start {
			_, err = m.RPC.ChannelsStart(ctx, "mattermost", id)
		} else {
			err = m.RPC.ChannelsStop(ctx, "mattermost", id)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func restoreEnabled(raw any) any {
	if enabled := asMap(raw)["enabled"]; enabled != nil {
		return enabled
	}
	return true
}

func resumeEffects(current any, u *BrokerUserSnapshot, desired map[string]any, rebuild bool) (map[string]any, error) {
	accounts := map[string]any{}
	for id := range mattermostAccounts(current) {
		if ownedAccount(id, u.Slug) {
			accounts[id] = map[string]any{"enabled": true}
		}
	}
	coachID := u.Slug + "-coach"
	if accounts[coachID] == nil {
		return nil, errFresh
	}
	mm := map[string]any{"accounts": accounts}
	channels := map[string]any{"mattermost": mm}
	patch := map[string]any{"channels": channels}
	if desired == nil {
		return patch, nil
	}
	mm["enabled"] = true
	patch["cron"] = map[string]any{"enabled": restoreEnabled(desired["cron"])}
	if !rebuild {
		if talk := asMap(desired["talk"]); talk != nil {
			patch["talk"] = map[string]any{"agentId": talk["agentId"]}
		}
		for name, v := range asMap(desired["channels"]) {
			ch := map[string]any{}
			if name == "mattermost" {
				ch = mm
			}
			ch["enabled"] = restoreEnabled(v)
			if rows := asMap(asMap(v)["accounts"]); rows != nil {
				next := map[string]any{}
				if name == "mattermost" {
					next = accounts
				}
				for id, row := range rows {
					next[id] = map[string]any{"enabled": restoreEnabled(row)}
				}
				ch["accounts"] = next
			}
			channels[name] = ch
		}
	}
	if coach := asMap(accounts[coachID]); coach["enabled"] == true {
		restoreCoachPolicy(coach, current, u, desired)
	}
	return patch, nil
}

func restoreCoachPolicy(patch map[string]any, current any, u *BrokerUserSnapshot, desired map[string]any) {
	id := u.Slug + "-coach"
	if u.CustomerMMUserID == nil || !mattermostIDRe.MatchString(*u.CustomerMMUserID) {
		return
	}
	for _, cfg := range []any{current, desired} {
		for _, policy := range []map[string]any{asMap(asMap(asMap(cfg)["channels"])["mattermost"]), asMap(mattermostAccounts(cfg)[id])} {
			_, chat := policy["chatmode"]
			_, mention := policy["requireMention"]
			if chat || mention || policy["groups"] != nil {
				return
			}
		}
	}
	coach := asMap(mattermostAccounts(current)[id])
	ref, err := mmsecrets.SecretRef(id)
	raw := asMap(coach["botToken"])
	allowed, _ := coach["groupAllowFrom"].([]any)
	if err != nil || raw["source"] != ref.Source || raw["provider"] != ref.Provider || raw["id"] != ref.ID && raw["id"] != "__OPENCLAW_REDACTED__" || coach["dmPolicy"] != "disabled" || coach["groupPolicy"] != "open" || len(allowed) != 1 || allowed[0] != *u.CustomerMMUserID {
		return
	}
	channel := ""
	for _, c := range u.Channels {
		if c.Scope == "workspace" && c.Kind == "coach-dm" {
			if channel != "" || !mattermostIDRe.MatchString(c.ChannelID) {
				return
			}
			channel = c.ChannelID
		}
	}
	if channel == "" {
		return
	}
	for _, c := range u.Channels {
		if c.ChannelID == channel && (c.Scope != "workspace" || c.Kind != "coach-dm") {
			return
		}
	}
	patch["groups"] = map[string]any{"*": map[string]any{}, channel: map[string]any{"requireMention": false}}
}

func (m *MigrationHTTPState) resumeAssigned(ctx context.Context, slug, migration string, expectedEpoch int64) (string, error) {
	if m.RPC == nil || migration == "" {
		return "", errFresh
	}
	user, epoch, err := m.servingUser(ctx, slug)
	if err != nil || expectedEpoch > 0 && epoch != expectedEpoch {
		return "", errFresh
	}
	current := func() error {
		u, n, e := m.servingUser(ctx, slug)
		if e != nil || n != epoch || u.UID != user.UID {
			return errFresh
		}
		return nil
	}
	var desired map[string]any
	var fence *sysconfiglease.WatchFence
	var rebuild bool
	if m.Lifecycle.Isolated {
		fence, err = sysconfiglease.ReadSystemConfigWatchFence(m.OpenClawDir)
		if err != nil || fence != nil && fence.Slug != slug {
			return "", errFresh
		}
		desired, err = sysconfig.ReadAcceptedUserConfig(m.OpenClawDir, m.LookupEnv)
		if err != nil {
			return "", err
		}
		rebuild, err = sysconfig.HasDurableConfigProjection(m.OpenClawDir, slug)
	} else {
		rebuild, err = sysconfig.HasSharedDurableConfigRestore(m.OpenClawDir, migration, slug)
	}
	if err != nil {
		return "", err
	}
	if rebuild {
		cfg, e := m.RPC.ConfigGet(ctx)
		if e != nil {
			return "", e
		}
		if asMap(mattermostAccounts(cfg.Config)[slug+"-coach"])["enabled"] != true {
			if e = m.Lifecycle.Broker.ReconcileProjectAgentMembership(ctx, user.UID); e != nil {
				return "", e
			}
		}
	}
	if cache := m.Lifecycle.ConfigCache; cache != nil {
		cache.Invalidate()
		defer cache.Invalidate()
	}
	var expected map[string]any
	_, err = ApplyConfigPatch(ctx, ApplyConfigPatchArgs{SkipIfAlreadyApplied: true, LogPrefix: "[resume:" + slug + "]", BuildPatch: func(raw any) (any, error) {
		if e := current(); e != nil {
			return nil, e
		}
		patch, e := resumeEffects(raw, user, desired, rebuild)
		expected = patch
		return patch, e
	}}, ApplyConfigPatchOptions{RPC: m.RPC, Log: m.Log, TotalDeadline: ConfigPatchDeadline})
	if err != nil {
		return "", err
	}
	if err = current(); err != nil {
		return "", err
	}
	if err = m.setUserChannels(ctx, slug, true, expected); err != nil {
		return "", err
	}
	if err = current(); err != nil {
		return "", err
	}
	if m.Lifecycle.Isolated {
		if err = sysconfiglease.EnableSystemConfigWatch(ctx, m.OpenClawDir, slug, fence); err != nil {
			return "", err
		}
	}
	return user.UID, nil
}
