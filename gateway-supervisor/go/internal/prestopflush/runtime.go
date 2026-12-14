package prestopflush

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/runtimerestore"
)

type AnchorBrokerAPI interface {
	ReportAgentAnchors(ctx context.Context, input fleetbroker.ReportAgentAnchorsInput) error
	ReadAgentAnchors(ctx context.Context, input fleetbroker.ReadAgentAnchorsInput) (fleetbroker.AgentAnchorsResponse, error)
}

type CheckpointUserAnchorsDeps struct {
	StateDir        string
	Slug            string
	GatewayID       string
	Config          map[string]any
	Broker          AnchorBrokerAPI
	Ops             runtimerestore.AnchorOps
	VerifyAgent     func(context.Context, fleetbroker.AgentAnchor) error
	VerifyState     func(context.Context, fleetbroker.GatewayStateAnchor) error
	VerifyAuxiliary func(context.Context, fleetbroker.AuxiliaryAnchor) error
}

func sameAnchorIdentity(leftStoreID, leftSchema, rightStoreID, rightSchema string) bool {
	return leftStoreID == rightStoreID && leftSchema == rightSchema
}

func CheckpointUserStoreAnchors(ctx context.Context, input CheckpointUserAnchorsDeps) error {
	ops := input.Ops
	if ops == nil {
		ops = runtimerestore.NodeAnchorOps{}
	}
	configuredAgentIDs := runtimerestore.AgentIDsFromConfig(input.Config)
	anchors, err := runtimerestore.ReadLocalAgentAnchors(ctx, ops, input.StateDir, configuredAgentIDs)
	if err != nil {
		return err
	}
	state, err := runtimerestore.ReadLocalGatewayStateAnchor(ctx, ops, input.StateDir)
	if err != nil {
		return err
	}
	auxiliary, err := runtimerestore.ReadLocalAuxiliaryAnchors(ctx, ops, input.StateDir)
	if err != nil {
		return err
	}
	if state == nil || len(anchors) == 0 {
		return errors.New("User migration requires native state and agent anchors before durable checkpoint")
	}
	verifyState := input.VerifyState
	if verifyState == nil {
		verifyState = func(c context.Context, a fleetbroker.GatewayStateAnchor) error {
			return runtimerestore.VerifyGatewayStateAnchorInPostgres(c, ops, a)
		}
	}
	verifyAgent := input.VerifyAgent
	if verifyAgent == nil {
		verifyAgent = func(c context.Context, a fleetbroker.AgentAnchor) error {
			return runtimerestore.VerifyAgentAnchorInPostgres(c, ops, a)
		}
	}
	verifyAux := input.VerifyAuxiliary
	if verifyAux == nil {
		verifyAux = func(c context.Context, a fleetbroker.AuxiliaryAnchor) error {
			return runtimerestore.VerifyAuxiliaryAnchorInPostgres(c, ops, a)
		}
	}
	if err := verifyState(ctx, *state); err != nil {
		return err
	}
	for _, a := range anchors {
		if err := verifyAgent(ctx, a); err != nil {
			return err
		}
	}
	for _, a := range auxiliary {
		if err := verifyAux(ctx, a); err != nil {
			return err
		}
	}
	if err := input.Broker.ReportAgentAnchors(ctx, fleetbroker.ReportAgentAnchorsInput{
		Slug:               input.Slug,
		Anchors:            anchors,
		ConfiguredAgentIDs: configuredAgentIDs,
		State:              state,
		Auxiliary:          auxiliary,
	}); err != nil {
		return err
	}
	recorded, err := input.Broker.ReadAgentAnchors(ctx, fleetbroker.ReadAgentAnchorsInput{Slug: input.Slug})
	if err != nil {
		return err
	}
	if recorded.State == nil || !sameAnchorIdentity(recorded.State.StoreID, recorded.State.Schema, state.StoreID, state.Schema) {
		return errors.New("User store anchors were not durably recorded; keep the source held and deploy the matching fleet broker before retrying")
	}
	recordedAgents := make(map[string]fleetbroker.AgentAnchor, len(recorded.Anchors))
	for _, a := range recorded.Anchors {
		recordedAgents[a.AgentID] = a
	}
	for _, a := range anchors {
		rec, ok := recordedAgents[a.AgentID]
		if !ok || !sameAnchorIdentity(rec.StoreID, rec.Schema, a.StoreID, a.Schema) {
			return errors.New("User store anchors were not durably recorded; keep the source held and deploy the matching fleet broker before retrying")
		}
	}
	recordedAux := make(map[string]fleetbroker.AuxiliaryAnchor, len(recorded.Auxiliary))
	for _, a := range recorded.Auxiliary {
		recordedAux[a.Family] = a
	}
	for _, a := range auxiliary {
		rec, ok := recordedAux[a.Family]
		if !ok || !sameAnchorIdentity(rec.StoreID, rec.Schema, a.StoreID, a.Schema) {
			return errors.New("User store anchors were not durably recorded; keep the source held and deploy the matching fleet broker before retrying")
		}
	}
	return nil
}

type ScheduleCheckpointer func(ctx context.Context, slug, gatewayID string) error

const nodeScheduleCheckpointScript = `
import { checkpointGatewaySchedules } from "/octogee/scripts/lib/gateway-schedule-observer.js";
import { createGatewayRpc } from "/octogee/scripts/lib/gateway-rpc.js";
import { createFleetBrokerClient } from "/octogee/scripts/lib/fleet-broker-client.js";
const [slug, gatewayId] = process.argv.slice(1);
const broker = createFleetBrokerClient(gatewayId);
const rpc = createGatewayRpc({ allowLegacyGatewayTokenFallback: true, connectTimeoutMs: 3000, callTimeoutMs: 3000 });
await checkpointGatewaySchedules({ broker, rpc, log: (m) => console.error(m) }, { requireSlug: slug });
`

func DefaultScheduleCheckpointer(lookup func(string) string) ScheduleCheckpointer {
	return func(ctx context.Context, slug, gatewayID string) error {
		tsxBin := "/octogee/scripts/node_modules/.bin/tsx"
		if _, err := os.Stat(tsxBin); err != nil {
			tsxBin = "tsx"
		}
		tmpDir, err := os.MkdirTemp("", "octogee-schedule-cp-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()
		scriptPath := filepath.Join(tmpDir, "checkpoint.mts")
		if err := os.WriteFile(scriptPath, []byte(nodeScheduleCheckpointScript), 0o600); err != nil {
			return err
		}
		cmd := exec.CommandContext(ctx, tsxBin, scriptPath, slug, gatewayID)
		if lookup != nil {
			overrides := map[string]string{}
			for _, k := range []string{"PATH", "HOME", "OPENCLAW_DIR", "OPENCLAW_CONFIG_PATH", "OPENCLAW_STATE_DIR", "GATEWAY_ID", "GATEWAY_CLASS", "FLEET_BROKER_URL", "OCTOGEE_API_SA_TOKEN_PATH"} {
				if v := lookup(k); v != "" {
					overrides[k] = v
				}
			}
			var envList []string
			for _, e := range os.Environ() {
				k, _, ok := strings.Cut(e, "=")
				if _, overridden := overrides[k]; ok && !overridden {
					envList = append(envList, e)
				}
			}
			for k, v := range overrides {
				envList = append(envList, fmt.Sprintf("%s=%s", k, v))
			}
			cmd.Env = envList
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			detail := strings.TrimSpace(stderr.String())
			if detail == "" {
				detail = err.Error()
			}
			return errors.New(detail)
		}
		return nil
	}
}
