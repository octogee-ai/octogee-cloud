package surgeopenclaw

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
)

const (
	SurgeOpenClawProcessSocketFile = ".surge-openclaw-process-gate.sock"
	SurgeOpenClawProcessGateFile   = ".surge-openclaw-process-gate.json"
	SurgeOpenClawPIDFile           = ".surge-openclaw-process.pid"
	SurgeReadinessMarker           = ".surge-handoff-ready.json"
)

var supervisorActions = map[string]bool{
	"status":                 true,
	"hold":                   true,
	"rehold":                 true,
	"rehold-released-target": true,
	"claim":                  true,
	"finalize-cancellation":  true,
	"release-target":         true,
	"hold-normal":            true,
	"migrate-builder-stores": true,
	"hydrate":                true,
	"permit":                 true,
	"permit-normal":          true,
	"resume":                 true,
	"unreserve":              true,
	"settle":                 true,
}

var migrationNamedActions = map[string]bool{
	"hold":                   true,
	"rehold":                 true,
	"rehold-released-target": true,
	"claim":                  true,
	"finalize-cancellation":  true,
	"release-target":         true,
	"hydrate":                true,
	"permit":                 true,
	"resume":                 true,
	"unreserve":              true,
}

var validRoles = map[string]bool{
	"normal": true,
	"source": true,
	"target": true,
}

var validModes = map[string]bool{
	"held":      true,
	"permitted": true,
}

var validPhases = map[string]bool{
	"held":       true,
	"stopping":   true,
	"completing": true,
	"cancelling": true,
	"starting":   true,
	"running":    true,
}

type TerminalTarget struct {
	MigrationID       string `json:"migrationId"`
	Slug              string `json:"slug"`
	TargetPodUID      string `json:"targetPodUid"`
	CompletionStarted *bool  `json:"completionStarted,omitempty"`
}

type GateState struct {
	Version            int             `json:"version"`
	PodUID             string          `json:"podUid"`
	Role               string          `json:"role"`
	Mode               string          `json:"mode"`
	Phase              string          `json:"phase"`
	PrelaunchPreparing bool            `json:"prelaunchPreparing,omitempty"`
	MigrationID        string          `json:"migrationId,omitempty"`
	Slug               string          `json:"slug,omitempty"`
	TargetPodUID       string          `json:"targetPodUid,omitempty"`
	CompletionStarted  *bool           `json:"completionStarted,omitempty"`
	TerminalTarget     *TerminalTarget `json:"terminalTarget,omitempty"`
}

type MigrationRequest struct {
	MigrationID  string `json:"migrationId"`
	Slug         string `json:"slug"`
	TargetPodUID string `json:"targetPodUid"`
}

type SupervisorRequest struct {
	Action         string `json:"action"`
	AwaitReady     *bool  `json:"awaitReady,omitempty"`
	ExpectedPodUID string `json:"expectedPodUid,omitempty"`
	MigrationID    string `json:"migrationId,omitempty"`
	Slug           string `json:"slug,omitempty"`
	TargetPodUID   string `json:"targetPodUid,omitempty"`
}

func boolPtr(v bool) *bool {
	b := v
	return &b
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	return boolPtr(*v)
}

func SocketPath(openclawDir string) string {
	return filepath.Join(openclawDir, SurgeOpenClawProcessSocketFile)
}

func IsSupervisorAction(action string) bool {
	return supervisorActions[action]
}

func ActionNamesMigration(action string) bool {
	return migrationNamedActions[action]
}

func requireGateString(val any, name string) (string, error) {
	s, ok := val.(string)
	if !ok || strings.TrimSpace(s) == "" || len(s) > 512 {
		return "", fmt.Errorf("surge OpenClaw process gate has invalid %s", name)
	}
	return s, nil
}

