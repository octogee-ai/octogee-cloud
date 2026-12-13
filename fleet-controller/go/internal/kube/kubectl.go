package kube

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout string, stderr string, err error)
}

type ExecCommandRunner struct {
	Timeout time.Duration
}

func (r *ExecCommandRunner) Run(ctx context.Context, name string, args ...string) (string, string, error) {
	if r != nil && r.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	return outBuf.String(), errBuf.String(), err
}

type KubeOps interface {
	ScaleDeployment(ctx context.Context, namespace, deployment string, replicas int) error
	RestartOpenClawInPlace(ctx context.Context, namespace, gatewayID string) error
	ReadDeployedReplicas(ctx context.Context, namespace, deployment string) (*int, error)
	ReadAvailableReplicas(ctx context.Context, namespace, deployment string) (*int, error)
	ReadGatewayPodDiagnostics(ctx context.Context, namespace, gatewayID string) (GatewayPodDiagnostics, error)
	ReadGatewayPodDiagnosticsBatch(ctx context.Context, namespace string, gatewayIDs []string) (map[string]GatewayPodDiagnostics, error)
	DeletePVC(ctx context.Context, namespace, name string) (bool, error)
	DeleteSecret(ctx context.Context, namespace, name string) (bool, error)
	DeleteServiceAccount(ctx context.Context, namespace, name string) (bool, error)
	DeleteService(ctx context.Context, namespace, name string) (bool, error)
	DeleteJob(ctx context.Context, namespace, name string) (bool, error)
	ReadJobStatus(ctx context.Context, namespace, name string) (*JobStatus, error)
}

type JobStatus struct {
	Name       string
	Exists     bool
	Succeeded  int
	Failed     int
	Active     int
	Complete   bool
	Terminated bool
}

type DefaultKubeOps struct {
	Client *Client
	Cache  *FleetInformerCache
	Runner CommandRunner
	Now    func() time.Time
}

func NewDefaultKubeOps(client *Client, cache *FleetInformerCache, runner CommandRunner) *DefaultKubeOps {
	if runner == nil {
		runner = &ExecCommandRunner{Timeout: 30 * time.Second}
	}
	return &DefaultKubeOps{
		Client: client,
		Cache:  cache,
		Runner: runner,
		Now:    time.Now,
	}
}

func (k *DefaultKubeOps) nowMillis() int64 {
	if k != nil && k.Now != nil {
		return k.Now().UnixMilli()
	}
	return time.Now().UnixMilli()
}

func (k *DefaultKubeOps) ScaleDeployment(ctx context.Context, namespace, deployment string, replicas int) error {
	if k.Client != nil && k.Client.Transport != nil {
		path, err := ResourcePath("apps/v1", "Deployment", namespace, deployment)
		if err != nil {
			return err
		}
		err = k.Client.PatchJSONMerge(ctx, path, map[string]any{
			"spec": map[string]any{"replicas": replicas},
		}, nil)
		if err == nil {
			return nil
		}
		if IsNotFoundError(err) {
			return nil
		}
	}
	_, stderr, err := k.Runner.Run(ctx, "kubectl", "-n", namespace, "scale", "deployment/"+deployment, fmt.Sprintf("--replicas=%d", replicas))
	if err != nil {
		return fmt.Errorf("kubectl scale deployment/%s: %w (%s)", deployment, err, strings.TrimSpace(stderr))
	}
	return nil
}

func (k *DefaultKubeOps) RestartOpenClawInPlace(ctx context.Context, namespace, gatewayID string) error {
	_, stderr, err := k.Runner.Run(
		ctx,
		"kubectl", "-n", namespace, "exec",
		fmt.Sprintf("deployment/octogee-gateway-%s", gatewayID),
		"-c", "gateway",
		"--",
		"sh", "-c", "pkill -f openclaw || true",
	)
	if err != nil {
		return fmt.Errorf("restart openclaw in place for %s: %w (%s)", gatewayID, err, strings.TrimSpace(stderr))
	}
	return nil
}

