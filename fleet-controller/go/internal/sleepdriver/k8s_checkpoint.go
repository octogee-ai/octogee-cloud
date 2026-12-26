package sleepdriver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const K8sCheckpointDriverName = "k8s-checkpoint"

// K8sCheckpointConfig configures K8sCheckpointDriver for portable non-GKE
// Kubernetes clusters (EKS, bare-metal K8s) using the upstream Kubelet
// Checkpoint API.
type K8sCheckpointConfig struct {
	Client               KubeRESTClient
	Transport            kube.HTTPTransport
	CheckpointEndpoint   string
	ContainerName        string
	CheckpointAnnotation string
	EdgePort             int
	HealthPath           string
	HTTPClient           *http.Client
	PollInterval         time.Duration
	Now                  func() time.Time
}

// K8sCheckpointDriver implements SandboxSleepDriver using the upstream
// Kubernetes Kubelet Checkpoint API
// (`POST /api/v1/nodes/{node}/proxy/checkpoint/{ns}/{pod}/{container}` or a
// configurable checkpoint endpoint) combined with Deployment scale 0 <-> 1.
type K8sCheckpointDriver struct {
	client               KubeRESTClient
	transport            kube.HTTPTransport
	checkpointEndpoint   string
	containerName        string
	checkpointAnnotation string
	edgePort             int
	healthPath           string
	httpClient           *http.Client
	pollInterval         time.Duration
	now                  func() time.Time
}

