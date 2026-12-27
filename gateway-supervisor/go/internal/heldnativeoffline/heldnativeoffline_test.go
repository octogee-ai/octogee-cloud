package heldnativeoffline

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testEd25519KeyPairPEM(t *testing.T) (pubPEM string, privPEM string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	privDER, err := x509.MarshalPKCS8PrivateKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	privPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: privDER}))
	return pubPEM, privPEM
}

func testRecoveryIdentity(desiredSha, cleanSha, anchorSha string) ExpectedRecoveryIdentity {
	return ExpectedRecoveryIdentity{
		UID:                   "uid-owner",
		Slug:                  "owner",
		OperationID:           "return-owner",
		SourceGatewayID:       "builder-owner",
		TargetGatewayID:       "shared",
		RequestID:             strings.Repeat("a", 64),
		SourceEpoch:           1,
		SchedulerMigrationID:  "scheduler",
		HoldGeneration:        strings.Repeat("b", 64),
		Original:              OriginalVMIdentity{InstanceID: "1", BootDiskID: "2", HomeDiskID: "3"},
		Maintenance:           MaintenanceVMIdentity{InstanceID: "4", BootDiskID: "5", BootID: "336053f2-c076-4202-9851-d713bce658a3", AcceptedImageID: "6", CloneDiskID: "7"},
		ImmutableSnapshotID:   "8",
		CleanFileSha256:       cleanSha,
		OwnerAnchorSha256:     anchorSha,
		OwnerStoreSha256:      strings.Repeat("e", 64),
		DesiredSnapshotSha256: desiredSha,
	}
}

func signDesiredFixture(t *testing.T, privPEM string, scope HeldNativeProjectionScope, coachToken string) (SignedEnvelope, string) {
	t.Helper()
	desiredObj := map[string]any{
		"version": 1,
		"scope":   scope,
		"snapshot": map[string]any{
			"uid":                   scope.UID,
			"slug":                  scope.Slug,
			"gatewayId":             scope.GatewayID,
			"status":                "complete",
			"runtimeMutationFenced": true,
			"coachToken":            nil,
			"agentIds":              []string{"octogee-owner-coach"},
			"channels":              []any{},
			"projects":              []any{},
		},
		"credentials": []map[string]string{
			{"accountId": "owner-coach", "sha256": sha256HexBytes([]byte(coachToken))},
		},
	}
	raw, err := json.Marshal(desiredObj)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := SignFleetRequest(privPEM, desiredPurpose(scope), string(raw))
	if err != nil {
		t.Fatal(err)
	}
	return SignedEnvelope{Raw: string(raw), Signature: sig}, sha256HexBytes(raw)
}