func (k *DefaultKubeOps) ReadDeployedReplicas(ctx context.Context, namespace, deployment string) (*int, error) {
	if k.Cache != nil {
		if desired, _, _, ok := k.Cache.ReadDeploymentReplicas(deployment); ok {
			return &desired, nil
		}
	}
	if k.Client != nil && k.Client.Transport != nil {
		obj, ok, err := k.Client.GetResource(ctx, "apps/v1", "Deployment", namespace, deployment)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		spec, _ := obj["spec"].(map[string]any)
		val := readIntField(spec, "replicas", 1)
		return &val, nil
	}
	stdout, stderr, err := k.Runner.Run(ctx, "kubectl", "-n", namespace, "get", "deployment", deployment, "-o", "jsonpath={.spec.replicas}")
	if err != nil {
		if strings.Contains(stderr, "NotFound") {
			return nil, nil
		}
		return nil, fmt.Errorf("read deployed replicas for %s: %w (%s)", deployment, err, strings.TrimSpace(stderr))
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		v := 1
		return &v, nil
	}
	v, convErr := strconv.Atoi(trimmed)
	if convErr != nil {
		return nil, fmt.Errorf("invalid replicas %q for %s: %w", trimmed, deployment, convErr)
	}
	return &v, nil
}

func (k *DefaultKubeOps) ReadAvailableReplicas(ctx context.Context, namespace, deployment string) (*int, error) {
	if k.Cache != nil {
		if _, available, _, ok := k.Cache.ReadDeploymentReplicas(deployment); ok {
			return &available, nil
		}
	}
	if k.Client != nil && k.Client.Transport != nil {
		obj, ok, err := k.Client.GetResource(ctx, "apps/v1", "Deployment", namespace, deployment)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, nil
		}
		status, _ := obj["status"].(map[string]any)
		val := readIntField(status, "availableReplicas", 0)
		return &val, nil
	}
	stdout, stderr, err := k.Runner.Run(ctx, "kubectl", "-n", namespace, "get", "deployment", deployment, "-o", "jsonpath={.status.availableReplicas}")
	if err != nil {
		if strings.Contains(stderr, "NotFound") {
			return nil, nil
		}
		return nil, fmt.Errorf("read available replicas for %s: %w (%s)", deployment, err, strings.TrimSpace(stderr))
	}
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		v := 0
		return &v, nil
	}
	v, convErr := strconv.Atoi(trimmed)
	if convErr != nil {
		return nil, fmt.Errorf("invalid availableReplicas %q for %s: %w", trimmed, deployment, convErr)
	}
	return &v, nil
}

func (k *DefaultKubeOps) ReadGatewayPodDiagnostics(ctx context.Context, namespace, gatewayID string) (GatewayPodDiagnostics, error) {
	if k.Cache != nil {
		if diag, ok := k.Cache.ReadGatewayPodDiagnostics(gatewayID); ok {
			return *diag, nil
		}
	}
	if k.Client != nil && k.Client.Transport != nil {
		selector := "octogee.io/gateway-id=" + gatewayID
		pods, err := k.Client.ListResources(ctx, "v1", "Pod", namespace, selector)
		if err != nil {
			return GatewayPodDiagnostics{Status: PodStatusUnknown, Error: err.Error()}, err
		}
		rss, err := k.Client.ListResources(ctx, "apps/v1", "ReplicaSet", namespace, selector)
		if err != nil {
			return GatewayPodDiagnostics{Status: PodStatusUnknown, Error: err.Error()}, err
		}
		nodeMap := map[string]K8sObject{}
		nodeNames := map[string]struct{}{}
		for _, p := range pods.Items {
			if nodeName, _ := p.Spec["nodeName"].(string); nodeName != "" {
				nodeNames[nodeName] = struct{}{}
			}
		}
		if len(nodeNames) > 0 {
			if nodes, nodeErr := k.Client.ListResources(ctx, "v1", "Node", "", ""); nodeErr == nil {
				for _, n := range nodes.Items {
					nodeMap[n.Metadata.Name] = n
				}
			}
		}
		return BuildGatewayPodDiagnostics(pods.Items, rss.Items, nodeMap, k.nowMillis()), nil
	}
	return GatewayPodDiagnostics{Status: PodStatusUnknown, Pods: []GatewayPodDiagnostic{}}, nil
}

