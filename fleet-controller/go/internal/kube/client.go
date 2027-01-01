package kube

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	DefaultServiceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"
	HelmReleaseSecretType    = "helm.sh/release.v1"
	DefaultHelmFieldManager  = "octogee-fleet-controller"
	GatewayReleasePrefix     = "octogee-gw-"
	helmReleaseListPageSize  = 100
)

type HTTPTransport interface {
	Request(ctx context.Context, req HTTPRequest) (*HTTPResponse, error)
}

type InClusterConfig struct {
	BaseURL     string
	BearerToken string
	CACertPEM   []byte
	Namespace   string
}

func InClusterConfigFromEnv(saDir string) (*InClusterConfig, error) {
	if saDir == "" {
		saDir = DefaultServiceAccountDir
	}
	host := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_HOST"))
	port := strings.TrimSpace(os.Getenv("KUBERNETES_SERVICE_PORT"))
	if host == "" {
		host = "kubernetes.default.svc"
	}
	if port == "" {
		port = "443"
	}
	tokenBytes, err := os.ReadFile(filepath.Join(saDir, "token"))
	if err != nil {
		return nil, fmt.Errorf("read in-cluster service account token: %w", err)
	}
	caBytes, err := os.ReadFile(filepath.Join(saDir, "ca.crt"))
	if err != nil {
		return nil, fmt.Errorf("read in-cluster CA certificate: %w", err)
	}
	nsBytes, _ := os.ReadFile(filepath.Join(saDir, "namespace"))
	ns := strings.TrimSpace(string(nsBytes))
	if ns == "" {
		ns = strings.TrimSpace(os.Getenv("K8S_NAMESPACE"))
	}
	if ns == "" {
		ns = "default"
	}
	baseURL := (&url.URL{
		Scheme: "https",
		Host:   host + ":" + port,
	}).String()
	return &InClusterConfig{
		BaseURL:     baseURL,
		BearerToken: strings.TrimSpace(string(tokenBytes)),
		CACertPEM:   caBytes,
		Namespace:   ns,
	}, nil
}

type RoundTripperTransport struct {
	BaseURL     string
	BearerToken string
	Client      *http.Client
}

func NewRoundTripperTransport(baseURL, bearerToken string, rt http.RoundTripper, caPEM []byte) (*RoundTripperTransport, error) {
	if rt == nil {
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12}
		if len(caPEM) > 0 {
			pool := x509.NewCertPool()
			if !pool.AppendCertsFromPEM(caPEM) {
				return nil, errors.New("failed to append Kubernetes CA PEM")
			}
			tlsConfig.RootCAs = pool
		}
		rt = &http.Transport{
			TLSClientConfig:     tlsConfig,
			MaxIdleConns:        64,
			MaxIdleConnsPerHost: 32,
			IdleConnTimeout:     90 * time.Second,
		}
	}
	return &RoundTripperTransport{
		BaseURL:     strings.TrimRight(baseURL, "/"),
		BearerToken: bearerToken,
		Client: &http.Client{
			Transport: rt,
		},
	}, nil
}

func NewInClusterTransport(cfg *InClusterConfig) (*RoundTripperTransport, error) {
	if cfg == nil {
		return nil, errors.New("in-cluster config is required")
	}
	return NewRoundTripperTransport(cfg.BaseURL, cfg.BearerToken, nil, cfg.CACertPEM)
}

func (t *RoundTripperTransport) buildHTTPRequest(ctx context.Context, req HTTPRequest) (*http.Request, error) {
	targetURL, err := url.Parse(t.BaseURL + req.Path)
	if err != nil {
		return nil, err
	}
	if len(req.Query) > 0 {
		q := targetURL.Query()
		for k, v := range req.Query {
			if v != "" {
				q.Set(k, v)
			}
		}
		targetURL.RawQuery = q.Encode()
	}
	var bodyReader io.Reader
	if len(req.Body) > 0 {
		bodyReader = bytes.NewReader(req.Body)
	}
	method := req.Method
	if method == "" {
		method = http.MethodGet
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, targetURL.String(), bodyReader)
	if err != nil {
		return nil, err
	}
	if t.BearerToken != "" {
		httpReq.Header.Set("Authorization", "Bearer "+t.BearerToken)
	}
	for k, v := range req.Headers {
		httpReq.Header.Set(k, v)
	}
	return httpReq, nil
}

