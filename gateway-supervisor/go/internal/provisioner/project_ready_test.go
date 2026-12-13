package provisioner

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sync"
	"testing"
)

type activationRPC struct {
	GatewayRPCClient
	config ConfigGetResult
	status any
}

func (m *activationRPC) ChannelsStatus(context.Context) (any, error)        { return m.status, nil }
func (m *activationRPC) ConfigGet(context.Context) (ConfigGetResult, error) { return m.config, nil }

func TestActivationReadiness(t *testing.T) {
	ctx := context.Background()
	token, id, status, mm := "fixture", "activation", "provisioning", "agent"
	snap := &BrokerUserSnapshot{Slug: "alice", GatewayID: "gw1", UID: "u1", ProjectAgents: []BrokerProjectAgent{{ProjectID: "app", Enabled: true, ActivationID: &id, Token: &token, Status: &status, MMUserID: &mm}}, Channels: []ChannelBinding{{ProjectID: "app", Scope: "project", ChannelID: "two"}, {ProjectID: "app", Scope: "project", ChannelID: "one"}, {ProjectID: "app", Scope: "project", ChannelID: "admin", Kind: "admin"}}}
	if err := validateMount(snap, "u1", "alice", "gw1"); err != nil {
		t.Fatal(err)
	}
	if validateMount(snap, "u1", "alice", "gw2") == nil {
		t.Fatal("stale assignment")
	}
	fenced := true
	snap.RuntimeMutationFenced = &fenced
	if validateMount(snap, "u1", "alice", "gw1") == nil {
		t.Fatal("fenced user")
	}
	row := map[string]any{"accountId": "alice-proj-app", "connected": true, "running": true, "lastStartAt": 1}
	rpc := &activationRPC{status: map[string]any{"channelAccounts": map[string]any{"mattermost": []any{row}}}}
	targets, err := captureProjectBaselines(ctx, rpc, snap)
	if err != nil || len(targets) != 1 {
		t.Fatal(err)
	}
	a := targets[0]
	if a.ready(rpc.status) {
		t.Fatal("accepted stale account")
	}
	row["lastStartAt"] = 2
	row["lifecycle"] = "authenticating"
	if a.ready(rpc.status) {
		t.Fatal("accepted unauthenticated account")
	}
	row["lifecycle"] = "ready"
	if !a.ready(rpc.status) {
		t.Fatal("did not accept fresh account")
	}
	var bindings []any
	for _, b := range BuildUserBindings(snap.Slug, snap.Channels, snap.ProjectAgents) {
		bindings = append(bindings, b)
	}
	config := map[string]any{"agents": map[string]any{"entries": map[string]any{a.agent: map[string]any{}}}, "bindings": bindings, "channels": map[string]any{"mattermost": map[string]any{"accounts": map[string]any{a.account: map[string]any{}}}}}
	rpc.config = ConfigGetResult{Config: config, ConfigRevisionHash: "a", AppliedConfigHash: "b"}
	reports := 0
	report := func(ctx context.Context, uid string, projects any) error {
		reports++
		row := projects.([]map[string]any)[0]
		if uid != "u1" || row["tokenHash"] != fmt.Sprintf("%x", sha256.Sum256([]byte(token))) || row["projectId"] != "app" || row["activationId"] != "activation" || fmt.Sprint(row["channelIds"]) != "[one two]" {
			t.Error(row)
		}
		return nil
	}
	if settleProjects(ctx, rpc, targets, report) == nil || reports != 0 {
		t.Fatal("unapplied config")
	}
	rpc.config.AppliedConfigHash = "a"
	config["bindings"] = bindings[:len(bindings)-1]
	if settleProjects(ctx, rpc, targets, report) == nil || reports != 0 {
		t.Fatal("missing binding")
	}
	config["bindings"] = bindings
	if err := settleProjects(ctx, rpc, targets, report); err != nil || reports != 1 {
		t.Fatal(err, reports)
	}
}

func TestConcurrentMountCaches(t *testing.T) {
	c := &ConfigCache{}
	var wg sync.WaitGroup
	for _, id := range []string{"a", "b", "c", "d"} {
		wg.Go(func() {
			for range 100 {
				c.Seed(id, id)
				if value, hash := c.read(); value != nil && value != hash {
					t.Error("inconsistent cache")
				}
				c.Invalidate()
			}
		})
	}
	wg.Wait()
}