func (k *DefaultKubeOps) ReadGatewayPodDiagnosticsBatch(ctx context.Context, namespace string, gatewayIDs []string) (map[string]GatewayPodDiagnostics, error) {
	out := make(map[string]GatewayPodDiagnostics, len(gatewayIDs))
	if len(gatewayIDs) == 0 {
		return out, nil
	}
	if k.Cache != nil {
		allCached := true
		for _, id := range gatewayIDs {
			diag, ok := k.Cache.ReadGatewayPodDiagnostics(id)
			if !ok {
				allCached = false
				break
			}
			out[id] = *diag
		}
		if allCached {
			return out, nil
		}
	}
	if k.Client != nil && k.Client.Transport != nil {
		pods, err := k.Client.ListResources(ctx, "v1", "Pod", namespace, "app.kubernetes.io/part-of=octogee-gateway")
		if err != nil {
			return nil, err
		}
		rss, err := k.Client.ListResources(ctx, "apps/v1", "ReplicaSet", namespace, "app.kubernetes.io/part-of=octogee-gateway")
		if err != nil {
			return nil, err
		}
		nodeMap := map[string]K8sObject{}
		if nodes, nodeErr := k.Client.ListResources(ctx, "v1", "Node", "", ""); nodeErr == nil {
			for _, n := range nodes.Items {
				nodeMap[n.Metadata.Name] = n
			}
		}
		podsByGW := map[string][]K8sObject{}
		for _, p := range pods.Items {
			id := p.Metadata.Labels["octogee.io/gateway-id"]
			if id != "" {
				podsByGW[id] = append(podsByGW[id], p)
			}
		}
		rssByGW := map[string][]K8sObject{}
		for _, rs := range rss.Items {
			id := rs.Metadata.Labels["octogee.io/gateway-id"]
			if id != "" {
				rssByGW[id] = append(rssByGW[id], rs)
			}
		}
		nowMs := k.nowMillis()
		for _, id := range gatewayIDs {
			out[id] = BuildGatewayPodDiagnostics(podsByGW[id], rssByGW[id], nodeMap, nowMs)
		}
		return out, nil
	}
	for _, id := range gatewayIDs {
		diag, err := k.ReadGatewayPodDiagnostics(ctx, namespace, id)
		if err != nil {
			return nil, err
		}
		out[id] = diag
	}
	return out, nil
}

func (k *DefaultKubeOps) deleteNamedResource(ctx context.Context, apiVersion, kind, kubectlKind, namespace, name string) (bool, error) {
	if k.Client != nil && k.Client.Transport != nil {
		path, err := ResourcePath(apiVersion, kind, namespace, name)
		if err != nil {
			return false, err
		}
		deleted, err := k.Client.Delete(ctx, path, map[string]string{"propagationPolicy": "Background"})
		if err != nil {
			return false, err
		}
		return deleted, nil
	}
	_, stderr, err := k.Runner.Run(ctx, "kubectl", "-n", namespace, "delete", kubectlKind, name, "--ignore-not-found")
	if err != nil {
		return false, fmt.Errorf("delete %s %s: %w (%s)", kubectlKind, name, err, strings.TrimSpace(stderr))
	}
	return true, nil
}

func (k *DefaultKubeOps) DeletePVC(ctx context.Context, namespace, name string) (bool, error) {
	return k.deleteNamedResource(ctx, "v1", "PersistentVolumeClaim", "pvc", namespace, name)
}

func (k *DefaultKubeOps) DeleteSecret(ctx context.Context, namespace, name string) (bool, error) {
	return k.deleteNamedResource(ctx, "v1", "Secret", "secret", namespace, name)
}

func (k *DefaultKubeOps) DeleteServiceAccount(ctx context.Context, namespace, name string) (bool, error) {
	return k.deleteNamedResource(ctx, "v1", "ServiceAccount", "serviceaccount", namespace, name)
}

func (k *DefaultKubeOps) DeleteService(ctx context.Context, namespace, name string) (bool, error) {
	return k.deleteNamedResource(ctx, "v1", "Service", "service", namespace, name)
}

func (k *DefaultKubeOps) DeleteJob(ctx context.Context, namespace, name string) (bool, error) {
	return k.deleteNamedResource(ctx, "batch/v1", "Job", "job", namespace, name)
}