func (t *RoundTripperTransport) Request(ctx context.Context, req HTTPRequest) (*HTTPResponse, error) {
	httpReq, err := t.buildHTTPRequest(ctx, req)
	if err != nil {
		return nil, err
	}
	resp, err := t.Client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	return &HTTPResponse{
		Status:  resp.StatusCode,
		Headers: resp.Header.Clone(),
		Body:    body,
	}, nil
}

type Client struct {
	Namespace string
	Transport HTTPTransport
}

func NewClient(namespace string, transport HTTPTransport) *Client {
	if namespace == "" {
		namespace = "default"
	}
	return &Client{
		Namespace: namespace,
		Transport: transport,
	}
}

func ResourcePath(apiVersion, kind, namespace, name string) (string, error) {
	groupVersion := apiVersion
	if groupVersion == "" {
		groupVersion = "v1"
	}
	var prefix string
	if groupVersion == "v1" {
		prefix = "/api/v1"
	} else {
		prefix = "/apis/" + groupVersion
	}

	plural := ""
	namespaced := true
	switch kind {
	case "ServiceAccount":
		plural = "serviceaccounts"
	case "Secret":
		plural = "secrets"
	case "ConfigMap":
		plural = "configmaps"
	case "Service":
		plural = "services"
	case "PersistentVolumeClaim":
		plural = "persistentvolumeclaims"
	case "Pod":
		plural = "pods"
	case "Endpoints":
		plural = "endpoints"
	case "Node":
		plural = "nodes"
		namespaced = false
	case "Namespace":
		plural = "namespaces"
		namespaced = false
	case "Deployment":
		plural = "deployments"
		if apiVersion == "" {
			prefix = "/apis/apps/v1"
		}
	case "ReplicaSet":
		plural = "replicasets"
		if apiVersion == "" {
			prefix = "/apis/apps/v1"
		}
	case "Job":
		plural = "jobs"
		if apiVersion == "" {
			prefix = "/apis/batch/v1"
		}
	case "Ingress":
		plural = "ingresses"
		if apiVersion == "" {
			prefix = "/apis/networking.k8s.io/v1"
		}
	case "NetworkPolicy":
		plural = "networkpolicies"
		if apiVersion == "" {
			prefix = "/apis/networking.k8s.io/v1"
		}
	case "EndpointSlice":
		plural = "endpointslices"
		if apiVersion == "" {
			prefix = "/apis/discovery.k8s.io/v1"
		}
	case "HorizontalPodAutoscaler":
		plural = "horizontalpodautoscalers"
		if apiVersion == "" {
			prefix = "/apis/autoscaling/v2"
		}
	case "PodDisruptionBudget":
		plural = "poddisruptionbudgets"
		if apiVersion == "" {
			prefix = "/apis/policy/v1"
		}
	default:
		return "", fmt.Errorf("unsupported Kubernetes resource %s (%s)", kind, groupVersion)
	}

	var path string
	if namespaced {
		if namespace == "" {
			namespace = "default"
		}
		path = prefix + "/namespaces/" + url.PathEscape(namespace) + "/" + plural
	} else {
		path = prefix + "/" + plural
	}
	if name != "" {
		path += "/" + url.PathEscape(name)
	}
	return path, nil
}

func parseAPIErrorReason(body []byte) string {
	var payload struct {
		Reason  string `json:"reason"`
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &payload); err == nil {
		if payload.Reason != "" {
			return payload.Reason
		}
	}
	return ""
}

func IsNotFoundError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusNotFound
	}
	return false
}

func IsConflictError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict
	}
	return false
}

func IsAlreadyExistsError(err error) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == http.StatusConflict && strings.EqualFold(apiErr.Reason, "AlreadyExists")
	}
	return false
}

