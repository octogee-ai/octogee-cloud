package sourcerecovery

import (
	"maps"
	"regexp"
	"strings"
)

var (
	immutableDigest = regexp.MustCompile("@(sha256:[a-f0-9]{64})$")
	sourceCommit    = regexp.MustCompile("^[a-f0-9]{40}$")
)

type Boot struct {
	Gateway, Pod, UID, Action, Release, Request string
	Verified                                    any
	Now                                         int64
}

func millis(v any) int64 {
	switch n := v.(type) {
	case float64:
		if n == float64(int64(n)) && n <= 9007199254740991 {
			return int64(n)
		}
	case int64:
		return n
	case int:
		return int64(n)
	}
	return 0
}

func object(v any) Object { m, _ := v.(Object); return m }
func (a Authority) Doctor(fence, input Object, b Boot) (response, next Object, err error) {
	target, doctor := object(fence["target"]), object(fence["doctor"])
	id, _ := doctor["requestId"].(string)
	sha, _ := input["sourceSha"].(string)
	start := millis(fence["startedAt"])
	if id == "" || strings.Contains(id, "/") || b.Release == "" || b.UID == "" || b.Pod == "" || start <= 0 || fence["kind"] != "source-recovery" || fence["phase"] != "dispatched" || fence["attemptId"] != id || fence["auditId"] != id || fence["gatewayId"] != b.Gateway || target["podUid"] != b.UID || target["podName"] != b.Pod || !sourceCommit.MatchString(sha) || target["sourceSha"] != sha || !Same(target["images"], input["images"]) || !a.Matches(input) || !a.MatchesTarget(target) || len(a.Stores) == 0 {
		return nil, nil, ErrConflict
	}
	if _, failed := doctor["error"]; failed {
		return nil, nil, ErrConflict
	}
	img, _ := object(input["images"])["gateway"].(string)
	digest := immutableDigest.FindStringSubmatch(img)
	if digest == nil {
		return nil, nil, ErrConflict
	}
	proof, installed := fence["installedImage"]
	if installed {
		p := object(proof)
		imageID, _ := p["gatewayImageId"].(string)
		if p["podUid"] != b.UID || millis(p["verifiedAt"]) < start || !strings.HasSuffix(imageID, digest[1]) {
			return nil, nil, ErrConflict
		}
	}
	var ids []string
	var stores []Object
	for _, s := range a.Stores {
		ids = append(ids, s["agentId"].(string))
		stores = append(stores, Object{"agentId": s["agentId"], "schema": s["schema"], "storeId": s["storeId"]})
	}
	started, attempted := doctor["startedAt"]
	done, completed := doctor["completedAt"]
	current := installed && attempted && millis(started) > 0 && doctor["releaseKey"] == b.Release
	success := current && completed && millis(done) >= millis(started) && Same(doctor["verifiedAgentIds"], ids)
	if completed && !success {
		return nil, nil, ErrConflict
	}
	patch := func(fields Object) Object {
		out, d := maps.Clone(fence), maps.Clone(doctor)
		maps.Copy(d, fields)
		out["doctor"] = d
		return out
	}
	switch b.Action {
	case "claim":
		if success {
			return Object{"action": "start"}, nil, nil
		}
		if attempted || len(doctor) != 1 {
			return nil, nil, ErrConflict
		}
		request := Object{"requestId": id, "agentIds": ids, "schedulerStateRecovery": true, "postgresAgentStores": stores}
		if !installed {
			return Object{"action": "wait", "sourceDoctor": request}, nil, nil
		}
		if b.Now < millis(object(proof)["verifiedAt"]) {
			return nil, nil, ErrConflict
		}
		return Object{"action": "doctor", "sourceDoctor": request}, patch(Object{"startedAt": b.Now, "releaseKey": b.Release}), nil
	case "doctor-current":
		if current && b.Request == id {
			return nil, nil, nil
		}
	case "doctor-complete":
		if current && b.Request == id && Same(ids, b.Verified) {
			if success {
				return nil, nil, nil
			}
			if b.Now >= millis(started) {
				return nil, patch(Object{"completedAt": b.Now, "verifiedAgentIds": ids}), nil
			}
		}
	case "healthy":
		if success {
			return nil, nil, nil
		}
	}
	return nil, nil, ErrConflict
}
