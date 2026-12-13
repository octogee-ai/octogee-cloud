package sourcerecovery

import (
	"maps"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func (a Authority) Predecessor(op *platformstate.OperationRecord, f Object, fingerprint func(any) string) (Object, error) {
	if op == nil || op.ID == "" || op.Status != "failed" || op.Kind != "restart-gateway" || op.Input["gatewayId"] != a.Root["gatewayId"] || op.StartedAt == nil || *op.StartedAt <= 0 || op.CompletedAt == nil || *op.CompletedAt < *op.StartedAt || op.CancellationRequestedAt != nil || op.SourceRuntimeRecovery != nil || op.SourceRecoverySupersededBy != nil || op.Input["restoreRecovery"] != nil || op.Error == nil {
		return nil, ErrConflict
	}
	src := object(op.Input["sourceRecovery"])
	target, doctor := object(f["target"]), object(f["doctor"])
	if f["phase"] != "dispatched" || f["kind"] != "source-recovery" || f["attemptId"] != op.ID || f["auditId"] != op.ID || f["gatewayId"] != a.Root["gatewayId"] || doctor["requestId"] != op.ID || target["sourceSha"] != src["sourceSha"] || !Same(target["images"], src["images"]) || !a.Matches(src) || !a.MatchesTarget(target) {
		return nil, ErrConflict
	}
	name, _ := target["podName"].(string)
	uid, _ := target["podUid"].(string)
	if name == "" || uid == "" {
		return nil, ErrConflict
	}
	switch *op.Error {
	case "another source operation is active":
		if len(doctor) != 1 || src["supersede"] != nil {
			return nil, ErrConflict
		}
	case "source repair is not ready; outcome remains fenced":
		proof := object(f["installedImage"])
		key, _ := doctor["releaseKey"].(string)
		at := millis(doctor["startedAt"])
		if len(doctor) != 3 && len(doctor) != 5 || millis(f["startedAt"]) < *op.StartedAt || !immutableDigest.MatchString(valueString(proof["gatewayImageId"])) || millis(proof["verifiedAt"]) > at || at > *op.CompletedAt || key == "" || strings.TrimSpace(key) != key || len(key) > 512 {
			return nil, ErrConflict
		}
		if len(doctor) == 5 && (millis(doctor["completedAt"]) < at || millis(doctor["completedAt"]) > *op.CompletedAt) {
			return nil, ErrConflict
		}
		_, _, err := a.Doctor(f, src, Boot{Gateway: valueString(a.Root["gatewayId"]), Pod: name, UID: uid, Release: key, Request: op.ID, Action: "doctor-current"})
		if err != nil {
			return nil, ErrConflict
		}
	default:
		return nil, ErrConflict
	}
	input := maps.Clone(op.Input)
	copySrc := maps.Clone(src)
	delete(copySrc, "supersede")
	input["sourceRecovery"] = copySrc
	return Object{"operationId": op.ID, "input": input, "inputFingerprint": fingerprint(op.Input), "startedAt": *op.StartedAt, "completedAt": *op.CompletedAt, "error": *op.Error, "fence": f}, nil
}

func valueString(v any) string { s, _ := v.(string); return s }
