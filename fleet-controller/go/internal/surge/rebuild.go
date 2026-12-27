package surge

import (
	"context"
	"time"
)

func (c *SurgeRuntimeClient) RebuildPreflight(ctx context.Context, ip, gateway string, body map[string]any) (map[string]any, error) {
	migration, _ := body["migrationId"].(string)
	var out map[string]any
	bounded := *c
	// Leave 60s headroom beyond the supervisor's 90s privateValidationTimeout for
	// configLock contention during concurrent applyConfig, broker calls, and HTTP.
	bounded.Timeout = 150 * time.Second
	_, err := bounded.signedPost(ctx, SurgePod{PodIP: ip}, gateway, "/durable-rebuild-preflight/"+gateway, "durable-rebuild-preflight/"+migration, body, &out)
	return out, err
}
func (c *SurgeRuntimeClient) RebuildRequest(ctx context.Context, at MoveEndpoint, action string, body map[string]any, timeout time.Duration) (map[string]any, error) {
	bounded := *c
	bounded.Timeout = timeout
	body["migrationId"], body["slug"] = at.MigrationID, at.Slug
	job := at.MigrationID
	if action == "resume-fresh-target" {
		job = action + "/" + job
	}
	var response map[string]any
	_, err := bounded.signedPost(ctx, at.Pod, at.GatewayID, "/"+action+"/"+at.GatewayID, job, body, &response)
	return response, err
}
