package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"strings"
	"time"
)

type ProvisioningModel string

const (
	ProvisioningStandard ProvisioningModel = "STANDARD"
	ProvisioningSpot     ProvisioningModel = "SPOT"
)

type VmDescription struct {
	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Zone                string            `json:"zone"`
	Status              string            `json:"status"`
	MachineType         string            `json:"machineType"`
	ProvisioningModel   ProvisioningModel `json:"provisioningModel"`
	InternalIP          string            `json:"internalIp"`
	ExternalIP          string            `json:"externalIp,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
	Metadata            map[string]string `json:"metadata,omitempty"`
	MetadataFingerprint string            `json:"metadataFingerprint,omitempty"`
	LastStartTimestamp  string            `json:"lastStartTimestamp,omitempty"`
	CreationTimestamp   string            `json:"creationTimestamp,omitempty"`
	SelfLink            string            `json:"selfLink,omitempty"`
}

type VmCreateOpts struct {
	Name              string
	Zone              string
	MachineType       string
	ProvisioningModel ProvisioningModel
	BootImage         string
	BootDiskSizeGiB   int
	HomeDiskSource    string
	HomeDiskSizeGiB   int
	Network           string
	Subnetwork        string
	ServiceAccount    string
	Tags              []string
	Labels            map[string]string
	Metadata          map[string]string
	GuestAgentImage   string
	GatewayRuntimeRaw string
}

type BootImageConfig struct {
	Project     string `json:"project,omitempty"`
	Family      string `json:"family,omitempty"`
	Image       string `json:"image,omitempty"`
	SelfLink    string `json:"selfLink,omitempty"`
	Description string `json:"description,omitempty"`
}

type VmClient interface {
	Get(ctx context.Context, zone, name string) (*VmDescription, error)
	List(ctx context.Context, zone string, labelFilter map[string]string) ([]VmDescription, error)
	Create(ctx context.Context, opts VmCreateOpts) (*VmDescription, error)
	Start(ctx context.Context, zone, name string) error
	Stop(ctx context.Context, zone, name string) error
	Suspend(ctx context.Context, zone, name string) error
	Resume(ctx context.Context, zone, name string) error
	Delete(ctx context.Context, zone, name string) error
	SetMetadata(ctx context.Context, zone, name string, updates map[string]string) error
	SetMachineType(ctx context.Context, zone, name, machineType string) error
	SetProvisioningModel(ctx context.Context, zone, name string, model ProvisioningModel) error
	ClaimStandby(ctx context.Context, zone, name, ownerUID, gatewayID, expectedLeaseToken string) (*VmDescription, error)
	PlaceAcrossZones(ctx context.Context, zones []string, opts VmCreateOpts, allowStandardFallback bool) (*VmDescription, error)
	ReadImage(ctx context.Context, project, name string) (*BootImageConfig, error)
	ReadFamilyImage(ctx context.Context, project, family string) (*BootImageConfig, error)
	LastPreemptedAt(ctx context.Context, zone, name string) (*int64, error)
}

type GCEVmClient struct {
	HTTP *ComputeHTTPClient
}

func NewGCEVmClient(httpClient *ComputeHTTPClient) *GCEVmClient {
	return &GCEVmClient{HTTP: httpClient}
}

type rawGCEInstance struct {
	ID                 string            `json:"id"`
	Name               string            `json:"name"`
	Zone               string            `json:"zone"`
	Status             string            `json:"status"`
	MachineType        string            `json:"machineType"`
	LastStartTimestamp string            `json:"lastStartTimestamp"`
	CreationTimestamp  string            `json:"creationTimestamp"`
	SelfLink           string            `json:"selfLink"`
	Labels             map[string]string `json:"labels"`
	Scheduling         *struct {
		ProvisioningModel string `json:"provisioningModel"`
		Preemptible       bool   `json:"preemptible"`
	} `json:"scheduling"`
	Metadata *struct {
		Fingerprint string `json:"fingerprint"`
		Items       []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"items"`
	} `json:"metadata"`
	NetworkInterfaces []struct {
		NetworkIP     string `json:"networkIP"`
		AccessConfigs []struct {
			NatIP string `json:"natIP"`
		} `json:"accessConfigs"`
	} `json:"networkInterfaces"`
}