func requireSupervisorString(val any, field string) (string, error) {
	s, ok := val.(string)
	if !ok || strings.TrimSpace(s) == "" || len(s) > 512 {
		return "", fmt.Errorf("invalid surge OpenClaw process supervisor %s", field)
	}
	return s, nil
}

func AssertMigrationRequest(podUID string, req MigrationRequest) error {
	if _, err := requireGateString(podUID, "podUid"); err != nil {
		return err
	}
	if _, err := requireGateString(req.MigrationID, "migrationId"); err != nil {
		return err
	}
	if _, err := requireGateString(req.Slug, "slug"); err != nil {
		return err
	}
	if _, err := requireGateString(req.TargetPodUID, "targetPodUid"); err != nil {
		return err
	}
	return nil
}

func assertModePhaseCoherent(mode string, phase string) error {
	if mode == "held" && phase == "running" {
		return errors.New("held surge OpenClaw process gate cannot be running")
	}
	if mode == "permitted" && (phase == "held" || phase == "stopping" || phase == "completing" || phase == "cancelling") {
		return errors.New("permitted surge OpenClaw process gate has invalid phase")
	}
	return nil
}

func ParseGateState(raw []byte) (GateState, error) {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return GateState{}, errors.New("surge OpenClaw process gate is malformed")
	}
	m, ok := decoded.(map[string]any)
	if !ok || m == nil {
		return GateState{}, errors.New("surge OpenClaw process gate is malformed")
	}
	ver, ok := m["version"].(float64)
	if !ok || ver != 1 {
		return GateState{}, errors.New("surge OpenClaw process gate is malformed")
	}
	podUID, err := requireGateString(m["podUid"], "podUid")
	if err != nil {
		return GateState{}, err
	}
	role, ok := m["role"].(string)
	if !ok || !validRoles[role] {
		return GateState{}, errors.New("surge OpenClaw process gate has invalid role")
	}
	mode, ok := m["mode"].(string)
	if !ok || !validModes[mode] {
		return GateState{}, errors.New("surge OpenClaw process gate has invalid mode")
	}
	phase, ok := m["phase"].(string)
	if !ok || !validPhases[phase] {
		return GateState{}, errors.New("surge OpenClaw process gate has invalid phase")
	}

	var terminal *TerminalTarget
	if rawTerm, exists := m["terminalTarget"]; exists && rawTerm != nil {
		tm, ok := rawTerm.(map[string]any)
		if !ok || role != "normal" || tm == nil {
			return GateState{}, errors.New("surge OpenClaw process gate has invalid terminal target")
		}
		var cs *bool
		if rawCS, hasCS := tm["completionStarted"]; hasCS {
			b, ok := rawCS.(bool)
			if !ok {
				return GateState{}, errors.New("surge OpenClaw process gate has invalid terminal completion state")
			}
			cs = boolPtr(b)
		}
		mID, err := requireGateString(tm["migrationId"], "terminalTarget.migrationId")
		if err != nil {
			return GateState{}, err
		}
		slug, err := requireGateString(tm["slug"], "terminalTarget.slug")
		if err != nil {
			return GateState{}, err
		}
		tPod, err := requireGateString(tm["targetPodUid"], "terminalTarget.targetPodUid")
		if err != nil {
			return GateState{}, err
		}
		terminal = &TerminalTarget{
			MigrationID:       mID,
			Slug:              slug,
			TargetPodUID:      tPod,
			CompletionStarted: cs,
		}
	} else if exists && rawTerm == nil {
		return GateState{}, errors.New("surge OpenClaw process gate has invalid terminal target")
	}

	var completionStarted *bool
	if rawCS, exists := m["completionStarted"]; exists {
		b, ok := rawCS.(bool)
		if !ok || role != "target" {
			return GateState{}, errors.New("surge OpenClaw process gate has invalid completion state")
		}
		completionStarted = boolPtr(b)
	}

	if err := assertModePhaseCoherent(mode, phase); err != nil {
		return GateState{}, err
	}

	prelaunchPreparing := false
	if rawPrep, exists := m["prelaunchPreparing"]; exists {
		b, ok := rawPrep.(bool)
		if !ok {
			return GateState{}, errors.New("surge OpenClaw process gate has invalid prelaunch preparing state")
		}
		if b && (role != "normal" || mode != "held" || phase != "held") {
			return GateState{}, errors.New("only a normal held surge OpenClaw process gate can be preparing prelaunch")
		}
		prelaunchPreparing = b
	}

	var migrationID, slug, targetPodUID string
	var hasMig, hasSlug, hasTPod bool
	if v, exists := m["migrationId"]; exists {
		s, err := requireGateString(v, "migrationId")
		if err != nil {
			return GateState{}, err
		}
		migrationID = s
		hasMig = true
	}
	if v, exists := m["slug"]; exists {
		s, err := requireGateString(v, "slug")
		if err != nil {
			return GateState{}, err
		}
		slug = s
		hasSlug = true
	}
	if v, exists := m["targetPodUid"]; exists {
		s, err := requireGateString(v, "targetPodUid")
		if err != nil {
			return GateState{}, err
		}
		targetPodUID = s
		hasTPod = true
	}
	named := hasMig || hasSlug || hasTPod
	if role == "normal" && named {
		return GateState{}, errors.New("normal surge OpenClaw process gate cannot name a migration")
	}
	if role != "normal" && (!hasMig || !hasSlug || !hasTPod) {
		return GateState{}, errors.New("migration surge OpenClaw process gate is missing migration identity")
	}

	return GateState{
		Version:            1,
		PodUID:             podUID,
		Role:               role,
		Mode:               mode,
		Phase:              phase,
		PrelaunchPreparing: prelaunchPreparing,
		MigrationID:        migrationID,
		Slug:               slug,
		TargetPodUID:       targetPodUID,
		CompletionStarted:  completionStarted,
		TerminalTarget:     terminal,
	}, nil
}