func TestValidateEnrollmentAndDesiredInode(t *testing.T) {
	pubPEM, privPEM := testEd25519KeyPairPEM(t)
	scope := HeldNativeProjectionScope{
		UID:            "uid-owner",
		Slug:           "owner",
		GatewayID:      "builder-owner",
		OperationID:    "return-owner",
		RequestID:      strings.Repeat("a", 64),
		HoldGeneration: strings.Repeat("b", 64),
	}
	desiredEnv, desiredSha := signDesiredFixture(t, privPEM, scope, "private-fixture-token")
	desiredJSON, _ := json.Marshal(desiredEnv)

	expected := testRecoveryIdentity(desiredSha, strings.Repeat("c", 64), strings.Repeat("d", 64))
	enrollment := Enrollment{
		Version:                1,
		MaintenanceUID:         1000,
		EarliestClaimStartedAt: 10,
		Expected:               expected,
		CloneDevice:            "fixture-disk",
		OriginalConfig:         ".openclaw/openclaw.json",
		OriginalOwnerAnchor:    ".openclaw/owner.md",
		AnchorWitnesses:        []AnchorWitness{{Path: ".openclaw/owner.md", Sha256: strings.Repeat("0", 64)}},
		AgentIDs:               []string{"octogee-owner-coach"},
	}

	if err := ValidateHeldNativeMaintenanceEnrollment(enrollment, 1000); err != nil {
		t.Fatalf("unexpected validation error: %v", err)
	}
	if err := ValidateHeldNativeMaintenanceEnrollment(enrollment, 1002); err == nil || !strings.Contains(err.Error(), "enrollment is invalid") {
		t.Fatalf("expected UID mismatch error, got %v", err)
	}
	rootEnroll := enrollment
	rootEnroll.MaintenanceUID = 0
	if err := ValidateHeldNativeMaintenanceEnrollment(rootEnroll, 0); err == nil || !strings.Contains(err.Error(), "enrollment is invalid") {
		t.Fatalf("expected root refusal, got %v", err)
	}
	badAnchor := enrollment
	badAnchor.AnchorWitnesses = []AnchorWitness{{Path: "../foreign", Sha256: strings.Repeat("0", 64)}}
	if err := ValidateHeldNativeMaintenanceEnrollment(badAnchor, 1000); err == nil || !strings.Contains(err.Error(), "clone-relative file") {
		t.Fatalf("expected clone-relative error, got %v", err)
	}

	home := t.TempDir()
	realHome, _ := filepath.EvalSymlinks(home)
	cleanCred := filepath.Join(realHome, "clean.json")
	aliasCred := filepath.Join(realHome, "alias.json")
	creds := `{"owner-coach":"private-fixture-token"}`
	if err := os.WriteFile(cleanCred, []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aliasCred, []byte(creds), 0o600); err != nil {
		t.Fatal(err)
	}
	req := OfflineNativeRequest{
		Identity:  expected.WithClaimStartedAt(10),
		Action:    "reconcile",
		Nonce:     strings.Repeat("f", 64),
		ExpiresAt: 20,
	}
	opts := ReadDesiredOptions{
		CleanCredential:     cleanCred,
		AliasCredential:     aliasCred,
		ReadReviewedDesired: func() ([]byte, error) { return desiredJSON, nil },
	}
	prepareCalled := false
	prep := func(snap map[string]any) (ProjectionComposer, error) {
		prepareCalled = true
		if snap["coachToken"] != "private-fixture-token" {
			t.Fatalf("expected rehydrated coachToken, got %v", snap["coachToken"])
		}
		return func(any) (ProjectionPlan, error) {
			return ProjectionPlan{Patch: map[string]any{}, ReplacePaths: []string{}}, nil
		}, nil
	}
	if _, err := ReadVerifiedHeldNativeDesired(req, []string{"octogee-owner-coach"}, pubPEM, opts, prep); err == nil || !strings.Contains(err.Error(), "not the exact restored file") {
		t.Fatalf("expected inode mismatch error, got %v", err)
	}
	_ = os.Remove(aliasCred)
	if err := os.Link(cleanCred, aliasCred); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadVerifiedHeldNativeDesired(req, []string{"octogee-foreign-coach"}, pubPEM, opts, prep); err == nil || !strings.Contains(err.Error(), "roster differs") {
		t.Fatalf("expected roster mismatch error, got %v", err)
	}
	if prepareCalled {
		t.Fatal("prepare must not be called on mismatch")
	}
	compose, err := ReadVerifiedHeldNativeDesired(req, []string{"octogee-owner-coach"}, pubPEM, opts, prep)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := compose(map[string]any{})
	if err != nil || len(plan.Patch) != 0 || !prepareCalled {
		t.Fatalf("unexpected compose result: %+v err=%v", plan, err)
	}
}

func TestLinuxWitnessParsing(t *testing.T) {
	goodMount := []byte(`{"filesystems":[{"target":"/mnt/clone","source":"/dev/sdb1","options":"ro,nosuid,nodev,noexec,norecovery","maj:min":"8:17"}]}`)
	if _, err := ReadEligibleOfflineMount(goodMount, "/mnt/clone"); err != nil {
		t.Fatalf("expected valid mount, got %v", err)
	}
	badMount := []byte(`{"filesystems":[{"target":"/mnt/clone","source":"/dev/sdb1","options":"rw,nosuid,nodev,noexec","maj:min":"8:17"}]}`)
	if _, err := ReadEligibleOfflineMount(badMount, "/mnt/clone"); err == nil {
		t.Fatal("expected rw mount rejected")
	}

	goodTCP := "  sl  local_address rem_address   st\n   0: 00000000:0016 00000000:0000 0A\n   1: 0100007F:0035 00000000:0000 0A\n"
	if err := AssertOfflineListenSockets(goodTCP); err != nil {
		t.Fatalf("expected valid tcp sockets, got %v", err)
	}
	badTCP := "  sl  local_address rem_address   st\n   0: 00000000:1F90 00000000:0000 0A\n"
	if err := AssertOfflineListenSockets(badTCP); err == nil {
		t.Fatal("expected unexpected TCP listener rejected")
	}
}

