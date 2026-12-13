package adminapi

import (
	"context"
	"errors"
	"net/http"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

type scalerWrite struct {
	expected     *int64
	replacements []map[string]any
}

func parseScalerWrite(v any) (scalerWrite, error) {
	var w scalerWrite
	data, _ := v.(map[string]any)
	seq, ok := data["expectedSequence"]
	if !ok {
		return w, errors.New("automationState.expectedSequence required")
	}
	if seq != nil {
		n, ok := parseJSONNumberInt64(seq)
		if !ok || n < 0 || n >= 9007199254740991 {
			return w, errors.New("invalid automation sequence")
		}
		w.expected = &n
	}
	pairs, ok := data["replacements"].([]any)
	if !ok && data["replacements"] != nil {
		return w, errors.New("invalid replacement list")
	}
	used := map[string]bool{}
	for _, v := range pairs {
		p, _ := v.(map[string]any)
		source, target := asString(p["sourceGatewayId"]), asString(p["targetGatewayId"])
		at, ok := parseJSONNumberInt64(p["updatedAt"])
		if !ok || at < 0 || at > 9007199254740991 || !isValidGatewayID(source) || !isValidGatewayID(target) || source == target || used[source] || used[target] {
			return w, errors.New("invalid or duplicate replacement pair")
		}
		used[source], used[target] = true, true
		w.replacements = append(w.replacements, map[string]any{"sourceGatewayId": source, "targetGatewayId": target, "updatedAt": at})
	}
	return w, nil
}
func (w scalerWrite) matches(cur *platformstate.SharedPoolScalerState) bool {
	if w.expected == nil {
		return cur == nil
	}
	return cur != nil && cur.ActionSequence == *w.expected
}
func (w scalerWrite) next() int64 {
	if w.expected == nil {
		return 1
	}
	return *w.expected + 1
}
func (w scalerWrite) put(ctx context.Context, tx *platformstate.Store, at int64, last map[string]any) error {
	cur, err := tx.ControllerState.GetSharedPoolScaler(ctx)
	if err != nil {
		return err
	}
	if !w.matches(cur) {
		return &HTTPRefusalError{Status: http.StatusConflict, Body: map[string]any{"error": "automation sequence conflict"}}
	}
	fence := &platformstate.SharedPoolScalerFence{ActionSequence: w.expected}
	if cur != nil {
		fence.Revision = cur.Revision
		if last == nil {
			last = cur.LastAction
		}
	}
	return tx.ControllerState.PutSharedPoolScaler(ctx, platformstate.SharedPoolScalerState{SchemaVersion: 1, ActionSequence: w.next(), LastActionAt: &at, Replacements: w.replacements, LastAction: last, UpdatedAt: &at}, cur == nil, fence)
}
