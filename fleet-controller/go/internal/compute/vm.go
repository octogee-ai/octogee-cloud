package compute

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
)

type ProvisioningModel string

const (
	ProvisioningStandard ProvisioningModel = "STANDARD"
	ProvisioningSpot     ProvisioningModel = "SPOT"
	DefaultBootDiskType                    = "pd-balanced"
)

type ServiceAccount struct {
	Email  string   `json:"email"`
	Scopes []string `json:"scopes"`
}

var requiredScopes = []string{"https://www.googleapis.com/auth/cloud-platform", "https://www.googleapis.com/auth/userinfo.email"}

func isZeroGSAServiceAccount(email string) bool {
	trimmed := strings.TrimSpace(email)
	return trimmed == "" || strings.EqualFold(trimmed, "none")
}

func (v *VmDescription) HasIdentity(email string) bool {
	if v == nil {
		return false
	}
	if isZeroGSAServiceAccount(email) {
		return len(v.ServiceAccounts) == 0
	}
	trimmed := strings.TrimSpace(email)
	if strings.EqualFold(trimmed, "default") {
		return false
	}
	for _, account := range v.ServiceAccounts {
		if account.Email == trimmed && slices.Contains(account.Scopes, requiredScopes[0]) && slices.Contains(account.Scopes, requiredScopes[1]) {
			return true
		}
	}
	return false
}