func (c *Client) doJSON(ctx context.Context, req HTTPRequest, target any) error {
	if c == nil || c.Transport == nil {
		return errors.New("Kubernetes client transport is not configured")
	}
	resp, err := c.Transport.Request(ctx, req)
	if err != nil {
		return err
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return &APIError{
			StatusCode: resp.Status,
			Path:       req.Path,
			Body:       string(resp.Body),
			Reason:     parseAPIErrorReason(resp.Body),
		}
	}
	if target != nil && len(resp.Body) > 0 {
		if err := json.Unmarshal(resp.Body, target); err != nil {
			return fmt.Errorf("decode Kubernetes response for %s: %w", req.Path, err)
		}
	}
	return nil
}

func (c *Client) Get(ctx context.Context, path string, out any) (bool, error) {
	err := c.doJSON(ctx, HTTPRequest{
		Method:  http.MethodGet,
		Path:    path,
		Headers: map[string]string{"Accept": "application/json"},
	}, out)
	if err != nil {
		if IsNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func (c *Client) GetResource(ctx context.Context, apiVersion, kind, namespace, name string) (map[string]any, bool, error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	path, err := ResourcePath(apiVersion, kind, namespace, name)
	if err != nil {
		return nil, false, err
	}
	var out map[string]any
	ok, err := c.Get(ctx, path, &out)
	return out, ok, err
}

func (c *Client) List(ctx context.Context, path string, query map[string]string, out any) error {
	return c.doJSON(ctx, HTTPRequest{
		Method:  http.MethodGet,
		Path:    path,
		Query:   query,
		Headers: map[string]string{"Accept": "application/json"},
	}, out)
}

func (c *Client) ListResources(ctx context.Context, apiVersion, kind, namespace string, labelSelector string) (*K8sList[K8sObject], error) {
	if namespace == "" {
		namespace = c.Namespace
	}
	path, err := ResourcePath(apiVersion, kind, namespace, "")
	if err != nil {
		return nil, err
	}
	query := map[string]string{}
	if labelSelector != "" {
		query["labelSelector"] = labelSelector
	}
	var out K8sList[K8sObject]
	if err := c.List(ctx, path, query, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) Create(ctx context.Context, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, HTTPRequest{
		Method: http.MethodPost,
		Path:   path,
		Headers: map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
		},
		Body: raw,
	}, out)
}

func (c *Client) Replace(ctx context.Context, path string, body any, out any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, HTTPRequest{
		Method: http.MethodPut,
		Path:   path,
		Headers: map[string]string{
			"Content-Type": "application/json",
			"Accept":       "application/json",
		},
		Body: raw,
	}, out)
}

func (c *Client) ServerSideApply(ctx context.Context, path string, manifest any, fieldManager string, force bool, out any) error {
	if fieldManager == "" {
		fieldManager = DefaultHelmFieldManager
	}
	raw, err := json.Marshal(manifest)
	if err != nil {
		return err
	}
	query := map[string]string{
		"fieldManager": fieldManager,
	}
	if force {
		query["force"] = "true"
	}
	return c.doJSON(ctx, HTTPRequest{
		Method: http.MethodPatch,
		Path:   path,
		Query:  query,
		Headers: map[string]string{
			"Content-Type": "application/apply-patch+yaml",
			"Accept":       "application/json",
		},
		Body: raw,
	}, out)
}

func (c *Client) PatchJSONMerge(ctx context.Context, path string, patch any, out any) error {
	raw, err := json.Marshal(patch)
	if err != nil {
		return err
	}
	return c.doJSON(ctx, HTTPRequest{
		Method: http.MethodPatch,
		Path:   path,
		Headers: map[string]string{
			"Content-Type": "application/merge-patch+json",
			"Accept":       "application/json",
		},
		Body: raw,
	}, out)
}

func (c *Client) Delete(ctx context.Context, path string, query map[string]string) (bool, error) {
	return c.DeleteWithOptions(ctx, path, query, nil)
}