func (k *DefaultKubeOps) ReadJobStatus(ctx context.Context, namespace, name string) (*JobStatus, error) {
	if k.Client != nil && k.Client.Transport != nil {
		obj, ok, err := k.Client.GetResource(ctx, "batch/v1", "Job", namespace, name)
		if err != nil {
			return nil, err
		}
		if !ok {
			return &JobStatus{Name: name, Exists: false}, nil
		}
		return parseJobStatusMap(name, obj), nil
	}
	stdout, stderr, err := k.Runner.Run(ctx, "kubectl", "-n", namespace, "get", "job", name, "-o", "json")
	if err != nil {
		if strings.Contains(stderr, "NotFound") {
			return &JobStatus{Name: name, Exists: false}, nil
		}
		return nil, fmt.Errorf("get job %s: %w (%s)", name, err, strings.TrimSpace(stderr))
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(stdout), &obj); err != nil {
		return nil, err
	}
	return parseJobStatusMap(name, obj), nil
}

func parseJobStatusMap(name string, obj map[string]any) *JobStatus {
	status, _ := obj["status"].(map[string]any)
	meta, _ := obj["metadata"].(map[string]any)
	delTS, _ := meta["deletionTimestamp"].(string)
	succeeded := readIntField(status, "succeeded", 0)
	failed := readIntField(status, "failed", 0)
	active := readIntField(status, "active", 0)
	complete := succeeded > 0
	terminated := delTS != ""
	if conds, ok := status["conditions"].([]any); ok {
		for _, c := range conds {
			cm, _ := c.(map[string]any)
			t, _ := cm["type"].(string)
			s, _ := cm["status"].(string)
			if t == "Complete" && s == "True" {
				complete = true
			}
			if t == "Failed" && s == "True" {
				terminated = true
			}
		}
	}
	return &JobStatus{
		Name:       name,
		Exists:     true,
		Succeeded:  succeeded,
		Failed:     failed,
		Active:     active,
		Complete:   complete,
		Terminated: terminated,
	}
}

var gceProviderInstanceRe = regexp.MustCompile(`/([^/]+)$`)

func ParseNodeFacts(node K8sObject) GatewayNodeFacts {
	labels := node.Metadata.Labels
	providerID, _ := node.Spec["providerID"].(string)
	var instanceID *string
	if m := gceProviderInstanceRe.FindStringSubmatch(providerID); len(m) == 2 && m[1] != "" {
		v := m[1]
		instanceID = &v
	}
	var nodePool *string
	if v := labels["cloud.google.com/gke-nodepool"]; v != "" {
		nodePool = &v
	} else if v := labels["eks.amazonaws.com/nodegroup"]; v != "" {
		nodePool = &v
	}
	capType := CapacityOnDemand
	if labels["cloud.google.com/gke-spot"] == "true" ||
		labels["cloud.google.com/gke-provisioning"] == "spot" ||
		labels["eks.amazonaws.com/capacityType"] == "SPOT" {
		capType = CapacitySpot
	}
	return GatewayNodeFacts{
		CapacityType: capType,
		ProviderID:   providerID,
		InstanceID:   instanceID,
		NodePool:     nodePool,
	}
}

func BuildGatewayPodDiagnostics(pods []K8sObject, replicaSets []K8sObject, nodes map[string]K8sObject, nowMs int64) GatewayPodDiagnostics {
	rsSummaries := make([]GatewayReplicaSetSummary, 0, len(replicaSets))
	for _, rs := range replicaSets {
		desired := readIntField(rs.Spec, "replicas", 0)
		observed := readIntField(rs.Status, "replicas", 0)
		if desired == 0 && observed == 0 {
			continue
		}
		rsSummaries = append(rsSummaries, GatewayReplicaSetSummary{
			UID:              rs.Metadata.UID,
			Name:             rs.Metadata.Name,
			DesiredReplicas:  desired,
			ObservedReplicas: observed,
		})
	}
	slices.SortFunc(rsSummaries, func(a, b GatewayReplicaSetSummary) int {
		return strings.Compare(a.Name, b.Name)
	})

	diagPods := make([]GatewayPodDiagnostic, 0, len(pods))
	readyPods := 0
	totalRestarts := 0
	spotPods := 0
	onDemandPods := 0
	unknownCap := 0

	for _, p := range pods {
		diag := buildSinglePodDiagnostic(p, nodes, nowMs)
		diagPods = append(diagPods, diag)
		totalRestarts += diag.Restarts
		if diag.TotalContainers > 0 && diag.ReadyContainers == diag.TotalContainers && !diag.Deleting && diag.Phase == "Running" {
			readyPods++
		}
		if diag.CapacityType == nil {
			unknownCap++
		} else if *diag.CapacityType == CapacitySpot {
			spotPods++
		} else {
			onDemandPods++
		}
	}
	slices.SortFunc(diagPods, func(a, b GatewayPodDiagnostic) int {
		return strings.Compare(a.Name, b.Name)
	})

	status := PodStatusNotReady
	if len(diagPods) == 0 {
		status = PodStatusMissing
	} else if readyPods > 0 {
		status = PodStatusReady
	}

	return GatewayPodDiagnostics{
		Status:              status,
		TotalPods:           len(diagPods),
		ReadyPods:           readyPods,
		TotalRestarts:       totalRestarts,
		SpotPods:            spotPods,
		OnDemandPods:        onDemandPods,
		UnknownCapacityPods: unknownCap,
		Pods:                diagPods,
		ReplicaSets:         rsSummaries,
	}
}

