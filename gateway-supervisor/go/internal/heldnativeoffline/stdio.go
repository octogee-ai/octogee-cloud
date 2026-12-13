package heldnativeoffline

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"time"
)

const (
	enrollmentRoot          = "/etc/octogee-held-native-offline"
	maintenanceRoot         = "/var/lib/octogee-held-native-offline"
	cloneRoot               = "/mnt/octogee-held-native-original"
	sourceState             = "/home/node/.openclaw"
	localMattermostAccounts = "secrets/mattermost-accounts.json"
	maxStdioEnvelopeBytes   = 24576
)

func timeNowUnixMilli() int64 {
	return time.Now().UnixMilli()
}

func ReadHeldNativeStdioEnvelope(r io.Reader) (SignedEnvelope, error) {
	rawBytes, err := io.ReadAll(io.LimitReader(r, maxStdioEnvelopeBytes+1))
	if err != nil {
		return SignedEnvelope{}, err
	}
	if len(rawBytes) > maxStdioEnvelopeBytes {
		return SignedEnvelope{}, errors.New("Held Native stdio envelope is too large")
	}
	var signed SignedEnvelope
	if err := json.Unmarshal(rawBytes, &signed); err != nil {
		return SignedEnvelope{}, errors.New("Held Native stdio envelope is malformed")
	}
	if signed.Raw == "" || len(signed.Raw) > 8192 || !stdSigFormatRe.MatchString(signed.Signature) {
		return SignedEnvelope{}, errors.New("Held Native stdio envelope is malformed")
	}
	return signed, nil
}

type StdioOptions struct {
	Expected               ExpectedRecoveryIdentity
	EarliestClaimStartedAt int64
	FleetPublicKey         string
	MaintenancePrivateKey  string
	Workspace              MaintainedNativeWorkspace
	PrepareProjection      func(ctx context.Context, req OfflineNativeRequest) (ProjectionComposer, error)
	RunNative              OpenClawRunner
	NowMs                  func() int64
}

func RunHeldNativeOfflineStdio(ctx context.Context, opts StdioOptions, r io.Reader) (SignedEnvelope, error) {
	signed, err := ReadHeldNativeStdioEnvelope(r)
	if err != nil {
		return SignedEnvelope{}, err
	}
	nowMs := opts.NowMs
	if nowMs == nil {
		nowMs = timeNowUnixMilli
	}
	var rawHeader struct {
		Identity struct {
			ClaimStartedAt *int64 `json:"claimStartedAt"`
		} `json:"identity"`
	}
	if err := json.Unmarshal([]byte(signed.Raw), &rawHeader); err != nil || rawHeader.Identity.ClaimStartedAt == nil {
		return SignedEnvelope{}, errors.New("Held Native stdio request has no enrolled claim")
	}
	claimStartedAt := *rawHeader.Identity.ClaimStartedAt
	if claimStartedAt < opts.EarliestClaimStartedAt || claimStartedAt > nowMs() {
		return SignedEnvelope{}, errors.New("Held Native stdio request has no enrolled claim")
	}
	expected := opts.Expected.WithClaimStartedAt(claimStartedAt)
	req, err := VerifyOfflineNativeRequest(signed.Raw, signed.Signature, opts.FleetPublicKey, expected, nowMs())
	if err != nil {
		return SignedEnvelope{}, err
	}
	if err := opts.Workspace.AssertIsolatedRuntime(ctx); err != nil {
		return SignedEnvelope{}, err
	}
	if err := opts.Workspace.AssertReadOnlyOriginal(ctx); err != nil {
		return SignedEnvelope{}, err
	}
	var compose ProjectionComposer
	if req.Action == "reconcile" {
		compose, err = opts.PrepareProjection(ctx, req)
		if err != nil {
			return SignedEnvelope{}, err
		}
	} else {
		compose = func(any) (ProjectionPlan, error) {
			return ProjectionPlan{}, errors.New("Held Native rollback cannot compose desired config")
		}
	}
	return ExecuteOfflineWorkspaceActor(ctx, OfflineWorkspaceOptions{
		Expected:              expected,
		FleetPublicKey:        opts.FleetPublicKey,
		MaintenancePrivateKey: opts.MaintenancePrivateKey,
		Workspace:             opts.Workspace,
		Compose:               compose,
		RunNative:             opts.RunNative,
		NowMs:                 nowMs,
		AssertCurrent: func(_ context.Context, cur OfflineNativeRequest) error {
			if cur.Identity.ClaimStartedAt != claimStartedAt || cur.ExpiresAt <= nowMs() {
				return errors.New("Held Native local staged claim expired")
			}
			return nil
		},
	}, signed)
}

