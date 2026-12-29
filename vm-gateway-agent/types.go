package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata"
)

const (
	GatewayDesktopNodeContainer = "desktop-node"
	GatewayDesktopRuntimeDir    = "/run/user/1000"
	GatewayHostDesktopAuthDir   = "/run/octogee-desktop-vnc"
	VMHomeCheckpointMaxBytes    = int64(4) * 1024 * 1024 * 1024
	VMHomeCheckpointContentType = "application/gzip"
	UserClaimFile               = "builder-claim.json"
	SurgeOpenClawSocketFile     = ".surge-openclaw-process-gate.sock"
	GatewayIDMaxLength          = 32
	OwnerUIDMaxLength           = 128
	UsernameMinLength           = 2
	UsernameMaxLength           = 24
	IANATimeZoneMaxLength       = 64
	DeskConfigDir               = ".config/octogee"
)

var (
	GatewayVmImageServices   = []string{"gateway", "gateway-edge"}
	VMHomeCheckpointNameRe   = regexp.MustCompile(`^\d{8}T\d{6}Z\.tar\.gz$`)
	builderSlugRe            = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)
	usernameRe               = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	imageRefRe               = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@-]*$`)
	digestRefRe              = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]*@sha256:[a-f0-9]{64}$`)
	sha256HexRe              = regexp.MustCompile(`^[a-f0-9]{64}$`)
	generationRe             = regexp.MustCompile(`^[1-9]\d*$`)
	currentPointIDRe         = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}-[a-f0-9]{32}$`)
	numericIDRe              = regexp.MustCompile(`^\d+$`)
	lookColorRe              = regexp.MustCompile(`^#[0-9a-f]{6}$`)
	ianaTimeZoneRe           = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_+-]*(/[A-Za-z0-9_+-]+)*$`)
	reservedUsernames        = map[string]bool{"town-square": true, "off-topic": true, "general": true, "coach": true, "admin": true, "proj": true, "community": true}
	reservedMattermostPrefix = []string{"admin", "api", "channel", "claim", "error", "files", "help", "landing", "login", "mfa", "oauth", "plug", "plugins", "post", "signup", "boards", "playbooks"}
)

type GatewayVmRuntimeMount struct {
	Volume    string  `json:"volume"`
	MountPath string  `json:"mountPath"`
	ReadOnly  bool    `json:"readOnly"`
	SubPath   *string `json:"subPath"`
}

type GatewayVmRuntimeContainer struct {
	Name    string                  `json:"name"`
	Image   string                  `json:"image"`
	Env     map[string]string       `json:"env"`
	Command *[]string               `json:"command"`
	Args    *[]string               `json:"args"`
	Mounts  []GatewayVmRuntimeMount `json:"mounts"`
}

type GatewayVmRuntimeVolume struct {
	Name     string `json:"name"`
	Kind     string `json:"kind"`
	Audience string `json:"audience,omitempty"`
}

type RuntimeUserIdentity struct {
	OwnerUID    string `json:"ownerUid"`
	BuilderSlug string `json:"builderSlug"`
	LeaseID     string `json:"leaseId,omitempty"`
	Generation  *int64 `json:"generation,omitempty"`
}

type GatewayVmHomeCheckpoint struct {
	Generation     *string `json:"generation,omitempty"`
	Coverage       *string `json:"coverage,omitempty"`
	WriterProtocol *int    `json:"writerProtocol,omitempty"`
	Name           string  `json:"name"`
	Size           int64   `json:"size"`
	SHA256         string  `json:"sha256"`
	InstanceID     *string `json:"instanceId"`
	CompletedAt    int64   `json:"completedAt"`
}

type GatewayVmKubernetes struct {
	APIHost string `json:"apiHost"`
	APIPort string `json:"apiPort"`
	CACert  string `json:"caCert"`
}

type GatewayVmRuntimeBundle struct {
	Version               string                      `json:"version"`
	GatewayID             string                      `json:"gatewayId"`
	BuilderIdentity       *RuntimeUserIdentity        `json:"builderIdentity,omitempty"`
	Namespace             *string                     `json:"namespace,omitempty"`
	ImageRepository       string                      `json:"imageRepository"`
	ImageTag              string                      `json:"imageTag"`
	Desktop               *string                     `json:"desktop,omitempty"`
	Init                  *GatewayVmRuntimeContainer  `json:"init"`
	Containers            []GatewayVmRuntimeContainer `json:"containers"`
	Volumes               []GatewayVmRuntimeVolume    `json:"volumes"`
	HostAliases           map[string]string           `json:"hostAliases"`
	Kubernetes            *GatewayVmKubernetes        `json:"kubernetes"`
	RenderedAt            int64                       `json:"renderedAt"`
	HomeRestoreCheckpoint *GatewayVmHomeCheckpoint    `json:"homeRestoreCheckpoint,omitempty"`
	OpenShell             *GatewayVmOpenShellConfig   `json:"openshell,omitempty"`
	OpenShellWithdrawal   bool                        `json:"openShellWithdrawal,omitempty"`
	AllowPasswordlessSudo bool                        `json:"allowPasswordlessSudo,omitempty"`
}

type HomeCheckpointSignal struct {
	RequestedAt    *int64 `json:"requestedAt"`
	CompletedAt    *int64 `json:"completedAt"`
	DeferScheduled bool   `json:"deferScheduled,omitempty"`
}

type GatewayVmRuntimeResponse struct {
	Bundle         GatewayVmRuntimeBundle `json:"bundle"`
	HomeCheckpoint HomeCheckpointSignal   `json:"homeCheckpoint"`
}

// GatewayVmDiskSample is the state disk, which holds the home. The boot
// fields are the root filesystem, where images are pulled.
type GatewayVmDiskSample struct {
	SizeBytes     int64 `json:"sizeBytes"`
	FreeBytes     int64 `json:"freeBytes"`
	BootSizeBytes int64 `json:"bootSizeBytes,omitempty"`
	BootFreeBytes int64 `json:"bootFreeBytes,omitempty"`
}

type GatewayVmContainerImage struct {
	Name           string   `json:"name"`
	ImageReference string   `json:"imageReference"`
	Digests        []string `json:"digests"`
	Running        bool     `json:"running"`
}

// Ready means convergence succeeded for this version. Availability is a
// separate capability: a host can withdraw OpenShell while its service is down.
type GatewayVmOpenShellSample struct {
	BundleVersion string `json:"bundleVersion"`
	Enabled       bool   `json:"enabled"`
	Available     bool   `json:"available"`
	Ready         bool   `json:"ready"`
}

// Failures counts consecutive init exits with this same error.
type GatewayVmInitFailure struct {
	BundleVersion string `json:"bundleVersion"`
	RenderedAt    int64  `json:"renderedAt"`
	Failures      int    `json:"failures"`
	Error         string `json:"error"`
	cause         string
}

type GatewayVmImageSample struct {
	OpenShell   *GatewayVmOpenShellSample `json:"openShell,omitempty"`
	InitFailure *GatewayVmInitFailure     `json:"initFailure,omitempty"`
	Agent       *GatewayVmContainerImage  `json:"agent,omitempty"`
	Containers  []GatewayVmContainerImage `json:"containers"`
}

type GatewayVmBootRecoverySample struct {
	CurrentPointID *string `json:"currentPointId"`
	RetainedPoints int     `json:"retainedPoints"`
	Ready          bool    `json:"ready"`
	BundleVersion  string  `json:"bundleVersion"`
	FreeBytes      int64   `json:"freeBytes"`
}

type GatewayVmRuntimeRequest struct {
	CheckScheduledHomeCheckpoint bool                         `json:"checkScheduledHomeCheckpoint,omitempty"`
	Disk                         *GatewayVmDiskSample         `json:"disk,omitempty"`
	Images                       *GatewayVmImageSample        `json:"images,omitempty"`
	Preempted                    bool                         `json:"preempted,omitempty"`
	BootRecovery                 *GatewayVmBootRecoverySample `json:"bootRecovery,omitempty"`
}

type FleetBrokerBlobSignedURL struct {
	Storage         string            `json:"storage,omitempty"`
	URL             string            `json:"url"`
	Method          string            `json:"method"`
	GCSPath         string            `json:"gcsPath"`
	ExpiresAt       string            `json:"expiresAt"`
	RequiredHeaders map[string]string `json:"requiredHeaders,omitempty"`
}

type FleetBrokerVmHomeCheckpointURL struct {
	Name   string                   `json:"name"`
	Upload FleetBrokerBlobSignedURL `json:"upload"`
}

type FleetBrokerVmHomeCheckpointCommit struct {
	Name        string `json:"name"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	CompletedAt int64  `json:"completedAt"`
}