func buildSinglePodDiagnostic(p K8sObject, nodes map[string]K8sObject, nowMs int64) GatewayPodDiagnostic {
	var gatewayID *string
	if gw := p.Metadata.Labels["octogee.io/gateway-id"]; gw != "" {
		gatewayID = &gw
	}
	var uid *string
	if p.Metadata.UID != "" {
		u := p.Metadata.UID
		uid = &u
	}
	var rsUID *string
	for _, ref := range p.Metadata.OwnerReferences {
		if ref.Kind == "ReplicaSet" && ref.UID != "" {
			u := ref.UID
			rsUID = &u
			break
		}
	}
	var createdAt *int64
	var ageMs *int64
	if p.Metadata.CreationTimestamp != "" {
		if ts, err := time.Parse(time.RFC3339, p.Metadata.CreationTimestamp); err == nil {
			ms := ts.UnixMilli()
			createdAt = &ms
			if nowMs > 0 {
				age := nowMs - ms
				if age < 0 {
					age = 0
				}
				ageMs = &age
			}
		}
	}
	phase, _ := p.Status["phase"].(string)
	if phase == "" {
		phase = "Unknown"
	}
	var reason *string
	if r, _ := p.Status["reason"].(string); r != "" {
		reason = &r
	}

	readyCount := 0
	totalCount := 0
	restarts := 0
	writerTerminated := false
	var gatewayStartedAt *int64

	if cStatuses, ok := p.Status["containerStatuses"].([]any); ok {
		for _, item := range cStatuses {
			cm, _ := item.(map[string]any)
			if cm == nil {
				continue
			}
			totalCount++
			if ready, _ := cm["ready"].(bool); ready {
				readyCount++
			}
			restarts += readIntField(cm, "restartCount", 0)
			cname, _ := cm["name"].(string)
			state, _ := cm["state"].(map[string]any)
			if waiting, _ := state["waiting"].(map[string]any); waiting != nil {
				if wr, _ := waiting["reason"].(string); wr != "" && reason == nil {
					reason = &wr
				}
			}
			if term, _ := state["terminated"].(map[string]any); term != nil {
				if tr, _ := term["reason"].(string); tr != "" && reason == nil {
					reason = &tr
				}
				if cname == "gateway" {
					writerTerminated = true
				}
			}
			if cname == "gateway" {
				if running, _ := state["running"].(map[string]any); running != nil {
					if startedStr, _ := running["startedAt"].(string); startedStr != "" {
						if ts, err := time.Parse(time.RFC3339, startedStr); err == nil {
							ms := ts.UnixMilli()
							gatewayStartedAt = &ms
						}
					}
				}
			}
		}
	}
	if reason == nil && p.Metadata.DeletionTimestamp != "" {
		r := "Terminating"
		reason = &r
	}

	var nodeName *string
	var instanceID *string
	var nodePool *string
	var capacityType *GatewayPodCapacityType
	providerID := ""
	if nn, _ := p.Spec["nodeName"].(string); nn != "" {
		nodeName = &nn
		if n, exists := nodes[nn]; exists {
			facts := ParseNodeFacts(n)
			providerID = facts.ProviderID
			instanceID = facts.InstanceID
			nodePool = facts.NodePool
			ct := facts.CapacityType
			capacityType = &ct
		}
	}

	return GatewayPodDiagnostic{
		Name:                      p.Metadata.Name,
		GatewayID:                 gatewayID,
		Deleting:                  p.Metadata.DeletionTimestamp != "",
		WriterTerminated:          writerTerminated,
		GatewayContainerStartedAt: gatewayStartedAt,
		CreatedAt:                 createdAt,
		UID:                       uid,
		ReplicaSetUID:             rsUID,
		Phase:                     phase,
		ReadyContainers:           readyCount,
		TotalContainers:           totalCount,
		Restarts:                  restarts,
		Reason:                    reason,
		NodeName:                  nodeName,
		InstanceID:                instanceID,
		NodePool:                  nodePool,
		CapacityType:              capacityType,
		ProviderID:                providerID,
		AgeMs:                     ageMs,
	}
}

