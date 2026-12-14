package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

func SpreadZones(zones []string, occupied []string, avoid map[string]bool) []string {
	load := make(map[string]int, len(zones))
	zoneIndex := make(map[string]int, len(zones))
	for i, z := range zones {
		load[z] = 0
		zoneIndex[z] = i
	}
	for _, occ := range occupied {
		if cnt, ok := load[occ]; ok {
			load[occ] = cnt + 1
		}
	}
	out := make([]string, len(zones))
	copy(out, zones)
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		avA, avB := 0, 0
		if avoid[a] {
			avA = 1
		}
		if avoid[b] {
			avB = 1
		}
		if avA != avB {
			return avA < avB
		}
		if load[a] != load[b] {
			return load[a] < load[b]
		}
		return zoneIndex[a] < zoneIndex[b]
	})
	return out
}

func OrderWarmStandbyCandidates(candidates []VmDescription, preferredZones []string) []VmDescription {
	zoneIdx := make(map[string]int, len(preferredZones))
	for i, z := range preferredZones {
		zoneIdx[z] = i
	}
	var out []VmDescription
	for _, c := range candidates {
		if _, ok := zoneIdx[c.Zone]; ok {
			out = append(out, c)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		return zoneIdx[out[i].Zone] < zoneIdx[out[j].Zone]
	})
	return out
}

type VmEndpoint struct {
	UID          string `json:"uid"`
	Name         string `json:"name"`
	PodIP        string `json:"podIP"`
	Terminating  bool   `json:"terminating"`
	CrashLooping bool   `json:"crashLooping"`
}

type VmPod struct {
	VmEndpoint
	Ready bool `json:"ready"`
}

type VmPodSnapshot struct {
	Pods            []VmPod  `json:"pods"`
	ObservedPodUIDs []string `json:"observedPodUids"`
}

func GatewayVMPodName(gatewayID, instanceID string) string {
	return fmt.Sprintf("octogee-gateway-%s-vm-%s", gatewayID, instanceID)
}

func EndpointFromVM(gatewayID, status, instanceID, instanceName, internalIP string) *VmEndpoint {
	if status != "RUNNING" || instanceID == "" || instanceName == "" || internalIP == "" {
		return nil
	}
	return &VmEndpoint{
		UID:   GatewayVMPodName(gatewayID, instanceID),
		Name:  instanceName,
		PodIP: internalIP,
	}
}

type VmReadinessProbe func(ctx context.Context, endpoint VmEndpoint, gatewayID string) bool

func ListVMEndpoints(ctx context.Context, gatewayID, status, instanceID, instanceName, internalIP string, probe VmReadinessProbe) VmPodSnapshot {
	var observed []string
	if instanceID != "" {
		observed = []string{GatewayVMPodName(gatewayID, instanceID)}
	} else {
		observed = []string{}
	}
	ep := EndpointFromVM(gatewayID, status, instanceID, instanceName, internalIP)
	if ep == nil {
		return VmPodSnapshot{Pods: []VmPod{}, ObservedPodUIDs: observed}
	}
	ready := false
	if probe != nil {
		ready = probe(ctx, *ep, gatewayID)
	}
	return VmPodSnapshot{
		Pods:            []VmPod{{VmEndpoint: *ep, Ready: ready}},
		ObservedPodUIDs: observed,
	}
}

