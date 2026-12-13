package openclawboot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

const (
	PlatformOpenClawBinary = "/usr/local/bin/openclaw"
	claimPath              = "/internal/fleet/openclaw-boot/claim"
	healthyPath            = "/internal/fleet/openclaw-boot/healthy"
	waitTimeout            = 120 * time.Second
	waitPollInterval       = 2 * time.Second
)

var (
	commitHexRe     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	doctorAgentIDRe = regexp.MustCompile(`^octogee-[a-z0-9][a-z0-9_-]*-coach$`)
)

type BootClient interface {
	ClaimOpenClawBoot(ctx context.Context, input fleetbroker.OpenClawBootClaimInput) (fleetbroker.OpenClawBootClaim, error)
	CompleteOpenClawBoot(ctx context.Context, input fleetbroker.OpenClawBootClaimInput) error
	CompleteOpenClawDoctor(ctx context.Context, input fleetbroker.OpenClawDoctorCompleteInput) error
	AssertOpenClawDoctor(ctx context.Context, input fleetbroker.OpenClawDoctorAssertInput) error
}

type Options struct {
	LookupEnv              func(string) string
	HTTPClient             *http.Client
	Client                 BootClient
	Log                    func(string)
	OpenClawBinary         string
	InstalledOpenClawBuild func() (string, error)
	RepairSourceDoctor     func(ctx context.Context, req fleetbroker.SourceDoctorRequest, releaseKey string, assertCurrent func() error) error
	InspectUserStores      func(ctx context.Context) error
	NodeDoctorRunner       func(ctx context.Context) error
	Now                    func() time.Time
	Wait                   func(context.Context, time.Duration) error
}

