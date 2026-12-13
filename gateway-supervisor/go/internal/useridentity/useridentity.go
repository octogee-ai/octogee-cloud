package useridentity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sysconfiglease"
)

const (
	FatalExit                  = 2
	ReboundExit                = 72
	DefaultCheckpointClaimPath = "/var/run/octogee/checkpoint-claim/claim.json"
)

var (
	podUIDRe       = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	snapshotNameRe = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`)
)

type HobbyPodClaim struct {
	Version         int
	SlotID          string
	GatewayID       string
	PodUID          string
	UID             string
	Slug            string
	AssignmentEpoch int64
	SnapshotName    string
	Mode            string
	Namespace       string
}

func parseCheckpointClaim(raw []byte) (*HobbyPodClaim, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	if _, hasRecovery := m["recovery"]; hasRecovery {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	epochFloat, ok := m["assignmentEpoch"].(float64)
	if !ok || epochFloat != 0 {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	gwID, ok := m["gatewayId"].(string)
	if !ok || !identity.IsValidGatewayID(gwID) {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	slotID, ok := m["slotId"].(string)
	if !ok || slotID != gwID {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	podUID, ok := m["podUid"].(string)
	if !ok || !podUIDRe.MatchString(podUID) {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	uid, ok := m["uid"].(string)
	if !ok || !identity.IsUserOwnerUID(uid) {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	slug, ok := m["slug"].(string)
	if !ok || !identity.IsValidUsername(slug) {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}

	verFloat, ok := m["version"].(float64)
	if !ok {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	if verFloat == 1 {
		if _, hasMode := m["mode"]; hasMode {
			return nil, errors.New("Invalid gateway checkpoint claim projection")
		}
		snap, ok := m["snapshotName"].(string)
		if !ok || !snapshotNameRe.MatchString(snap) {
			return nil, errors.New("Invalid gateway checkpoint claim projection")
		}
		return &HobbyPodClaim{
			Version:         1,
			SlotID:          slotID,
			GatewayID:       gwID,
			PodUID:          podUID,
			UID:             uid,
			Slug:            slug,
			AssignmentEpoch: 0,
			SnapshotName:    snap,
		}, nil
	}
	if verFloat == 2 {
		if _, hasSnap := m["snapshotName"]; hasSnap {
			return nil, errors.New("Invalid gateway checkpoint claim projection")
		}
		mode, _ := m["mode"].(string)
		ns, ok := m["namespace"].(string)
		if mode != "live" || !ok || !snapshotNameRe.MatchString(ns) {
			return nil, errors.New("Invalid gateway checkpoint claim projection")
		}
		return &HobbyPodClaim{
			Version:         2,
			SlotID:          slotID,
			GatewayID:       gwID,
			PodUID:          podUID,
			UID:             uid,
			Slug:            slug,
			AssignmentEpoch: 0,
			Mode:            "live",
			Namespace:       ns,
		}, nil
	}
	return nil, errors.New("Invalid gateway checkpoint claim projection")
}

func ReadMountedCheckpointClaim(claimPath string) (*HobbyPodClaim, error) {
	if claimPath == "" {
		claimPath = DefaultCheckpointClaimPath
	}
	raw, err := os.ReadFile(claimPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	return parseCheckpointClaim(raw)
}

func CheckCheckpointIdentity(claim *HobbyPodClaim, id *identity.UserIdentity, roster []fleetbroker.AssignmentRosterEntry) bool {
	if claim == nil || id == nil {
		return false
	}
	return id.State == "claimed" &&
		id.GatewayID == claim.GatewayID &&
		id.OwnerUID == claim.UID &&
		id.BuilderSlug == claim.Slug &&
		len(roster) == 1 &&
		roster[0].UID == claim.UID &&
		roster[0].Epoch == claim.AssignmentEpoch &&
		roster[0].State == "serving"
}

type BootResult struct {
	ExitCode           int
	BuilderSlug        string
	DurableRebuildHeld bool
}

type BootInput struct {
	LookupEnv     func(string) string
	FetchIdentity func(context.Context) (*identity.UserIdentity, error)
	Now           func() int64
	Log           func(string)
}

func ResolveUserIdentityBoot(ctx context.Context, input BootInput) (BootResult, error) {
	lookup := input.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	now := input.Now
	if now == nil {
		now = func() int64 { return time.Now().UnixMilli() }
	}
	logFn := input.Log
	if logFn == nil {
		logFn = func(string) {}
	}

	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	if gatewayID == "" {
		logFn("[builder-identity] FATAL: GATEWAY_ID is required")
		return BootResult{ExitCode: FatalExit}, nil
	}

	id, err := input.FetchIdentity(ctx)
	if err != nil {
		if fleetbroker.IsGatewayBindingMismatch(err) {
			logFn(fmt.Sprintf("[builder-identity] FATAL: gateway %s does not match the bound gateway", gatewayID))
			return BootResult{ExitCode: ReboundExit}, nil
		}
		logFn(fmt.Sprintf("[builder-identity] broker read failed: %s", err.Error()))
		return BootResult{ExitCode: 1}, nil
	}

	openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
	if openclawDir == "" {
		openclawDir = identity.DefaultOpenClawDir
	}
	if id.State == "unavailable" {
		logFn(fmt.Sprintf("[builder-identity] FATAL: gateway %s has no claimed user: unavailable (%s)", gatewayID, id.Reason))
		return BootResult{ExitCode: FatalExit}, nil
	}

	claim, err := identity.WriteUserClaim(openclawDir, identity.UserClaimFromIdentity(*id, now()))
	if err != nil {
		var claimErr *identity.UserClaimError
		if errors.As(err, &claimErr) {
			logFn(fmt.Sprintf("[builder-identity] FATAL: %s", claimErr.Message))
			return BootResult{ExitCode: FatalExit}, nil
		}
		return BootResult{ExitCode: FatalExit}, err
	}

	if id.BootMode == "prelaunch" || id.BootMode == "activating" {
		if _, err := sysconfiglease.DisableSystemConfigWatch(ctx, openclawDir, claim.BuilderSlug, sysconfiglease.WatchFenceOptions{
			RuntimeProjection: true,
		}); err != nil {
			return BootResult{ExitCode: FatalExit}, err
		}
	}

	return BootResult{
		ExitCode:           0,
		BuilderSlug:        claim.BuilderSlug,
		DurableRebuildHeld: id.BootMode == "durable-rebuild-held",
	}, nil
}

func RunEntrypoint(ctx context.Context, input BootInput, stdout io.Writer) (int, error) {
	res, err := ResolveUserIdentityBoot(ctx, input)
	if err != nil {
		return FatalExit, err
	}
	if res.ExitCode != 0 {
		return res.ExitCode, nil
	}
	out := res.BuilderSlug + "\n"
	if res.DurableRebuildHeld {
		out += "durable-rebuild-held\n"
	}
	if _, err := io.WriteString(stdout, out); err != nil {
		return FatalExit, err
	}
	return 0, nil
}

type Broker interface {
	BuilderIdentity(ctx context.Context, opts fleetbroker.BuilderIdentityOptions) (*identity.UserIdentity, error)
	AssignmentRoster(ctx context.Context) ([]fleetbroker.AssignmentRosterEntry, error)
}

type Dependencies struct {
	LookupEnv           func(string) string
	CheckpointClaimPath string
	NewBroker           func(gatewayID string) Broker
	Now                 func() int64
	Stdout              io.Writer
	Stderr              io.Writer
}

func Execute(ctx context.Context, deps Dependencies) int {
	lookup := deps.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	stdout := deps.Stdout
	if stdout == nil {
		stdout = os.Stdout
	}
	stderr := deps.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	logFn := func(msg string) {
		fmt.Fprintln(stderr, msg)
	}

	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	var checkpointClaim *HobbyPodClaim
	if lookup("OCTOGEE_CHECKPOINT_SLOT_ID") != "" {
		claim, err := ReadMountedCheckpointClaim(deps.CheckpointClaimPath)
		if err != nil {
			logFn(fmt.Sprintf("[builder-identity] FATAL: %s", err.Error()))
			return FatalExit
		}
		if claim == nil || claim.GatewayID != gatewayID || claim.PodUID != lookup("POD_UID") {
			logFn("[builder-identity] FATAL: Expected the restored pod's exact gateway checkpoint claim")
			return FatalExit
		}
		checkpointClaim = claim
	}

	var broker Broker
	if deps.NewBroker != nil {
		broker = deps.NewBroker(gatewayID)
	} else {
		broker = fleetbroker.NewClient(gatewayID, "", fleetbroker.ClientOptions{
			LookupEnv:  lookup,
			HTTPClient: &http.Client{},
		})
	}

	code, err := RunEntrypoint(ctx, BootInput{
		LookupEnv: lookup,
		FetchIdentity: func(c context.Context) (*identity.UserIdentity, error) {
			runtimeKind := lookup("GATEWAY_RUNTIME_KIND")
			vmBoot := runtimeKind == "gce-vm"
			nativeBoot := vmBoot || runtimeKind == "cluster"
			id, err := broker.BuilderIdentity(c, fleetbroker.BuilderIdentityOptions{
				NativeBoot:         nativeBoot,
				DurableRebuildHeld: vmBoot,
			})
			if err != nil {
				return nil, err
			}
			if checkpointClaim != nil {
				roster, err := broker.AssignmentRoster(c)
				if err != nil {
					return nil, err
				}
				if !CheckCheckpointIdentity(checkpointClaim, id, roster) {
					return nil, &fleetbroker.HTTPError{
						Message:      "checkpoint claim differs from the gateway assignment",
						Status:       http.StatusForbidden,
						DenialReason: fleetbroker.GatewayBindingMismatchReason,
					}
				}
			}
			return id, nil
		},
		Now: deps.Now,
		Log: logFn,
	}, stdout)
	if err != nil {
		logFn(fmt.Sprintf("[builder-identity] FATAL: %s", err.Error()))
		return FatalExit
	}
	return code
}

func Run(_ []string) int {
	return Execute(context.Background(), Dependencies{})
}