func (c *Client) DeleteWithOptions(ctx context.Context, path string, query map[string]string, body any) (bool, error) {
	headers := map[string]string{"Accept": "application/json"}
	var raw []byte
	if body != nil {
		var err error
		raw, err = json.Marshal(body)
		if err != nil {
			return false, err
		}
		headers["Content-Type"] = "application/json"
	}
	err := c.doJSON(ctx, HTTPRequest{
		Method:  http.MethodDelete,
		Path:    path,
		Query:   query,
		Headers: headers,
		Body:    raw,
	}, nil)
	if err != nil {
		if IsNotFoundError(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

func DecodeHelmReleaseSecret(encodedRelease string) (*DecodedHelmRelease, error) {
	if encodedRelease == "" {
		return nil, errors.New("empty helm release payload")
	}
	stage1, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encodedRelease))
	if err != nil {
		return nil, fmt.Errorf("decode outer base64 helm release: %w", err)
	}
	stage2, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(stage1)))
	if err != nil {
		stage2 = stage1
	}
	var jsonBytes []byte
	if len(stage2) >= 2 && stage2[0] == 0x1f && stage2[1] == 0x8b {
		gz, err := gzip.NewReader(bytes.NewReader(stage2))
		if err != nil {
			return nil, fmt.Errorf("open gzip helm release: %w", err)
		}
		defer gz.Close()
		jsonBytes, err = io.ReadAll(gz)
		if err != nil {
			return nil, fmt.Errorf("decompress helm release: %w", err)
		}
	} else {
		jsonBytes = stage2
	}
	var raw struct {
		Name    string `json:"name"`
		Version int    `json:"version"`
		Info    *struct {
			Status string `json:"status"`
		} `json:"info"`
		Config   map[string]any `json:"config"`
		Manifest string         `json:"manifest"`
	}
	if err := json.Unmarshal(jsonBytes, &raw); err != nil {
		return nil, fmt.Errorf("decode helm release JSON: %w", err)
	}
	status := ""
	if raw.Info != nil {
		status = raw.Info.Status
	}
	return &DecodedHelmRelease{
		Name:     raw.Name,
		Version:  raw.Version,
		Status:   status,
		Config:   raw.Config,
		Manifest: raw.Manifest,
	}, nil
}

type helmReleaseEntry struct {
	version int
	encoded string
}

type UnreadableHelmReleaseError struct {
	Release  string
	Revision string
}

func (e *UnreadableHelmReleaseError) Error() string {
	return fmt.Sprintf("helm release %s revision %s cannot be decoded", e.Release, e.Revision)
}

type helmReleaseState struct {
	release *DecodedHelmRelease
	err     error
}

type FleetInformerCache struct {
	client    *Client
	namespace string
	now       func() time.Time

	mu          sync.RWMutex
	helmSecrets map[string]helmReleaseState
	deployments map[string]K8sObject
	replicaSets map[string]K8sObject
	pods        map[string]K8sObject
	nodes       map[string]K8sObject
	synced      bool
}

func NewFleetInformerCache(client *Client, now func() time.Time) *FleetInformerCache {
	if now == nil {
		now = time.Now
	}
	ns := "default"
	if client != nil && client.Namespace != "" {
		ns = client.Namespace
	}
	return &FleetInformerCache{
		client:      client,
		namespace:   ns,
		now:         now,
		helmSecrets: map[string]helmReleaseState{},
		deployments: map[string]K8sObject{},
		replicaSets: map[string]K8sObject{},
		pods:        map[string]K8sObject{},
		nodes:       map[string]K8sObject{},
	}
}