type FleetBrokerVmHomeDownload struct {
	Name           string                   `json:"name"`
	Size           int64                    `json:"size"`
	SHA256         string                   `json:"sha256"`
	CompletedAt    int64                    `json:"completedAt"`
	Coverage       string                   `json:"coverage,omitempty"`
	WriterProtocol int                      `json:"writerProtocol,omitempty"`
	InstanceID     *string                  `json:"instanceId,omitempty"`
	Generation     string                   `json:"generation,omitempty"`
	Download       FleetBrokerBlobSignedURL `json:"download"`
}

type FleetBrokerVmHomePruneResult struct {
	Deleted int `json:"deleted"`
}

type AgentLook struct {
	Style string `json:"style"`
	Color string `json:"color"`
}

type FleetBrokerConfiguredUserDesk struct {
	BuilderName string    `json:"builderName"`
	AgentName   string    `json:"agentName"`
	Look        AgentLook `json:"look"`
	TimeZone    *string   `json:"timeZone"`
}

type UserClaimRecord struct {
	SchemaVersion    int     `json:"schemaVersion"`
	GatewayID        string  `json:"gatewayId"`
	OwnerUID         string  `json:"ownerUid"`
	BuilderSlug      string  `json:"builderSlug"`
	LeaseID          *string `json:"leaseId"`
	Generation       *int64  `json:"generation"`
	ClaimedAt        int64   `json:"claimedAt"`
	OverlayAppliedAt *int64  `json:"overlayAppliedAt"`
}