func ReadInstalledOpenClawBuild(binary string) (string, error) {
	realBin, err := filepath.EvalSymlinks(binary)
	if err != nil {
		return "", err
	}
	packageRoot := filepath.Dir(realBin)
	raw, err := os.ReadFile(filepath.Join(packageRoot, "dist", "build-info.json"))
	if err != nil {
		return "", err
	}
	var doc struct {
		Commit any `json:"commit"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", err
	}
	commit, ok := doc.Commit.(string)
	if !ok || !commitHexRe.MatchString(commit) {
		return "", fmt.Errorf("installed OpenClaw at %s has no source commit in dist/build-info.json", packageRoot)
	}
	return commit, nil
}

func bootIdentity(lookup func(string) string) (gatewayID, revisionID, releaseKey string, err error) {
	gatewayID = strings.TrimSpace(lookup("GATEWAY_ID"))
	if gatewayID == "" {
		return "", "", "", errors.New("GATEWAY_ID is required for the OpenClaw boot claim")
	}
	releaseKey = strings.TrimSpace(lookup("BUILD_SHA"))
	if releaseKey == "" {
		releaseKey = strings.TrimSpace(lookup("GATEWAY_IMAGE_TAG"))
	}
	if releaseKey == "" {
		return "", "", "", errors.New("BUILD_SHA or GATEWAY_IMAGE_TAG is required for the OpenClaw boot claim")
	}
	revisionID = strings.TrimSpace(lookup("GATEWAY_REVISION_ID"))
	if revisionID == "" {
		revisionID = gatewayID
	}
	return gatewayID, revisionID, releaseKey, nil
}

func missingBrokerRoute(err error, path string) bool {
	if err == nil {
		return false
	}
	return fleetbroker.IsNotFound(err) || strings.Contains(err.Error(), fmt.Sprintf("fleet-broker POST %s → 404", path))
}

func validateSourceDoctorRequest(req *fleetbroker.SourceDoctorRequest) (*fleetbroker.SourceDoctorRequest, error) {
	if req == nil {
		return nil, nil
	}
	if req.RequestID == "" || strings.Contains(req.RequestID, "/") ||
		!req.HasPostgresAgentStores || len(req.AgentIDs) == 0 {
		return nil, errors.New("invalid source Doctor request")
	}
	seen := make(map[string]struct{}, len(req.AgentIDs))
	for _, id := range req.AgentIDs {
		if !doctorAgentIDRe.MatchString(id) {
			return nil, errors.New("invalid source Doctor request")
		}
		if _, dup := seen[id]; dup {
			return nil, errors.New("invalid source Doctor request")
		}
		seen[id] = struct{}{}
	}
	if req.HasSchedulerRecovery && (!req.SchedulerStateRecovery || !req.HasPostgresAgentStores) {
		return nil, errors.New("invalid source Doctor request")
	}
	return req, nil
}

func defaultWait(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func defaultNodeDoctorRunner(ctx context.Context) error {
	nodeBin := "/usr/local/bin/node"
	if _, err := os.Stat(nodeBin); err != nil {
		nodeBin = "node"
	}
	bundled := "/octogee/scripts/bundled-entrypoints/openclaw-boot-sentinel.mjs"
	if _, err := os.Stat(bundled); err == nil {
		cmd := exec.CommandContext(ctx, nodeBin, bundled, "before-start")
		cmd.Stdin = os.Stdin
		cmd.Stdout = os.Stdout
		cmd.Stderr = os.Stderr
		return cmd.Run()
	}
	tsxBin := "/octogee/scripts/node_modules/.bin/tsx"
	tsEntry := "/octogee/scripts/entrypoints/openclaw-boot-sentinel.ts"
	cmd := exec.CommandContext(ctx, tsxBin, tsEntry, "before-start")
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func RunPhase(ctx context.Context, phase string, hasPhase bool, opts Options) error {
	if !hasPhase {
		return errors.New("invalid OpenClaw boot phase: undefined")
	}
	if phase != "before-start" && phase != "healthy" {
		return fmt.Errorf("invalid OpenClaw boot phase: %s", phase)
	}
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	gatewayID, revisionID, releaseKey, err := bootIdentity(lookup)
	if err != nil {
		return err
	}
	client := opts.Client
	if client == nil {
		client = fleetbroker.NewClient(gatewayID, revisionID, fleetbroker.ClientOptions{
			LookupEnv:  lookup,
			HTTPClient: opts.HTTPClient,
		})
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(msg string) {
			_, _ = fmt.Fprintln(os.Stderr, msg)
		}
	}
	openclawBin := opts.OpenClawBinary
	if openclawBin == "" {
		openclawBin = PlatformOpenClawBinary
	}
	installedBuildFn := opts.InstalledOpenClawBuild
	if installedBuildFn == nil {
		installedBuildFn = func() (string, error) {
			return ReadInstalledOpenClawBuild(openclawBin)
		}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	waitFn := opts.Wait
	if waitFn == nil {
		waitFn = defaultWait
	}

	if phase == "healthy" {
		build, err := installedBuildFn()
		if err != nil {
			return err
		}
		err = client.CompleteOpenClawBoot(ctx, fleetbroker.OpenClawBootClaimInput{
			ReleaseKey:    releaseKey,
			OpenClawBuild: build,
		})
		if err != nil {
			if missingBrokerRoute(err, healthyPath) {
				logFn("[openclaw-boot] boot sentinel completion unavailable on this platform release")
				return nil
			}
			return err
		}
		return nil
	}

	build, err := installedBuildFn()
	if err != nil {
		return err
	}

	var claim fleetbroker.OpenClawBootClaim
	deadline := nowFn().Add(waitTimeout)
	pendingRequest := ""
	for {
		c, claimErr := client.ClaimOpenClawBoot(ctx, fleetbroker.OpenClawBootClaimInput{
			ReleaseKey:    releaseKey,
			OpenClawBuild: build,
		})
		if claimErr != nil {
			if pendingRequest != "" {
				return fmt.Errorf("source Doctor claim failed while awaiting installed image proof: %w", claimErr)
			}
			if missingBrokerRoute(claimErr, claimPath) {
				logFn("[openclaw-boot] boot sentinel unavailable on this platform release; starting normally")
				claim = fleetbroker.OpenClawBootClaim{Action: "start"}
				break
			}
			return claimErr
		}
		req, reqErr := validateSourceDoctorRequest(c.SourceDoctor)
		if reqErr != nil {
			return reqErr
		}
		if pendingRequest != "" && (req == nil || req.RequestID != pendingRequest) {
			return errors.New("source Doctor request changed while waiting for installed image proof")
		}
		if c.Action != "wait" {
			claim = c
			break
		}
		if req == nil {
			return errors.New("source Doctor image wait requires an explicit request")
		}
		pendingRequest = req.RequestID
		remaining := deadline.Sub(nowFn())
		if remaining <= 0 {
			return errors.New("source Doctor installed image proof wait timed out")
		}
		logFn("[openclaw-boot] awaiting controller verification of the installed source recovery image")
		sleepFor := waitPollInterval
		if remaining < sleepFor {
			sleepFor = remaining
		}
		if err := waitFn(ctx, sleepFor); err != nil {
			return err
		}
	}

	if claim.Action != "start" && claim.Action != "doctor" {
		return fmt.Errorf("invalid OpenClaw boot claim action: %s", claim.Action)
	}
	if claim.Action == "doctor" && claim.SourceDoctor == nil {
		return errors.New("OpenClaw boot claim requested Doctor without a source request")
	}
	if opts.InspectUserStores != nil {
		if err := opts.InspectUserStores(ctx); err != nil {
			return err
		}
	}
	if claim.Action == "start" || claim.SourceDoctor == nil {
		return nil
	}

	if opts.RepairSourceDoctor != nil {
		logFn("[openclaw-boot] running explicitly requested source Doctor before gateway startup")
		assertCurrent := func() error {
			return client.AssertOpenClawDoctor(ctx, fleetbroker.OpenClawDoctorAssertInput{
				ReleaseKey: releaseKey,
				RequestID:  claim.SourceDoctor.RequestID,
			})
		}
		if err := opts.RepairSourceDoctor(ctx, *claim.SourceDoctor, releaseKey, assertCurrent); err != nil {
			return err
		}
		return client.CompleteOpenClawDoctor(ctx, fleetbroker.OpenClawDoctorCompleteInput{
			ReleaseKey:       releaseKey,
			RequestID:        claim.SourceDoctor.RequestID,
			VerifiedAgentIDs: claim.SourceDoctor.AgentIDs,
		})
	}

	nodeRunner := opts.NodeDoctorRunner
	if nodeRunner == nil {
		nodeRunner = defaultNodeDoctorRunner
	}
	return nodeRunner(ctx)
}

func RunWithIO(ctx context.Context, args []string, opts Options, stderr io.Writer) int {
	phase := ""
	hasPhase := len(args) > 0
	if hasPhase {
		phase = args[0]
	}
	if opts.Log == nil {
		opts.Log = func(msg string) {
			_, _ = fmt.Fprintln(stderr, msg)
		}
	}
	if err := RunPhase(ctx, phase, hasPhase, opts); err != nil {
		_, _ = fmt.Fprintf(stderr, "[openclaw-boot] %s\n", err.Error())
		return 1
	}
	return 0
}

func Run(args []string) int {
	return RunWithIO(context.Background(), args, Options{}, os.Stderr)
}
