package kube

import (
	"fmt"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/jstext"
)

type OwnerReference struct {
	APIVersion string `json:"apiVersion,omitempty"`
	Kind       string `json:"kind,omitempty"`
	Name       string `json:"name,omitempty"`
	UID        string `json:"uid,omitempty"`
	Controller *bool  `json:"controller,omitempty"`
}

type ObjectMeta struct {
	Name              string            `json:"name"`
	Namespace         string            `json:"namespace,omitempty"`
	ResourceVersion   string            `json:"resourceVersion,omitempty"`
	Generation        int64             `json:"generation,omitempty"`
	UID               string            `json:"uid,omitempty"`
	CreationTimestamp string            `json:"creationTimestamp,omitempty"`
	DeletionTimestamp string            `json:"deletionTimestamp,omitempty"`
	Labels            map[string]string `json:"labels,omitempty"`
	Annotations       map[string]string `json:"annotations,omitempty"`
	OwnerReferences   []OwnerReference  `json:"ownerReferences,omitempty"`
}

type K8sObject struct {
	APIVersion string         `json:"apiVersion,omitempty"`
	Kind       string         `json:"kind,omitempty"`
	Metadata   ObjectMeta     `json:"metadata"`
	Data       map[string]any `json:"data,omitempty"`
	Spec       map[string]any `json:"spec,omitempty"`
	Status     map[string]any `json:"status,omitempty"`
	Extra      map[string]any `json:"-"`
}

type K8sList[T any] struct {
	Metadata struct {
		Continue        string `json:"continue,omitempty"`
		ResourceVersion string `json:"resourceVersion,omitempty"`
	} `json:"metadata,omitempty"`
	Items []T `json:"items"`
}

type WatchEvent[T any] struct {
	Type   string `json:"type"`
	Object T      `json:"object"`
}

type APIError struct {
	StatusCode int
	Path       string
	Body       string
	Reason     string
}

func (e *APIError) Error() string {
	reasonSuffix := ""
	if e.Reason != "" {
		reasonSuffix = " " + e.Reason
	}
	return fmt.Sprintf("Kubernetes API %s failed (HTTP %d%s): %s", e.Path, e.StatusCode, reasonSuffix, jstext.Truncate(e.Body, 300))
}

type HTTPRequest struct {
	Method  string
	Path    string
	Query   map[string]string
	Headers map[string]string
	Body    []byte
}

type HTTPResponse struct {
	Status  int
	Headers http.Header
	Body    []byte
}

type DecodedHelmRelease struct {
	Name     string
	Version  int
	Status   string
	Config   map[string]any
	Manifest string
}

type GatewayPodDiagnosticsStatus string

const (
	PodStatusReady    GatewayPodDiagnosticsStatus = "ready"
	PodStatusNotReady GatewayPodDiagnosticsStatus = "not-ready"
	PodStatusMissing  GatewayPodDiagnosticsStatus = "missing"
	PodStatusUnknown  GatewayPodDiagnosticsStatus = "unknown"
)

type GatewayPodCapacityType string

const (
	CapacitySpot     GatewayPodCapacityType = "spot"
	CapacityOnDemand GatewayPodCapacityType = "on-demand"
)

type GatewayNodeFacts struct {
	CapacityType GatewayPodCapacityType `json:"capacityType"`
	ProviderID   string                 `json:"providerId,omitempty"`
	InstanceID   *string                `json:"instanceId"`
	NodePool     *string                `json:"nodePool"`
}

type GatewayReplicaSetSummary struct {
	UID              string `json:"uid"`
	Name             string `json:"name"`
	DesiredReplicas  int    `json:"desiredReplicas"`
	ObservedReplicas int    `json:"observedReplicas"`
}

type GatewayPodDiagnostic struct {
	Name                      string                  `json:"name"`
	GatewayID                 *string                 `json:"gatewayId"`
	Deleting                  bool                    `json:"deleting"`
	WriterTerminated          bool                    `json:"writerTerminated,omitempty"`
	GatewayContainerStartedAt *int64                  `json:"gatewayContainerStartedAt"`
	CreatedAt                 *int64                  `json:"createdAt,omitempty"`
	UID                       *string                 `json:"uid"`
	ReplicaSetUID             *string                 `json:"replicaSetUid"`
	Phase                     string                  `json:"phase"`
	ReadyContainers           int                     `json:"readyContainers"`
	TotalContainers           int                     `json:"totalContainers"`
	Restarts                  int                     `json:"restarts"`
	Reason                    *string                 `json:"reason"`
	NodeName                  *string                 `json:"nodeName"`
	InstanceID                *string                 `json:"instanceId"`
	NodePool                  *string                 `json:"nodePool"`
	CapacityType              *GatewayPodCapacityType `json:"capacityType"`
	ProviderID                string                  `json:"providerId,omitempty"`
	AgeMs                     *int64                  `json:"ageMs"`
}

type GatewayPodDiagnostics struct {
	Status              GatewayPodDiagnosticsStatus `json:"status"`
	TotalPods           int                         `json:"totalPods"`
	ReadyPods           int                         `json:"readyPods"`
	TotalRestarts       int                         `json:"totalRestarts"`
	SpotPods            int                         `json:"spotPods"`
	OnDemandPods        int                         `json:"onDemandPods"`
	UnknownCapacityPods int                         `json:"unknownCapacityPods"`
	Pods                []GatewayPodDiagnostic      `json:"pods"`
	ReplicaSets         []GatewayReplicaSetSummary  `json:"replicaSets,omitempty"`
	Error               string                      `json:"error,omitempty"`
}

type GatewayPodPlacement struct {
	UID           string  `json:"uid"`
	Name          string  `json:"name"`
	ReplicaSetUID *string `json:"replicaSetUid"`
	NodeName      *string `json:"nodeName"`
	ProviderID    string  `json:"providerId,omitempty"`
	InstanceID    *string `json:"instanceId"`
	NodePool      *string `json:"nodePool"`
}

type GatewayPodReplacements struct {
	RecentAt              []int64 `json:"recentAt"`
	LastAt                *int64  `json:"lastAt"`
	LastVacatedPodUID     *string `json:"lastVacatedPodUid"`
	LastVacatedNodeName   *string `json:"lastVacatedNodeName"`
	LastVacatedInstanceID *string `json:"lastVacatedInstanceId"`
	LastVacatedNodePool   *string `json:"lastVacatedNodePool"`
	Total                 int     `json:"total"`
}

type ObservedReplicaSet struct {
	UID              string
	Name             string
	DesiredReplicas  int
	ObservedReplicas int
}