type VmDescription struct {
	ServiceAccounts []ServiceAccount    `json:"serviceAccounts"`
	Disks           []AttachedGuestDisk `json:"disks"`

	ID                  string            `json:"id"`
	Name                string            `json:"name"`
	Zone                string            `json:"zone"`
	Status              string            `json:"status"`
	MachineType         string            `json:"machineType"`
	ProvisioningModel   ProvisioningModel `json:"provisioningModel"`
	InternalIP          string            `json:"internalIp"`
	ExternalIP          string            `json:"externalIp,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
	LabelFingerprint    string            `json:"labelFingerprint,omitempty"`
	Metadata            map[string]string `json:"metadata,omitempty"`
	MetadataFingerprint string            `json:"metadataFingerprint,omitempty"`
	LastStartTimestamp  string            `json:"lastStartTimestamp,omitempty"`
	CreationTimestamp   string            `json:"creationTimestamp,omitempty"`
	SelfLink            string            `json:"selfLink,omitempty"`
}

type VmCreateOpts struct {
	Name                  string
	Zone                  string
	MachineType           string
	ProvisioningModel     ProvisioningModel
	BootImage             string
	BootDiskSizeGiB       int
	BootDiskType          string
	HomeDiskSource        string
	HomeDiskSizeGiB       int
	Network               string
	Subnetwork            string
	ServiceAccount        string
	ServiceAccountEmail   string
	DisableServiceAccount bool
	Tags                  []string
	Labels                map[string]string
	Metadata              map[string]string
	GuestAgentImage       string
	GatewayRuntimeRaw     string
}

type BootImageConfig struct {
	HomeAdmission bool
	RestoreGate   bool
	Deprecated    bool
	ID            string `json:"id"`
	Status        string `json:"status"`
	Project       string `json:"project,omitempty"`
	Family        string `json:"family,omitempty"`
	Image         string `json:"image,omitempty"`
	SelfLink      string `json:"selfLink,omitempty"`
	Description   string `json:"description,omitempty"`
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
	// Claim serializes lifecycle requests with the orphan sweeper. Release
	// once GCE accepts the operation so polling never holds a DB connection.
	Claim func(context.Context, string, string, string, func(context.Context) error) error
}

func (c *GCEVmClient) submit(ctx context.Context, zone, name string, send func(context.Context) error) error {
	if c.Claim == nil {
		return send(ctx)
	}
	return c.Claim(ctx, c.HTTP.ProjectID, zone, name, send)
}

func NewGCEVmClient(httpClient *ComputeHTTPClient) *GCEVmClient {
	return &GCEVmClient{HTTP: httpClient}
}

type rawGCEInstance struct {
	ServiceAccounts    []ServiceAccount    `json:"serviceAccounts"`
	Disks              []AttachedGuestDisk `json:"disks"`
	ID                 string              `json:"id"`
	Name               string              `json:"name"`
	Zone               string              `json:"zone"`
	Status             string              `json:"status"`
	MachineType        string              `json:"machineType"`
	LastStartTimestamp string              `json:"lastStartTimestamp"`
	CreationTimestamp  string              `json:"creationTimestamp"`
	SelfLink           string              `json:"selfLink"`
	Labels             map[string]string   `json:"labels"`
	LabelFingerprint   string              `json:"labelFingerprint"`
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
		ServiceAccounts: r.ServiceAccounts, Disks: r.Disks,
		ID:                  r.ID,
		Name:                r.Name,
		Zone:                zone,
		Status:              r.Status,
		MachineType:         path.Base(r.MachineType),
		ProvisioningModel:   model,
		InternalIP:          internalIP,
		ExternalIP:          externalIP,
		Labels:              r.Labels,
		LabelFingerprint:    r.LabelFingerprint,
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
			parts = append(parts, fmt.Sprintf("(labels.%s = %q)", k, v))
		}
		slices.Sort(parts)
		reqPath += "?filter=" + url.QueryEscape(strings.Join(parts, " AND "))
	}
	var out []VmDescription
	seen := map[string]bool{}
	for page := ""; ; {
		if seen[page] {
			return nil, errors.New("repeated Compute inventory page")
		}
		seen[page] = true
		endpoint := reqPath
		if page != "" {
			sep := "?"
			if strings.Contains(endpoint, "?") {
				sep = "&"
			}
			endpoint += sep + "pageToken=" + url.QueryEscape(page)
		}
		if zone != "" {
			var resp struct {
				Items         []rawGCEInstance
				NextPageToken string
			}
			if err := c.HTTP.doJSON(ctx, false, http.MethodGet, endpoint, nil, &resp); err != nil {
				return nil, err
			}
			for _, item := range resp.Items {
				out = append(out, *item.toDescription(zone))
			}
			page = resp.NextPageToken
		} else {
			var resp struct {
				Items map[string]struct {
					Instances []rawGCEInstance
					Warning   *struct{ Code string }
				}
				NextPageToken string
				Unreachables  []string
			}
			if err := c.HTTP.doJSON(ctx, false, http.MethodGet, endpoint, nil, &resp); err != nil {
				return nil, err
			}
			if len(resp.Unreachables) > 0 {
				return nil, errors.New("incomplete Compute inventory")
			}
			for scope, group := range resp.Items {
				if group.Warning != nil && group.Warning.Code != "NO_RESULTS_ON_PAGE" {
					return nil, errors.New("incomplete zonal inventory")
				}
				for _, item := range group.Instances {
					out = append(out, *item.toDescription(strings.TrimPrefix(scope, "zones/")))
				}
			}
			page = resp.NextPageToken
		}
		if page == "" {
			return out, nil
		}
	}
}

func (c *GCEVmClient) Create(ctx context.Context, opts VmCreateOpts) (*VmDescription, error) {
	if opts.Zone == "" || opts.Name == "" || opts.MachineType == "" {
		return nil, errors.New("VM create requires name, zone, and machineType")
	}
	model := opts.ProvisioningModel
	if model == "" {
		model = ProvisioningStandard
	}
	mergedMeta := make(map[string]string)
	for k, v := range opts.Metadata {
		mergedMeta[k] = v
	}
	mergedMeta["block-project-ssh-keys"] = "true"
	if opts.GuestAgentImage != "" {
		mergedMeta["octogee-guest-agent-image"] = opts.GuestAgentImage
	}
	if opts.GatewayRuntimeRaw != "" {
		mergedMeta["octogee-gateway-runtime"] = opts.GatewayRuntimeRaw
	}
	metaItems := make([]map[string]string, 0, len(mergedMeta))
	for k, v := range mergedMeta {
		metaItems = append(metaItems, map[string]string{"key": k, "value": v})
	}
	bootDiskType := opts.BootDiskType
	bootDiskSizeGiB := maxInt(opts.BootDiskSizeGiB, 30)
	if bootDiskType == "" {
		bootDiskType = DefaultBootDiskType
	} else {
		if bootDiskType != "pd-ssd" && bootDiskType != "pd-balanced" || opts.BootDiskSizeGiB < 1 {
			return nil, errors.New("invalid VM boot disk")
		}
		bootDiskSizeGiB = opts.BootDiskSizeGiB
	}
	disks := []map[string]any{
		{
			"boot":       true,
			"autoDelete": true,
			"initializeParams": map[string]any{
				"sourceImage": opts.BootImage,
				"diskSizeGb":  strconv.Itoa(bootDiskSizeGiB),
				"diskType":    "zones/" + opts.Zone + "/diskTypes/" + bootDiskType,
			},
		},
	}
	if opts.HomeDiskSource != "" {
		disks = append(disks, map[string]any{
			"boot":       false,
			"autoDelete": false,
			"deviceName": "octogee-home",
			"source":     opts.HomeDiskSource, "mode": "READ_WRITE",
		})
	} else if opts.HomeDiskSizeGiB > 0 {
		owner := opts.Labels["octogee-owner-uid"]
		if owner == "" || opts.HomeDiskSizeGiB < 10 {
			return nil, errors.New("new VM home requires owner label and capacity")
		}
		disks = append(disks, map[string]any{
			"boot":       false,
			"autoDelete": false,
			"deviceName": "octogee-home",
			"initializeParams": map[string]any{
				"diskSizeGb": strconv.Itoa(opts.HomeDiskSizeGiB), "diskName": opts.Name + "-home", "labels": map[string]string{"octogee-owner-uid": owner, "octogee-storage": "customer-home"},
				"diskType": fmt.Sprintf("projects/%s/zones/%s/diskTypes/pd-balanced", c.HTTP.ProjectID, opts.Zone),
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
	scheduling := map[string]any{"provisioningModel": string(model), "automaticRestart": true, "onHostMaintenance": "MIGRATE"}
	if model == ProvisioningSpot {
		scheduling["automaticRestart"], scheduling["onHostMaintenance"] = false, "TERMINATE"
		scheduling["instanceTerminationAction"] = "STOP"
	}
	payload := map[string]any{
		"name":              opts.Name,
		"machineType":       fmt.Sprintf("zones/%s/machineTypes/%s", opts.Zone, opts.MachineType),
		"disks":             disks,
		"networkInterfaces": []map[string]any{netIface},
		"labels":            opts.Labels,
		"metadata":          map[string]any{"items": metaItems},
		// octogee-computer uses an unsigned Omarchy/Arch UEFI bootloader (UEFI_COMPATIBLE
		// without Secure Boot signing); enabling Secure Boot causes GCE UEFI firmware to
		// reject boot with Status: Security Violation. Keep vTPM and Integrity Monitoring on.
		"scheduling": scheduling, "shieldedInstanceConfig": map[string]bool{"enableSecureBoot": false, "enableVtpm": true, "enableIntegrityMonitoring": true},
	}
	if len(opts.Tags) > 0 {
		payload["tags"] = map[string]any{"items": opts.Tags}
	}
	if !opts.DisableServiceAccount {
		saEmail := strings.TrimSpace(opts.ServiceAccount)
		if saEmail == "" {
			saEmail = strings.TrimSpace(opts.ServiceAccountEmail)
		}
		if strings.EqualFold(saEmail, "default") {
			return nil, errors.New("default Compute Engine service account is forbidden")
		}
		if !isZeroGSAServiceAccount(saEmail) {
			payload["serviceAccounts"] = []map[string]any{{
				"email":  saEmail,
				"scopes": requiredScopes,
			}}
		}
	}
	var op ComputeOperation
	if err := c.submit(ctx, opts.Zone, opts.Name, func(ctx context.Context) error {
		return c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(opts.Zone, ""), payload, &op)
	}); err != nil {
		return nil, err
	}
	if err := c.HTTP.WaitZoneOperation(ctx, false, opts.Zone, op.Name); err != nil {
		return nil, err
	}
	return c.Get(ctx, opts.Zone, opts.Name)
}

func (c *GCEVmClient) Start(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	if err := c.submit(ctx, zone, name, func(ctx context.Context) error {
		return c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/start", nil, &op)
	}); err != nil {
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
	if err := c.submit(ctx, zone, name, func(ctx context.Context) error {
		return c.HTTP.doJSON(ctx, false, http.MethodPost, c.instancePath(zone, name)+"/resume", nil, &op)
	}); err != nil {
		return err
	}
	return c.HTTP.WaitZoneOperation(ctx, false, zone, op.Name)
}

func (c *GCEVmClient) Delete(ctx context.Context, zone, name string) error {
	var op ComputeOperation
	err := c.submit(ctx, zone, name, func(ctx context.Context) error {
		return c.HTTP.doJSON(ctx, false, http.MethodDelete, c.instancePath(zone, name), nil, &op)
	})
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
	return c.updateMetadata(ctx, zone, name, inst, updates)
}
func (c *GCEVmClient) PublishGuestImage(ctx context.Context, expected VmDescription, gatewayID, owner, image string) error {
	inst, err := c.Get(ctx, expected.Zone, expected.Name)
	if err != nil {
		return err
	}
	if inst == nil || expected.ID == "" || inst.ID != expected.ID || inst.Status != "RUNNING" || inst.Metadata["gateway-id"] != gatewayID || inst.Metadata["octogee-owner-uid"] != owner || expected.MetadataFingerprint == "" || inst.MetadataFingerprint != expected.MetadataFingerprint || image == "" {
		return fmt.Errorf("guest image publication lost VM ownership")
	}
	return c.updateMetadata(ctx, expected.Zone, expected.Name, inst, map[string]string{"gateway-image": image})
}
func (c *GCEVmClient) updateMetadata(ctx context.Context, zone, name string, inst *VmDescription, updates map[string]string) error {
	var err error
	merged := make(map[string]string, max(len(inst.Metadata), len(updates)))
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
	if curOwner := inst.Metadata["octogee-owner-uid"]; curOwner != "" && curOwner != ownerUID {
		return nil, fmt.Errorf("standby VM %s already owned by another user", name)
	}
	curToken := inst.Metadata["octogee-standby-claim-token"]
	if expectedLeaseToken != "" && curToken != "" && curToken != expectedLeaseToken {
		return nil, fmt.Errorf("standby VM %s already claimed by another lease", name)
	}
	claimToken := expectedLeaseToken
	if claimToken == "" {
		claimToken = fmt.Sprintf("claim-%s-%d", ownerUID, time.Now().UnixMilli())
	}
	if err := c.updateMetadata(ctx, zone, name, inst, map[string]string{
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
	return c.readImage(ctx, project, url.PathEscape(name), "")
}
func (c *GCEVmClient) ReadFamilyImage(ctx context.Context, project, family string) (*BootImageConfig, error) {
	return c.readImage(ctx, project, "family/"+url.PathEscape(family), family)
}
func (c *GCEVmClient) readImage(ctx context.Context, project, selector, family string) (*BootImageConfig, error) {
	if project == "" {
		project = c.HTTP.ProjectID
	}
	var raw struct {
		Name, ID, Status, SelfLink, Description string
		Labels                                  map[string]string
		Deprecated                              struct{ State string }
	}
	err := c.HTTP.doJSON(ctx, false, http.MethodGet, fmt.Sprintf("projects/%s/global/images/%s", url.PathEscape(project), selector), nil, &raw)
	if IsNotFoundError(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &BootImageConfig{Project: project, Family: family, Image: raw.Name, ID: raw.ID, Status: raw.Status, SelfLink: raw.SelfLink, Description: raw.Description, HomeAdmission: raw.Labels["home-admission"] == "retained-v1", RestoreGate: raw.Labels["home-restore"] == "gated-v1", Deprecated: raw.Deprecated.State != "" && raw.Deprecated.State != "ACTIVE"}, nil
}

func (c *GCEVmClient) LastPreemptedAt(ctx context.Context, zone, name string) (*int64, error) {
	if zone == "" || name == "" {
		return nil, nil
	}
	base := fmt.Sprintf("projects/%s/zones/%s/operations", url.PathEscape(c.HTTP.ProjectID), url.PathEscape(zone))
	q := url.Values{"filter": {`operationType = "compute.instances.preempted"`}}
	var latest *int64
	seen := map[string]bool{}
	for {
		var resp struct {
			Items []struct {
				TargetLink string `json:"targetLink"`
				InsertTime string `json:"insertTime"`
			} `json:"items"`
			Next string `json:"nextPageToken"`
		}
		if err := c.HTTP.doJSON(ctx, false, http.MethodGet, base+"?"+q.Encode(), nil, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.Items {
			if !strings.HasSuffix(item.TargetLink, "/instances/"+name) {
				continue
			}
			ts, err := time.Parse(time.RFC3339Nano, item.InsertTime)
			if err != nil {
				continue
			}
			ms := ts.UnixMilli()
			if latest == nil || *latest < ms {
				latest = &ms
			}
		}
		if resp.Next == "" {
			return latest, nil
		}
		if seen[resp.Next] {
			return nil, errors.New("repeated Compute operation page")
		}
		seen[resp.Next] = true
		q.Set("pageToken", resp.Next)
	}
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