func (r rawGCEInstance) toDescription(fallbackZone string) *VmDescription {
	zone := path.Base(r.Zone)
	if zone == "" || zone == "." {
		zone = fallbackZone
	}
	model := ProvisioningStandard
	if r.Scheduling != nil {
		if r.Scheduling.ProvisioningModel == string(ProvisioningSpot) || r.Scheduling.Preemptible {
			model = ProvisioningSpot
		}
	}
	internalIP := ""
	externalIP := ""
	if len(r.NetworkInterfaces) > 0 {
		internalIP = r.NetworkInterfaces[0].NetworkIP
		if len(r.NetworkInterfaces[0].AccessConfigs) > 0 {
			externalIP = r.NetworkInterfaces[0].AccessConfigs[0].NatIP
		}
	}
	meta := map[string]string{}
	fingerprint := ""
	if r.Metadata != nil {
		fingerprint = r.Metadata.Fingerprint
		for _, item := range r.Metadata.Items {
			meta[item.Key] = item.Value
		}
	}
	return &VmDescription{
		ID:                  r.ID,
		Name:                r.Name,
		Zone:                zone,
		Status:              r.Status,
		MachineType:         path.Base(r.MachineType),
		ProvisioningModel:   model,
		InternalIP:          internalIP,
		ExternalIP:          externalIP,
		Labels:              r.Labels,
		Metadata:            meta,
		MetadataFingerprint: fingerprint,
		LastStartTimestamp:  r.LastStartTimestamp,
		CreationTimestamp:   r.CreationTimestamp,
		SelfLink:            r.SelfLink,
	}
}

func (c *GCEVmClient) instancePath(zone, name string) string {
	base := fmt.Sprintf("projects/%s/zones/%s/instances", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone))
	if name != "" {
		return base + "/" + url.PathEscape(name)
	}
	return base
}

func (c *GCEVmClient) Get(ctx context.Context, zone, name string) (*VmDescription, error) {
	var raw rawGCEInstance
	err := c.HTTP.doJSON(ctx, false, http.MethodGet, c.instancePath(zone, name), nil, &raw)
	if err != nil {
		if IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	return raw.toDescription(zone), nil
}

func (c *GCEVmClient) List(ctx context.Context, zone string, labelFilter map[string]string) ([]VmDescription, error) {
	var reqPath string
	if zone != "" {
		reqPath = c.instancePath(zone, "")
	} else {
		reqPath = fmt.Sprintf("projects/%s/aggregated/instances", url.PathEscape(c.HTTP.ProjectID))
	}
	if len(labelFilter) > 0 {
		parts := make([]string, 0, len(labelFilter))
		for k, v := range labelFilter {
			parts = append(parts, fmt.Sprintf("labels.%s=%q", k, v))
		}
		reqPath += "?filter=" + url.QueryEscape(strings.Join(parts, " AND "))
	}
	if zone != "" {
		var listResp struct {
			Items []rawGCEInstance `json:"items"`
		}
		if err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &listResp); err != nil {
			return nil, err
		}
		out := make([]VmDescription, 0, len(listResp.Items))
		for _, item := range listResp.Items {
			out = append(out, *item.toDescription(zone))
		}
		return out, nil
	}
	var aggResp struct {
		Items map[string]struct {
			Instances []rawGCEInstance `json:"instances"`
		} `json:"items"`
	}
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &aggResp); err != nil {
		return nil, err
	}
	var out []VmDescription
	for scope, group := range aggResp.Items {
		z := strings.TrimPrefix(scope, "zones/")
		for _, item := range group.Instances {
			out = append(out, *item.toDescription(z))
		}
	}
	return out, nil
}