type SurgeOpenClawProcessGateState struct {
	Version           int                         `json:"version"`
	PodUID            string                      `json:"podUid"`
	Role              string                      `json:"role"`
	Mode              string                      `json:"mode"`
	Phase             string                      `json:"phase"`
	MigrationID       string                      `json:"migrationId,omitempty"`
	Slug              string                      `json:"slug,omitempty"`
	TargetPodUID      string                      `json:"targetPodUid,omitempty"`
	CompletionStarted *bool                       `json:"completionStarted,omitempty"`
	TerminalTarget    *SurgeOpenClawTerminalState `json:"terminalTarget,omitempty"`
}

type SurgeOpenClawTerminalState struct {
	MigrationID       string `json:"migrationId"`
	Slug              string `json:"slug"`
	TargetPodUID      string `json:"targetPodUid"`
	CompletionStarted *bool  `json:"completionStarted,omitempty"`
}

func IsGatewayVmDesktop(value string) bool {
	return value == "omarchy" || value == "x11"
}

func IsRuntimeUserIdentity(identity *RuntimeUserIdentity) bool {
	if identity == nil || identity.OwnerUID == "" || !builderSlugRe.MatchString(identity.BuilderSlug) {
		return false
	}
	if identity.LeaseID == "" && identity.Generation == nil {
		return true
	}
	return identity.LeaseID != "" && identity.Generation != nil && *identity.Generation > 0
}

func IsGatewayVmHomeCheckpoint(c *GatewayVmHomeCheckpoint) bool {
	if c == nil {
		return false
	}
	if !VMHomeCheckpointNameRe.MatchString(c.Name) {
		return false
	}
	if c.Size <= 0 || c.Size > VMHomeCheckpointMaxBytes {
		return false
	}
	if !sha256HexRe.MatchString(c.SHA256) {
		return false
	}
	if c.Coverage != nil && *c.Coverage != "builder-home-v2" {
		return false
	}
	if c.WriterProtocol != nil && *c.WriterProtocol != 2 && *c.WriterProtocol != 3 {
		return false
	}
	if c.Generation != nil && !generationRe.MatchString(*c.Generation) {
		return false
	}
	return true
}

func IsDisposableHomeCheckpoint(c *GatewayVmHomeCheckpoint) bool {
	return IsGatewayVmHomeCheckpoint(c) && c.Generation != nil && c.InstanceID != nil && *c.InstanceID != ""
}

func SameHomeCheckpoint(a, b *GatewayVmHomeCheckpoint) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Name == b.Name &&
		strPtrEq(a.Generation, b.Generation) &&
		a.Size == b.Size &&
		a.SHA256 == b.SHA256 &&
		strPtrEq(a.InstanceID, b.InstanceID) &&
		a.CompletedAt == b.CompletedAt &&
		strPtrEq(a.Coverage, b.Coverage) &&
		intPtrEq(a.WriterProtocol, b.WriterProtocol)
}

func strPtrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func intPtrEq(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func IsGatewayVmRuntimeBundle(b *GatewayVmRuntimeBundle) bool {
	if b == nil || b.Version == "" || b.GatewayID == "" {
		return false
	}
	if b.Desktop != nil && !IsGatewayVmDesktop(*b.Desktop) {
		return false
	}
	if len(b.Containers) == 0 || b.Volumes == nil {
		return false
	}
	if b.HostAliases == nil || b.Kubernetes == nil {
		return false
	}
	if b.BuilderIdentity != nil && !IsRuntimeUserIdentity(b.BuilderIdentity) {
		return false
	}
	if b.HomeRestoreCheckpoint != nil && !IsDisposableHomeCheckpoint(b.HomeRestoreCheckpoint) {
		return false
	}
	if b.OpenShell != nil && (b.OpenShellWithdrawal || ValidateOpenShellConfig(b.OpenShell) != nil) {
		return false
	}
	return true
}

func isValidVmContainerImage(c GatewayVmContainerImage) bool {
	if len(c.ImageReference) > 1024 {
		return false
	}
	if c.ImageReference == "" {
		if c.Running || c.Digests == nil || len(c.Digests) != 0 {
			return false
		}
	} else if !imageRefRe.MatchString(c.ImageReference) {
		return false
	}
	if c.Digests == nil || len(c.Digests) > 16 {
		return false
	}
	for _, d := range c.Digests {
		if len(d) > 1024 || !digestRefRe.MatchString(d) {
			return false
		}
	}
	return true
}

func IsGatewayVmImageSample(sample *GatewayVmImageSample) bool {
	if sample == nil || len(sample.Containers) != len(GatewayVmImageServices) {
		return false
	}
	seen := make(map[string]bool, len(sample.Containers))
	for _, c := range sample.Containers {
		validName := false
		for _, svc := range GatewayVmImageServices {
			if c.Name == svc {
				validName = true
				break
			}
		}
		if !validName || seen[c.Name] || !isValidVmContainerImage(c) {
			return false
		}
		seen[c.Name] = true
	}
	if sample.Agent != nil && (sample.Agent.Name != "agent" || !isValidVmContainerImage(*sample.Agent)) {
		return false
	}
	return len(seen) == len(GatewayVmImageServices)
}

func IsGatewayVmBootRecoverySample(r *GatewayVmBootRecoverySample) bool {
	if r == nil || r.BundleVersion == "" {
		return false
	}
	if r.RetainedPoints < 0 || r.RetainedPoints > 1000 || r.FreeBytes < 0 {
		return false
	}
	if r.CurrentPointID != nil && !currentPointIDRe.MatchString(*r.CurrentPointID) {
		return false
	}
	return true
}

func GatewayVmPodName(gatewayID, instanceID string) (string, error) {
	if !numericIDRe.MatchString(instanceID) {
		return "", fmt.Errorf("gatewayVmPodName: instance id must be numeric, got %s", instanceID)
	}
	return fmt.Sprintf("octogee-gateway-%s-vm-%s", gatewayID, instanceID), nil
}

func IsValidGatewayID(id string) bool {
	if len(id) == 0 || len(id) > GatewayIDMaxLength {
		return false
	}
	if !isGatewayIDEndpoint(id[0]) || !isGatewayIDEndpoint(id[len(id)-1]) {
		return false
	}
	for i := 1; i < len(id)-1; i++ {
		c := id[i]
		if !isGatewayIDEndpoint(c) && c != '-' {
			return false
		}
	}
	return true
}

func isGatewayIDEndpoint(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9')
}

func IsValidUsername(name string) bool {
	if len(name) < UsernameMinLength || len(name) > UsernameMaxLength {
		return false
	}
	if !usernameRe.MatchString(name) || reservedUsernames[name] {
		return false
	}
	for _, prefix := range reservedMattermostPrefix {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	for _, seg := range strings.Split(name, "-") {
		if reservedUsernames[seg] {
			return false
		}
	}
	return true
}

func IsUserOwnerUID(value string) bool {
	return len(value) > 0 && len(value) <= OwnerUIDMaxLength && strings.TrimSpace(value) == value && !strings.Contains(value, "/")
}

func ParseUserClaimRecord(raw []byte) *UserClaimRecord {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil || top == nil {
		return nil
	}
	var rec UserClaimRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil
	}
	if rec.SchemaVersion != 1 || !IsValidGatewayID(rec.GatewayID) {
		return nil
	}
	if !IsUserOwnerUID(rec.OwnerUID) || !IsValidUsername(rec.BuilderSlug) {
		return nil
	}
	if (rec.LeaseID == nil) != (rec.Generation == nil) {
		return nil
	}
	if rec.LeaseID != nil && *rec.LeaseID == "" {
		return nil
	}
	if rec.Generation != nil && *rec.Generation <= 0 {
		return nil
	}
	if rec.ClaimedAt <= 0 {
		return nil
	}
	if _, hasOverlay := top["overlayAppliedAt"]; !hasOverlay {
		return nil
	}
	if rec.OverlayAppliedAt != nil && *rec.OverlayAppliedAt <= 0 {
		return nil
	}
	return &rec
}

func UserClaimFromIdentity(gatewayID string, identity RuntimeUserIdentity, claimedAt int64) UserClaimRecord {
	var leaseID *string
	if identity.LeaseID != "" {
		v := identity.LeaseID
		leaseID = &v
	}
	var gen *int64
	if identity.Generation != nil {
		v := *identity.Generation
		gen = &v
	}
	return UserClaimRecord{
		SchemaVersion:    1,
		GatewayID:        gatewayID,
		OwnerUID:         identity.OwnerUID,
		BuilderSlug:      identity.BuilderSlug,
		LeaseID:          leaseID,
		Generation:       gen,
		ClaimedAt:        claimedAt,
		OverlayAppliedAt: nil,
	}
}

func ParseAgentLook(raw map[string]any) *AgentLook {
	if raw == nil {
		return nil
	}
	style, _ := raw["style"].(string)
	color, _ := raw["color"].(string)
	switch style {
	case "octo", "blob", "droplet", "ghost", "star", "kit":
	default:
		return nil
	}
	if !lookColorRe.MatchString(color) {
		return nil
	}
	return &AgentLook{Style: style, Color: color}
}

func ParseTimeZone(zone string) (string, bool) {
	if len(zone) == 0 || len(zone) > IANATimeZoneMaxLength || !ianaTimeZoneRe.MatchString(zone) {
		return "", false
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return "", false
	}
	return zone, true
}

func ParseDeskIdentity(raw map[string]any) *FleetBrokerConfiguredUserDesk {
	if raw == nil {
		return nil
	}
	builderName, okB := raw["builderName"].(string)
	agentName, okA := raw["agentName"].(string)
	lookMap, okL := raw["look"].(map[string]any)
	if !okB || !okA || !okL {
		return nil
	}
	look := ParseAgentLook(lookMap)
	if look == nil {
		return nil
	}
	tzVal, hasTZ := raw["timeZone"]
	var tz *string
	if hasTZ && tzVal != nil {
		tzStr, ok := tzVal.(string)
		if !ok {
			return nil
		}
		valid, ok := ParseTimeZone(tzStr)
		if !ok {
			return nil
		}
		tz = &valid
	}
	return &FleetBrokerConfiguredUserDesk{
		BuilderName: builderName,
		AgentName:   agentName,
		Look:        *look,
		TimeZone:    tz,
	}
}

const (
	svgInk        = "#333"
	svgBox        = "0 0 100 100"
	svgStarPoints = "50,10 61.8,35.8 90,38.6 69,58.2 75.4,86.6 50,72 24.6,86.6 31,58.2 10,38.6 38.2,35.8"
	octoViewBox   = "0 0 512 512"
	octoBodyPath  = "M150.25 19.97c-114.48-.574-139.972 184.95 20.563 212.124c-29.5.534-55.382 8.11-91.75 25.97C-19.2 306.313.665 462.966 100.874 446c34.48-5.838 51.21-50.325.875-65.375c16.515 29.61-27.968 47.1-41.906 1.938c-11.262-36.49 21.145-74.914 52.468-85c30.5-9.82 55.244-10.86 82.47-5.844c-36.585 34.247-56.547 80.465-42.376 123.624c44.522 135.595 192.146 82.52 162.844-6.72c-10.346-31.506-41.408-46.505-68-10.155c35.164-8.854 50.45 38.75 18.188 49.342c-26.355 8.655-60.212-13.527-66.032-41.343c-7.82-37.39 19.77-77.195 54.78-95.25c22.176 35.37 38.812 48.68 83.22 72.186c85.843 45.436 212.957-36.54 143.906-110.53c-22.626-24.244-54.574-30.02-67.5 13.124c30.188-20.09 60.748 26.8 33.875 47.563c-21.95 16.96-61.503 19.135-86.437 5.5c-30.797-16.842-53.79-37.798-70.188-66.532c57.07 13.69 119.584-1.065 143-45.342c45.72-86.45-7.046-152.467-59.125-153.375c-20.378-.356-40.654 9.237-54.875 31.5c-17.85 27.946-9.815 61.533 35.157 59.124c-29.11-21.628-1.9-63.623 26.717-45.343c23.378 14.932 22.494 51.88 9.75 77.28c-15.165 30.23-60.573 50.738-95.062 24.657c-3.008-5.71-5.563-11.683-7.78-17.843c8.99-6.49 14.874-17.028 14.874-28.875c0-17.772-13.252-32.64-30.345-35.218c-9.763-47.134-23.34-92.648-84.844-112.594c-13.64-4.424-26.437-6.472-38.28-6.53z"
)

func fmtNum(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

func fmtFixed2(v float64) string {
	s := strconv.FormatFloat(v, 'f', 2, 64)
	if strings.Contains(s, ".") {
		s = strings.TrimRight(s, "0")
		s = strings.TrimRight(s, ".")
	}
	return s
}

func svgEye(cx, cy, r float64) string {
	return `<g data-part="eye">` +
		`<circle cx="` + fmtNum(cx) + `" cy="` + fmtNum(cy) + `" r="` + fmtNum(r) + `" fill="#fff" stroke="` + svgInk + `" stroke-width="` + fmtFixed2(r*0.11) + `"/>` +
		`<g data-part="pupil"><circle cx="` + fmtFixed2(cx+r*0.27) + `" cy="` + fmtFixed2(cy-r*0.23) + `" r="` + fmtFixed2(r*0.5) + `" fill="#111"/>` +
		`<circle cx="` + fmtFixed2(cx+r*0.41) + `" cy="` + fmtFixed2(cy-r*0.36) + `" r="` + fmtFixed2(r*0.18) + `" fill="#fff"/></g>` +
		`</g>`
}

func svgMouthShape(kind string, x, y, w float64, stroke string, catSmile bool) string {
	line := func(d string) string {
		return `<path d="` + d + `" fill="none" stroke="` + svgInk + `" stroke-width="` + stroke + `" stroke-linecap="round"/>`
	}
	switch kind {
	case "smile":
		if catSmile {
			return line(`M` + fmtNum(x) + ` ` + fmtNum(y) + `Q` + fmtNum(x-w*0.9) + ` ` + fmtNum(y+w*1.1) + ` ` + fmtNum(x-w*1.7) + ` ` + fmtNum(y+w*0.4) +
				`M` + fmtNum(x) + ` ` + fmtNum(y) + `Q` + fmtNum(x+w*0.9) + ` ` + fmtNum(y+w*1.1) + ` ` + fmtNum(x+w*1.7) + ` ` + fmtNum(y+w*0.4))
		}
		return line(`M` + fmtNum(x-w) + ` ` + fmtNum(y) + `Q` + fmtNum(x) + ` ` + fmtNum(y+w*0.9) + ` ` + fmtNum(x+w) + ` ` + fmtNum(y))
	case "oh":
		return `<ellipse cx="` + fmtNum(x) + `" cy="` + fmtNum(y+w*0.5) + `" rx="` + fmtNum(w*0.6) + `" ry="` + fmtNum(w*0.78) + `" fill="` + svgInk + `"/>`
	case "hmm":
		return line(`M` + fmtNum(x-w*0.7) + ` ` + fmtNum(y+w*0.35) + `L` + fmtNum(x+w*0.7) + ` ` + fmtNum(y-w*0.15))
	case "line":
		return line(`M` + fmtNum(x-w*0.6) + ` ` + fmtNum(y+w*0.1) + `L` + fmtNum(x+w*0.6) + ` ` + fmtNum(y+w*0.1))
	case "grin":
		return `<path d="M` + fmtNum(x-w) + ` ` + fmtNum(y) + `Q` + fmtNum(x) + ` ` + fmtNum(y+w*1.5) + ` ` + fmtNum(x+w) + ` ` + fmtNum(y) + `Z" fill="` + svgInk + `"/>`
	default:
		return ""
	}
}

func svgMouth(x, y, w float64, rest string, catSmile bool) string {
	stroke := fmtFixed2(2.2 * w / 6)
	kinds := []string{"smile", "oh", "hmm", "line", "grin"}
	var b strings.Builder
	b.WriteString(`<g data-part="mouth" data-rest="` + rest + `">`)
	for _, kind := range kinds {
		b.WriteString(`<g data-mouth="` + kind + `"`)
		if kind != rest {
			b.WriteString(` display="none"`)
		}
		b.WriteString(`>`)
		b.WriteString(svgMouthShape(kind, x, y, w, stroke, catSmile))
		b.WriteString(`</g>`)
	}
	b.WriteString(`</g>`)
	return b.String()
}

func svgArms(color string, cy, inset float64) string {
	arm := func(side string, cx, tilt float64) string {
		return `<g data-part="arm-` + side + `"><ellipse cx="` + fmtNum(cx) + `" cy="` + fmtNum(cy) + `" rx="9" ry="5" transform="rotate(` + fmtNum(tilt) + ` ` + fmtNum(cx) + ` ` + fmtNum(cy) + `)" fill="` + color + `"/></g>`
	}
	return arm("l", inset, -28) + arm("r", 100-inset, 28)
}

func svgFigure(viewBox, arms, body, face string) string {
	return `<svg xmlns="http://www.w3.org/2000/svg" viewBox="` + viewBox + `">` +
		`<g data-part="body">` + body + `</g>` +
		arms +
		`<g data-part="face">` + face + `</g>` +
		`</svg>`
}

func CharacterSVG(look AgentLook) (string, error) {
	if !lookColorRe.MatchString(look.Color) {
		return "", fmt.Errorf("not a drawable agent look: %s %s", look.Style, look.Color)
	}
	color := look.Color
	switch look.Style {
	case "octo":
		circles := []string{
			`<circle cx="268" cy="157" r="22" fill="white" stroke="#333" stroke-width="2.5"></circle>`,
			`<circle cx="274" cy="152" r="11" fill="#111"></circle>`,
			`<circle cx="277" cy="149" r="4" fill="white"></circle>`,
			`<circle cx="203" cy="168" r="22" fill="white" stroke="#333" stroke-width="2.5"></circle>`,
			`<circle cx="209" cy="163" r="11" fill="#111"></circle>`,
			`<circle cx="212" cy="160" r="4" fill="white"></circle>`,
		}
		mascotEye := func(sclera, pupil, glint string) string {
			return `<g data-part="eye">` + sclera + `<g data-part="pupil">` + pupil + glint + `</g></g>`
		}
		face := mascotEye(circles[0], circles[1], circles[2]) +
			mascotEye(circles[3], circles[4], circles[5]) +
			`<g transform="rotate(-10 236 203)">` + svgMouth(236, 203, 13, "smile", false) + `</g>`
		return svgFigure(octoViewBox, "", `<path fill="`+color+`" d="`+octoBodyPath+`"/>`, face), nil
	case "blob":
		body := `<path fill="` + color + `" d="M50 14C74 14 88 32 86 56C84 78 70 90 50 90C30 90 16 78 14 56C12 32 26 14 50 14Z"/>` +
			`<ellipse cx="38" cy="90" rx="9" ry="4.5" fill="` + color + `"/><ellipse cx="62" cy="90" rx="9" ry="4.5" fill="` + color + `"/>`
		face := svgEye(39, 47, 9.5) + svgEye(61, 47, 9.5) + svgMouth(50, 63, 6, "smile", false)
		return svgFigure(svgBox, svgArms(color, 60, 13), body, face), nil
	case "droplet":
		body := `<path fill="` + color + `" d="M50 7C58 24 84 44 84 62C84 80 69 93 50 93C31 93 16 80 16 62C16 44 42 24 50 7Z"/>`
		face := svgEye(40, 60, 9) + svgEye(60, 60, 9) + svgMouth(50, 75, 5, "smile", false)
		return svgFigure(svgBox, svgArms(color, 68, 15), body, face), nil
	case "ghost":
		body := `<path fill="` + color + `" d="M50 10C72 10 84 26 84 48L84 86Q77 93 70 86Q63 79 56.5 86Q50 93 43.5 86Q37 79 30 86Q23 93 16 86L16 48C16 26 28 10 50 10Z"/>`
		face := svgEye(39, 44, 9.5) + svgEye(61, 44, 9.5) + svgMouth(50, 60, 6, "oh", false)
		return svgFigure(svgBox, svgArms(color, 56, 13), body, face), nil
	case "star":
		body := `<polygon points="` + svgStarPoints + `" fill="` + color + `" stroke="` + color + `" stroke-width="9" stroke-linejoin="round"/>`
		face := svgEye(41, 49, 7.5) + svgEye(59, 49, 7.5) + svgMouth(50, 61, 4.5, "smile", false)
		return svgFigure(svgBox, "", body, face), nil
	case "kit":
		arms := `<g data-part="arm-l"><ellipse cx="33" cy="88" rx="9" ry="5.5" fill="` + color + `"/></g>` +
			`<g data-part="arm-r"><ellipse cx="67" cy="88" rx="9" ry="5.5" fill="` + color + `"/></g>`
		body := `<path fill="` + color + `" stroke="` + color + `" stroke-width="5" stroke-linejoin="round" d="M22 36L25 12L44 26Z"/>` +
			`<path fill="` + color + `" stroke="` + color + `" stroke-width="5" stroke-linejoin="round" d="M78 36L75 12L56 26Z"/>` +
			`<ellipse cx="50" cy="56" rx="36" ry="31" fill="` + color + `"/>`
		face := svgEye(37, 53, 9) + svgEye(63, 53, 9) +
			`<path d="M47 64L53 64L50 67.5Z" fill="` + svgInk + `"/>` +
			svgMouth(50, 67.5, 4, "smile", true)
		return svgFigure(svgBox, arms, body, face), nil
	default:
		return "", fmt.Errorf("not a drawable agent look: %s", look.Style)
	}
}

func ParseSurgeOpenClawProcessGateState(raw []byte) (*SurgeOpenClawProcessGateState, error) {
	var state SurgeOpenClawProcessGateState
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, errors.New("surge OpenClaw process supervisor returned invalid JSON")
	}
	if state.Version != 1 {
		return nil, errors.New("surge OpenClaw process gate is malformed")
	}
	if err := requireGateString(state.PodUID, "podUid"); err != nil {
		return nil, err
	}
	switch state.Role {
	case "normal", "source", "target":
	default:
		return nil, errors.New("surge OpenClaw process gate has invalid role")
	}
	switch state.Mode {
	case "held", "permitted":
	default:
		return nil, errors.New("surge OpenClaw process gate has invalid mode")
	}
	switch state.Phase {
	case "held", "stopping", "completing", "cancelling", "starting", "running":
	default:
		return nil, errors.New("surge OpenClaw process gate has invalid phase")
	}
	if state.Mode == "held" && state.Phase == "running" {
		return nil, errors.New("held surge OpenClaw process gate cannot be running")
	}
	if state.Mode == "permitted" && (state.Phase == "held" || state.Phase == "stopping" || state.Phase == "completing" || state.Phase == "cancelling") {
		return nil, errors.New("permitted surge OpenClaw process gate has invalid phase")
	}
	if state.Role == "normal" && (state.MigrationID != "" || state.Slug != "" || state.TargetPodUID != "") {
		return nil, errors.New("normal surge OpenClaw process gate cannot name a migration")
	}
	if state.Role != "normal" && (state.MigrationID == "" || state.Slug == "" || state.TargetPodUID == "") {
		return nil, errors.New("migration surge OpenClaw process gate is missing migration identity")
	}
	if state.CompletionStarted != nil && state.Role != "target" {
		return nil, errors.New("surge OpenClaw process gate has invalid completion state")
	}
	if state.TerminalTarget != nil {
		if state.Role != "normal" {
			return nil, errors.New("surge OpenClaw process gate has invalid terminal target")
		}
		if err := requireGateString(state.TerminalTarget.MigrationID, "terminalTarget.migrationId"); err != nil {
			return nil, err
		}
		if err := requireGateString(state.TerminalTarget.Slug, "terminalTarget.slug"); err != nil {
			return nil, err
		}
		if err := requireGateString(state.TerminalTarget.TargetPodUID, "terminalTarget.targetPodUid"); err != nil {
			return nil, err
		}
	}
	return &state, nil
}

func requireGateString(v, name string) error {
	if strings.TrimSpace(v) == "" || len(v) > 512 {
		return fmt.Errorf("surge OpenClaw process gate has invalid %s", name)
	}
	return nil
}

func HoldNormalOpenClaw(ctx context.Context, openclawDir string, socketOverride ...string) error {
	sock := filepath.Join(openclawDir, SurgeOpenClawSocketFile)
	if len(socketOverride) > 0 && socketOverride[0] != "" {
		sock = socketOverride[0]
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(dialCtx, "unix", sock)
			},
		},
	}
	return holdNormalOpenClawWithClient(ctx, client)
}

