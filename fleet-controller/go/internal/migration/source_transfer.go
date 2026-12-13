package migration

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"regexp"
	"strings"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

var (
	transferIDRe   = regexp.MustCompile(`^[A-Za-z0-9_-]{1,200}$`)
	immutableImgRe = regexp.MustCompile(`^[a-z0-9./_-]+@sha256:[a-f0-9]{64}$`)
)

type SourceTransferAuthority struct {
	OperationID     string `json:"operationId"`
	ClaimStartedAt  int64  `json:"claimStartedAt"`
	MigrationID     string `json:"migrationId"`
	UID             string `json:"uid"`
	Slug            string `json:"slug"`
	SourceGatewayID string `json:"sourceGatewayId"`
	AssignmentEpoch int    `json:"assignmentEpoch"`
	Namespace       string `json:"namespace"`
	PodName         string `json:"podName"`
	PodUID          string `json:"podUid"`
	Image           string `json:"image"`
	TargetGatewayID string `json:"targetGatewayId"`
	TargetName      string `json:"targetName"`
	TargetIP        string `json:"targetIp"`
	TargetVM        bool   `json:"targetVm"`
	TargetIdentity  string `json:"targetIdentity"`
}

type SourceTransferExecution struct {
	SourceTransferAuthority
	ExecutionID   string `json:"executionId"`
	Status        string `json:"status"`
	ExitCode      *int   `json:"exitCode,omitempty"`
	FailureReason string `json:"failureReason,omitempty"`
	TargetCleanup string `json:"targetCleanup,omitempty"`
}

type SourceTransferPod struct {
	Metadata struct {
		Name              string `json:"name"`
		Namespace         string `json:"namespace"`
		UID               string `json:"uid"`
		ResourceVersion   string `json:"resourceVersion"`
		DeletionTimestamp string `json:"deletionTimestamp,omitempty"`
	} `json:"metadata"`
	Spec struct {
		ShareProcessNamespace *bool `json:"shareProcessNamespace,omitempty"`
		HostPID               *bool `json:"hostPID,omitempty"`
		Volumes               []struct {
			Name     string `json:"name"`
			EmptyDir any    `json:"emptyDir,omitempty"`
		} `json:"volumes,omitempty"`
		Containers []struct {
			Name         string `json:"name"`
			VolumeMounts []struct {
				Name      string `json:"name"`
				MountPath string `json:"mountPath"`
			} `json:"volumeMounts,omitempty"`
		} `json:"containers,omitempty"`
		EphemeralContainers []map[string]any `json:"ephemeralContainers,omitempty"`
	} `json:"spec"`
	Status *struct {
		EphemeralContainerStatuses []struct {
			Name  string `json:"name"`
			State *struct {
				Terminated *struct {
					ExitCode int    `json:"exitCode"`
					Message  string `json:"message,omitempty"`
				} `json:"terminated,omitempty"`
				Running map[string]any `json:"running,omitempty"`
			} `json:"state,omitempty"`
		} `json:"ephemeralContainerStatuses,omitempty"`
	} `json:"status,omitempty"`
}

type SourceTransferPlan struct {
	Record    SourceTransferExecution
	Container map[string]any
	Patch     []map[string]any
}

func assertTransferAuthority(auth SourceTransferAuthority, pod SourceTransferPod) error {
	if (pod.Spec.ShareProcessNamespace != nil && *pod.Spec.ShareProcessNamespace) ||
		(pod.Spec.HostPID != nil && *pod.Spec.HostPID) {
		return errors.New("source transfer requires an isolated process namespace")
	}
	if pod.Metadata.UID != auth.PodUID || pod.Metadata.Name != auth.PodName ||
		pod.Metadata.Namespace != auth.Namespace || pod.Metadata.DeletionTimestamp != "" ||
		pod.Metadata.ResourceVersion == "" {
		return errors.New("source pod changed")
	}
	if !strings.HasPrefix(auth.SourceGatewayID, "shared-") || auth.AssignmentEpoch < 1 || auth.ClaimStartedAt < 1 {
		return errors.New("invalid source transfer authority")
	}
	for _, v := range []string{auth.OperationID, auth.MigrationID, auth.UID, auth.Slug, auth.PodUID} {
		if !transferIDRe.MatchString(v) {
			return errors.New("invalid source transfer identity")
		}
	}
	if !immutableImgRe.MatchString(auth.Image) {
		return errors.New("source transfer requires immutable image")
	}
	hasDataVol := false
	for _, v := range pod.Spec.Volumes {
		if v.Name == "data" && v.EmptyDir != nil {
			hasDataVol = true
			break
		}
	}
	hasMount := false
	for _, c := range pod.Spec.Containers {
		for _, m := range c.VolumeMounts {
			if m.Name == "data" && m.MountPath == "/home/node" {
				hasMount = true
				break
			}
		}
	}
	if !hasDataVol || !hasMount {
		return errors.New("source data volume unavailable")
	}
	return nil
}

