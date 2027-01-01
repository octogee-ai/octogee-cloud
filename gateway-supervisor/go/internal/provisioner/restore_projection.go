package provisioner

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func (l *LifecycleService) heldPatch(ctx context.Context, current func() error, build func() (map[string]any, error)) error {
	l.ConfigCache.Invalidate()
	_, err := ApplyConfigPatch(ctx, ApplyConfigPatchArgs{LogPrefix: "[restore] ", BuildPatch: func(any) (any, error) {
		if err := current(); err != nil {
			return nil, err
		}
		return build()
	}}, ApplyConfigPatchOptions{RPC: l.RPC, Cache: l.ConfigCache, Log: l.Log, TotalDeadline: ConfigPatchDeadline})
	return err
}

// Register each owner with OpenClaw before publishing the final roster. Only
// Native creates a fresh PostgreSQL agent store and its identity metadata.
func (l *LifecycleService) registerMountAgents(ctx context.Context, slug string, entries []map[string]any, current func() error, heldAccounts map[string]any) error {
	if l.Isolated {
		if err := l.heldPatch(ctx, current, func() (map[string]any, error) {
			return map[string]any{"agents": map[string]any{"defaults": map[string]any{"skipBootstrap": true}}}, nil
		}); err != nil {
			return err
		}
	}
	for _, entry := range entries {
		id, _ := entry["id"].(string)
		workspace, _ := entry["workspace"].(string)
		if !sysconfig.AgentIDBelongsToSlug(id, slug) || !filepath.IsAbs(workspace) {
			return errFreshStore
		}
		if err := current(); err != nil {
			return err
		}
		if err := os.MkdirAll(workspace, 0700); err != nil {
			return err
		}
		if real, err := filepath.EvalSymlinks(workspace); err != nil || real != workspace {
			return errFreshStore
		}
		if l.Isolated {
			if _, _, err := l.heldConfigFile(slug); err != nil {
				return err
			}
		}
		created, err := l.createMountAgent(ctx, id, workspace)
		if err != nil && !IsAgentAlreadyExistsRPCError(err, id) {
			return err
		}
		if err == nil && created != id {
			return errFreshStore
		}
		retry := !l.Isolated && len(heldAccounts) > 0 && err != nil
		deadline := time.Now().Add(60 * time.Second)
		for {
			raw, err := l.RPC.ConfigGet(ctx)
			if err != nil {
				return err
			}
			cfg := preflightObject(raw.Config)
			if slices.Contains(runtimerestore.AgentIDsFromConfig(cfg), id) {
				if raw.ConfigRevisionHash == "" || raw.ConfigRevisionHash == raw.AppliedConfigHash {
					break
				}
				if retry {
					if err := l.resumeHeldAgent(ctx, raw, id, workspace, heldAccounts, current); err != nil {
						return err
					}
					break
				}
			}
			if time.Now().After(deadline) {
				return errFreshStore
			}
			if err := sleepCtx(ctx, 250*time.Millisecond); err != nil {
				return err
			}
		}
	}
	l.ConfigCache.Invalidate()
	return current()
}

// A failed roster reload can leave a saved agent behind. A duplicate
// create won't trigger another reload, and a lone move has no other
// writer. Only retry the exact saved config under the restore fence.
func (l *LifecycleService) resumeHeldAgent(ctx context.Context, raw ConfigGetResult, id, workspace string, heldAccounts map[string]any, current func() error) error {
	cfg := preflightObject(raw.Config)
	agents := asMap(asMap(cfg["agents"])["entries"])
	if raw.Hash == "" || asMap(agents[id])["workspace"] != workspace {
		return errFreshStore
	}
	mm := asMap(asMap(cfg["channels"])["mattermost"])
	accounts := asMap(mm["accounts"])
	for key := range heldAccounts {
		// Agent registration can persist before the roster adds its accounts.
		if account, present := accounts[key]; present && asMap(account)["enabled"] != false {
			return errFreshStore
		}
	}
	if err := current(); err != nil {
		return err
	}
	_, err := settleConfigNoop(ctx, l.RPC, l.ConfigCache, raw.Hash, 1)
	return err
}