func (c *GCEVmClient) Create(ctx context.Context, opts VmCreateOpts) (*VmDescription, error) {
	if opts.Zone == "" || opts.Name == "" || opts.MachineType == "" {
		return nil, errors.New("VM create requires name, zone, and machineType")
	}
	model := opts.ProvisioningModel
	if model == "" {
		model = ProvisioningStandard
	}
	metaItems := make([]map[string]string, 0, len(opts.Metadata)+2)
	for k, v := range opts.Metadata {
		metaItems = append(metaItems, map[string]string{"key": k, "value": v})
	}
	if opts.GuestAgentImage != "" {
		metaItems = append(metaItems, map[string]string{"key": "octogee-guest-agent-image", "value": opts.GuestAgentImage})
	}
	if opts.GatewayRuntimeRaw != "" {
		metaItems = append(metaItems, map[string]string{"key": "octogee-gateway-runtime", "value": opts.GatewayRuntimeRaw})
	}
	disks := []map[string]any{
		{
			"boot":       true,
			"autoDelete": true,
			"initializeParams": map[string]any{
				"sourceImage": opts.BootImage,
				"diskSizeGb":  maxInt(opts.BootDiskSizeGiB, 30),
			},
		},
	}
	if opts.HomeDiskSource != "" {
		disks = append(disks, map[string]any{
			"boot":       false,
			"autoDelete": false,
			"deviceName": "octogee-home",
			"source":     opts.HomeDiskSource,
		})
	} else if opts.HomeDiskSizeGiB > 0 {
		disks = append(disks, map[string]any{
			"boot":       false,
			"autoDelete": false,
			"deviceName": "octogee-home",
			"initializeParams": map[string]any{
				"diskSizeGb": opts.HomeDiskSizeGiB,
				"diskType":   fmt.Sprintf("projects/%s/zones/%s/diskTypes/pd-balanced", c.HTTP.ProjectID, opts.Zone),
			},
		})
	}
	netIface := map[string]any{}
	if opts.Network != "" {
		netIface["network"] = opts.Network
	}
	if opts.Subnetwork != "" {
		netIface["subnetwork"] = opts.Subnetwork
	}
	scheduling := map[string]any{"provisioningModel": string(model)}
	if model == ProvisioningSpot {
		scheduling["preemptible"] = true
		scheduling["instanceTerminationAction"] = "STOP"
	}
	payload := map[string]any{
		"name":              opts.Name,
		"machineType":       fmt.Sprintf("zones/%s/machineTypes/%s", opts.Zone, opts.MachineType),
		"disks":             disks,
		"networkInterfaces": []map[string]any{netIface},
		"labels":            opts.Labels,
		"metadata":          map[string]any{"items": metaItems},
		"scheduling":        scheduling,
	}
	if len(opts.Tags) > 0 {
		payload["tags"] = map[string]any{"items": opts.Tags}
	}
	if opts.ServiceAccount != "" {
		payload["serviceAccounts"] = []map[string]any{{
			"email":  opts.ServiceAccount,
			"scopes": []string{"https:" + string([]byte{'/', '/'}) + "www.googleapis.com/auth/cloud-platform"},
		}}
	}
	var op ComputeOperation
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(opts.Zone, ""), payload, &op); err != nil {
		return nil, err
	}
	if err := c.HTTP.WaitZoneOperation(ctx, false, opts.Zone, op.Name); err != nil {
		return nil, err
	}
	return c.Get(ctx, opts.Zone, opts.Name)
}

func (c *GCEVmClient) Start(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/start", nil, &op); err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) Stop(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/stop", nil, &op); err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) Suspend(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/suspend", nil, &op); err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) Resume(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	if err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/resume", nil, &op); err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) Delete(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	err := c.HTTP.doJSON(ctx, false, http.MethodDelete, c.instancePath(zone, name), nil, &op)
	if err != nil {
		if IsNotFoundError(err) {
			return nil
		}
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) SetMetadata(ctx context.Context, zone, name string, updates map[string]string) error {
	inst, err := c.Get(ctx, zone, name)
	if err != nil {
		return err
	}
	if inst == nil {
		return &ComputeError{StatusCode: 404, Reason: "notFound", Message: "instance not found"}
	}
	merged := make(map[string]string, len(inst.Metadata)+len(updates))
	for k, v := range inst.Metadata {
		merged[k] = v
	}
	for k, v := range updates {
		if v == "" {
			delete(merged, k)
		} else {
			merged[k] = v
		}
	}
	items := make([]map[string]string, 0, len(merged))
	for k, v := range merged {
		items = append(items, map[string]string{"key": k, "value": v})
	}
	var op ComputeOperation
	err = c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/setMetadata", map[string]any{
		"fingerprint": inst.MetadataFingerprint,
		"items":       items,
	}, &op)
	if err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) SetMachineType(ctx context.Context, zone, name, machineType string) error {
	var op ComputeOperation
	err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/setMachineType", map[string]any{
		"machineType": fmt.Sprintf("zones/%s/machineTypes/%s", zone, machineType),
	}, &op)
	if err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) SetProvisioningModel(ctx context.Context, zone, name string, model ProvisioningModel) error {
	var op ComputeOperation
	payload := map[string]any{
		"provisioningModel": string(model),
		"preemptible":       model == ProvisioningSpot,
	}
	if model == ProvisioningSpot {
		payload["instanceTerminationAction"] = "STOP"
	}
	err := c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/setScheduling", payload, &op)
	if err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) ClaimStandby(ctx context.Context, zone, name, ownerUID, gatewayID, expectedLeaseToken string) (*VmDescription, error) {
	inst, err := c.Get(ctx, zone, name)
	if err != nil || inst == nil {
		return nil, err
	}
	curToken := inst.Metadata["octogee-standby-claim-token"]
	if expectedLeaseToken != "" && curToken != "" && curToken != expectedLeaseToken {
		return nil, fmt.Errorf("standby VM %s already claimed by another lease", name)
	}
	claimToken := expectedLeaseToken
	if claimToken == "" {
		claimToken = fmt.Sprintf("claim-%s-%d", ownerUID, time.Now().UnixMilli())
	}
	if err := c.SetMetadata(ctx, zone, name, map[string]string{
		"octogee-standby-claim-token": claimToken,
		"octogee-owner-uid":           ownerUID,
		"gateway-id":                  gatewayID,
	}); err != nil {
		return nil, err
	}
	return c.Get(ctx, zone, name)
}

