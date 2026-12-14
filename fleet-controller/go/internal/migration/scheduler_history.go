package migration

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
)

type retirementRecord = map[string]any

func retirementText(m retirementRecord, k string) string { s, _ := m[k].(string); return s }
func retirementObject(m retirementRecord, k string) retirementRecord {
	r, _ := m[k].(retirementRecord)
	return r
}
func retirementTime(m retirementRecord, k string) int64 {
	switch t := m[k].(type) {
	case float64:
		if t > 0 && t <= 9007199254740991 && float64(int64(t)) == t {
			return int64(t)
		}
	case int64:
		if t > 0 {
			return t
		}
	case int:
		if t > 0 {
			return int64(t)
		}
	}
	return 0
}

var instanceNumber = regexp.MustCompile("^[1-9][0-9]{0,19}$")
var prewarmSHA = regexp.MustCompile("^[0-9a-f]{40}$")

type parkedEdge struct {
	from, to, image string
	start, end      int64
}

// Count candidate attempts before validating their timestamps. A partially
// recorded second attempt makes the replacement ambiguous.
func uniqueAttempt(ops []platformstate.OperationRecord, image string, after, before, now int64) *platformstate.OperationRecord {
	var match *platformstate.OperationRecord
	for i := range ops {
		op := &ops[i]
		if op.Input["bootImageId"] != image || op.FirstStartedAt == nil || *op.FirstStartedAt < after || before != 0 && (op.CompletedAt == nil || *op.CompletedAt > before) {
			continue
		}
		if match != nil || op.StartedAt == nil || op.CompletedAt == nil || op.CreatedAt > *op.FirstStartedAt || *op.FirstStartedAt >= *op.StartedAt || *op.StartedAt > *op.CompletedAt || *op.CompletedAt > now {
			return nil
		}
		match = op
	}
	return match
}

func parkedEvidence(op platformstate.OperationRecord, now int64) parkedEdge {
	var edge parkedEdge
	if op.CompletedAt == nil || op.FirstStartedAt == nil && op.StartedAt == nil {
		return edge
	}
	var start, retry int64
	if op.StartedAt != nil {
		start = *op.StartedAt
	}
	if op.FirstStartedAt != nil {
		start = *op.FirstStartedAt
	}
	retry = start
	if op.StartedAt != nil {
		retry = *op.StartedAt
	}
	end := *op.CompletedAt
	image := retirementText(op.Input, "bootImageId")
	if !instanceNumber.MatchString(image) || op.CreatedAt > start || start < 1 || start > retry || retry > end || end > now {
		return edge
	}
	from, to := retirementText(op.Output, "previousInstanceId"), retirementText(op.Output, "instanceId")
	if op.Output["prewarmState"] != "parked" || op.Output["bootImageId"] != image || !instanceNumber.MatchString(from) || !instanceNumber.MatchString(to) {
		return edge
	}
	var found bool
	for _, raw := range op.Steps {
		st, _ := raw.(retirementRecord)
		if st["name"] != "verify-prewarmed-computer" {
			continue
		}
		t := retirementTime(st, "completedAt")
		if found || st["status"] != "done" || st["detail"] != "instance="+to+" bootImage="+image || t < start || t > end {
			return edge
		}
		found = true
	}
	if found {
		edge = parkedEdge{from, to, image, start, end}
	}
	return edge
}

// A fork, a loop, or a time reversal breaks the chain even if one branch
// happens to reach the attached guest.
func parkedPath(edges []parkedEdge, from, to string, after int64) []parkedEdge {
	next := map[string]parkedEdge{}
	for _, edge := range edges {
		if _, ok := next[edge.from]; ok {
			next[edge.from] = parkedEdge{}
		} else {
			next[edge.from] = edge
		}
	}
	var path []parkedEdge
	seen := map[string]bool{from: true}
	for from != to {
		edge := next[from]
		if edge.to == "" || seen[edge.to] || edge.start < after {
			return nil
		}
		path = append(path, edge)
		from, after = edge.to, edge.end
		seen[from] = true
	}
	return path
}

