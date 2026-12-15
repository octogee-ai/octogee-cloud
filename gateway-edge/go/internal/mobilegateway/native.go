package mobilegateway

import (
	"context"
	"encoding/json"
	"errors"
)

type nativeDevice struct {
	DeviceID  string        `json:"deviceId"`
	PublicKey string        `json:"publicKey"`
	Role      string        `json:"role"`
	Roles     []string      `json:"roles"`
	Tokens    []nativeToken `json:"tokens"`
}

type nativeToken struct {
	Role        string `json:"role"`
	CreatedAtMs any    `json:"createdAtMs"`
	RotatedAtMs any    `json:"rotatedAtMs"`
	RevokedAtMs any    `json:"revokedAtMs"`
}

func pairedDevice(raw json.RawMessage, binding *Binding, role string) (*nativeDevice, error) {
	var list struct {
		Paired []nativeDevice `json:"paired"`
	}
	if err := json.Unmarshal(raw, &list); err != nil || list.Paired == nil {
		return nil, errors.New("Invalid native device list")
	}
	for i := range list.Paired {
		d := &list.Paired[i]
		if d.DeviceID != binding.DeviceID || d.PublicKey != binding.PublicKey {
			continue
		}
		if d.Role == role {
			return d, nil
		}
		for _, r := range d.Roles {
			if r == role {
				return d, nil
			}
		}
	}
	return nil, nil
}

func tokenGeneration(d *nativeDevice, role string) int64 {
	for _, t := range d.Tokens {
		if t.Role != role {
			continue
		}
		if t.RevokedAtMs != nil && t.RevokedAtMs != false && t.RevokedAtMs != float64(0) {
			return 0
		}
		generation := t.RotatedAtMs
		if generation == nil {
			generation = t.CreatedAtMs
		}
		if g, ok := integer(generation); ok && g > 0 {
			return g
		}
		return 0
	}
	return 0
}

func currentTokens(binding *Binding, d *nativeDevice) bool {
	node, operator := tokenGeneration(d, "node"), tokenGeneration(d, "operator")
	if node == 0 || operator == 0 || binding.NodeTokenIssuedAtMs != node {
		return false
	}
	for _, t := range binding.HTTPTokens {
		if t.IssuedAtMs == operator {
			return true
		}
	}
	return false
}

func checkNative(ctx context.Context, broker Broker, rpc RPC, enrollments *Enrollments, binding *Binding, role string) error {
	if err := enrollments.settle(ctx, binding.ID); err != nil {
		return err
	}
	raw, err := rpc(ctx, "device.pair.list", map[string]any{})
	if err != nil {
		return err
	}
	return checkNativeFrom(ctx, broker, rpc, enrollments, binding, raw, role)
}

func checkNativeFrom(ctx context.Context, broker Broker, rpc RPC, enrollments *Enrollments, binding *Binding, raw json.RawMessage, role string) error {
	paired, err := pairedDevice(raw, binding, role)
	if err != nil {
		return err
	}
	if paired != nil && currentTokens(binding, paired) {
		return nil
	}
	if err := enrollments.settle(ctx, binding.ID); err != nil {
		return err
	}
	current, err := broker.Call(ctx, "authorize", binding.ID, nil)
	if err != nil {
		return err
	}
	if raw, err = rpc(ctx, "device.pair.list", map[string]any{}); err != nil {
		return err
	}
	if paired, err = pairedDevice(raw, current, role); err != nil {
		return err
	}
	if enrollments.rotating(binding.ID) {
		return checkNative(ctx, broker, rpc, enrollments, current, role)
	}
	if paired != nil && currentTokens(current, paired) {
		return nil
	}
	if err := enrollments.revoke(ctx, broker, binding.ID, 0); err != nil {
		return err
	}
	return errors.New("Native mobile credentials no longer match the enrollment")
}