func (c *GCEVmClient) PlaceAcrossZones(ctx context.Context, zones []string, opts VmCreateOpts, allowStandardFallback bool) (*VmDescription, error) {
	if len(zones) == 0 {
		return nil, errors.New("PlaceAcrossZones requires at least one zone")
	}
	models := []ProvisioningModel{opts.ProvisioningModel}
	if models[0] == "" {
		models[0] = ProvisioningSpot
	}
	if allowStandardFallback && models[0] == ProvisioningSpot {
		models = append(models, ProvisioningStandard)
	}
	var lastErr error
	for _, model := range models {
		for _, zone := range zones {
			attempt := opts
			attempt.Zone = zone
			attempt.ProvisioningModel = model
			vm, err := c.Create(ctx, attempt)
			if err == nil {
				return vm, nil
			}
			lastErr = err
			if !IsStockoutOrQuotaError(err) {
				return nil, err
			}
		}
	}
	return nil, lastErr
}

func (c *GCEVmClient) ReadImage(ctx context.Context, project, name string) (*BootImageConfig, error) {
	if project == "" {
		project = c.HTTP.ProjectID
	}
	var raw struct {
		Name        string `json:"name"`
		SelfLink    string `json:"selfLink"`
		Description string `json:"description"`
	}
	err := c.HTTP.doJSON(ctx, false, http.MethodGet, fmt.Sprintf("projects/%s/global/images/%s", url.PathEscape(project), url.PathEscape(name)), nil, &raw)
	if err != nil {
		if IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	return &BootImageConfig{
		Project:     project,
		Image:       raw.Name,
		SelfLink:    raw.SelfLink,
		Description: raw.Description,
	}, nil
}

func (c *GCEVmClient) ReadFamilyImage(ctx context.Context, project, family string) (*BootImageConfig, error) {
	if project == "" {
		project = c.HTTP.ProjectID
	}
	var raw struct {
		Name        string `json:"name"`
		SelfLink    string `json:"selfLink"`
		Description string `json:"description"`
	}
	err := c.HTTP.doJSON(ctx, false, http.MethodGet, fmt.Sprintf("projects/%s/global/images/family/%s", url.PathEscape(project), url.PathEscape(family)), nil, &raw)
	if err != nil {
		if IsNotFoundError(err) {
			return nil, nil
		}
		return nil, err
	}
	return &BootImageConfig{
		Project:     project,
		Family:      family,
		Image:       raw.Name,
		SelfLink:    raw.SelfLink,
		Description: raw.Description,
	}, nil
}

func (c *GCEVmClient) LastPreemptedAt(ctx context.Context, zone, name string) (*int64, error) {
	filter := fmt.Sprintf(`targetLink="%s" AND operationType="compute.instances.preempted"`, url.PathEscape(name))
	if zone == "" {
		return nil, nil
	}
	reqPath := fmt.Sprintf("projects/%s/zones/%s/operations?filter=%s&maxResults=1", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone), url.QueryEscape(filter))
	var resp struct {
		Items []struct {
			EndTime string `json:"endTime"`
		} `json:"items"`
	}
	if err := c.HTTP.doJSON(ctx, false, http.MethodGet, reqPath, nil, &resp); err != nil {
		return nil, err
	}
	if len(resp.Items) == 0 || resp.Items[0].EndTime == "" {
		return nil, nil
	}
	ts, err := time.Parse(time.RFC3339, resp.Items[0].EndTime)
	if err != nil {
		return nil, err
	}
	ms := ts.UnixMilli()
	return &ms, nil
}

func IsEphemeralComputeWriter(meta map[string]string) bool {
	if meta == nil {
		return false
	}
	var parsed map[string]any
	raw := meta["octogee-gateway-runtime"]
	if raw == "" {
		return false
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err != nil {
		return false
	}
	if flag, ok := parsed["ephemeralComputeWriter"].(bool); ok {
		return flag
	}
	return false
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
