package openshellusage

import (
	"crypto/sha256"
	"encoding/json/v2"
	"regexp"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
)

const (
	PlacementAudit  = "controller-placement-audit-v1"
	AuditCheckLimit = 3 * time.Second
)

// TrustedRuntime is the immutable TEST controller configuration. Keep the
// field order and encoding of the original claim across upgrades.
type TrustedRuntime struct {
	WorkerID   string             `json:"workerId,case:strict"`
	BootID     string             `json:"bootId,case:strict"`
	Assignment *TrustedAssignment `json:"assignment,omitempty,case:strict"`
}

type TrustedAssignment struct {
	TenantID    string `json:"tenantId,case:strict"`
	BuilderID   string `json:"builderId,case:strict"`
	PlacementID string `json:"placementId,case:strict"`
	WorkspaceID string `json:"workspaceId,case:strict"`
	Epoch       uint64 `json:"epoch,case:strict"`
	WorkloadID  string `json:"workloadId,case:strict"`
	SessionID   string `json:"sessionId,case:strict"`
}

var (
	controllerWorker    = regexp.MustCompile(`^[a-z]([a-z0-9-]{0,18}[a-z0-9])?$`)
	controllerBoot      = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	controllerPlacement = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9_.-]{0,61}[A-Za-z0-9])?$`)
)

// Valid checks syntax only. The controller must independently confirm the
// assignment and the boot before trusting any identity in this request.
func (r TrustedRuntime) Valid() bool {
	q := r.Assignment
	return controllerWorker.MatchString(r.WorkerID) && controllerBoot.MatchString(r.BootID) &&
		(q == nil || q.Epoch > 0 && q.Epoch < 1<<53 && pool.ValidWorkerID(q.TenantID) && pool.ValidWorkerID(q.BuilderID) &&
			controllerPlacement.MatchString(q.PlacementID) && validID(q.WorkspaceID) && validID(q.WorkloadID) && validID(q.SessionID))
}

// Binding identifies the assignment independently of its result. A matching
// digest alone provides no proof of dispatch, completion or collection.
func (r TrustedRuntime) Binding() ([32]byte, error) {
	body, err := json.Marshal(r)
	if err != nil {
		return [32]byte{}, err
	}
	return sha256.Sum256(body), nil
}

// AuditReceipt measures only the guarded inventory check inside a trusted
// controller session. It never describes customer activity or grants access.
type AuditReceipt struct {
	Kind     string `json:"kind,case:strict"`
	WorkerID string `json:"workerId,case:strict"`
	BootID   string `json:"bootId,case:strict"`
	TrustedAssignment
	FromMS int64 `json:"fromMs,case:strict"`
	ToMS   int64 `json:"toMs,case:strict"`
}

func (a AuditReceipt) Runtime() TrustedRuntime {
	return TrustedRuntime{WorkerID: a.WorkerID, BootID: a.BootID, Assignment: &a.TrustedAssignment}
}

func (a AuditReceipt) Valid() bool {
	return a.Kind == PlacementAudit && a.FromMS > 0 && a.ToMS >= a.FromMS && a.ToMS-a.FromMS <= AuditCheckLimit.Milliseconds() && a.Runtime().Valid()
}
