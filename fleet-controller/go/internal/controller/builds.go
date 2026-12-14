package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
)

// Build discovery is advisory. Promotion still resolves the signed release independently.
func (a *registryAuthority) listGatewayBuilds(ctx context.Context, service string, limit int) ([]adminapi.GatewayBuildSummary, error) {
	if a == nil || limit <= 0 {
		return nil, nil
	} // Local installs have no hosted registry.
	token, err := a.tokens.AccessToken(ctx)
	if err != nil {
		return nil, errors.New("artifact registry unavailable")
	}
	cfg := a.cfg
	parent := fmt.Sprintf("projects/%s/locations/%s/repositories/%s/dockerImages", cfg.ProjectID, cfg.Location, cfg.Repository)
	prefix := parent + "/" + service + "@"
	params := url.Values{"pageSize": {"200"}, "orderBy": {"update_time desc"}}
	type build struct {
		adminapi.GatewayBuildSummary
		uploaded time.Time
	}
	seen := make(map[string]build)
	// Bound read amplification in the shared repository, as in the original API.
	for page := 0; page < 10; page++ {
		data, err := a.read(ctx, "https://artifactregistry.googleapis.com/v1/"+parent+"?"+params.Encode(), token, "")
		if err != nil {
			return nil, errors.New("could not list artifact registry images")
		}
		var result struct {
			DockerImages []struct {
				Name, UploadTime string
				Tags             []string
			}
			NextPageToken string
		}
		if err := json.Unmarshal(data, &result); err != nil {
			return nil, errors.New("invalid artifact registry response")
		}
		for _, image := range result.DockerImages {
			digest, ok := strings.CutPrefix(image.Name, prefix)
			if !ok || !digestPattern.MatchString(digest) {
				continue
			}
			uploaded, _ := time.Parse(time.RFC3339Nano, image.UploadTime)
			for _, tag := range image.Tags {
				if !imageTagPattern.MatchString(tag) {
					continue
				}
				if old, ok := seen[tag]; ok && !uploaded.After(old.uploaded) {
					continue
				}
				seen[tag] = build{adminapi.GatewayBuildSummary{Tag: tag, PushedAt: image.UploadTime, Digest: digest}, uploaded}
			}
		}
		if result.NextPageToken == "" || len(seen) >= limit*3 {
			break
		}
		params.Set("pageToken", result.NextPageToken)
	}
	builds := make([]adminapi.GatewayBuildSummary, 0, len(seen))
	for _, b := range seen {
		builds = append(builds, b.GatewayBuildSummary)
	}
	sort.Slice(builds, func(i, j int) bool {
		left, right := seen[builds[i].Tag], seen[builds[j].Tag]
		if left.uploaded.Equal(right.uploaded) {
			return left.Tag < right.Tag
		}
		return left.uploaded.After(right.uploaded)
	})
	return builds[:min(len(builds), limit)], nil
}
