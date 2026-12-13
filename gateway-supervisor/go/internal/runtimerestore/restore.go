package runtimerestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/servicelogger"
)

type UserStatePolicyError struct {
	msg string
}

func (e *UserStatePolicyError) Error() string {
	return e.msg
}

type IsolatedRuntimeStateRestoreDeps struct {
	LookupEnv      func(string) string
	Ops            AnchorOps
	Broker         func(gatewayID, revisionID string) BrokerAnchorReader
	VerifyState    func(context.Context, fleetbroker.GatewayStateAnchor) error
	DeferMigration bool
	Log            func(string)
}

type BrokerAnchorReader interface {
	ReadAgentAnchors(ctx context.Context, input fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error)
}

func RunIsolatedRuntimeStateRestore(ctx context.Context, deps IsolatedRuntimeStateRestoreDeps) error {
	lookup := deps.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	logFn := deps.Log
	if logFn == nil {
		logFn = servicelogger.New("builder-runtime-state-restore").Info
	}
	if !isIsolatedClass(lookup("GATEWAY_CLASS")) {
		return nil
	}
	gatewayID := strings.TrimSpace(lookup("GATEWAY_ID"))
	slug, err := identity.UserClaimSlug(lookup)
	if err != nil {
		return &UserStatePolicyError{msg: err.Error()}
	}
	if gatewayID == "" || slug == "" {
		return &UserStatePolicyError{msg: "User PostgreSQL state recovery requires a Gateway ID and verified claim"}
	}
	ops := deps.Ops
	if ops == nil {
		ops = NodeAnchorOps{LookupEnv: lookup}
	}
	stateDir := OpenClawStateRoot(lookup)
	stateFile := LocalStateStorePath(stateDir)
	kind, err := InspectLocalStateStoreKind(ctx, ops, stateFile)
	if err != nil {
		return &UserStatePolicyError{
			msg: fmt.Sprintf("Cannot inspect retained user state at %s; repair the local state before restarting: %v", stateFile, err),
		}
	}
	if kind == StateStoreSQLite {
		if deps.DeferMigration {
			logFn("restore preserved SQLite state for held native migration; gateway startup remains blocked")
			return nil
		}
		return &UserStatePolicyError{
			msg: "Retained SQLite user state requires an offline native database port --family state --to postgres; refusing checkpoint restore or engine-selector changes",
		}
	}
	if kind == StateStoreAnchor {
		logFn("restore preserved PostgreSQL state anchor")
		return nil
	}
	brokerFn := deps.Broker
	if brokerFn == nil {
		brokerFn = func(gwID, revID string) BrokerAnchorReader {
			return fleetbroker.NewClient(gwID, revID, fleetbroker.ClientOptions{LookupEnv: lookup})
		}
	}
	client := brokerFn(gatewayID, strings.TrimSpace(lookup("GATEWAY_REVISION_ID")))
	recorded, err := client.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{Slug: slug})
	if err != nil {
		return err
	}
	if recorded.State != nil {
		if _, err := LandGatewayStateAnchor(ctx, ops, stateDir, *recorded.State, deps.VerifyState); err != nil {
			return err
		}
		logFn("restore recovered recorded PostgreSQL state anchor")
	} else {
		logFn("restore no recorded PostgreSQL state anchor")
	}
	return nil
}

func RunIsolatedRuntimeStateRestoreCommand(args []string) int {
	deferMigration := false
	for _, arg := range args {
		if arg == "--defer-builder-store-migration" {
			deferMigration = true
		}
	}
	logger := servicelogger.New("builder-runtime-state-restore")
	err := RunIsolatedRuntimeStateRestore(context.Background(), IsolatedRuntimeStateRestoreDeps{
		DeferMigration: deferMigration,
		Log:            logger.Info,
	})
	if err != nil {
		logger.Error(fmt.Sprintf("[runtime-state] restore failed: %v", err))
		var policyErr *UserStatePolicyError
		if errors.As(err, &policyErr) {
			return 2
		}
		return 1
	}
	return 0
}

type AgentAnchorRestoreResult struct {
	Landed    []string
	Preserved []string
	State     string
	Skipped   bool
}

type AgentAnchorRestoreInput struct {
	LookupEnv       func(string) string
	Ops             AnchorOps
	Broker          BrokerAnchorReader
	ReadConfig      func() (map[string]any, error)
	VerifyAgent     func(context.Context, fleetbroker.AgentAnchor) error
	InitializeHost  func(context.Context, string) error
	PrepareHost     func(ctx context.Context, stateDir string, noRecordedHostAnchors bool) (bool, error)
	VerifyState     func(context.Context, fleetbroker.GatewayStateAnchor) error
	VerifyAuxiliary func(context.Context, fleetbroker.AuxiliaryAnchor) error
	Log             func(string)
}

func readDefaultOpenClawConfig(lookup func(string) string) (map[string]any, error) {
	cfgPath := strings.TrimSpace(lookup("OPENCLAW_CONFIG_PATH"))
	if cfgPath == "" {
		openclawDir := strings.TrimSpace(lookup("OPENCLAW_DIR"))
		if openclawDir == "" {
			home := strings.TrimSpace(lookup("HOME"))
			if home == "" {
				openclawDir = identity.DefaultOpenClawDir
			} else {
				openclawDir = filepath.Join(home, ".openclaw")
			}
		}
		cfgPath = filepath.Join(openclawDir, "openclaw.json")
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, fmt.Errorf("invalid openclaw config at %s", cfgPath)
	}
	return obj, nil
}

