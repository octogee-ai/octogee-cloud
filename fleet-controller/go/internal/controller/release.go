package controller

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/adminapi"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/helm"
)

var (
	registryPart    = regexp.MustCompile("^[a-z0-9][a-z0-9-]*$")
	hashPattern     = regexp.MustCompile("^[a-f0-9]{40}$")
	digestPattern   = regexp.MustCompile("^sha256:[a-f0-9]{64}$")
	imageTagPattern = regexp.MustCompile("^[a-f0-9]{7,40}(-oc[a-z0-9][a-z0-9.-]*)?(@sha256:[a-f0-9]{64})?$")
	versionPattern  = regexp.MustCompile("^[0-9]{4}[.][0-9]+[.][0-9]+(-[a-z0-9.]+)?$")
)

func namespaceFor(env map[string]string) string {
	for _, key := range []string{"K8S_NAMESPACE", "NAMESPACE", "KUBERNETES_NAMESPACE"} {
		if ns := strings.TrimSpace(env[key]); ns != "" {
			return ns
		}
	}
	return defaultNamespace
}

// GatewayNamespaceFor returns the namespace in which per-gateway Helm releases
// and workloads run. When GATEWAY_NAMESPACE is set (isolated gateway fleet
// namespace), it takes precedence over the control-plane namespace.
func GatewayNamespaceFor(env map[string]string) string {
	if ns := strings.TrimSpace(env["GATEWAY_NAMESPACE"]); ns != "" {
		return ns
	}
	return namespaceFor(env)
}

type registryConfig struct{ ProjectID, Location, Repository string }
type registryAuthority struct {
	cfg    registryConfig
	tokens compute.TokenProvider
	client *http.Client
}

type deploymentTarget struct {
	Environment, Namespace, ClusterName, ClusterProjectID string
	ArtifactRegistry                                      registryConfig
}

func deploymentAuthority(env map[string]string, namespace string) (deploymentTarget, adminapi.ReleaseAuthority, error) {
	file := strings.TrimSpace(env["OCTOGEE_DEPLOYMENT_TARGETS"])
	id := env["DEPLOYMENT_TARGET_ID"]
	if file == "" {
		return deploymentTarget{Environment: id}, nil, nil
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return deploymentTarget{}, nil, err
	}
	var doc struct {
		Targets map[string]deploymentTarget
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return deploymentTarget{}, nil, err
	}
	target, ok := doc.Targets[id]
	if !ok || target.Namespace != namespace {
		return deploymentTarget{}, nil, fmt.Errorf("deployment %q does not match namespace %q", id, namespace)
	}
	if target.Environment != "prod" && target.Environment != "test" {
		return target, nil, nil
	}
	cfg := target.ArtifactRegistry
	for _, v := range []string{cfg.ProjectID, cfg.Location, cfg.Repository} {
		if !registryPart.MatchString(v) {
			return deploymentTarget{}, nil, errors.New("invalid artifact registry coordinates")
		}
	}
	return target, &registryAuthority{cfg: cfg, tokens: &compute.MetadataTokenProvider{}, client: &http.Client{Timeout: 30 * time.Second}}, nil
}

const (
	splitGatewayRuntimeRepository = "octogee-gateway-runtime"
	legacyGatewayRepository       = "octogee"
)

type registryStatusError struct{ status int }

func (e registryStatusError) Error() string {
	return fmt.Sprintf("release manifest lookup returned HTTP %d", e.status)
}

func isRegistryNotFound(err error) bool {
	var statusErr registryStatusError
	return errors.As(err, &statusErr) && statusErr.status == http.StatusNotFound
}

func contentDigest(data []byte) string { return fmt.Sprintf("sha256:%x", sha256.Sum256(data)) }
func (a *registryAuthority) read(ctx context.Context, url, token, digest string) ([]byte, error) {
	return a.readLimited(ctx, url, token, digest, 4<<20)
}
func (a *registryAuthority) readLimited(ctx context.Context, url, token, digest string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if strings.Contains(url, "/manifests/") {
		req.Header.Set("Accept", "application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, registryStatusError{status: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("release manifest exceeds limit")
	}
	if digest != "" && contentDigest(data) != digest {
		return nil, errors.New("release content digest mismatch")
	}
	return data, nil
}
func releaseJSON(data []byte) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	r := tar.NewReader(io.LimitReader(gz, 4<<20))
	for {
		h, err := r.Next()
		if err != nil {
			return nil, fmt.Errorf("read release manifest archive: %w", err)
		}
		if strings.TrimPrefix(h.Name, "./") == "release-digest-manifest.json" && h.Typeflag == tar.TypeReg && h.Size <= 1<<20 {
			return io.ReadAll(r)
		}
	}
}
func artifact(repo, tag, builder, edgeRepo, edgeTag, source string) (map[string]any, error) {
	base, ok := strings.CutSuffix(repo, "/octogee-gateway")
	if !ok || base == "" || edgeRepo != base+"/gateway-edge" || !imageTagPattern.MatchString(tag) || !imageTagPattern.MatchString(builder) || !imageTagPattern.MatchString(edgeTag) || !strings.Contains(builder, "@") || strings.Split(builder, "@")[0] != strings.Split(tag, "@")[0] {
		return nil, errors.New("gateway release must identify the paired immutable gateway, builder and edge images")
	}
	out := map[string]any{"imageRepository": repo, "imageTag": tag, "profileImages": map[string]any{"isolated": map[string]any{"imageRepository": base + "/octogee-gateway-builder", "imageTag": builder}}, "gatewayEdgeImage": map[string]any{"imageRepository": edgeRepo, "imageTag": edgeTag}}
	if source != "" {
		if !hashPattern.MatchString(source) {
			return nil, errors.New("invalid OpenClaw source SHA")
		}
		out["openclawSourceSha"] = source
	}
	return out, nil
}
func (a *registryAuthority) readReleaseTag(ctx context.Context, token, repo, sha string) ([]byte, error) {
	tagURL := fmt.Sprintf("https://artifactregistry.googleapis.com/v1/projects/%s/locations/%s/repositories/%s/packages/release-digest-manifest/tags/%s", a.cfg.ProjectID, a.cfg.Location, repo, sha)
	return a.read(ctx, tagURL, token, "")
}