func (l *LifecycleService) createMountAgent(ctx context.Context, id, workspace string) (string, error) {
	dir, err := os.OpenRoot(workspace)
	if err != nil {
		return "", err
	}
	defer dir.Close()
	authored, found, err := readWorkspaceIdentity(dir)
	if err != nil {
		return "", err
	}
	created, err := l.RPC.AgentsCreate(ctx, map[string]any{"name": id, "workspace": workspace})
	if found {
		if restoreErr := restoreAuthoredIdentity(dir, id, authored); restoreErr != nil {
			return "", restoreErr
		}
	}
	return created, err
}

func (l *LifecycleService) heldConfigFile(slug string) ([]byte, map[string]any, error) {
	raw, err := os.ReadFile(l.OpenClawConfig)
	var baseline map[string]any
	if err != nil || json.Unmarshal(raw, &baseline) != nil || baseline == nil {
		return nil, nil, errFreshStore
	}
	if l.Isolated {
		defaults := preflightObject(preflightObject(baseline["agents"])["defaults"])
		if defaults["skipBootstrap"] != true || sysconfig.AssertHeldRestoreConfigContents(string(raw), slug) != nil {
			return nil, nil, errFreshStore
		}
	}
	return raw, baseline, nil
}

func (l *LifecycleService) restorePreferences(ctx context.Context, a RestoreAuthority, ids []string, current func() error) ([]sysconfig.ConfigProjectionOmission, error) {
	opts := sysconfig.AuditOptions{OpenClawDir: l.OpenClawDir, Broker: l.Gitea, LookupEnv: l.LookupEnv}
	desired, err := sysconfig.ReadRestorePreferences(a.Slug, a.ExpectedSystemConfigCommit, l.Isolated, opts)
	if err != nil {
		return nil, err
	}
	return l.applyRestorePreferences(ctx, a, ids, desired, current)
}

func (l *LifecycleService) applyRestorePreferences(ctx context.Context, a RestoreAuthority, ids []string, desired map[string]any, current func() error) ([]sysconfig.ConfigProjectionOmission, error) {
	opts := sysconfig.AuditOptions{OpenClawDir: l.OpenClawDir, Broker: l.Gitea, LookupEnv: l.LookupEnv}
	before, baseline, err := l.heldConfigFile(a.Slug)
	if err != nil {
		return nil, err
	}
	patch, omissions, err := sysconfig.RestorePreferencePatch(ctx, l.OpenClawDir, desired, baseline, ids, l.Isolated, l.LookupEnv)
	if err != nil {
		return nil, err
	}
	verifyUnchanged := func() error {
		latest, _, err := l.heldConfigFile(a.Slug)
		if err != nil || !bytes.Equal(latest, before) {
			return errFreshStore
		}
		head, err := sysconfig.ReadDurableSystemConfigHeadForSlug(a.Slug, opts)
		if err != nil || head != a.ExpectedSystemConfigCommit {
			return errFreshStore
		}
		return nil
	}
	if len(patch) > 0 {
		if err := l.heldPatch(ctx, current, func() (map[string]any, error) {
			if err := verifyUnchanged(); err != nil {
				return nil, err
			}
			return patch, nil
		}); err != nil {
			return nil, err
		}
	} else {
		if err := current(); err != nil {
			return nil, err
		}
		if err := verifyUnchanged(); err != nil {
			return nil, err
		}
	}
	_, applied, err := l.heldConfigFile(a.Slug)
	if err != nil {
		return nil, err
	}
	if err = sysconfig.VerifyRestoredPreferences(desired, applied, ids, l.Isolated, omissions); err != nil {
		return nil, err
	}
	if err = current(); err != nil {
		return nil, err
	}
	if l.Isolated {
		err = sysconfig.RecordDurableConfigProjection(l.OpenClawDir, a.Slug, a.ExpectedSystemConfigCommit, ids, applied, omissions)
	} else {
		err = sysconfig.RecordConfigRestoreOmissions(l.OpenClawDir, a.MigrationID, a.Slug, a.ExpectedSystemConfigCommit, omissions)
	}
	return omissions, err
}