func ParseSupervisorRequest(raw []byte) (SupervisorRequest, error) {
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		return SupervisorRequest{}, errors.New("invalid JSON request")
	}
	m, ok := decoded.(map[string]any)
	if !ok || m == nil {
		return SupervisorRequest{}, errors.New("invalid surge OpenClaw process supervisor request")
	}
	action, ok := m["action"].(string)
	if !ok || !IsSupervisorAction(action) {
		return SupervisorRequest{}, errors.New("invalid surge OpenClaw process supervisor action")
	}
	if action == "migrate-builder-stores" {
		expected, err := requireSupervisorString(m["expectedPodUid"], "expectedPodUid")
		if err != nil {
			return SupervisorRequest{}, err
		}
		return SupervisorRequest{Action: action, ExpectedPodUID: expected}, nil
	}
	if action == "permit-normal" {
		if rawAwait, exists := m["awaitReady"]; exists {
			b, ok := rawAwait.(bool)
			if !ok {
				return SupervisorRequest{}, errors.New("invalid surge OpenClaw process supervisor awaitReady")
			}
			return SupervisorRequest{Action: action, AwaitReady: boolPtr(b)}, nil
		}
		return SupervisorRequest{Action: action}, nil
	}
	if !ActionNamesMigration(action) {
		return SupervisorRequest{Action: action}, nil
	}
	migID, err := requireSupervisorString(m["migrationId"], "migrationId")
	if err != nil {
		return SupervisorRequest{}, err
	}
	slug, err := requireSupervisorString(m["slug"], "slug")
	if err != nil {
		return SupervisorRequest{}, err
	}
	targetPodUID, err := requireSupervisorString(m["targetPodUid"], "targetPodUid")
	if err != nil {
		return SupervisorRequest{}, err
	}
	return SupervisorRequest{
		Action:       action,
		MigrationID:  migID,
		Slug:         slug,
		TargetPodUID: targetPodUID,
	}, nil
}
