package surge

import (
	"context"
	"time"
)

func (c *SurgeRuntimeClient) RebuildPreflight(ctx context.Context, ip, gateway string, body map[string]any) (map[string]any, error) {
	migration, _ := body["migrationId"].(string)
	var out map[string]any
	bounded := *c
	bounded.Timeout = 90 * time.Second
	_, err := bounded.signedPost(ctx, SurgePod{PodIP: ip}, gateway, "/durable-rebuild-preflight/"+gateway, "durable-rebuild-preflight/"+migration, body, &out)
	return out, err
}
