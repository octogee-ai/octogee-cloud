package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/surgeopenclaw"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfig"
)

func (b *builderAdmission) dormant(raw any, configured bool) bool {
	cfg := asMap(raw)
	if asMap(cfg["cron"])["enabled"] != false {
		return false
	}
	channels := asMap(cfg["channels"])
	if cfg["channels"] != nil && channels == nil {
		return false
	}
	for id, raw := range channels {
		ch := asMap(raw)
		if ch["enabled"] != false && (id != "mattermost" || ch["botToken"] != nil) {
			return false
		}
		accounts := asMap(ch["accounts"])
		if ch["accounts"] != nil && accounts == nil {
			return false
		}
		for _, account := range accounts {
			if account != nil && asMap(account)["enabled"] != false {
				return false
			}
		}
	}
	for _, row := range fullAgentListFromCurrent(cfg) {
		id, _ := row["id"].(string)
		if id != SafeDefaultAgentID && !sysconfig.AgentIDBelongsToSlug(id, b.req.Slug) {
			return false
		}
	}
	if !configured {
		return true
	}
	defaults := asMap(asMap(cfg["agents"])["defaults"])
	return asMap(defaults["systemAgent"])["agentId"] == "octogee-"+b.req.Slug+"-coach" &&
		asMap(defaults["authInheritance"])["agentId"] == SafeDefaultAgentID &&
		asMap(cfg["commands"])["ownerAllowFrom"] != nil
}

// Held targets cannot admit agents over RPC until OpenClaw starts. Reconcile
// only the exact carried roster offline. A lost add response is reconciled
// by listing again on retry, never by removing a possibly admitted agent.
func (d *sharedDelivery) offlineAttach(ctx context.Context) error {
	return d.offlineAttachWithStatus(ctx, func(ctx context.Context) (surgeopenclaw.GateState, error) {
		return d.m.freshCommand(ctx, d.builder.req, "status")
	})
}

func (d *sharedDelivery) offlineAttachWithStatus(ctx context.Context, readStatus func(context.Context) (surgeopenclaw.GateState, error)) error {
	m := d.m
	run := m.finalCandidate.cli
	if run == nil {
		if m.LookupEnv("OPENCLAW_STATE_DIR") != m.OpenClawDir || os.Getenv("OPENCLAW_STATE_DIR") != m.OpenClawDir {
			return errRefuseStage
		}
		run = func(ctx context.Context, args ...string) ([]byte, error) {
			ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
			defer cancel()
			return exec.CommandContext(ctx, "/usr/local/bin/openclaw", args...).Output()
		}
	}
	verify := func() error {
		if err := d.verifyAnchors(ctx, m.OpenClawDir, false); err != nil {
			return err
		}
		s, err := readStatus(ctx)
		if err != nil || s.Mode != "held" || s.Phase != "held" {
			return errRefuseStage
		}
		return m.quietFresh(d.scope.slug)
	}
	if err := verify(); err != nil {
		return err
	}
	raw, err := run(ctx, "agents", "list", "--json")
	var agents []struct{ ID, Workspace, AgentDir string }
	if err != nil || json.Unmarshal(raw, &agents) != nil || agents == nil {
		return errRefuseStage
	}
	pending := map[string]GatewayRetainedAgentSpec{}
	for _, spec := range d.specs {
		pending[spec.AgentID] = spec
	}
	for _, row := range agents {
		if row.ID == SafeDefaultAgentID {
			continue
		}
		spec, ok := pending[row.ID]
		if !ok || row.Workspace != spec.Workspace || row.AgentDir != filepath.Join(m.OpenClawDir, "agents", row.ID, "agent") {
			return errRefuseStage
		}
		delete(pending, row.ID)
	}
	for _, spec := range d.specs {
		if _, ok := pending[spec.AgentID]; !ok {
			continue
		}
		if err := m.quietFresh(d.scope.slug); err != nil {
			return err
		}
		dir := filepath.Join(m.OpenClawDir, "agents", spec.AgentID, "agent")
		raw, err := run(ctx, "agents", "add", spec.AgentID, "--workspace", spec.Workspace, "--agent-dir", dir, "--non-interactive", "--json")
		var got struct{ AgentID, Workspace, AgentDir string }
		if err != nil || json.Unmarshal(raw, &got) != nil || got.AgentID != spec.AgentID || got.Workspace != spec.Workspace || got.AgentDir != dir {
			return errUnconfirmed
		}
	}
	return verify()
}

func (d *sharedDelivery) releaseHeld(ctx context.Context) (err error) {
	b, m := d.builder, d.m
	if b.held {
		if err = d.offlineAttach(ctx); err != nil {
			return err
		}
		defer func() {
			if err == nil {
				return
			}
			// Only a confirmed rehold permits the next offline retry.
			recoverCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer cancel()
			_, e := m.freshCommand(recoverCtx, b.req, "rehold")
			err = errors.Join(err, e)
		}()
		if _, err = m.freshCommand(ctx, b.req, "claim"); err != nil {
			return err
		}
		if _, err = m.freshCommand(ctx, b.req, "permit"); err != nil {
			return err
		}
		b.held = false
	}
	cfg, err := m.readyFresh(ctx, b.req)
	if err != nil || !b.dormant(cfg.Config, false) {
		return errUnconfirmed
	}
	ids, err := d.roster(cfg)
	if err != nil || len(ids) != len(d.specs) {
		return errUnconfirmed
	}
	if err = d.verifyAnchors(ctx, m.OpenClawDir, false); err != nil {
		return err
	}
	if err = d.a.Restore(ctx); err != nil {
		return err
	}
	return d.tx.mark("patching")
}