func (f *FleetInformerCache) SyncOnce(ctx context.Context) error {
	if f == nil || f.client == nil {
		return errors.New("informer cache requires a Kubernetes client")
	}
	nextHelm, err := f.listGatewayReleases(ctx)
	if err != nil {
		return err
	}
	deps, err := f.client.ListResources(ctx, "apps/v1", "Deployment", f.namespace, "app=octogee-gateway")
	if err != nil {
		return err
	}
	rss, err := f.client.ListResources(ctx, "apps/v1", "ReplicaSet", f.namespace, "app=octogee-gateway")
	if err != nil {
		return err
	}
	pods, err := f.client.ListResources(ctx, "v1", "Pod", f.namespace, "app=octogee-gateway")
	if err != nil {
		return err
	}
	nodes, err := f.client.ListResources(ctx, "v1", "Node", "", "")
	if err != nil {
		return err
	}

	nextDeps := map[string]K8sObject{}
	for _, d := range deps.Items {
		nextDeps[d.Metadata.Name] = d
	}
	nextRS := map[string]K8sObject{}
	for _, rs := range rss.Items {
		nextRS[rs.Metadata.Name] = rs
	}
	nextPods := map[string]K8sObject{}
	for _, p := range pods.Items {
		nextPods[p.Metadata.Name] = p
	}
	nextNodes := map[string]K8sObject{}
	for _, n := range nodes.Items {
		nextNodes[n.Metadata.Name] = n
	}

	f.mu.Lock()
	f.helmSecrets = nextHelm
	f.deployments = nextDeps
	f.replicaSets = nextRS
	f.pods = nextPods
	f.nodes = nextNodes
	f.synced = true
	f.mu.Unlock()
	return nil
}

func (c *Client) ReadHelmReleaseInNamespace(ctx context.Context, namespace, releaseName string) (*DecodedHelmRelease, bool, error) {
	if c == nil || strings.TrimSpace(namespace) == "" || strings.TrimSpace(releaseName) == "" {
		return nil, false, errors.New("helm release lookup scope unavailable")
	}
	path, err := ResourcePath("v1", "Secret", namespace, "")
	if err != nil {
		return nil, false, err
	}
	var newest *helmReleaseEntry
	query := map[string]string{
		"labelSelector": "owner=helm,status!=superseded,name=" + releaseName,
		"limit":         strconv.Itoa(helmReleaseListPageSize),
	}
	for {
		var page K8sList[K8sObject]
		if err := c.List(ctx, path, query, &page); err != nil {
			return nil, false, err
		}
		for _, obj := range page.Items {
			if obj.Metadata.Labels["name"] != releaseName {
				continue
			}
			version, err := strconv.Atoi(obj.Metadata.Labels["version"])
			if err != nil {
				return nil, false, &UnreadableHelmReleaseError{Release: releaseName, Revision: strconv.Quote(obj.Metadata.Labels["version"])}
			}
			if newest == nil || version > newest.version {
				raw, _ := obj.Data["release"].(string)
				newest = &helmReleaseEntry{version: version, encoded: raw}
			}
		}
		if page.Metadata.Continue == "" {
			break
		}
		query["continue"] = page.Metadata.Continue
	}
	if newest == nil {
		return nil, false, nil
	}
	decoded, err := DecodeHelmReleaseSecret(newest.encoded)
	if err != nil {
		return nil, false, &UnreadableHelmReleaseError{Release: releaseName, Revision: strconv.Itoa(newest.version)}
	}
	return decoded, true, nil
}

func (f *FleetInformerCache) listGatewayReleases(ctx context.Context) (map[string]helmReleaseState, error) {
	path, err := ResourcePath("v1", "Secret", f.namespace, "")
	if err != nil {
		return nil, err
	}
	newest := map[string]helmReleaseEntry{}
	unordered := map[string]string{}
	query := map[string]string{"labelSelector": "owner=helm,status!=superseded", "limit": strconv.Itoa(helmReleaseListPageSize)}
	for {
		var page K8sList[K8sObject]
		if err := f.client.List(ctx, path, query, &page); err != nil {
			return nil, err
		}
		for _, obj := range page.Items {
			name := obj.Metadata.Labels["name"]
			if !strings.HasPrefix(name, GatewayReleasePrefix) {
				continue
			}
			version, err := strconv.Atoi(obj.Metadata.Labels["version"])
			if err != nil {
				unordered[name] = obj.Metadata.Labels["version"]
				continue
			}
			if prev, ok := newest[name]; !ok || version > prev.version {
				raw, _ := obj.Data["release"].(string)
				newest[name] = helmReleaseEntry{version: version, encoded: raw}
			}
		}
		if page.Metadata.Continue == "" {
			break
		}
		query["continue"] = page.Metadata.Continue
	}
	out := make(map[string]helmReleaseState, len(newest)+len(unordered))
	for name, entry := range newest {
		if decoded, err := DecodeHelmReleaseSecret(entry.encoded); err != nil {
			out[name] = helmReleaseState{err: &UnreadableHelmReleaseError{Release: name, Revision: strconv.Itoa(entry.version)}}
		} else {
			out[name] = helmReleaseState{release: decoded}
		}
	}
	for name, revision := range unordered {
		out[name] = helmReleaseState{err: &UnreadableHelmReleaseError{Release: name, Revision: strconv.Quote(revision)}}
	}
	return out, nil
}