type osMaintainedWorkspace struct {
	stateDir            string
	controlDir          string
	originalConfig      string
	originalOwnerAnchor string
	stageEnv            map[string]string
	witness             LinuxWitness
	verifyRoster        []string
	anchorWitnesses     []AnchorWitness
}

func (w *osMaintainedWorkspace) StateDirectory() string      { return w.stateDir }
func (w *osMaintainedWorkspace) ControlDirectory() string    { return w.controlDir }
func (w *osMaintainedWorkspace) OriginalConfig() string      { return w.originalConfig }
func (w *osMaintainedWorkspace) OriginalOwnerAnchor() string { return w.originalOwnerAnchor }
func (w *osMaintainedWorkspace) StageEnvironment() map[string]string {
	return w.stageEnv
}
func (w *osMaintainedWorkspace) AssertReadOnlyOriginal(ctx context.Context) error {
	return w.witness.AssertReadOnlyOriginal(ctx)
}
func (w *osMaintainedWorkspace) AssertIsolatedRuntime(ctx context.Context) error {
	return w.witness.AssertIsolatedRuntime(ctx)
}
func (w *osMaintainedWorkspace) ReadStage() (StageReadResult, error) {
	b, err := readStableFile(filepath.Join(w.stateDir, "openclaw.json"), maxConfigBytes, false)
	if err != nil {
		return StageReadResult{}, err
	}
	var value any
	if err := json.Unmarshal(b, &value); err != nil {
		return StageReadResult{}, err
	}
	return StageReadResult{Value: value, ContentSha256: sha256HexBytes(b)}, nil
}
func (w *osMaintainedWorkspace) AssertOwnerAnchorsAndRoster(value any) error {
	if err := AssertSupportedConfig(value); err != nil {
		return err
	}
	root, _ := value.(map[string]any)
	agents, _ := root["agents"].(map[string]any)
	entries, _ := agents["entries"].(map[string]any)
	if entries == nil {
		return errors.New("Held Native staged roster differs from its enrolled owner")
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	if !reflect.DeepEqual(enrolledOwnerAgents(keys), w.verifyRoster) {
		return errors.New("Held Native staged roster differs from its enrolled owner")
	}
	for _, anchor := range w.anchorWitnesses {
		p, err := ClonePath(cloneRoot, anchor.Path)
		if err != nil {
			return err
		}
		b, err := readStableFile(p, maxConfigBytes, false)
		if err != nil {
			return err
		}
		if sha256HexBytes(b) != anchor.Sha256 {
			return errors.New("Held Native restored owner anchor differs from enrollment")
		}
	}
	return nil
}

func defaultComposeProjection(ctx context.Context, snapshot map[string]any) (ProjectionComposer, error) {
	scriptsDir := "/opt/octogee-held-native-offline-runtime/scripts"
	if _, err := os.Stat(scriptsDir); err != nil {
		scriptsDir = "/octogee/scripts"
	}
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	loader := filepath.Join(scriptsDir, "node_modules/tsx/dist/loader.mjs")
	snapBytes, err := json.Marshal(snapshot)
	if err != nil {
		return nil, err
	}
	const bridge = `import { prepareHeldBrokerNativeProjectionFromSnapshot } from "./lib/user-lifecycle-broker-adapter.js";
const chunks = [];
for await (const chunk of process.stdin) chunks.push(chunk);
const input = JSON.parse(Buffer.concat(chunks).toString("utf8"));
const compose = prepareHeldBrokerNativeProjectionFromSnapshot(input.snapshot);
process.stdout.write(JSON.stringify(compose(input.config)));`
	return func(config any) (ProjectionPlan, error) {
		payload, err := json.Marshal(map[string]any{
			"snapshot": json.RawMessage(snapBytes),
			"config":   config,
		})
		if err != nil {
			return ProjectionPlan{}, err
		}
		cmd := exec.CommandContext(ctx, nodeBin, "--import", loader, "--input-type=module", "-e", bridge)
		cmd.Dir = scriptsDir
		cmd.Stdin = bytes.NewReader(payload)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			return ProjectionPlan{}, fmt.Errorf("Held Native projection compose failed: %s", strings.TrimSpace(stderr.String()))
		}
		var plan ProjectionPlan
		if err := json.Unmarshal(stdout.Bytes(), &plan); err != nil {
			return ProjectionPlan{}, err
		}
		return plan, nil
	}, nil
}

