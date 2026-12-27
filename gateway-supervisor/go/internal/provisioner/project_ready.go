package provisioner

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

func validateMount(s *BrokerUserSnapshot, uid, slug, gw string) error {
	if s == nil || s.UID != uid || s.Slug != slug || !identity.IsValidUsername(slug) || s.GatewayID != gw {
		return errors.New("user snapshot no longer assigned to this gateway")
	}
	if s.RestoreAuthority != nil || s.RuntimeMutationFenced != nil && *s.RuntimeMutationFenced {
		return errors.New("user runtime mutation is fenced")
	}
	for _, p := range s.ProjectAgents {
		if !identity.IsValidProjectID(p.ProjectID) {
			return errors.New("invalid project identity")
		}
	}
	return nil
}

func mattermostAccountRows(raw any) map[string]map[string]any {
	status := asMap(raw)
	rows := map[string]map[string]any{}
	data := asMap(status["channelAccounts"])["mattermost"]
	if list, ok := data.([]any); ok {
		for _, item := range list {
			id, _ := asMap(item)["accountId"].(string)
			if _, seen := rows[id]; id != "" && !seen {
				rows[id] = asMap(item)
			}
		}
		return rows
	}
	for _, accounts := range []any{asMap(asMap(status["channels"])["mattermost"])["accounts"], data} {
		for id, row := range asMap(accounts) {
			if account := asMap(row); account != nil {
				rows[id] = account
			}
		}
	}
	return rows
}

func mattermostAccount(raw any, id string) map[string]any {
	return mattermostAccountRows(raw)[id]
}

func runningAccounts(raw any, slug string) []string {
	var running []string
	for id, row := range mattermostAccountRows(raw) {
		if ownedAccount(id, slug) && row["running"] == true {
			running = append(running, id)
		}
	}
	return running
}

func mattermostAccountHealthy(raw any, id string) bool {
	account := mattermostAccount(raw, id)
	lifecycle, has := account["lifecycle"]
	return account["running"] == true && account["connected"] == true && (!has || lifecycle == "ready")
}

type projectActivation struct {
	uid, project, agent, account, activation, tokenHash string
	channels                                            []string
	lastStart                                           float64
	pending                                             bool
}

func captureProjectBaselines(ctx context.Context, rpc GatewayRPCClient, snap *BrokerUserSnapshot) ([]projectActivation, error) {
	var pending []projectActivation
	for _, p := range snap.ProjectAgents {
		provisioning := p.Status != nil && *p.Status == "provisioning"
		if !p.Active() || !provisioning && !p.DeliveryPending || p.ActivationID == nil || *p.ActivationID == "" {
			continue
		}
		account := snap.Slug + "-proj-" + p.ProjectID
		target := projectActivation{uid: snap.UID, project: p.ProjectID, account: account, agent: "octogee-" + account + "-coach", activation: *p.ActivationID, tokenHash: fmt.Sprintf("%x", sha256.Sum256([]byte(*p.Token))), pending: provisioning}
		for _, c := range snap.Channels {
			if c.Scope == "project" && c.ProjectID == p.ProjectID && c.Kind != "admin" && c.ChannelID != "" {
				target.channels = append(target.channels, c.ChannelID)
			}
		}
		slices.Sort(target.channels)
		target.channels = slices.Compact(target.channels)
		pending = append(pending, target)
	}
	if len(pending) == 0 {
		return nil, nil
	}
	status, err := rpc.ChannelsStatus(ctx)
	if err != nil {
		return nil, err
	}
	for i, target := range pending {
		row := mattermostAccount(status, target.account)
		if row == nil || row["lastStartAt"] == nil {
			continue
		}
		last, ok := jsonNumberFloat(row["lastStartAt"])
		if !ok || last < 0 {
			return nil, fmt.Errorf("invalid lastStartAt for %s", target.account)
		}
		pending[i].lastStart = last
	}
	return pending, nil
}

func (a projectActivation) bound(current any) bool {
	if len(a.channels) == 0 {
		return false
	}
	config := asMap(current)
	accounts := asMap(asMap(asMap(config["channels"])["mattermost"])["accounts"])
	if asMap(accounts[a.account]) == nil {
		return false
	}
	found := false
	for _, entry := range fullAgentListFromCurrent(current) {
		if entry["id"] == a.agent {
			found = true
			break
		}
	}
	if !found {
		return false
	}
	direct := false
	bound := map[string]bool{}
	bindings, _ := config["bindings"].([]any)
	for _, raw := range bindings {
		b := asMap(raw)
		match := asMap(b["match"])
		if b["agentId"] != a.agent || match["accountId"] != a.account || match["channel"] != "mattermost" {
			continue
		}
		if match["peer"] == nil {
			direct = true
			continue
		}
		peer := asMap(match["peer"])
		if peer["kind"] == "group" {
			if id, ok := peer["id"].(string); ok {
				bound[id] = true
			}
		}
	}
	return direct && !slices.ContainsFunc(a.channels, func(id string) bool { return !bound[id] })
}

func (a projectActivation) ready(status any) bool {
	if !mattermostAccountHealthy(status, a.account) {
		return false
	}
	started, ok := jsonNumberFloat(mattermostAccount(status, a.account)["lastStartAt"])
	return !a.pending || ok && started > a.lastStart
}

func settleProjects(ctx context.Context, rpc GatewayRPCClient, targets []projectActivation, report func(context.Context, string, any) error) error {
	if len(targets) == 0 {
		return nil
	}
	current, err := rpc.ConfigGet(ctx)
	if err != nil {
		return err
	}
	if current.ConfigRevisionHash == "" || current.AppliedConfigHash != current.ConfigRevisionHash {
		return errors.New("project agent config is not applied")
	}
	status, err := rpc.ChannelsStatus(ctx)
	if err != nil {
		return err
	}
	var failures []error
	var waiting []projectActivation
	for _, a := range targets {
		if !a.bound(current.Config) {
			failures = append(failures, fmt.Errorf("project %s missing runtime bindings", a.project))
			continue
		}
		if a.pending && !a.ready(status) && a.lastStart > 0 {
			if last, ok := jsonNumberFloat(mattermostAccount(status, a.account)["lastStartAt"]); ok && last == a.lastStart {
				if err := rpc.ChannelsStop(ctx, "mattermost", a.account); err != nil {
					failures = append(failures, err)
					continue
				}
				if _, err := rpc.ChannelsStart(ctx, "mattermost", a.account); err != nil {
					failures = append(failures, err)
					continue
				}
			}
		}
		waiting = append(waiting, a)
	}
	deadline := time.Now().Add(VerifyAccountTimeout)
	for len(waiting) > 0 {
		next := waiting[:0]
		for _, a := range waiting {
			if !a.ready(status) {
				next = append(next, a)
				continue
			}
			row := map[string]any{"projectId": a.project, "activationId": a.activation, "tokenHash": a.tokenHash, "channelIds": a.channels}
			if err := report(ctx, a.uid, []map[string]any{row}); err != nil {
				failures = append(failures, err)
			}
		}
		waiting = next
		if len(waiting) == 0 {
			break
		}
		if time.Now().After(deadline) {
			failures = append(failures, errors.New("project channels did not become ready"))
			break
		}
		if err := sleepCtx(ctx, time.Second); err != nil {
			return err
		}
		status, err = rpc.ChannelsStatus(ctx)
		if err != nil {
			return err
		}
	}
	return errors.Join(failures...)
}