func (f *FleetInformerCache) ApplyWatchEvent(kind string, evt WatchEvent[K8sObject]) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.synced = true
	obj := evt.Object
	switch kind {
	case "Deployment":
		if evt.Type == "DELETED" {
			delete(f.deployments, obj.Metadata.Name)
		} else {
			f.deployments[obj.Metadata.Name] = obj
		}
	case "ReplicaSet":
		if evt.Type == "DELETED" {
			delete(f.replicaSets, obj.Metadata.Name)
		} else {
			f.replicaSets[obj.Metadata.Name] = obj
		}
	case "Pod":
		if evt.Type == "DELETED" {
			delete(f.pods, obj.Metadata.Name)
		} else {
			f.pods[obj.Metadata.Name] = obj
		}
	case "Node":
		if evt.Type == "DELETED" {
			delete(f.nodes, obj.Metadata.Name)
		} else {
			f.nodes[obj.Metadata.Name] = obj
		}
	}
}

func (f *FleetInformerCache) ReadHelmRelease(releaseName string) (*DecodedHelmRelease, bool, error) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil, false, nil
	}
	state, ok := f.helmSecrets[releaseName]
	return state.release, ok, state.err
}

func (f *FleetInformerCache) HasSynced() bool {
	if f == nil {
		return false
	}
	f.mu.RLock()
	defer f.mu.RUnlock()
	return f.synced
}

func (f *FleetInformerCache) NamespaceName() string {
	if f == nil {
		return ""
	}
	return f.namespace
}

func (f *FleetInformerCache) ListHelmReleases() []DecodedHelmRelease {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil
	}
	out := make([]DecodedHelmRelease, 0, len(f.helmSecrets))
	for _, state := range f.helmSecrets {
		if state.err == nil {
			out = append(out, *state.release)
		}
	}
	slices.SortFunc(out, func(a, b DecodedHelmRelease) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}

func (f *FleetInformerCache) ListGatewayPods(gatewayID string) []K8sObject {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil
	}
	out := make([]K8sObject, 0)
	for _, p := range f.pods {
		if gatewayLabel(p.Metadata.Labels) == gatewayID {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b K8sObject) int {
		return strings.Compare(a.Metadata.Name, b.Metadata.Name)
	})
	return out
}

func (f *FleetInformerCache) ListGatewayDeployments(release string) []K8sObject {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil
	}
	out := make([]K8sObject, 0)
	for _, d := range f.deployments {
		if d.Metadata.Labels["app.kubernetes.io/instance"] == release || d.Metadata.Name == release {
			out = append(out, d)
		}
	}
	slices.SortFunc(out, func(a, b K8sObject) int {
		return strings.Compare(a.Metadata.Name, b.Metadata.Name)
	})
	return out
}

func (f *FleetInformerCache) ReadDeploymentReplicas(name string) (desired int, available int, ready bool, ok bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return 0, 0, false, false
	}
	dep, exists := f.deployments[name]
	if !exists {
		return 0, 0, false, false
	}
	desired = readIntField(dep.Spec, "replicas", 1)
	available = readIntField(dep.Status, "availableReplicas", 0)
	ready = available >= desired && desired > 0
	return desired, available, ready, true
}

