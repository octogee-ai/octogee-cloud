package heldnativeoffline

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"syscall"
)

const SafeDefaultAgentID = "main"

var (
	sha256HexRe    = regexp.MustCompile(`^[a-f0-9]{64}$`)
	agentIDRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,127}$`)
	usernameRe     = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	projectIDRe    = regexp.MustCompile(`^[a-z0-9]+$`)
	stdSigFormatRe = regexp.MustCompile(`^[a-zA-Z0-9_-]{86}$`)
)

type OriginalVMIdentity struct {
	InstanceID string `json:"instanceId"`
	BootDiskID string `json:"bootDiskId"`
	HomeDiskID string `json:"homeDiskId"`
}

type MaintenanceVMIdentity struct {
	InstanceID      string `json:"instanceId"`
	BootDiskID      string `json:"bootDiskId"`
	BootID          string `json:"bootId"`
	AcceptedImageID string `json:"acceptedImageId"`
	CloneDiskID     string `json:"cloneDiskId"`
}

type OfflineNativeRecoveryIdentity struct {
	UID                   string                `json:"uid"`
	Slug                  string                `json:"slug"`
	OperationID           string                `json:"operationId"`
	SourceGatewayID       string                `json:"sourceGatewayId"`
	TargetGatewayID       string                `json:"targetGatewayId"`
	RequestID             string                `json:"requestId"`
	SourceEpoch           int64                 `json:"sourceEpoch"`
	SchedulerMigrationID  string                `json:"schedulerMigrationId"`
	ClaimStartedAt        int64                 `json:"claimStartedAt"`
	HoldGeneration        string                `json:"holdGeneration"`
	Original              OriginalVMIdentity    `json:"original"`
	Maintenance           MaintenanceVMIdentity `json:"maintenance"`
	ImmutableSnapshotID   string                `json:"immutableSnapshotId"`
	CleanFileSha256       string                `json:"cleanFileSha256"`
	OwnerAnchorSha256     string                `json:"ownerAnchorSha256"`
	OwnerStoreSha256      string                `json:"ownerStoreSha256"`
	DesiredSnapshotSha256 string                `json:"desiredSnapshotSha256"`
}

type ExpectedRecoveryIdentity struct {
	UID                   string                `json:"uid"`
	Slug                  string                `json:"slug"`
	OperationID           string                `json:"operationId"`
	SourceGatewayID       string                `json:"sourceGatewayId"`
	TargetGatewayID       string                `json:"targetGatewayId"`
	RequestID             string                `json:"requestId"`
	SourceEpoch           int64                 `json:"sourceEpoch"`
	SchedulerMigrationID  string                `json:"schedulerMigrationId"`
	HoldGeneration        string                `json:"holdGeneration"`
	Original              OriginalVMIdentity    `json:"original"`
	Maintenance           MaintenanceVMIdentity `json:"maintenance"`
	ImmutableSnapshotID   string                `json:"immutableSnapshotId"`
	CleanFileSha256       string                `json:"cleanFileSha256"`
	OwnerAnchorSha256     string                `json:"ownerAnchorSha256"`
	OwnerStoreSha256      string                `json:"ownerStoreSha256"`
	DesiredSnapshotSha256 string                `json:"desiredSnapshotSha256"`
}

func (e ExpectedRecoveryIdentity) WithClaimStartedAt(claimStartedAt int64) OfflineNativeRecoveryIdentity {
	return OfflineNativeRecoveryIdentity{
		UID:                   e.UID,
		Slug:                  e.Slug,
		OperationID:           e.OperationID,
		SourceGatewayID:       e.SourceGatewayID,
		TargetGatewayID:       e.TargetGatewayID,
		RequestID:             e.RequestID,
		SourceEpoch:           e.SourceEpoch,
		SchedulerMigrationID:  e.SchedulerMigrationID,
		ClaimStartedAt:        claimStartedAt,
		HoldGeneration:        e.HoldGeneration,
		Original:              e.Original,
		Maintenance:           e.Maintenance,
		ImmutableSnapshotID:   e.ImmutableSnapshotID,
		CleanFileSha256:       e.CleanFileSha256,
		OwnerAnchorSha256:     e.OwnerAnchorSha256,
		OwnerStoreSha256:      e.OwnerStoreSha256,
		DesiredSnapshotSha256: e.DesiredSnapshotSha256,
	}
}

type OfflineNativeRequest struct {
	Identity  OfflineNativeRecoveryIdentity `json:"identity"`
	Action    string                        `json:"action"`
	Nonce     string                        `json:"nonce"`
	ExpiresAt int64                         `json:"expiresAt"`
}

type OfflineNativeResult struct {
	Request           OfflineNativeRequest `json:"request"`
	Outcome           string               `json:"outcome"`
	FileSha256        string               `json:"fileSha256"`
	OwnerAnchorSha256 string               `json:"ownerAnchorSha256"`
}

type SignedEnvelope struct {
	Raw       string `json:"raw"`
	Signature string `json:"signature"`
}

type HeldNativeProjectionScope struct {
	UID            string `json:"uid"`
	Slug           string `json:"slug"`
	GatewayID      string `json:"gatewayId"`
	OperationID    string `json:"operationId"`
	RequestID      string `json:"requestId"`
	HoldGeneration string `json:"holdGeneration"`
}

type AnchorWitness struct {
	Path   string `json:"path"`
	Sha256 string `json:"sha256"`
}

type Enrollment struct {
	Version                int                      `json:"version"`
	MaintenanceUID         int                      `json:"maintenanceUid"`
	EarliestClaimStartedAt int64                    `json:"earliestClaimStartedAt"`
	Expected               ExpectedRecoveryIdentity `json:"expected"`
	CloneDevice            string                   `json:"cloneDevice"`
	OriginalConfig         string                   `json:"originalConfig"`
	OriginalOwnerAnchor    string                   `json:"originalOwnerAnchor"`
	AnchorWitnesses        []AnchorWitness          `json:"anchorWitnesses"`
	AgentIDs               []string                 `json:"agentIds"`
}

func sha256HexBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func normalizeKeyMaterial(raw string) string {
	value := strings.ReplaceAll(strings.TrimSpace(raw), `\n`, "\n")
	if strings.Contains(value, "-----BEGIN ") {
		return value
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.StdEncoding} {
		decoded, err := enc.DecodeString(value)
		if err == nil {
			s := strings.ReplaceAll(strings.TrimSpace(string(decoded)), `\n`, "\n")
			if strings.Contains(s, "-----BEGIN ") {
				return s
			}
		}
	}
	return value
}

func parseEd25519PublicKey(pemStr string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(normalizeKeyMaterial(pemStr)))
	if block == nil {
		return nil, errors.New("Held Native maintenance keys are not Ed25519")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, errors.New("Held Native maintenance keys are not Ed25519")
	}
	edPub, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("Held Native maintenance keys are not Ed25519")
	}
	return edPub, nil
}

func parseEd25519PrivateKey(pemStr string) (ed25519.PrivateKey, error) {
	block, _ := pem.Decode([]byte(normalizeKeyMaterial(pemStr)))
	if block == nil {
		return nil, errors.New("Held Native maintenance keys are not Ed25519")
	}
	priv, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, errors.New("Held Native maintenance keys are not Ed25519")
	}
	edPriv, ok := priv.(ed25519.PrivateKey)
	if !ok {
		return nil, errors.New("Held Native maintenance keys are not Ed25519")
	}
	return edPriv, nil
}

func SignFleetRequest(privateKeyPEM string, jobID string, rawBody string) (string, error) {
	priv, err := parseEd25519PrivateKey(privateKeyPEM)
	if err != nil {
		return "", err
	}
	payload := jobID + "\n" + rawBody
	sig := ed25519.Sign(priv, []byte(payload))
	return base64.RawURLEncoding.EncodeToString(sig), nil
}

func VerifyFleetRequest(publicKeyPEM string, jobID string, rawBody string, signature string) bool {
	if signature == "" {
		return false
	}
	pub, err := parseEd25519PublicKey(publicKeyPEM)
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	payload := jobID + "\n" + rawBody
	return ed25519.Verify(pub, []byte(payload), sig)
}

func offlineRequestPurpose(req OfflineNativeRequest, response bool) string {
	dir := "request"
	if response {
		dir = "result"
	}
	return fmt.Sprintf("held-native-offline-%s/%s/%s/%s@%s",
		dir, req.Action, req.Identity.Original.InstanceID, req.Identity.Maintenance.InstanceID, req.Identity.SourceGatewayID)
}

func VerifyOfflineNativeRequest(
	raw string,
	signature string,
	fleetPublicKey string,
	expected OfflineNativeRecoveryIdentity,
	nowMs int64,
) (OfflineNativeRequest, error) {
	if len(raw) > 8192 {
		return OfflineNativeRequest{}, errors.New("Held Native offline request exceeds its bounded scope")
	}
	var req OfflineNativeRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		return OfflineNativeRequest{}, errors.New("Held Native offline request has stale or mismatched authority")
	}
	if req.Identity != expected ||
		!sha256HexRe.MatchString(req.Identity.DesiredSnapshotSha256) ||
		(req.Action != "reconcile" && req.Action != "rollback") ||
		!sha256HexRe.MatchString(req.Nonce) ||
		req.ExpiresAt < nowMs || req.ExpiresAt > nowMs+120000 ||
		!VerifyFleetRequest(fleetPublicKey, offlineRequestPurpose(req, false), raw, signature) {
		return OfflineNativeRequest{}, errors.New("Held Native offline request has stale or mismatched authority")
	}
	return req, nil
}

func SignOfflineNativeResult(result OfflineNativeResult, maintenancePrivateKey string) (SignedEnvelope, error) {
	raw, err := json.Marshal(result)
	if err != nil {
		return SignedEnvelope{}, err
	}
	sig, err := SignFleetRequest(maintenancePrivateKey, offlineRequestPurpose(result.Request, true), string(raw))
	if err != nil {
		return SignedEnvelope{}, err
	}
	return SignedEnvelope{Raw: string(raw), Signature: sig}, nil
}

func ClonePath(cloneRoot string, rel string) (string, error) {
	if rel == "" {
		return "", errors.New("Invalid Held Native clone-relative file")
	}
	parts := strings.Split(rel, "/")
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", errors.New("Invalid Held Native clone-relative file")
		}
		for i := 0; i < len(part); i++ {
			c := part[i]
			valid := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-'
			if !valid {
				return "", errors.New("Invalid Held Native clone-relative file")
			}
		}
	}
	args := append([]string{cloneRoot}, parts...)
	return strings.Join(args, string(os.PathSeparator)), nil
}

func ValidateHeldNativeMaintenanceEnrollment(value Enrollment, uid int) error {
	if value.Version != 1 ||
		value.MaintenanceUID < 1000 ||
		value.MaintenanceUID != uid ||
		value.EarliestClaimStartedAt <= 0 ||
		value.Expected.Maintenance.InstanceID == "" ||
		!sha256HexRe.MatchString(value.Expected.DesiredSnapshotSha256) {
		return errors.New("Held Native maintenance enrollment is invalid")
	}
	if len(value.AgentIDs) == 0 || len(value.AnchorWitnesses) == 0 {
		return errors.New("Held Native offline enrollment has no exact roster and anchors")
	}
	seen := make(map[string]struct{}, len(value.AgentIDs))
	for _, id := range value.AgentIDs {
		if !agentIDRe.MatchString(id) {
			return errors.New("Held Native offline enrollment has no exact roster and anchors")
		}
		if _, dup := seen[id]; dup {
			return errors.New("Held Native offline enrollment has no exact roster and anchors")
		}
		seen[id] = struct{}{}
	}
	for _, anchor := range value.AnchorWitnesses {
		if _, err := ClonePath("/tmp", anchor.Path); err != nil {
			return err
		}
		if !sha256HexRe.MatchString(anchor.Sha256) {
			return errors.New("Held Native offline enrollment has no exact roster and anchors")
		}
	}
	return nil
}

func enrolledOwnerAgents(agentIDs []string) []string {
	var out []string
	for _, id := range agentIDs {
		if id != SafeDefaultAgentID {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func desiredPurpose(scope HeldNativeProjectionScope) string {
	return fmt.Sprintf("held-native-offline-desired/%s/%s@%s", scope.OperationID, scope.RequestID, scope.GatewayID)
}

func eligibleDesiredScope(scope HeldNativeProjectionScope, snapshot map[string]any) bool {
	sUID, _ := snapshot["uid"].(string)
	sSlug, _ := snapshot["slug"].(string)
	sGW, _ := snapshot["gatewayId"].(string)
	sStatus, _ := snapshot["status"].(string)
	sFenced, _ := snapshot["runtimeMutationFenced"].(bool)
	_, hasReset := snapshot["runtimeReset"]
	_, hasRestoreAuth := snapshot["restoreAuthority"]
	return scope.UID == sUID &&
		usernameRe.MatchString(scope.Slug) &&
		scope.Slug == sSlug &&
		scope.GatewayID == sGW &&
		scope.OperationID != "" &&
		sha256HexRe.MatchString(scope.RequestID) &&
		sha256HexRe.MatchString(scope.HoldGeneration) &&
		sStatus == "complete" &&
		sFenced &&
		!hasReset &&
		!hasRestoreAuth
}

func safeByotBase(snapshot map[string]any) error {
	sysCfg, _ := snapshot["systemConfig"].(map[string]any)
	byot, _ := sysCfg["byot"].(map[string]any)
	baseURL, _ := byot["baseUrl"].(string)
	if baseURL == "" {
		return nil
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return errors.New("Held Native broker projection has an unsafe model endpoint")
	}
	if (u.Scheme != "https" && u.Scheme != "http") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("Held Native broker projection has an unsafe model endpoint")
	}
	return nil
}

func ReadHeldNativeOfflineDesiredProjection(
	raw string,
	signature string,
	expectedSha256 string,
	scope HeldNativeProjectionScope,
	fleetPublicKey string,
	readRestoredCredential func(accountID string) (string, bool, error),
) (map[string]any, error) {
	if len(raw) > 128*1024 ||
		sha256HexBytes([]byte(raw)) != expectedSha256 ||
		!VerifyFleetRequest(fleetPublicKey, desiredPurpose(scope), raw, signature) {
		return nil, errors.New("Held Native desired projection does not match the signed maintenance request")
	}
	var desired struct {
		Version     int                       `json:"version"`
		Scope       HeldNativeProjectionScope `json:"scope"`
		Snapshot    map[string]any            `json:"snapshot"`
		Credentials []struct {
			AccountID string `json:"accountId"`
			Sha256    string `json:"sha256"`
		} `json:"credentials"`
	}
	if err := json.Unmarshal([]byte(raw), &desired); err != nil {
		return nil, errors.New("Held Native desired projection is not a credential-free fenced snapshot")
	}
	snapshot := desired.Snapshot
	if desired.Version != 1 ||
		snapshot == nil ||
		desired.Scope != scope ||
		!eligibleDesiredScope(scope, snapshot) ||
		desired.Credentials == nil {
		return nil, errors.New("Held Native desired projection is not a credential-free fenced snapshot")
	}
	if coachTok, exists := snapshot["coachToken"]; exists && coachTok != nil {
		return nil, errors.New("Held Native desired projection is not a credential-free fenced snapshot")
	}
	if rawPA, exists := snapshot["projectAgents"]; exists && rawPA != nil {
		paList, ok := rawPA.([]any)
		if !ok {
			return nil, errors.New("Held Native desired projection is not a credential-free fenced snapshot")
		}
		for _, item := range paList {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, errors.New("Held Native desired projection is not a credential-free fenced snapshot")
			}
			if tok, hasTok := m["token"]; hasTok && tok != nil {
				return nil, errors.New("Held Native desired projection is not a credential-free fenced snapshot")
			}
		}
	}
	if err := safeByotBase(snapshot); err != nil {
		return nil, err
	}

	slug, _ := snapshot["slug"].(string)
	allowed := map[string]bool{slug + "-coach": true}
	if rawPA, ok := snapshot["projectAgents"].([]any); ok {
		for _, item := range rawPA {
			m, _ := item.(map[string]any)
			pid, _ := m["projectId"].(string)
			if pid != "" {
				allowed[slug+"-proj-"+pid] = true
			}
		}
	}

	creds := make(map[string]string)
	for _, c := range desired.Credentials {
		if !allowed[c.AccountID] || creds[c.AccountID] != "" || !sha256HexRe.MatchString(c.Sha256) {
			return nil, errors.New("Held Native desired projection references an unauthorized credential")
		}
		tok, ok, err := readRestoredCredential(c.AccountID)
		if err != nil {
			return nil, err
		}
		if !ok || tok == "" || sha256HexBytes([]byte(tok)) != c.Sha256 {
			return nil, errors.New("Held Native restored credential does not match its broker projection")
		}
		creds[c.AccountID] = tok
	}

	coachToken := creds[slug+"-coach"]
	if coachToken == "" {
		return nil, errors.New("Held Native restored coach credential is unavailable")
	}
	snapshot["coachToken"] = coachToken
	if rawPA, ok := snapshot["projectAgents"].([]any); ok {
		for _, item := range rawPA {
			m, _ := item.(map[string]any)
			pid, _ := m["projectId"].(string)
			if tok := creds[slug+"-proj-"+pid]; tok != "" {
				m["token"] = tok
			} else {
				m["token"] = nil
			}
		}
	}
	return snapshot, nil
}

type ReadDesiredOptions struct {
	CleanCredential     string
	AliasCredential     string
	ReadReviewedDesired func() ([]byte, error)
}

func sameInode(aPath, bPath string) error {
	aInfo, err := os.Stat(aPath)
	if err != nil {
		return err
	}
	bInfo, err := os.Stat(bPath)
	if err != nil {
		return err
	}
	aSys, okA := aInfo.Sys().(*syscall.Stat_t)
	bSys, okB := bInfo.Sys().(*syscall.Stat_t)
	if !okA || !okB || aSys.Dev != bSys.Dev || aSys.Ino != bSys.Ino {
		return errors.New("Held Native projection credential reference is not the exact restored file")
	}
	return nil
}

type ProjectionPlan struct {
	Patch        map[string]any `json:"patch"`
	ReplacePaths []string       `json:"replacePaths"`
}

type ProjectionComposer func(config any) (ProjectionPlan, error)

func ReadVerifiedHeldNativeDesired(
	req OfflineNativeRequest,
	enrolledAgentIDs []string,
	publicKey string,
	opts ReadDesiredOptions,
	prepareProjection func(snapshot map[string]any) (ProjectionComposer, error),
) (ProjectionComposer, error) {
	desiredBytes, err := opts.ReadReviewedDesired()
	if err != nil {
		return nil, err
	}
	if err := sameInode(opts.CleanCredential, opts.AliasCredential); err != nil {
		return nil, err
	}
	var env SignedEnvelope
	if err := json.Unmarshal(desiredBytes, &env); err != nil {
		return nil, err
	}
	var cachedSecrets map[string]any
	var secretsLoaded bool
	id := req.Identity
	snapshot, err := ReadHeldNativeOfflineDesiredProjection(
		env.Raw,
		env.Signature,
		id.DesiredSnapshotSha256,
		HeldNativeProjectionScope{
			UID:            id.UID,
			Slug:           id.Slug,
			GatewayID:      id.SourceGatewayID,
			OperationID:    id.OperationID,
			RequestID:      id.RequestID,
			HoldGeneration: id.HoldGeneration,
		},
		publicKey,
		func(accountID string) (string, bool, error) {
			if !secretsLoaded {
				rawCreds, err := readStableFile(opts.CleanCredential, maxConfigBytes, false)
				if err != nil {
					return "", false, err
				}
				var parsed map[string]any
				if err := json.Unmarshal(rawCreds, &parsed); err != nil {
					return "", false, err
				}
				cachedSecrets = parsed
				secretsLoaded = true
			}
			v, ok := cachedSecrets[accountID].(string)
			return v, ok, nil
		},
	)
	if err != nil {
		return nil, err
	}

	rawAgentIDs, _ := snapshot["agentIds"].([]any)
	snapAgents := make([]string, 0, len(rawAgentIDs))
	for _, a := range rawAgentIDs {
		if s, ok := a.(string); ok {
			snapAgents = append(snapAgents, s)
		}
	}
	sort.Strings(snapAgents)
	if !reflect.DeepEqual(snapAgents, enrolledOwnerAgents(enrolledAgentIDs)) {
		return nil, errors.New("Held Native broker roster differs from the verified retained owner")
	}

	compose, err := prepareProjection(snapshot)
	if err != nil {
		return nil, err
	}
	return func(config any) (ProjectionPlan, error) {
		proj, err := compose(config)
		if err != nil {
			return ProjectionPlan{}, err
		}
		if err := AssertSupportedConfig(proj.Patch); err != nil {
			return ProjectionPlan{}, err
		}
		return proj, nil
	}, nil
}
