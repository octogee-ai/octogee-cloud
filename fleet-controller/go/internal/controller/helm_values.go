package controller

import (
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

// RenderReleaseHelmValues resolves a selected release from the active TEST registry.
// A bootstrap must never silently select a manifest from a retired repository.
func RenderReleaseHelmValues(ctx context.Context, file, sha string, tokens compute.TokenProvider) ([]byte, error) {
	if !hashPattern.MatchString(sha) {
		return nil, errors.New("selected release requires a full 40-character source SHA")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc struct {
		ActiveTargets map[string]string
		Targets       map[string]struct {
			Environment, Lifecycle string
			ArtifactRegistry       registryConfig
		}
	}
	// Two spellings of one field must fail rather than let the last one choose the registry.
	if err = jsonv2.Unmarshal(raw, &doc, jsonv2.MatchCaseInsensitiveNames(true)); err != nil {
		return nil, fmt.Errorf("deployment targets: %w", err)
	}
	id := doc.ActiveTargets["test"]
	target := doc.Targets[id]
	if id == "" || target.Environment != "test" || target.Lifecycle != "active" {
		return nil, errors.New("missing active test deployment target")
	}
	cfg := target.ArtifactRegistry
	for _, v := range []string{cfg.ProjectID, cfg.Location, cfg.Repository} {
		if !registryPart.MatchString(v) {
			return nil, errors.New("invalid artifact registry coordinates")
		}
	}
	a := registryAuthority{cfg, tokens, &http.Client{Timeout: 30 * time.Second}}
	return a.helmValues(ctx, sha)
}

type helmImage struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Digest     string `json:"digest"`
}

func (a *registryAuthority) helmValues(ctx context.Context, sha string) ([]byte, error) {
	m, err := a.resolveManifest(ctx, sha, false)
	if err != nil {
		return nil, err
	}
	if !hashPattern.MatchString(m.OpenclawSourceSHA) {
		return nil, errors.New("selected release is missing its OpenClaw source SHA")
	}
	if ref := m.OpenclawUpstreamRef; ref != "" && ref != "main" && (ref != "v"+m.OpenclawVersion || strings.Contains(ref, "-")) {
		return nil, errors.New("invalid OpenClaw upstream ref")
	}
	for _, name := range []string{"octogee-gateway", "octogee-gateway-builder", "gateway-edge"} {
		if m.Surfaces["gateway"][name] == "" {
			return nil, fmt.Errorf("selected release is missing %s", name)
		}
	}
	images := make(map[string]helmImage)
	for name, digest := range m.Surfaces["platform"] {
		images[name] = helmImage{m.Repository + "/" + name, sha[:7], digest}
	}
	for _, name := range []string{"octogee-api", "octogee-project-runner", "glm-controller", "llm-broker"} {
		if _, ok := images[name]; !ok {
			return nil, fmt.Errorf("selected release is missing %s", name)
		}
	}
	edge := map[string]any{"image": helmImage{m.Repository + "/gateway-edge", sha[:7], m.Surfaces["gateway"]["gateway-edge"]}}
	if router, ok := images["gateway-router"]; ok {
		edge["router"] = map[string]helmImage{"image": router}
	}
	values := map[string]any{
		"releaseImages": images,
		"global":        map[string]helmImage{"projectRunnerImage": images["octogee-project-runner"]},
		"octogee-api":   map[string]helmImage{"image": images["octogee-api"]},
		"llmBroker":     map[string]helmImage{"image": images["llm-broker"]},
		"gateway-edge":  edge,
		"glm-controller": map[string]any{
			"image": images["glm-controller"],
			"platformRelease": map[string]string{
				"sourceSha": sha, "openclawSourceSha": m.OpenclawSourceSHA,
				"gatewayImageRepository":     m.Repository + "/octogee-gateway",
				"gatewayImageTag":            m.imageTag("octogee-gateway"),
				"builderImageTag":            m.imageTag("octogee-gateway-builder"),
				"gatewayEdgeImageRepository": m.Repository + "/gateway-edge",
				"gatewayEdgeImageTag":        m.imageTag("gateway-edge"),
			},
		},
	}
	for name, key := range map[string]string{"provisioning-service": "provisioningService", "npm-cache-proxy": "npmCacheProxy", "mattermost-callback-router": "mattermostCallbackRouter"} {
		if img, ok := images[name]; ok {
			values[key] = map[string]helmImage{"image": img}
		}
	}
	return json.Marshal(values)
}