func (f *FleetInformerCache) ListObservedReplicaSets(gatewayID string) ([]ObservedReplicaSet, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil, false
	}
	out := make([]ObservedReplicaSet, 0)
	for _, rs := range f.replicaSets {
		if gatewayLabel(rs.Metadata.Labels) != gatewayID {
			continue
		}
		desired := readIntField(rs.Spec, "replicas", 0)
		observed := readIntField(rs.Status, "replicas", 0)
		if desired == 0 && observed == 0 {
			continue
		}
		out = append(out, ObservedReplicaSet{
			UID:              rs.Metadata.UID,
			Name:             rs.Metadata.Name,
			DesiredReplicas:  desired,
			ObservedReplicas: observed,
		})
	}
	slices.SortFunc(out, func(a, b ObservedReplicaSet) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out, true
}

func (f *FleetInformerCache) ReadGatewayPodDiagnostics(gatewayID string) (*GatewayPodDiagnostics, bool) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if !f.synced {
		return nil, false
	}
	var pods []K8sObject
	for _, p := range f.pods {
		if gatewayLabel(p.Metadata.Labels) == gatewayID {
			pods = append(pods, p)
		}
	}
	var rss []K8sObject
	for _, rs := range f.replicaSets {
		if gatewayLabel(rs.Metadata.Labels) == gatewayID {
			rss = append(rss, rs)
		}
	}
	diag := BuildGatewayPodDiagnostics(pods, rss, f.nodes, f.now().UnixMilli())
	return &diag, true
}

func readIntField(m map[string]any, key string, fallback int) int {
	if m == nil {
		return fallback
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return fallback
	}
}

func (c *Client) DeleteObservedResource(ctx context.Context, kind, ns, name string) error {
	return c.deleteObserved(ctx, kind, ns, name, "")
}

func (c *Client) DeleteOwnedPodHome(ctx context.Context, ns, id string) error {
	if id == "" {
		return errors.New("gateway identity missing")
	}
	return c.deleteObserved(ctx, "PersistentVolumeClaim", ns, "octogee-gateway-"+id+"-data", id)
}

// DeleteOwnedWarmPod deletes a claimed bare warm Pod only if its UID and
// gateway-id label match the observed retiring gateway, preventing accidental
// deletion of an unrelated Pod in another namespace.
func (c *Client) DeleteOwnedWarmPod(ctx context.Context, ns, name, expectedUID, gatewayID string) error {
	if ns == "" || name == "" || expectedUID == "" || gatewayID == "" {
		return errors.New("warm pod namespace, name, uid, and gatewayId required")
	}
	obj, found, err := c.GetResource(ctx, "v1", "Pod", ns, name)
	if err != nil || !found {
		return err
	}
	meta, _ := obj["metadata"].(map[string]any)
	uid, _ := meta["uid"].(string)
	rev, _ := meta["resourceVersion"].(string)
	labels, _ := meta["labels"].(map[string]any)
	if uid != expectedUID || rev == "" || labels["gateway-id"] != gatewayID {
		return nil
	}
	path, err := ResourcePath("v1", "Pod", ns, name)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": expectedUID, "resourceVersion": rev}})
	if err != nil {
		return err
	}
	err = c.doJSON(ctx, HTTPRequest{Method: http.MethodDelete, Path: path, Body: raw, Headers: map[string]string{"Content-Type": "application/json", "Accept": "application/json"}}, nil)
	if IsNotFoundError(err) {
		return nil
	}
	return err
}

const maxOwnedSecretDeleteAttempts = 4

