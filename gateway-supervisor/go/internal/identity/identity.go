package identity

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/atomicfile"
)

const (
	UsernameMinLength    = 2
	UsernameMaxLength    = 24
	ProjectIDMinLength   = 1
	ProjectIDMaxLength   = 16
	GatewayIDMaxLength   = 32
	OwnerUIDMaxLength    = 128
	AgentIDPrefix        = "octogee-"
	AgentIDSuffix        = "-coach"
	ProjectDiscriminator = "proj"
	UserClaimFile        = "builder-claim.json"
	DefaultOpenClawDir   = "/home/node/.openclaw"
)

var (
	usernameRe  = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	projectIDRe = regexp.MustCompile(`^[a-z0-9]+$`)

	reservedUsernames = map[string]struct{}{
		"town-square": {},
		"off-topic":   {},
		"general":     {},
		"coach":       {},
		"admin":       {},
		"proj":        {},
		"community":   {},
	}

	reservedMattermostTeamPrefixes = []string{
		"admin",
		"api",
		"channel",
		"claim",
		"error",
		"files",
		"help",
		"landing",
		"login",
		"mfa",
		"oauth",
		"plug",
		"plugins",
		"post",
		"signup",
		"boards",
		"playbooks",
	}
)

func IsValidUsername(name string) bool {
	if len(name) < UsernameMinLength || len(name) > UsernameMaxLength {
		return false
	}
	if !usernameRe.MatchString(name) {
		return false
	}
	if _, ok := reservedUsernames[name]; ok {
		return false
	}
	for _, prefix := range reservedMattermostTeamPrefixes {
		if strings.HasPrefix(name, prefix) {
			return false
		}
	}
	for _, segment := range strings.Split(name, "-") {
		if _, ok := reservedUsernames[segment]; ok {
			return false
		}
	}
	return true
}

func IsValidProjectID(id string) bool {
	if len(id) < ProjectIDMinLength || len(id) > ProjectIDMaxLength {
		return false
	}
	return projectIDRe.MatchString(id)
}

type AgentKind string

const (
	AgentKindCoach   AgentKind = "coach"
	AgentKindProject AgentKind = "project"
	AgentKindUnknown AgentKind = "unknown"
)

type ParsedAgentID struct {
	Kind     AgentKind
	Username string
	Project  string
	ID       string
}

