package surge

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
)

type ErasureRoster struct {
	GatewayID   string
	Status      string
	PodUID      string
	StartedAt   int64
	Customers   []string
	MigratingIn []string
}

func (c *SurgeRuntimeClient) ErasureRoster(ctx context.Context, pod SurgePod, id string) (ErasureRoster, error) {
	var roster ErasureRoster
	reader := heartbeat.FleetStateClient{PrivateKey: c.PrivateKey, Transport: c.Transport, Now: c.Now}
	status, body, err := reader.RequestFleetState(ctx, c.podBaseURL(pod), id, "")
	if err != nil {
		return roster, err
	}
	if status != 200 || json.Unmarshal(body, &roster) != nil || id == "" || roster.GatewayID != id || roster.PodUID == "" || roster.PodUID != pod.UID || roster.Status != "ready" || roster.StartedAt <= 0 || roster.Customers == nil || roster.MigratingIn == nil || slices.Contains(roster.Customers, "") || slices.Contains(roster.MigratingIn, "") {
		return roster, errors.New("invalid shared erasure roster")
	}
	return roster, nil
}
func (c *SurgeRuntimeClient) UnmountForErasure(ctx context.Context, pod SurgePod, id, op, slug string, agents []string) error {
	return c.unmountRoster(ctx, pod, id, op, slug, agents, false)
}
func (c *SurgeRuntimeClient) UnmountDurableSource(ctx context.Context, pod SurgePod, id, op, slug string, agents []string) error {
	return c.unmountRoster(ctx, pod, id, op, slug, agents, true)
}
func (c *SurgeRuntimeClient) unmountRoster(ctx context.Context, pod SurgePod, id, op, slug string, agents []string, durable bool) error {
	if pod.UID == "" || agents == nil || op == "" || slug == "" || id == "" {
		return errors.New("missing unmount coverage")
	}
	client := *c
	client.Timeout = 270 * time.Second
	var response struct {
		MigrationID, Slug string
		AgentStoreErasure struct {
			PodUID        string
			AgentIDs      []string
			DurableSource json.RawMessage
		}
	}
	body := map[string]any{"migrationId": op, "slug": slug, "agentStoreErasure": map[string]any{"podUid": pod.UID, "agentIds": agents}}
	if durable {
		body["agentStoreErasure"].(map[string]any)["durableSource"] = true
	}
	_, err := client.signedPost(ctx, pod, id, "/unmount/"+id, op, body, &response)
	if err != nil {
		return err
	}
	proof := response.AgentStoreErasure
	slices.Sort(proof.AgentIDs)
	if response.MigrationID != op || response.Slug != slug || proof.PodUID != pod.UID || (!durable && proof.DurableSource != nil || durable && string(proof.DurableSource) != "true") || proof.AgentIDs == nil || !slices.Equal(proof.AgentIDs, agents) {
		return errors.New("source did not confirm exact erasure coverage")
	}
	return nil
}