// DeleteOwnedGatewaySecret deletes Secret ns/name with UID and resourceVersion
// preconditions only when it carries metadata.labels["octogee.io/gateway-id"] == owner.
// Missing Secrets (404), Secrets owned by a different gateway, unlabeled Secrets,
// or a Secret whose UID or provisioning-adoption state changed (confirmed
// replacement or adoption by an active gateway) are left untouched and return nil.
// On 409 Conflict where the same UID is still owned by owner without concurrent
// adoption/commit (e.g. unrelated resourceVersion bump), it re-reads and retries
// up to maxOwnedSecretDeleteAttempts times before returning an error.
func (c *Client) DeleteOwnedGatewaySecret(ctx context.Context, ns, name, owner string) error {
	if ns == "" || name == "" || owner == "" {
		return errors.New("secret namespace, name, and gateway owner required")
	}
	path, err := ResourcePath("v1", "Secret", ns, name)
	if err != nil {
		return err
	}
	var (
		initialUID            string
		initialAdoptedRev     string
		initialCommittedNonce string
		initialUnregistered   bool
		lastConflictErr       error
	)
	for attempt := 0; attempt < maxOwnedSecretDeleteAttempts; attempt++ {
		obj, found, err := c.GetResource(ctx, "v1", "Secret", ns, name)
		if err != nil || !found {
			return err
		}
		meta, _ := obj["metadata"].(map[string]any)
		labels, _ := meta["labels"].(map[string]any)
		gotOwner, _ := labels["octogee.io/gateway-id"].(string)
		if strings.TrimSpace(gotOwner) != owner || meta["name"] != name || meta["namespace"] != ns {
			return nil
		}
		uid, _ := meta["uid"].(string)
		rev, _ := meta["resourceVersion"].(string)
		if uid == "" || rev == "" {
			return errors.New("resource identity missing")
		}
		curAdoptedRev := objectAnnotation(obj, ProvisioningAdoptedRevisionAnnotKey)
		curCommittedNonce := objectAnnotation(obj, ProvisioningCommittedNonceAnnotKey)
		curUnregistered := isProvisioningUnregistered(obj)
		if initialUID == "" {
			initialUID = uid
			initialAdoptedRev = curAdoptedRev
			initialCommittedNonce = curCommittedNonce
			initialUnregistered = curUnregistered
		} else if uid != initialUID || curAdoptedRev != initialAdoptedRev || curCommittedNonce != initialCommittedNonce || (initialUnregistered && !curUnregistered) {
			// Original Secret was replaced or concurrently adopted/committed by
			// an active gateway; stop retrying so we never delete an active Secret.
			return nil
		}
		raw, err := json.Marshal(map[string]any{
			"apiVersion": "v1",
			"kind":       "DeleteOptions",
			"preconditions": map[string]string{
				"uid":             uid,
				"resourceVersion": rev,
			},
		})
		if err != nil {
			return err
		}
		err = c.doJSON(ctx, HTTPRequest{
			Method:  http.MethodDelete,
			Path:    path,
			Body:    raw,
			Headers: map[string]string{"Content-Type": "application/json", "Accept": "application/json"},
		}, nil)
		if err == nil || IsNotFoundError(err) {
			return nil
		}
		if IsConflictError(err) {
			lastConflictErr = err
			continue
		}
		return err
	}
	return fmt.Errorf("delete owned gateway secret %s/%s after %d attempts: %w", ns, name, maxOwnedSecretDeleteAttempts, lastConflictErr)
}

func (c *Client) deleteObserved(ctx context.Context, kind, ns, name, owner string) error {
	if ns == "" || name == "" {
		return errors.New("resource namespace and name required")
	}
	obj, found, err := c.GetResource(ctx, "v1", kind, ns, name)
	if err != nil || !found {
		return err
	}
	meta, _ := obj["metadata"].(map[string]any)
	if owner != "" {
		labels, _ := meta["labels"].(map[string]any)
		if labels["octogee.ai/gateway-id"] != owner || meta["name"] != name || meta["namespace"] != ns {
			return errors.New("isolated gateway home ownership changed")
		}
	}
	uid, _ := meta["uid"].(string)
	rev, _ := meta["resourceVersion"].(string)
	if uid == "" || rev == "" {
		return errors.New("resource identity missing")
	}
	path, err := ResourcePath("v1", kind, ns, name)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{"apiVersion": "v1", "kind": "DeleteOptions", "preconditions": map[string]string{"uid": uid, "resourceVersion": rev}})
	if err != nil {
		return err
	}
	err = c.doJSON(ctx, HTTPRequest{Method: http.MethodDelete, Path: path, Body: raw, Headers: map[string]string{"Content-Type": "application/json", "Accept": "application/json"}}, nil)
	if IsNotFoundError(err) {
		return nil
	}
	return err
}