func NewK8sCheckpointDriver(cfg K8sCheckpointConfig) (*K8sCheckpointDriver, error) {
	if cfg.Client == nil {
		return nil, errors.New("k8s-checkpoint driver requires a Kubernetes client")
	}
	transport := cfg.Transport
	if transport == nil {
		if kc, ok := cfg.Client.(*kube.Client); ok {
			transport = kc.Transport
		}
	}
	endpoint := strings.TrimSpace(cfg.CheckpointEndpoint)
	if endpoint == "" && transport == nil {
		return nil, errors.New("k8s-checkpoint driver requires a Kubernetes HTTPTransport or CheckpointEndpoint")
	}
	containerName := strings.TrimSpace(cfg.ContainerName)
	if containerName == "" {
		containerName = DefaultGatewayContainerName
	}
	annotation := strings.TrimSpace(cfg.CheckpointAnnotation)
	if annotation == "" {
		annotation = K8sCheckpointAnnotation
	}
	edgePort := cfg.EdgePort
	if edgePort <= 0 {
		edgePort = DefaultEdgePort
	}
	healthPath := cfg.HealthPath
	if healthPath == "" {
		healthPath = DefaultEdgeHealthPath
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &K8sCheckpointDriver{
		client:               cfg.Client,
		transport:            transport,
		checkpointEndpoint:   endpoint,
		containerName:        containerName,
		checkpointAnnotation: annotation,
		edgePort:             edgePort,
		healthPath:           healthPath,
		httpClient:           cfg.HTTPClient,
		pollInterval:         pollInterval,
		now:                  nowFn,
	}, nil
}

func (*K8sCheckpointDriver) Name() string {
	return K8sCheckpointDriverName
}

func kubeletCheckpointProxyPath(nodeName, namespace, podName, containerName string) string {
	return "/api/v1/nodes/" + url.PathEscape(nodeName) +
		"/proxy/checkpoint/" + url.PathEscape(defaultNamespace(namespace)) +
		"/" + url.PathEscape(podName) +
		"/" + url.PathEscape(containerName)
}

func (d *K8sCheckpointDriver) customCheckpointURL(nodeName, namespace, podName, containerName string) string {
	ep := d.checkpointEndpoint
	if strings.Contains(ep, "{") {
		replacer := strings.NewReplacer(
			"{node}", url.PathEscape(nodeName),
			"{ns}", url.PathEscape(defaultNamespace(namespace)),
			"{namespace}", url.PathEscape(defaultNamespace(namespace)),
			"{pod}", url.PathEscape(podName),
			"{container}", url.PathEscape(containerName),
		)
		return replacer.Replace(ep)
	}
	return strings.TrimRight(ep, "/") + "/checkpoint/" +
		url.PathEscape(defaultNamespace(namespace)) + "/" +
		url.PathEscape(podName) + "/" +
		url.PathEscape(containerName)
}

func parseCheckpointResponse(body []byte) (string, int64, error) {
	var resp struct {
		Items         []string `json:"items"`
		CheckpointRef string   `json:"checkpointRef"`
		ID            string   `json:"id"`
		SizeBytes     int64    `json:"sizeBytes"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", 0, fmt.Errorf("decode kubelet checkpoint response: %w", err)
	}
	for _, item := range resp.Items {
		if trimmed := strings.TrimSpace(item); trimmed != "" {
			return trimmed, resp.SizeBytes, nil
		}
	}
	if trimmed := strings.TrimSpace(resp.CheckpointRef); trimmed != "" {
		return trimmed, resp.SizeBytes, nil
	}
	if trimmed := strings.TrimSpace(resp.ID); trimmed != "" {
		return trimmed, resp.SizeBytes, nil
	}
	return "", 0, errors.New("kubelet checkpoint response returned no checkpoint artifact reference")
}

func (d *K8sCheckpointDriver) invokeCheckpoint(ctx context.Context, nodeName, namespace, podName string) (string, int64, error) {
	if d.checkpointEndpoint != "" {
		client := d.httpClient
		if client == nil {
			client = &http.Client{Timeout: 60 * time.Second}
		}
		targetURL := d.customCheckpointURL(nodeName, namespace, podName, d.containerName)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, nil)
		if err != nil {
			return "", 0, fmt.Errorf("build checkpoint request: %w", err)
		}
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return "", 0, fmt.Errorf("checkpoint request %s failed: %w", targetURL, err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if err != nil {
			return "", 0, fmt.Errorf("read checkpoint response: %w", err)
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return "", 0, fmt.Errorf("checkpoint endpoint %s returned HTTP %d: %s", targetURL, resp.StatusCode, strings.TrimSpace(string(body)))
		}
		return parseCheckpointResponse(body)
	}

	if nodeName == "" {
		return "", 0, errors.New("k8s-checkpoint Freeze requires pod spec.nodeName for kubelet API server proxy")
	}
	path := kubeletCheckpointProxyPath(nodeName, namespace, podName, d.containerName)
	resp, err := d.transport.Request(ctx, kube.HTTPRequest{
		Method: http.MethodPost,
		Path:   path,
		Headers: map[string]string{
			"Accept": "application/json",
		},
	})
	if err != nil {
		return "", 0, fmt.Errorf("kubelet checkpoint proxy %s failed: %w", path, err)
	}
	if resp.Status < 200 || resp.Status >= 300 {
		return "", 0, &kube.APIError{
			StatusCode: resp.Status,
			Path:       path,
			Body:       string(resp.Body),
		}
	}
	return parseCheckpointResponse(resp.Body)
}

func (d *K8sCheckpointDriver) Freeze(ctx context.Context, target GatewaySleepTarget) (SnapshotRef, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return SnapshotRef{}, errors.New("k8s-checkpoint Freeze requires target.GatewayID")
	}
	ns := defaultNamespace(target.Namespace)

	pod, err := resolveActiveGatewayPod(ctx, d.client, ns, target.GatewayID, strings.TrimSpace(target.PodName), strings.TrimSpace(target.PodUID))
	if err != nil {
		return SnapshotRef{}, err
	}

	checkpointRef, sizeBytes, err := d.invokeCheckpoint(ctx, pod.NodeName, ns, pod.Name)
	if err != nil {
		return SnapshotRef{}, err
	}

	ref := SnapshotRef{
		Driver:      K8sCheckpointDriverName,
		ID:          checkpointRef,
		PayloadHash: target.PayloadHash,
		Release:     target.Release,
		NodeHint:    pod.NodeName,
		CreatedAt:   d.now().UnixMilli(),
		SizeBytes:   sizeBytes,
	}
	cleanupOrphan := func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cleanTarget := target
		cleanTarget.PodName = pod.Name
		_ = d.DeleteSnapshot(cleanCtx, cleanTarget, ref)
	}

	if err := scaleGatewayDeployment(ctx, d.client, ns, target.GatewayID, 0, nil); err != nil {
		// Only delete the newly created checkpoint when a fresh read confirms
		// the Deployment still has positive replicas. If the scale-to-zero
		// patch committed before the response dropped/timed out (or if the
		// re-read fails), preserve the checkpoint artifact for recovery.
		if deploymentConfirmedPositiveReplicas(d.client, ns, target.GatewayID) {
			cleanupOrphan()
		}
		return SnapshotRef{}, fmt.Errorf("scale deployment %s/%s to 0: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}
	// Once Deployment scale-to-zero has committed, preserve the checkpoint
	// artifact even if waiting for pod termination times out.
	if err := waitForZeroRunningPods(ctx, d.client, ns, target.GatewayID, d.pollInterval); err != nil {
		return SnapshotRef{}, err
	}

	return ref, nil
}

func (d *K8sCheckpointDriver) Restore(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) (WakeResult, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return WakeResult{}, errors.New("k8s-checkpoint Restore requires target.GatewayID")
	}
	start := d.now()
	ns := defaultNamespace(target.Namespace)

	useSnapshot := shouldUseSnapshot(target, ref)
	var annotations map[string]any
	if useSnapshot {
		annotations = map[string]any{
			d.checkpointAnnotation: strings.TrimSpace(ref.ID),
		}
	} else {
		annotations = map[string]any{
			d.checkpointAnnotation: nil,
		}
	}

	if err := scaleGatewayDeployment(ctx, d.client, ns, target.GatewayID, 1, annotations); err != nil {
		return WakeResult{}, fmt.Errorf("restore deployment %s/%s: %w", ns, gatewayDeploymentName(target.GatewayID), err)
	}

	pod, err := waitForReadyGatewayPod(ctx, d.client, ns, target.GatewayID, d.pollInterval)
	if err != nil {
		return WakeResult{}, err
	}

	origin := edgeOriginForPodIP(pod.PodIP, d.edgePort)
	if err := waitForEdgeHealth(ctx, d.httpClient, origin, d.healthPath, d.pollInterval); err != nil {
		return WakeResult{}, err
	}

	latencyMs := max(int64(0), d.now().Sub(start).Milliseconds())
	return WakeResult{
		Origin:        origin,
		PodName:       pod.Name,
		PodUID:        pod.UID,
		WakeLatencyMs: latencyMs,
		CacheTier:     resolveCacheTier(target, ref, useSnapshot, pod.NodeName),
	}, nil
}

func (d *K8sCheckpointDriver) DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error {
	refID := strings.TrimSpace(ref.ID)
	if refID == "" {
		return nil
	}
	ns := defaultNamespace(target.Namespace)
	podName := strings.TrimSpace(target.PodName)
	if podName == "" && target.GatewayID != "" {
		podName = gatewayDeploymentName(target.GatewayID)
	}

	if d.checkpointEndpoint != "" {
		client := d.httpClient
		if client == nil {
			client = &http.Client{Timeout: 30 * time.Second}
		}
		targetURL := d.customCheckpointURL(ref.NodeHint, ns, podName, d.containerName)
		parsed, err := url.Parse(targetURL)
		if err != nil {
			return fmt.Errorf("parse checkpoint delete URL: %w", err)
		}
		q := parsed.Query()
		q.Set("ref", refID)
		if target.GatewayID != "" {
			q.Set("gatewayId", target.GatewayID)
		}
		parsed.RawQuery = q.Encode()

		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, parsed.String(), nil)
		if err != nil {
			return fmt.Errorf("build checkpoint delete request: %w", err)
		}
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("delete checkpoint %s failed: %w", refID, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		if resp.StatusCode == http.StatusNotFound || (resp.StatusCode >= 200 && resp.StatusCode < 300) {
			return nil
		}
		return fmt.Errorf("delete checkpoint %s returned HTTP %d: %s", refID, resp.StatusCode, strings.TrimSpace(string(body)))
	}

	if ref.NodeHint == "" || d.transport == nil {
		return nil
	}
	path := kubeletCheckpointProxyPath(ref.NodeHint, ns, podName, d.containerName)
	resp, err := d.transport.Request(ctx, kube.HTTPRequest{
		Method: http.MethodDelete,
		Path:   path,
		Query: map[string]string{
			"ref": refID,
		},
		Headers: map[string]string{
			"Accept": "application/json",
		},
	})
	if err != nil {
		return fmt.Errorf("delete kubelet checkpoint %s failed: %w", refID, err)
	}
	if resp.Status == http.StatusNotFound || (resp.Status >= 200 && resp.Status < 300) {
		return nil
	}
	return &kube.APIError{
		StatusCode: resp.Status,
		Path:       path,
		Body:       string(resp.Body),
	}
}