// Historical parked replacements predate explicit custody on every image.
// Accept only a unique journal chain or one gap with independent Compute
// history and an unambiguous readiness receipt for its successor.
func historicalBoot(r, image retirementRecord, current string, prior *platformstate.OperationRecord, ops []platformstate.OperationRecord, now int64) (*compute.BootReplacementWindow, error) {
	if prior == nil || prior.CompletedAt == nil {
		return nil, errRetirement
	}
	original, gw := retirementText(r, "instanceId"), retirementText(r, "sourceGatewayId")
	generation, err := strconv.ParseInt(strings.TrimPrefix(prior.ID, "builder-return-"+gw+"-g"), 10, 53)
	park := retirementObject(prior.Output, "nativeSourcePark")["parked"]
	if err != nil || generation < 1 || prior.ID != fmt.Sprintf("builder-return-%s-g%d", gw, generation) || prior.InputUID == nil || *prior.InputUID != r["uid"] || park != "stopped" && park != "suspended" {
		return nil, errRetirement
	}
	prev := retirementText(retirementObject(image, "sourceComputer"), "instanceId")
	id := retirementText(image, "id")
	if image["operationId"] != "boot-"+gw+"-"+prev+"-"+id || !instanceNumber.MatchString(current) || prev == current {
		return nil, errRetirement
	}
	var edges, confirmations []parkedEdge
	var gaps []platformstate.OperationRecord
	for _, op := range ops {
		if op.Kind != "prewarm-gateway" || op.Status != "succeeded" || op.InputUID == nil || *op.InputUID != r["uid"] || op.Input["uid"] != r["uid"] || op.Input["gatewayId"] != gw || op.GatewayID == nil || *op.GatewayID != gw || retirementTime(op.Input, "generation") != generation || !prewarmSHA.MatchString(retirementText(op.Input, "sourceSha")) {
			continue
		}
		if op.Output["prewarmState"] == "ineligible" {
			gaps = append(gaps, op)
			continue
		}
		edge := parkedEvidence(op, now)
		switch {
		case edge.start == 0:
			continue
		case edge.from == edge.to:
			confirmations = append(confirmations, edge)
		default:
			edges = append(edges, edge)
		}
	}
	returned := *prior.CompletedAt
	matches := func(path []parkedEdge) bool {
		n := len(path)
		return n >= 2 && path[n-2].image == retirementObject(image, "previous")["id"] && path[n-1].image == id && path[n-1].from == prev
	}
	if matches(parkedPath(edges, original, current, returned)) {
		return nil, nil
	}
	var windows []compute.BootReplacementWindow
	for _, before := range edges {
		path := parkedPath(edges, original, before.to, returned)
		if len(path) == 0 || path[len(path)-1] != before {
			continue
		}
		hasNext := false
		for _, e := range edges {
			if e.from == before.to {
				hasNext = true
				break
			}
		}
		if hasNext {
			continue
		}
		try := func(to, image string, deadline, ready int64) {
			gap := uniqueAttempt(gaps, image, before.end, deadline, now)
			if gap == nil {
				return
			}
			if ready == 0 {
				ready = *gap.CompletedAt
			}
			bridge := parkedEdge{before.to, to, image, *gap.FirstStartedAt, ready}
			if matches(parkedPath(append(edges, bridge), original, current, returned)) {
				windows = append(windows, compute.BootReplacementWindow{InstanceName: retirementText(r, "instanceName"), Zone: retirementText(r, "zone"), PreviousInstanceID: before.to, InstanceID: to, StartedAt: *gap.FirstStartedAt, EndedAt: *gap.StartedAt})
			}
		}
		if before.to == prev {
			try(current, id, 0, 0)
		}
		for _, ready := range confirmations {
			if ready.to != current {
				try(ready.to, ready.image, ready.start, ready.end)
			}
		}
	}
	if len(windows) != 1 {
		return nil, errRetirement
	}
	return &windows[0], nil
}