func RunAgentAnchorRestore(ctx context.Context, input AgentAnchorRestoreInput) (AgentAnchorRestoreResult, error) {
	lookup := input.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	logFn := input.Log
	if logFn == nil {
		logFn = servicelogger.New("agent-anchor-restore").Info
	}
	var slug string
	if strings.TrimSpace(lookup("GATEWAY_CLASS")) != "shared" {
		var sErr error
		slug, sErr = identity.UserClaimSlug(lookup)
		if sErr != nil {
			return AgentAnchorRestoreResult{}, sErr
		}
	}
	if slug == "" {
		return AgentAnchorRestoreResult{Skipped: true}, nil
	}
	readCfg := input.ReadConfig
	if readCfg == nil {
		readCfg = func() (map[string]any, error) {
			return readDefaultOpenClawConfig(lookup)
		}
	}
	cfg, err := readCfg()
	if err != nil {
		return AgentAnchorRestoreResult{}, err
	}
	configuredSet := map[string]bool{}
	for _, id := range AgentIDsFromConfig(cfg) {
		configuredSet[id] = true
	}
	broker := input.Broker
	if broker == nil {
		broker = fleetbroker.NewClient(strings.TrimSpace(lookup("GATEWAY_ID")), strings.TrimSpace(lookup("GATEWAY_REVISION_ID")), fleetbroker.ClientOptions{LookupEnv: lookup})
	}
	recorded, err := broker.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{Slug: slug})
	if err != nil {
		return AgentAnchorRestoreResult{}, err
	}
	ops := input.Ops
	if ops == nil {
		ops = NodeAnchorOps{LookupEnv: lookup}
	}
	stateRoot := OpenClawStateRoot(lookup)
	noRecordedHostAnchors := recorded.State == nil && len(recorded.Auxiliary) == 0
	var preparedHost bool
	if input.PrepareHost != nil {
		preparedHost, err = input.PrepareHost(ctx, stateRoot, noRecordedHostAnchors)
	} else {
		preparedHost, err = PrepareFreshIsolatedPostgresState(ctx, ops, stateRoot, lookup, noRecordedHostAnchors, nil)
	}
	if err != nil {
		return AgentAnchorRestoreResult{}, err
	}
	landedState := ""
	if recorded.State != nil && ClusterIsolatedGateway(lookup) {
		landedState, err = LandGatewayStateAnchor(ctx, ops, stateRoot, *recorded.State, input.VerifyState)
		if err != nil {
			return AgentAnchorRestoreResult{}, err
		}
	}
	if err := LandAuxiliaryAnchors(ctx, ops, stateRoot, recorded.Auxiliary, input.VerifyAuxiliary); err != nil {
		return AgentAnchorRestoreResult{}, err
	}
	if len(recorded.Auxiliary) > 0 {
		logFn(fmt.Sprintf("[agent-anchors] restored and verified %d auxiliary anchor(s) for %s", len(recorded.Auxiliary), slug))
	}
	if preparedHost {
		logFn(fmt.Sprintf("[agent-anchors] prepared Native PostgreSQL state before first import for %s", slug))
	} else if input.InitializeHost != nil {
		if err := input.InitializeHost(ctx, stateRoot); err != nil {
			return AgentAnchorRestoreResult{}, err
		}
	} else {
		if err := InitializeIsolatedNativeState(ctx, ops, stateRoot, nil, lookup); err != nil {
			return AgentAnchorRestoreResult{}, err
		}
	}
	verifyAgent := input.VerifyAgent
	if verifyAgent == nil {
		verifyAgent = func(c context.Context, a fleetbroker.AgentAnchor) error {
			return VerifyAgentAnchorInPostgres(c, ops, a)
		}
	}
	var filtered []fleetbroker.AgentAnchor
	for _, a := range recorded.Anchors {
		if configuredSet[a.AgentID] {
			filtered = append(filtered, a)
		}
	}
	landed, preserved, err := LandAgentAnchors(ctx, ops, stateRoot, filtered, verifyAgent)
	if err != nil {
		return AgentAnchorRestoreResult{}, err
	}
	logFn(fmt.Sprintf("[agent-anchors] landed %d agent anchor(s) for %s; %d already present; %d recorded",
		len(landed), slug, len(preserved), len(recorded.Anchors)))
	if landedState == "" {
		return AgentAnchorRestoreResult{Landed: landed, Preserved: preserved, Skipped: false}, nil
	}
	stateWord := "already present"
	if landedState == "landed" {
		stateWord = "landed"
	}
	logFn(fmt.Sprintf("[agent-anchors] gateway state anchor for %s %s", slug, stateWord))
	return AgentAnchorRestoreResult{Landed: landed, Preserved: preserved, State: landedState, Skipped: false}, nil
}

func RunAgentAnchorRestoreCommand(args []string) int {
	_ = args
	logger := servicelogger.New("agent-anchor-restore")
	if _, err := RunAgentAnchorRestore(context.Background(), AgentAnchorRestoreInput{Log: logger.Info}); err != nil {
		logger.Error(fmt.Sprintf("[agent-anchors] restore failed: %v", err))
		return 1
	}
	return 0
}