func CreateVMReadinessProbe(port string, timeout time.Duration, rt http.RoundTripper, logger *servicelogger.Logger) VmReadinessProbe {
	if port == "" {
		port = "3003"
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := &http.Client{Transport: rt, Timeout: timeout}
	var mu sync.Mutex
	lastOutcome := map[string]string{}
	return func(ctx context.Context, endpoint VmEndpoint, gatewayID string) bool {
		host := endpoint.PodIP
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		targetURL := (&url.URL{Scheme: "http", Host: host + ":" + port, Path: "/surge-ready"}).String()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
		if err != nil {
			return false
		}
		resp, err := client.Do(req)
		outcome := "unreachable"
		ready := false
		if err == nil {
			_ = resp.Body.Close()
			ready = resp.StatusCode >= 200 && resp.StatusCode < 300
			outcome = fmt.Sprintf("http:%v", ready)
		}
		mu.Lock()
		prev := lastOutcome[endpoint.UID]
		if prev != outcome {
			lastOutcome[endpoint.UID] = outcome
			if logger != nil {
				logger.Info("VM readiness probe outcome changed", servicelogger.Fields{"gatewayId": gatewayID, "vm": endpoint.Name, "outcome": outcome})
			}
		}
		mu.Unlock()
		return ready
	}
}

type VmRuntimeSpec struct {
	GatewayID                   string `json:"gatewayId"`
	ImageRepository             string `json:"imageRepository"`
	ImageTag                    string `json:"imageTag"`
	OwnerUID                    string `json:"ownerUid"`
	DeploymentIntentFingerprint string `json:"deploymentIntentFingerprint,omitempty"`
	Replicas                    int    `json:"replicas"`
	AuthToken                   string `json:"authToken,omitempty"`
}

func EncodeGatewayRuntime(spec VmRuntimeSpec) (string, error) {
	if spec.GatewayID == "" || spec.ImageRepository == "" || spec.ImageTag == "" {
		return "", errors.New("gateway VM runtime requires gatewayId, imageRepository, and imageTag")
	}
	raw, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func StampGatewayRuntime(ctx context.Context, vm VmClient, zone, instanceName string, spec VmRuntimeSpec) error {
	raw, err := EncodeGatewayRuntime(spec)
	if err != nil {
		return err
	}
	return vm.SetMetadata(ctx, zone, instanceName, map[string]string{
		"octogee-gateway-runtime": raw,
	})
}

type RecoveryIdentity struct {
	OwnerUID    string
	GatewayID   string
	InstanceID  string
	OperationID string
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func intField(m map[string]any, key string) (int, bool) {
	if m == nil {
		return 0, false
	}
	switch v := m[key].(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		if v == float64(int(v)) {
			return int(v), true
		}
	}
	return 0, false
}

func AssertOwnerOperationUnfenced(ctx context.Context, store *platformstate.Store, operationID, uid string) error {
	if store == nil || uid == "" || strings.Contains(uid, "/") {
		return nil
	}
	user, err := store.Users.Get(ctx, uid)
	if err != nil || user == nil {
		return err
	}
	if fence := user.Fences.ComputerRecovery; fence != nil && strField(fence, "operationId") != operationID {
		return errors.New("Gateway VM recovery is in progress")
	}
	return nil
}

func assertFenceAndAssignment(ctx context.Context, store *platformstate.Store, id RecoveryIdentity) (*platformstate.PlatformUserRecord, error) {
	owner, err := store.Users.Get(ctx, id.OwnerUID)
	if err != nil {
		return nil, err
	}
	if owner == nil || owner.Fences.ComputerRecovery == nil {
		return nil, errors.New("VM recovery owner fence changed")
	}
	fence := owner.Fences.ComputerRecovery
	sharedGW := strField(fence, "sharedGatewayId")
	epoch, epochOK := intField(fence, "assignmentEpoch")
	if strField(fence, "operationId") != id.OperationID ||
		strField(fence, "gatewayId") != id.GatewayID ||
		strField(fence, "instanceId") != id.InstanceID ||
		sharedGW == "" ||
		strings.Contains(sharedGW, "/") ||
		!epochOK ||
		epoch < 0 ||
		owner.Gateway == nil ||
		owner.Gateway.GatewayID != sharedGW {
		return nil, errors.New("VM recovery owner fence changed")
	}
	if owner.ActivationLease != nil {
		status := strField(owner.ActivationLease, "status")
		if status != "failed" && status != "parked" {
			return nil, errors.New("VM recovery owner fence changed")
		}
	}
	if owner.Home.Computer != nil && (strField(owner.Home.Computer, "gatewayId") != id.GatewayID || strField(owner.Home.Computer, "instanceId") != id.InstanceID) {
		return nil, errors.New("VM recovery owner fence changed")
	}
	root, err := store.Gateways.GetRoot(ctx, sharedGW)
	if err != nil {
		return nil, err
	}
	if root == nil || root.GatewayClass != "shared" {
		return nil, errors.New("VM recovery Shared assignment changed")
	}
	assignment, err := store.Gateways.GetAssignment(ctx, sharedGW, id.OwnerUID)
	if err != nil {
		return nil, err
	}
	if assignment == nil || assignment.UID != id.OwnerUID || assignment.GatewayID != sharedGW ||
		assignment.State != "serving" || assignment.Epoch != epoch {
		return nil, errors.New("VM recovery Shared assignment changed")
	}
	return owner, nil
}

func AssertVMRecoveryFence(ctx context.Context, store *platformstate.Store, id RecoveryIdentity) error {
	if store == nil {
		return errors.New("platform state store is required")
	}
	_, err := assertFenceAndAssignment(ctx, store, id)
	return err
}

func FinishVMRecovery(ctx context.Context, store *platformstate.Store, id RecoveryIdentity) error {
	if store == nil {
		return errors.New("platform state store is required")
	}
	return store.Transaction(ctx, platformstate.TransactionOptions{Label: "computer-recovery.finish"}, func(tx *platformstate.Store) error {
		owner, err := assertFenceAndAssignment(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := tx.Users.SetFence(ctx, id.OwnerUID, "computerRecovery", platformstate.Clear, owner.Fences.ComputerRecovery); err != nil {
			return err
		}
		if owner.Home.Computer != nil {
			return tx.Users.Patch(ctx, id.OwnerUID, map[string]any{
				"home": map[string]any{
					"computer": platformstate.Clear,
				},
			}, nil)
		}
		return nil
	})
}

type VMLifecycleManager struct {
	VM          VmClient
	Home        *HomeDiskClient
	Environment string
	Zones       []string
	Logger      *servicelogger.Logger
}

func (m *VMLifecycleManager) EnsureWarmStandbyPool(ctx context.Context, targetCount int, opts VmCreateOpts) ([]VmDescription, error) {
	if targetCount <= 0 {
		return nil, nil
	}
	existing, err := m.VM.List(ctx, "", map[string]string{
		"octogee-environment": m.Environment,
		"purpose":             "octogee-warm-standby",
	})
	if err != nil {
		return nil, err
	}
	var occupied []string
	var active []VmDescription
	for _, vm := range existing {
		if vm.Status == "RUNNING" || vm.Status == "STAGING" || vm.Status == "PROVISIONING" {
			occupied = append(occupied, vm.Zone)
			active = append(active, vm)
		}
	}
	created := 0
	for len(active)+created < targetCount {
		orderedZones := SpreadZones(m.Zones, occupied, nil)
		if len(orderedZones) == 0 {
			break
		}
		attempt := opts
		attempt.Name = fmt.Sprintf("octogee-standby-%d-%d", time.Now().UnixMilli(), created)
		if attempt.Labels == nil {
			attempt.Labels = map[string]string{}
		}
		attempt.Labels["octogee-environment"] = m.Environment
		attempt.Labels["purpose"] = "octogee-warm-standby"
		vm, err := m.VM.PlaceAcrossZones(ctx, orderedZones, attempt, true)
		if err != nil {
			return active, err
		}
		if vm != nil {
			occupied = append(occupied, vm.Zone)
			active = append(active, *vm)
		}
		created++
	}
	return active, nil
}

func (m *VMLifecycleManager) ParkVM(ctx context.Context, zone, name string) error {
	vm, err := m.VM.Get(ctx, zone, name)
	if err != nil || vm == nil {
		return err
	}
	if vm.Status == "TERMINATED" || vm.Status == "STOPPED" {
		return nil
	}
	return m.VM.Stop(ctx, zone, name)
}

func (m *VMLifecycleManager) PauseVM(ctx context.Context, zone, name string) error {
	vm, err := m.VM.Get(ctx, zone, name)
	if err != nil || vm == nil {
		return err
	}
	if vm.Status == "SUSPENDED" {
		return nil
	}
	if err := m.VM.Suspend(ctx, zone, name); err == nil {
		return nil
	}
	return m.VM.Stop(ctx, zone, name)
}

func (m *VMLifecycleManager) RecoverStoppedOrPreempted(ctx context.Context, zone, name string, fallbackModel ProvisioningModel) (*VmDescription, bool, error) {
	vm, err := m.VM.Get(ctx, zone, name)
	if err != nil || vm == nil {
		return vm, false, err
	}
	if vm.Status == "RUNNING" {
		return vm, false, nil
	}
	preemptedAt, _ := m.VM.LastPreemptedAt(ctx, zone, name)
	if err := m.VM.Start(ctx, zone, name); err != nil {
		if IsStockoutOrQuotaError(err) && fallbackModel != "" && vm.ProvisioningModel != fallbackModel {
			if schedErr := m.VM.SetProvisioningModel(ctx, zone, name, fallbackModel); schedErr == nil {
				if startErr := m.VM.Start(ctx, zone, name); startErr == nil {
					updated, _ := m.VM.Get(ctx, zone, name)
					return updated, preemptedAt != nil, nil
				}
			}
		}
		return vm, preemptedAt != nil, err
	}
	updated, err := m.VM.Get(ctx, zone, name)
	return updated, preemptedAt != nil, err
}

func (m *VMLifecycleManager) DeleteVM(ctx context.Context, zone, name string, retainHomeDisk string) error {
	if retainHomeDisk != "" && m.Home != nil {
		if err := m.Home.RetainHome(ctx, zone, name, retainHomeDisk); err != nil {
			return err
		}
	}
	return m.VM.Delete(ctx, zone, name)
}