func PlanSourceTransfer(auth SourceTransferAuthority, pod SourceTransferPod) (*SourceTransferPlan, error) {
	if err := assertTransferAuthority(auth, pod); err != nil {
		return nil, err
	}
	identity, _ := json.Marshal([]any{
		auth.OperationID, auth.ClaimStartedAt, auth.MigrationID, auth.UID, auth.Slug,
		auth.SourceGatewayID, auth.AssignmentEpoch, auth.Namespace, auth.PodName, auth.PodUID,
		auth.Image, auth.TargetGatewayID, auth.TargetName, auth.TargetIP, auth.TargetVM, auth.TargetIdentity,
	})
	sum := sha256.Sum256(identity)
	execID := "snapshot-transfer-" + hex.EncodeToString(sum[:])[:24]
	rec := SourceTransferExecution{
		SourceTransferAuthority: auth,
		ExecutionID:             execID,
		Status:                  "reserved",
	}
	container := map[string]any{
		"name":      execID,
		"image":     auth.Image,
		"command":   []string{"/usr/bin/python3", "/octogee/scripts/libexec/source-transfer-launcher.py", execID},
		"stdin":     true,
		"stdinOnce": true,
		"tty":       false,
		"env": []map[string]any{
			{"name": "SOURCE_POD_UID", "valueFrom": map[string]any{"fieldRef": map[string]any{"fieldPath": "metadata.uid"}}},
		},
		"volumeMounts": []map[string]any{
			{"name": "data", "mountPath": "/home/node", "readOnly": true},
		},
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"runAsNonRoot":             true,
			"runAsUser":                1000,
			"capabilities":             map[string]any{"drop": []string{"ALL"}},
			"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
		},
		"terminationMessagePath":   "/dev/termination-log",
		"terminationMessagePolicy": "File",
	}
	for _, existing := range pod.Spec.EphemeralContainers {
		if existing["name"] == execID {
			if !reflect.DeepEqual(normalizeAny(existing), normalizeAny(container)) {
				return nil, errors.New("source transfer execution collision")
			}
			return &SourceTransferPlan{Record: rec, Container: container, Patch: nil}, nil
		}
	}
	nextContainers := append(append([]map[string]any{}, pod.Spec.EphemeralContainers...), container)
	patch := []map[string]any{
		{"op": "test", "path": "/metadata/uid", "value": auth.PodUID},
		{"op": "test", "path": "/metadata/resourceVersion", "value": pod.Metadata.ResourceVersion},
		{"op": "add", "path": "/spec/ephemeralContainers", "value": nextContainers},
	}
	return &SourceTransferPlan{Record: rec, Container: container, Patch: patch}, nil
}

func normalizeAny(v any) any {
	b, _ := json.Marshal(v)
	var out any
	_ = json.Unmarshal(b, &out)
	return out
}

func SourceTransferBlocksRelease(rec *SourceTransferExecution) bool {
	if rec == nil {
		return false
	}
	return rec.TargetCleanup == "pending" || (rec.Status != "transferred" && rec.Status != "failed")
}

func transferReceiptMatches(rec SourceTransferExecution, msg string) bool {
	if msg == "" || len(msg) > 1024 {
		return false
	}
	var receipt map[string]any
	if err := json.Unmarshal([]byte(msg), &receipt); err != nil || len(receipt) != 5 {
		return false
	}
	ver, ok := receipt["version"].(float64)
	return ok && ver == 1 &&
		receipt["executionId"] == rec.ExecutionID &&
		receipt["migrationId"] == rec.MigrationID &&
		receipt["sourcePodUid"] == rec.PodUID &&
		receipt["status"] == "transferred"
}

func ObserveSourceTransfer(rec SourceTransferExecution, pod SourceTransferPod) SourceTransferExecution {
	if rec.PodUID != pod.Metadata.UID {
		out := rec
		out.Status = "unresolved"
		return out
	}
	if pod.Status == nil {
		return rec
	}
	for _, st := range pod.Status.EphemeralContainerStatuses {
		if st.Name != rec.ExecutionID || st.State == nil || st.State.Terminated == nil {
			continue
		}
		term := st.State.Terminated
		code := term.ExitCode
		out := rec
		out.ExitCode = &code
		if code != 0 {
			out.Status = "failed"
			return out
		}
		if transferReceiptMatches(rec, term.Message) {
			out.Status = "transferred"
		} else {
			out.Status = "unresolved"
		}
		return out
	}
	return rec
}

func AssertRetainedSourceAuthority(
	op *platformstate.OperationRecord,
	user *platformstate.PlatformUserRecord,
	assignment *platformstate.GatewayAssignment,
	sourceRoot *platformstate.GatewayRoot,
	targetRoot *platformstate.GatewayRoot,
	sourceGatewayID string,
	targetGatewayID string,
	sourceEpoch int,
) error {
	if op == nil || user == nil || assignment == nil || sourceRoot == nil || targetRoot == nil {
		return errors.New("retained source transfer authority missing record")
	}
	if op.Kind != "migrate-user" || op.Status != "running" {
		return errors.New("retained source transfer operation not running")
	}
	if assignment.UID != user.UID || assignment.GatewayID != sourceGatewayID ||
		assignment.Epoch != sourceEpoch || assignment.State != "quiescing" {
		return errors.New("retained source transfer assignment mismatch")
	}
	if sourceRoot.GatewayClass != "shared" || sourceRoot.RetirementClaim != nil {
		return errors.New("retained source gateway invalid")
	}
	if targetRoot.DesiredStatus != "running" || targetRoot.RetirementClaim != nil {
		return errors.New("retained source target gateway invalid")
	}
	return nil
}