func ParseAgentID(id string) ParsedAgentID {
	unknown := ParsedAgentID{Kind: AgentKindUnknown, ID: id}
	if !strings.HasPrefix(id, AgentIDPrefix) || !strings.HasSuffix(id, AgentIDSuffix) {
		return unknown
	}
	body := id[len(AgentIDPrefix) : len(id)-len(AgentIDSuffix)]
	if body == "" {
		return unknown
	}
	marker := "-" + ProjectDiscriminator + "-"
	markerIdx := strings.Index(body, marker)
	if markerIdx == -1 {
		if IsValidUsername(body) {
			return ParsedAgentID{Kind: AgentKindCoach, Username: body}
		}
		return unknown
	}
	username := body[:markerIdx]
	project := body[markerIdx+len(marker):]
	if !IsValidUsername(username) || !IsValidProjectID(project) {
		return unknown
	}
	return ParsedAgentID{Kind: AgentKindProject, Username: username, Project: project}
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

func DualReadGatewayClassValue(value string) string {
	if value == "builder" {
		return "isolated"
	}
	return value
}

func IsIsolatedGatewayClassValue(value string) bool {
	return DualReadGatewayClassValue(value) == "isolated"
}

func IsUserOwnerUID(value string) bool {
	return len(value) > 0 && len(value) <= OwnerUIDMaxLength &&
		strings.TrimSpace(value) == value && !strings.Contains(value, "/")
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

const UserIdentityRoute = "/internal/fleet/builder-identity"

type UserIdentity struct {
	GatewayID                string
	State                    string
	Reason                   string
	OwnerUID                 string
	BuilderSlug              string
	LeaseID                  *string
	Generation               *int64
	BootMode                 string
	ActivationMigrationID    string
	RetiredTargetMigrationID string
}

type UserClaimError struct {
	Message string
}

func (e *UserClaimError) Error() string {
	return e.Message
}

func UserClaimPath(openclawDir string) string {
	return filepath.Join(openclawDir, UserClaimFile)
}

func parsePositiveSafeInt(v any) (int64, bool) {
	n, ok := v.(float64)
	if !ok || math.IsNaN(n) || math.IsInf(n, 0) {
		return 0, false
	}
	if n <= 0 || n != math.Trunc(n) || n > 9007199254740991 {
		return 0, false
	}
	return int64(n), true
}

func ParseUserClaimRecord(raw []byte) (*UserClaimRecord, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("invalid json")
	}
	sv, ok := parsePositiveSafeInt(m["schemaVersion"])
	if !ok || sv != 1 {
		return nil, errors.New("invalid schemaVersion")
	}
	gwID, ok := m["gatewayId"].(string)
	if !ok || !IsValidGatewayID(gwID) {
		return nil, errors.New("invalid gatewayId")
	}
	ownerUID, ok := m["ownerUid"].(string)
	if !ok || !IsUserOwnerUID(ownerUID) {
		return nil, errors.New("invalid ownerUid")
	}
	slug, ok := m["builderSlug"].(string)
	if !ok || !IsValidUsername(slug) {
		return nil, errors.New("invalid builderSlug")
	}

	var leaseID *string
	if v, exists := m["leaseId"]; exists && v != nil {
		s, ok := v.(string)
		if !ok || len(s) == 0 {
			return nil, errors.New("invalid leaseId")
		}
		leaseID = &s
	} else if !exists {
		return nil, errors.New("missing leaseId")
	}

	var generation *int64
	if v, exists := m["generation"]; exists && v != nil {
		g, ok := parsePositiveSafeInt(v)
		if !ok {
			return nil, errors.New("invalid generation")
		}
		generation = &g
	} else if !exists {
		return nil, errors.New("missing generation")
	}

	if (leaseID == nil) != (generation == nil) {
		return nil, errors.New("leaseId/generation mismatch")
	}

	claimedAt, ok := parsePositiveSafeInt(m["claimedAt"])
	if !ok {
		return nil, errors.New("invalid claimedAt")
	}

	var overlayAppliedAt *int64
	if v, exists := m["overlayAppliedAt"]; exists && v != nil {
		o, ok := parsePositiveSafeInt(v)
		if !ok {
			return nil, errors.New("invalid overlayAppliedAt")
		}
		overlayAppliedAt = &o
	} else if !exists {
		return nil, errors.New("missing overlayAppliedAt")
	}

	return &UserClaimRecord{
		SchemaVersion:    1,
		GatewayID:        gwID,
		OwnerUID:         ownerUID,
		BuilderSlug:      slug,
		LeaseID:          leaseID,
		Generation:       generation,
		ClaimedAt:        claimedAt,
		OverlayAppliedAt: overlayAppliedAt,
	}, nil
}

func ReadUserClaim(openclawDir string, gatewayID string) (*UserClaimRecord, error) {
	file := UserClaimPath(openclawDir)
	raw, err := os.ReadFile(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if gatewayID == "" {
		return nil, &UserClaimError{Message: "GATEWAY_ID is required to read the user claim"}
	}
	rec, err := ParseUserClaimRecord(raw)
	if err != nil {
		return nil, &UserClaimError{Message: fmt.Sprintf("User claim %s is malformed", file)}
	}
	if rec.GatewayID != gatewayID {
		return nil, &UserClaimError{Message: fmt.Sprintf("User claim %s belongs to gateway %s, not %s", file, rec.GatewayID, gatewayID)}
	}
	return rec, nil
}

func ReadUserClaimFromEnv(lookup func(string) string) (*UserClaimRecord, error) {
	openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
	if openclawDir == "" {
		openclawDir = DefaultOpenClawDir
	}
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	return ReadUserClaim(openclawDir, gatewayID)
}

func UserClaimSlug(lookup func(string) string) (string, error) {
	rec, err := ReadUserClaimFromEnv(lookup)
	if err != nil || rec == nil {
		return "", err
	}
	return rec.BuilderSlug, nil
}

func SameUserOwner(left, right *UserClaimRecord) bool {
	if left == nil || right == nil {
		return false
	}
	return left.GatewayID == right.GatewayID &&
		left.OwnerUID == right.OwnerUID &&
		left.BuilderSlug == right.BuilderSlug
}

func UserClaimFromIdentity(id UserIdentity, claimedAt int64) UserClaimRecord {
	return UserClaimRecord{
		SchemaVersion:    1,
		GatewayID:        id.GatewayID,
		OwnerUID:         id.OwnerUID,
		BuilderSlug:      id.BuilderSlug,
		LeaseID:          id.LeaseID,
		Generation:       id.Generation,
		ClaimedAt:        claimedAt,
		OverlayAppliedAt: nil,
	}
}

func validateClaimRecord(rec UserClaimRecord) (*UserClaimRecord, error) {
	raw, err := json.Marshal(rec)
	if err != nil {
		return nil, err
	}
	return ParseUserClaimRecord(raw)
}

func writeClaimAtomically(file string, rec UserClaimRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	raw = append(raw, '\n')
	return atomicfile.WriteFileStrictAtomically(file, raw, 0o600)
}

func WriteUserClaim(openclawDir string, record UserClaimRecord) (*UserClaimRecord, error) {
	file := UserClaimPath(openclawDir)
	raw, err := os.ReadFile(file)
	if err == nil {
		existing, parseErr := ParseUserClaimRecord(raw)
		if parseErr != nil {
			return nil, &UserClaimError{Message: fmt.Sprintf("User claim %s is malformed", file)}
		}
		if !SameUserOwner(existing, &record) {
			return nil, &UserClaimError{
				Message: fmt.Sprintf(
					"User claim %s already binds %s to %s; refusing to rebind it to %s/%s",
					file, existing.GatewayID, existing.BuilderSlug, record.GatewayID, record.BuilderSlug,
				),
			}
		}
		return existing, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	validated, err := validateClaimRecord(record)
	if err != nil {
		return nil, &UserClaimError{Message: fmt.Sprintf("refusing to write a malformed user claim to %s", file)}
	}
	if err := writeClaimAtomically(file, *validated); err != nil {
		return nil, err
	}
	return validated, nil
}

func MarkUserClaimOverlayApplied(openclawDir string, gatewayID string, appliedAt int64) (*UserClaimRecord, error) {
	existing, err := ReadUserClaim(openclawDir, gatewayID)
	if err != nil {
		return nil, err
	}
	if existing == nil {
		return nil, &UserClaimError{Message: fmt.Sprintf("gateway %s has no user claim to mark its overlay applied", gatewayID)}
	}
	if existing.OverlayAppliedAt != nil {
		return existing, nil
	}
	next := *existing
	next.OverlayAppliedAt = &appliedAt
	validated, err := validateClaimRecord(next)
	if err != nil {
		return nil, &UserClaimError{Message: fmt.Sprintf("refusing to write a malformed user claim for %s", gatewayID)}
	}
	if err := writeClaimAtomically(UserClaimPath(openclawDir), *validated); err != nil {
		return nil, err
	}
	return validated, nil
}

func ParseUserIdentity(raw any, expectedGatewayID string) (*UserIdentity, bool) {
	m, ok := raw.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	gwID, ok := m["gatewayId"].(string)
	if !ok || gwID != expectedGatewayID || !IsValidGatewayID(gwID) {
		return nil, false
	}
	state, _ := m["state"].(string)
	if state == "unavailable" {
		reason, _ := m["reason"].(string)
		switch reason {
		case "retired", "retiring", "not-builder":
			return &UserIdentity{
				GatewayID: gwID,
				State:     "unavailable",
				Reason:    reason,
			}, true
		default:
			return nil, false
		}
	}
	if state != "claimed" {
		return nil, false
	}
	ownerUID, ok := m["ownerUid"].(string)
	if !ok || !IsUserOwnerUID(ownerUID) {
		return nil, false
	}
	slug, ok := m["builderSlug"].(string)
	if !ok || !IsValidUsername(slug) {
		return nil, false
	}
	var leaseID *string
	if v, exists := m["leaseId"]; exists && v != nil {
		s, ok := v.(string)
		if !ok || len(s) == 0 {
			return nil, false
		}
		leaseID = &s
	} else if !exists {
		return nil, false
	}
	var generation *int64
	if v, exists := m["generation"]; exists && v != nil {
		g, ok := parsePositiveSafeInt(v)
		if !ok {
			return nil, false
		}
		generation = &g
	} else if !exists {
		return nil, false
	}
	if (leaseID == nil) != (generation == nil) {
		return nil, false
	}

	var bootMode string
	if v, exists := m["bootMode"]; exists && v != nil {
		bm, ok := v.(string)
		if !ok {
			return nil, false
		}
		switch bm {
		case "prelaunch", "normal", "activating", "durable-rebuild-held":
			bootMode = bm
		default:
			return nil, false
		}
	} else if exists && v == nil {
		return nil, false
	}
	var activationMigrationID string
	if bootMode == "activating" {
		mig, ok := m["activationMigrationId"].(string)
		if !ok || mig == "" {
			return nil, false
		}
		activationMigrationID = mig
	}

	retired, _ := m["retiredTargetMigrationId"].(string)
	return &UserIdentity{
		RetiredTargetMigrationID: retired,
		GatewayID:                gwID,
		State:                    "claimed",
		OwnerUID:                 ownerUID,
		BuilderSlug:              slug,
		LeaseID:                  leaseID,
		Generation:               generation,
		BootMode:                 bootMode,
		ActivationMigrationID:    activationMigrationID,
	}, true
}

func randomUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

func BeginWorkspaceIdentityBoot(env map[string]string) error {
	if !IsIsolatedGatewayClassValue(env["GATEWAY_CLASS"]) || env["OPENCLAW_CONTROL_IDENTITY"] != "per-user" {
		return nil
	}
	openclawDir := env["OPENCLAW_DIR"]
	gatewayID := env["GATEWAY_ID"]
	if openclawDir == "" || gatewayID == "" {
		return errors.New("Workspace identity initialization requires gateway and state directory")
	}
	bootID, err := randomUUIDv4()
	if err != nil {
		return err
	}
	if err := atomicfile.WriteFileStrictAtomically(filepath.Join(openclawDir, "workspace-identity-boot"), []byte(bootID), 0o600); err != nil {
		return err
	}
	if err := os.Remove(filepath.Join(openclawDir, "workspace-identity-ready")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func WorkspaceIdentityReady(lookup func(string) string) bool {
	if lookup == nil {
		lookup = os.Getenv
	}
	if !IsIsolatedGatewayClassValue(lookup("GATEWAY_CLASS")) || lookup("OPENCLAW_CONTROL_IDENTITY") != "per-user" {
		return true
	}
	openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	if openclawDir == "" || gatewayID == "" {
		return false
	}
	bootBytes, err := os.ReadFile(filepath.Join(openclawDir, "workspace-identity-boot"))
	if err != nil {
		return false
	}
	readyBytes, err := os.ReadFile(filepath.Join(openclawDir, "workspace-identity-ready"))
	if err != nil {
		return false
	}
	return string(bootBytes) == string(readyBytes)
}