func queryOpenClawProcessGateWithClient(ctx context.Context, client *http.Client, payload string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://unix/", bytes.NewReader([]byte(payload)))
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("content-type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, err
	}
	return body, resp.StatusCode, nil
}

func holdNormalOpenClawWithClient(ctx context.Context, client *http.Client) error {
	body, status, err := queryOpenClawProcessGateWithClient(ctx, client, `{"action":"hold-normal"}`)
	if err != nil {
		return err
	}
	if status != http.StatusOK {
		var errBody struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errBody) == nil && errBody.Error != "" {
			holdErr := errors.New(errBody.Error)
			if errBody.Error == "surge OpenClaw process gate is owned by a migration" {
				stBody, stCode, stErr := queryOpenClawProcessGateWithClient(ctx, client, `{"action":"status"}`)
				if stErr == nil && stCode == http.StatusOK {
					if state, parseErr := ParseSurgeOpenClawProcessGateState(stBody); parseErr == nil &&
						state.Role == "target" && state.Mode == "held" && state.Phase == "held" &&
						(state.CompletionStarted == nil || !*state.CompletionStarted) {
						return nil
					}
				}
			}
			return holdErr
		}
		return fmt.Errorf("surge OpenClaw process supervisor returned HTTP %d", status)
	}
	_, err = ParseSurgeOpenClawProcessGateState(body)
	return err
}

func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func marshalJSONIndentNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}