type LoggingKubeOps struct {
	Inner  KubeOps
	Logger *servicelogger.Logger
}

func (l *LoggingKubeOps) ScaleDeployment(ctx context.Context, namespace, deployment string, replicas int) error {
	if l.Logger != nil {
		l.Logger.Debug("scaling deployment", servicelogger.Fields{"namespace": namespace, "deployment": deployment, "replicas": replicas})
	}
	err := l.Inner.ScaleDeployment(ctx, namespace, deployment, replicas)
	if err != nil && l.Logger != nil {
		l.Logger.Error("scale deployment failed", servicelogger.Fields{"error": err.Error(), "namespace": namespace, "deployment": deployment})
	}
	return err
}

func (l *LoggingKubeOps) RestartOpenClawInPlace(ctx context.Context, namespace, gatewayID string) error {
	if l.Logger != nil {
		l.Logger.Info("restarting openclaw in place", servicelogger.Fields{"namespace": namespace, "gatewayId": gatewayID})
	}
	return l.Inner.RestartOpenClawInPlace(ctx, namespace, gatewayID)
}

func (l *LoggingKubeOps) ReadDeployedReplicas(ctx context.Context, namespace, deployment string) (*int, error) {
	return l.Inner.ReadDeployedReplicas(ctx, namespace, deployment)
}

func (l *LoggingKubeOps) ReadAvailableReplicas(ctx context.Context, namespace, deployment string) (*int, error) {
	return l.Inner.ReadAvailableReplicas(ctx, namespace, deployment)
}

func (l *LoggingKubeOps) ReadGatewayPodDiagnostics(ctx context.Context, namespace, gatewayID string) (GatewayPodDiagnostics, error) {
	return l.Inner.ReadGatewayPodDiagnostics(ctx, namespace, gatewayID)
}

func (l *LoggingKubeOps) ReadGatewayPodDiagnosticsBatch(ctx context.Context, namespace string, gatewayIDs []string) (map[string]GatewayPodDiagnostics, error) {
	return l.Inner.ReadGatewayPodDiagnosticsBatch(ctx, namespace, gatewayIDs)
}

func (l *LoggingKubeOps) DeletePVC(ctx context.Context, namespace, name string) (bool, error) {
	return l.Inner.DeletePVC(ctx, namespace, name)
}

func (l *LoggingKubeOps) DeleteSecret(ctx context.Context, namespace, name string) (bool, error) {
	return l.Inner.DeleteSecret(ctx, namespace, name)
}

func (l *LoggingKubeOps) DeleteServiceAccount(ctx context.Context, namespace, name string) (bool, error) {
	return l.Inner.DeleteServiceAccount(ctx, namespace, name)
}

func (l *LoggingKubeOps) DeleteService(ctx context.Context, namespace, name string) (bool, error) {
	return l.Inner.DeleteService(ctx, namespace, name)
}

func (l *LoggingKubeOps) DeleteJob(ctx context.Context, namespace, name string) (bool, error) {
	return l.Inner.DeleteJob(ctx, namespace, name)
}

func (l *LoggingKubeOps) ReadJobStatus(ctx context.Context, namespace, name string) (*JobStatus, error) {
	return l.Inner.ReadJobStatus(ctx, namespace, name)
}

func EnsureErrIsNotEmpty(err error) error {
	if err == nil {
		return errors.New("unknown kubernetes operation failure")
	}
	return err
}