type registryManifest struct {
	digest                                                                         string
	SourceSHA, OpenclawVersion, OpenclawSourceSHA, OpenclawUpstreamRef, Repository string
	Surfaces                                                                       map[string]map[string]string
}

func (a *registryAuthority) resolveManifest(ctx context.Context, sha string, allowLegacy bool) (*registryManifest, error) {
	if !hashPattern.MatchString(sha) {
		return nil, errors.New("invalid source SHA")
	}
	token, err := a.tokens.AccessToken(ctx)
	if err != nil {
		return nil, err
	}
	cfg := a.cfg
	repo := cfg.Repository
	tag, err := a.readReleaseTag(ctx, token, repo, sha)
	if allowLegacy && err != nil && repo == splitGatewayRuntimeRepository && isRegistryNotFound(err) {
		repo = legacyGatewayRepository
		tag, err = a.readReleaseTag(ctx, token, repo, sha)
	}
	if err != nil {
		return nil, err
	}
	var ref struct{ Version string }
	if err := json.Unmarshal(tag, &ref); err != nil {
		return nil, err
	}
	_, digest, ok := strings.Cut(ref.Version, "/versions/")
	if !ok || !digestPattern.MatchString(digest) {
		return nil, errors.New("invalid release manifest digest")
	}
	host := cfg.Location + "-docker.pkg.dev"
	path := cfg.ProjectID + "/" + repo
	base := "https://" + host + "/v2/" + path + "/release-digest-manifest/"
	manifest, err := a.read(ctx, base+"manifests/"+digest, token, digest)
	if err != nil {
		return nil, err
	}
	var image struct{ Layers []struct{ Digest string } }
	if json.Unmarshal(manifest, &image) != nil || len(image.Layers) != 1 || !digestPattern.MatchString(image.Layers[0].Digest) {
		return nil, errors.New("expected one immutable manifest layer")
	}
	layer := image.Layers[0].Digest
	blob, err := a.read(ctx, base+"blobs/"+layer, token, layer)
	if err != nil {
		return nil, err
	}
	raw, err := releaseJSON(blob)
	if err != nil {
		return nil, err
	}
	// The release producer and readers agree on exact identity keys.
	// JSON v2 rejects duplicate names, including duplicates inside surfaces.
	// Allow unrelated metadata, but never aliases of the fields we consume.
	var fields map[string]json.RawMessage
	if err := jsonv2.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		for _, name := range []string{"sourceSha", "repository", "openclawVersion", "openclawSourceSha", "openclawUpstreamRef", "surfaces"} {
			if key != name && strings.EqualFold(key, name) {
				return nil, fmt.Errorf("invalid release field spelling for %s", name)
			}
		}
	}
	var m registryManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, err
	}
	if m.SourceSHA != sha || m.Repository != host+"/"+path || !versionPattern.MatchString(m.OpenclawVersion) || len(m.Surfaces) != 2 || m.Surfaces["platform"] == nil {
		return nil, errors.New("inconsistent release coordinates or version")
	}
	for _, surface := range m.Surfaces {
		for _, d := range surface {
			if !digestPattern.MatchString(d) {
				return nil, errors.New("invalid release digest")
			}
		}
	}
	m.digest = digest
	return &m, nil
}

func (m *registryManifest) imageTag(name string) string {
	return m.SourceSHA[:7] + "-oc" + m.OpenclawVersion + "@" + m.Surfaces["gateway"][name]
}

func (a *registryAuthority) ResolveBySourceSHA(ctx context.Context, sha string) (*adminapi.ResolvedGatewayRelease, error) {
	m, err := a.resolveManifest(ctx, sha, true)
	if err != nil {
		return nil, err
	}
	payload, err := artifact(m.Repository+"/octogee-gateway", m.imageTag("octogee-gateway"), m.imageTag("octogee-gateway-builder"), m.Repository+"/gateway-edge", m.imageTag("gateway-edge"), m.OpenclawSourceSHA)
	if err != nil {
		return nil, err
	}
	return &adminapi.ResolvedGatewayRelease{SourceSHA: sha, ManifestDigest: m.digest, PayloadHash: helm.CanonicalFingerprint(payload), Payload: payload, Artifact: payload, OpenClawVersion: m.OpenclawVersion, OpenClawSourceSHA: m.OpenclawSourceSHA, OpenClawUpstreamRef: m.OpenclawUpstreamRef}, nil
}