func TestConfigSupportedAndMergePatch(t *testing.T) {
	if err := AssertSupportedConfig(map[string]any{"plugins": map[string]any{"load": map[string]any{"paths": []any{}}}}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := AssertSupportedConfig(map[string]any{"secret": map[string]any{"source": "exec"}}); err == nil {
		t.Fatal("expected exec source rejected")
	}
	if err := AssertSupportedConfig(map[string]any{"a": map[string]any{"$include": "/etc/passwd"}}); err == nil {
		t.Fatal("expected $include rejected")
	}
	if !MergePatchValueAlreadyApplied(map[string]any{"a": float64(1), "b": map[string]any{"c": "x"}}, map[string]any{"b": map[string]any{"c": "x"}, "missing": nil}) {
		t.Fatal("expected merge patch already applied")
	}
	if MergePatchValueAlreadyApplied(map[string]any{"a": float64(1), "b": "keep"}, map[string]any{"b": nil}) {
		t.Fatal("expected null tombstone not applied when key present")
	}
}

type fakeWorkspace struct {
	stateDir   string
	controlDir string
	origConfig string
	origAnchor string
}

func (f *fakeWorkspace) StateDirectory() string      { return f.stateDir }
func (f *fakeWorkspace) ControlDirectory() string    { return f.controlDir }
func (f *fakeWorkspace) OriginalConfig() string      { return f.origConfig }
func (f *fakeWorkspace) OriginalOwnerAnchor() string { return f.origAnchor }
func (f *fakeWorkspace) StageEnvironment() map[string]string {
	return map[string]string{"OPENCLAW_OFFLINE": "1"}
}
func (f *fakeWorkspace) AssertReadOnlyOriginal(context.Context) error { return nil }
func (f *fakeWorkspace) AssertIsolatedRuntime(context.Context) error  { return nil }
func (f *fakeWorkspace) ReadStage() (StageReadResult, error) {
	b, err := readStableFile(filepath.Join(f.stateDir, "openclaw.json"), maxConfigBytes, false)
	if err != nil {
		return StageReadResult{}, err
	}
	var v any
	if err := json.Unmarshal(b, &v); err != nil {
		return StageReadResult{}, err
	}
	return StageReadResult{Value: v, ContentSha256: sha256HexBytes(b)}, nil
}
func (f *fakeWorkspace) AssertOwnerAnchorsAndRoster(any) error { return nil }

func TestStdioWorkspaceReconcileAndRollback(t *testing.T) {
	fleetPub, fleetPriv := testEd25519KeyPairPEM(t)
	maintPub, maintPriv := testEd25519KeyPairPEM(t)

	root := t.TempDir()
	realRoot, _ := filepath.EvalSymlinks(root)
	stageDir := filepath.Join(realRoot, "stage")
	controlDir := filepath.Join(realRoot, "control")
	origDir := filepath.Join(realRoot, "orig")
	for _, d := range []string{stageDir, controlDir, origDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	origBytes := []byte(`{"agents":{"entries":{"octogee-owner-coach":{"model":"m1"}}}}`)
	anchorBytes := []byte("owner-anchor")
	origConfig := filepath.Join(origDir, "openclaw.json")
	origAnchor := filepath.Join(origDir, "owner.md")
	if err := os.WriteFile(origConfig, origBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(origAnchor, anchorBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	expected := testRecoveryIdentity(strings.Repeat("a", 64), sha256HexBytes(origBytes), sha256HexBytes(anchorBytes))
	ws := &fakeWorkspace{
		stateDir:   stageDir,
		controlDir: controlDir,
		origConfig: origConfig,
		origAnchor: origAnchor,
	}

	reqReconcile := OfflineNativeRequest{
		Identity:  expected.WithClaimStartedAt(100),
		Action:    "reconcile",
		Nonce:     strings.Repeat("1", 64),
		ExpiresAt: 5000,
	}
	rawRec, _ := json.Marshal(reqReconcile)
	sigRec, _ := SignFleetRequest(fleetPriv, offlineRequestPurpose(reqReconcile, false), string(rawRec))
	envRec, _ := json.Marshal(SignedEnvelope{Raw: string(rawRec), Signature: sigRec})

	patchedBytes := []byte(`{"agents":{"entries":{"octogee-owner-coach":{"model":"m2"}}}}`)
	resEnv, err := RunHeldNativeOfflineStdio(context.Background(), StdioOptions{
		Expected:               expected,
		EarliestClaimStartedAt: 50,
		FleetPublicKey:         fleetPub,
		MaintenancePrivateKey:  maintPriv,
		Workspace:              ws,
		NowMs:                  func() int64 { return 1000 },
		PrepareProjection: func(context.Context, OfflineNativeRequest) (ProjectionComposer, error) {
			return func(any) (ProjectionPlan, error) {
				return ProjectionPlan{
					Patch:        map[string]any{"agents": map[string]any{"entries": map[string]any{"octogee-owner-coach": map[string]any{"model": "m2"}}}},
					ReplacePaths: []string{},
				}, nil
			}, nil
		},
		RunNative: func(_ context.Context, args []string, _ map[string]string, _ string) (OpenClawCommandResult, error) {
			for _, a := range args {
				if a == "--dry-run" {
					return OpenClawCommandResult{Code: 0, Stdout: `{"ok":true,"checks":{"schema":true,"resolvability":true,"resolvabilityComplete":true},"skippedExecRefs":0}`}, nil
				}
			}
			if len(args) >= 2 && args[1] == "patch" {
				if err := os.WriteFile(filepath.Join(stageDir, "openclaw.json"), patchedBytes, 0o600); err != nil {
					return OpenClawCommandResult{Code: 1}, err
				}
			}
			return OpenClawCommandResult{Code: 0}, nil
		},
	}, strings.NewReader(string(envRec)))
	if err != nil {
		t.Fatalf("reconcile failed: %v", err)
	}
	var parsedRes OfflineNativeResult
	if err := json.Unmarshal([]byte(resEnv.Raw), &parsedRes); err != nil {
		t.Fatal(err)
	}
	if parsedRes.Outcome != "staged" || parsedRes.FileSha256 != sha256HexBytes(patchedBytes) {
		t.Fatalf("unexpected reconcile result: %+v", parsedRes)
	}
	if !VerifyFleetRequest(maintPub, offlineRequestPurpose(reqReconcile, true), resEnv.Raw, resEnv.Signature) {
		t.Fatal("maintenance signature failed verification")
	}

	reqRollback := OfflineNativeRequest{
		Identity:  expected.WithClaimStartedAt(100),
		Action:    "rollback",
		Nonce:     strings.Repeat("2", 64),
		ExpiresAt: 5000,
	}
	rawRoll, _ := json.Marshal(reqRollback)
	sigRoll, _ := SignFleetRequest(fleetPriv, offlineRequestPurpose(reqRollback, false), string(rawRoll))
	envRoll, _ := json.Marshal(SignedEnvelope{Raw: string(rawRoll), Signature: sigRoll})

	rollEnv, err := RunHeldNativeOfflineStdio(context.Background(), StdioOptions{
		Expected:               expected,
		EarliestClaimStartedAt: 50,
		FleetPublicKey:         fleetPub,
		MaintenancePrivateKey:  maintPriv,
		Workspace:              ws,
		NowMs:                  func() int64 { return 1000 },
	}, strings.NewReader(string(envRoll)))
	if err != nil {
		t.Fatalf("rollback failed: %v", err)
	}
	var rollRes OfflineNativeResult
	if err := json.Unmarshal([]byte(rollEnv.Raw), &rollRes); err != nil {
		t.Fatal(err)
	}
	if rollRes.Outcome != "restored" || rollRes.FileSha256 != sha256HexBytes(origBytes) {
		t.Fatalf("unexpected rollback result: %+v", rollRes)
	}
	if !VerifyFleetRequest(maintPub, offlineRequestPurpose(reqRollback, true), rollEnv.Raw, rollEnv.Signature) {
		t.Fatal("rollback maintenance signature failed verification")
	}
}

func TestDefaultComposeProjectionValidatesAndComposes(t *testing.T) {
	if _, err := defaultComposeProjection(context.Background(), map[string]any{"status": "complete"}); err == nil {
		t.Fatal("expected unfenced snapshot to fail")
	}
	ownerID := "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	projID := "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	tokProj := "pat-proj"
	fenced := map[string]any{
		"uid":                   "u-1",
		"slug":                  "alice",
		"gatewayId":             "gw-alice",
		"status":                "complete",
		"coachToken":            "pat-coach",
		"customerMmUserId":      ownerID,
		"runtimeMutationFenced": true,
		"channels":              []any{},
		"projectAgents": []any{
			map[string]any{
				"projectId": projID,
				"enabled":   true,
				"mmUserId":  &ownerID,
				"token":     &tokProj,
			},
		},
	}
	composer, err := defaultComposeProjection(context.Background(), fenced)
	if err != nil {
		t.Fatalf("defaultComposeProjection failed: %v", err)
	}
	plan, err := composer(map[string]any{
		"agents": map[string]any{"entries": map[string]any{}},
	})
	if err != nil {
		t.Fatalf("composer failed: %v", err)
	}
	agentsMap, _ := plan.Patch["agents"].(map[string]any)
	entries, _ := agentsMap["entries"].(map[string]any)
	if entries["octogee-alice-coach"] == nil || entries["octogee-unmatched-route"] == nil {
		t.Fatalf("expected coach and safe-default agent in entries: %+v", entries)
	}
	if len(plan.ReplacePaths) == 0 {
		t.Fatal("expected replacePaths in projection plan")
	}
}
