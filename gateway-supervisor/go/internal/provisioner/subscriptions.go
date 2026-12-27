package provisioner

import (
	"context"
	"encoding/json"
	"errors"
	"os"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/fleetbroker"
)

type subscriptionInput struct {
	AgentIDs     []string                             `json:"agentIds,omitempty"`
	Credentials  []fleetbroker.SubscriptionCredential `json:"credentials"`
	Disconnected []string                             `json:"disconnected"`
	Action       string                               `json:"action"`
	AgentID      string                               `json:"agentId,omitempty"`
	FlowID       string                               `json:"flowId,omitempty"`
	Code         string                               `json:"code,omitempty"`
}

type subscriptionCall func(context.Context, string, subscriptionInput) (json.RawMessage, error)

type nativeSubscriptionManager struct {
	openclawDir string
	lookup      func(string) string
	rpc         GatewayRPCClient
	logFn       func(string)
	deviceAuth  *deviceAuthManager
	claudeSso   *claudeSsoManager
	googlePlan  *googlePlanManager
}

func newNativeSubscriptionManager(openclawDir string, lookup func(string) string, rpc GatewayRPCClient, internalKey string, logFn func(string)) *nativeSubscriptionManager {
	if lookup == nil {
		lookup = os.Getenv
	}
	if logFn == nil {
		logFn = func(string) {}
	}
	return &nativeSubscriptionManager{
		openclawDir: openclawDir,
		lookup:      lookup,
		rpc:         rpc,
		logFn:       logFn,
		deviceAuth:  newDeviceAuthManager(openclawDir, internalKey, lookup, logFn),
		claudeSso:   newClaudeSsoManager(openclawDir, internalKey, lookup, logFn),
		googlePlan:  newGooglePlanManager(openclawDir, internalKey, lookup, logFn),
	}
}

func (m *nativeSubscriptionManager) close() {}

func marshalSubscriptionValue(v any) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage("null"), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

func (m *nativeSubscriptionManager) call(ctx context.Context, provider string, in subscriptionInput) (json.RawMessage, error) {
	switch provider {
	case "profiles":
		return reconcileOpenClawProfiles(ctx, m.openclawDir, m.lookup("HOME"), in, m.rpc, m.lookup, m.logFn)
	case "device-auth":
		switch in.Action {
		case "start":
			res, err := m.deviceAuth.start(ctx, in.AgentID)
			if err != nil {
				return nil, err
			}
			return marshalSubscriptionValue(res)
		case "status":
			res := m.deviceAuth.status(in.FlowID)
			if res == nil {
				return json.RawMessage("null"), nil
			}
			return marshalSubscriptionValue(res)
		default:
			return nil, errors.New("unexpected submission")
		}
	case "claude-sso":
		switch in.Action {
		case "start":
			res, err := m.claudeSso.start(ctx, in.AgentID)
			if err != nil {
				return nil, err
			}
			return marshalSubscriptionValue(res)
		case "status":
			res := m.claudeSso.status(in.FlowID)
			if res == nil {
				return json.RawMessage("null"), nil
			}
			return marshalSubscriptionValue(res)
		case "submit":
			res := m.claudeSso.submit(in.FlowID, in.Code)
			if res == nil {
				return json.RawMessage("null"), nil
			}
			return marshalSubscriptionValue(res)
		default:
			return nil, errors.New("unexpected submission")
		}
	case "google-plan":
		switch in.Action {
		case "start":
			res, err := m.googlePlan.start(in.AgentID)
			if err != nil {
				return nil, err
			}
			return marshalSubscriptionValue(res)
		case "status":
			res := m.googlePlan.status(in.FlowID)
			if res == nil {
				return json.RawMessage("null"), nil
			}
			return marshalSubscriptionValue(res)
		case "submit":
			res := m.googlePlan.submit(ctx, in.FlowID, in.Code)
			if res == nil {
				return json.RawMessage("null"), nil
			}
			return marshalSubscriptionValue(res)
		default:
			return nil, errors.New("unexpected submission")
		}
	default:
		return nil, errors.New("sign-in unavailable")
	}
}