func runMain(args []string, stdin io.Reader, stdout io.Writer) error {
	if !reflect.DeepEqual(args, []string{"--stdio"}) {
		return errors.New("Held Native maintenance takes its signed input on stdin only")
	}
	enrollBytes, err := readStableFile(filepath.Join(enrollmentRoot, "enrollment.json"), maxConfigBytes, true)
	if err != nil {
		return err
	}
	fleetPubBytes, err := readStableFile(filepath.Join(enrollmentRoot, "fleet-public.pem"), 16384, true)
	if err != nil {
		return err
	}
	maintPrivBytes, err := readStableFile(filepath.Join(enrollmentRoot, "maintenance-private.pem"), 16384, true)
	if err != nil {
		return err
	}
	var enrollment Enrollment
	if err := json.Unmarshal(enrollBytes, &enrollment); err != nil {
		return err
	}
	if err := ValidateHeldNativeMaintenanceEnrollment(enrollment, os.Getuid()); err != nil {
		return err
	}
	fleetPublicKey := string(fleetPubBytes)
	maintenancePrivateKey := string(maintPrivBytes)
	if _, err := parseEd25519PublicKey(fleetPublicKey); err != nil {
		return err
	}
	if _, err := parseEd25519PrivateKey(maintenancePrivateKey); err != nil {
		return err
	}
	witness, err := CreateOfflineLinuxWitness(
		cloneRoot,
		enrollment.CloneDevice,
		enrollment.Expected.Maintenance.InstanceID,
		enrollment.Expected.Maintenance.BootID,
	)
	if err != nil {
		return err
	}
	origConfig, err := ClonePath(cloneRoot, enrollment.OriginalConfig)
	if err != nil {
		return err
	}
	origAnchor, err := ClonePath(cloneRoot, enrollment.OriginalOwnerAnchor)
	if err != nil {
		return err
	}
	stageDir := filepath.Join(maintenanceRoot, "stage")
	controlDir := filepath.Join(maintenanceRoot, "control")
	ws := &osMaintainedWorkspace{
		stateDir:            stageDir,
		controlDir:          controlDir,
		originalConfig:      origConfig,
		originalOwnerAnchor: origAnchor,
		stageEnv: map[string]string{
			"PATH":                "/usr/local/bin:/usr/bin:/bin",
			"OPENCLAW_NO_RESPAWN": "1",
			"OPENCLAW_OFFLINE":    "1",
			"OPENCLAW_DIR":        stageDir,
		},
		witness:         witness,
		verifyRoster:    enrolledOwnerAgents(enrollment.AgentIDs),
		anchorWitnesses: enrollment.AnchorWitnesses,
	}
	ctx := context.Background()
	res, err := RunHeldNativeOfflineStdio(ctx, StdioOptions{
		Expected:               enrollment.Expected,
		EarliestClaimStartedAt: enrollment.EarliestClaimStartedAt,
		FleetPublicKey:         fleetPublicKey,
		MaintenancePrivateKey:  maintenancePrivateKey,
		Workspace:              ws,
		PrepareProjection: func(c context.Context, req OfflineNativeRequest) (ProjectionComposer, error) {
			return ReadVerifiedHeldNativeDesired(
				req,
				enrollment.AgentIDs,
				fleetPublicKey,
				ReadDesiredOptions{
					CleanCredential: filepath.Join(filepath.Dir(origConfig), localMattermostAccounts),
					AliasCredential: filepath.Join(sourceState, localMattermostAccounts),
					ReadReviewedDesired: func() ([]byte, error) {
						return readStableFile(filepath.Join(enrollmentRoot, "desired.json"), 256*1024, true)
					},
				},
				func(snapshot map[string]any) (ProjectionComposer, error) {
					return defaultComposeProjection(c, snapshot)
				},
			)
		},
	}, stdin)
	if err != nil {
		return err
	}
	encoded, err := json.Marshal(res)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", string(encoded))
	return err
}

func Run(args []string) int {
	if err := runMain(args, os.Stdin, os.Stdout); err != nil {
		_, _ = os.Stderr.WriteString("Held Native offline maintenance refused; no receipt emitted.\n")
		return 1
	}
	return 0
}
