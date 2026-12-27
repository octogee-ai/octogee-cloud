package openshellservice

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

// AuditPolicy is an independently supplied operator mapping for a single
// effective interval. PayerRef is a hypothetical opaque reporting group.
type AuditPolicy struct {
	Environment string `json:"environment"`
	TenantID    string `json:"tenantId"`
	BuilderID   string `json:"builderId"`
	PayerRef    string `json:"payerRef"`
	Revision    int64  `json:"revision"`
	FromMS      int64  `json:"fromMs"`
	ToMS        int64  `json:"toMs"`
	KeepDays    int    `json:"keepDays"`
}

// AuditPreview includes the unmodified metered report. AuditMS sums the
// controller's callback samples, which can overlap and omit dispatch cost.
type AuditPreview struct {
	WitnessedReport
	Kind           string `json:"kind"`
	Provisional    bool   `json:"provisional"`
	Billable       bool   `json:"billable"`
	PayerRef       string `json:"payerRef"`
	PolicyRevision int64  `json:"policyRevision"`
	BuilderSeconds string `json:"builderSeconds"`
	AuditMS        int64  `json:"auditMs"`
	RetainUntilMS  int64  `json:"retainUntilMs"`
	EvidenceDigest string `json:"evidenceDigest"`
}

type auditSnapshot struct {
	policy   AuditPolicy
	events   []usage.Event
	receipts map[string]usage.AuditReceipt
}

// PreviewAudit is read-only and accepts only completed TEST controller
// audits. Require one operator mapping covering the entire report window.
func (a UsageArchive) PreviewAudit(ctx context.Context, q usage.Query, proofs []ClockProof, policy AuditPolicy) (AuditPreview, error) {
	if policy.Environment != "test" || policy.TenantID != q.TenantID || policy.BuilderID != q.BuilderID ||
		!pool.ValidWorkerID(policy.PayerRef) || policy.Revision < 1 || policy.FromMS <= 0 || policy.FromMS > q.FromMS || policy.ToMS < q.ToMS ||
		policy.KeepDays < 30 || policy.KeepDays > 3650 {
		return AuditPreview{}, pool.ErrInvalid
	}
	s := auditSnapshot{policy: policy}
	witnessed, err := a.witnessReport(ctx, q, proofs, &s)
	if err != nil {
		return AuditPreview{}, err
	}
	return s.reconcile(witnessed)
}

// Join the completed claims and historical workspace bindings in exactly
// the same read-only snapshot as the signed clock and usage checks.
func (s *auditSnapshot) read(ctx context.Context, tx pgx.Tx, q usage.Query, events []usage.Event) error {
	var insufficient bool
	// Earlier days in a multi-day report must survive through the same
	// horizon as the final day. A nil policy means no expiry.
	days := s.policy.KeepDays + int((q.ToMS-1)/dayMS-q.FromMS/dayMS)
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT FROM openshell_test.usage_retention
 WHERE tenant=$1 AND builder=$2 AND coalesce(keep_days,0)<$3)`, q.TenantID, q.BuilderID, days).Scan(&insufficient)
	if err != nil {
		return err
	}
	if insufficient {
		return pool.ErrConflict
	}
	rows, err := tx.Query(ctx, `SELECT c.id,c.binding,c.result,coalesce(p.body->>'workspaceId','')
 FROM openshell_test.runtime_claims c LEFT JOIN openshell_test.placements p ON p.id=c.result->>'placementId'
 AND p.body->>'placementId'=p.id AND p.body->>'tenantId'=$1 AND p.body->>'builderId'=$2
 AND p.body->>'workerId'=c.result->>'workerId' AND p.body->>'epoch'=c.result->>'epoch'
 WHERE c.completed AND c.result IS NOT NULL AND c.result->>'tenantId'=$1 AND c.result->>'builderId'=$2 LIMIT $3`, q.TenantID, q.BuilderID, liveReplay+1)
	if err != nil {
		return err
	}
	defer rows.Close()
	s.events = events
	s.receipts = make(map[string]usage.AuditReceipt)
	var boundaries map[string]boundarySession
	for n := 0; rows.Next(); n++ {
		if n >= liveReplay {
			return ErrReportLimit
		}
		var id, binding, body []byte
		var workspace string
		if err := rows.Scan(&id, &binding, &body, &workspace); err != nil {
			return err
		}
		var r usage.AuditReceipt
		if jsonv2.Unmarshal(body, &r, jsonv2.RejectUnknownMembers(true)) != nil || !r.Valid() ||
			r.TenantID != q.TenantID || r.BuilderID != q.BuilderID {
			return pool.ErrConflict
		}
		// The owner replay cap and structural checks cover all history.
		// Only in-scope results depend on retained placement bindings.
		callbackInWindow := r.FromMS < q.ToMS && (r.ToMS > q.FromMS || r.FromMS == q.FromMS)
		sessionInWindow := callbackInWindow
		if nearBoundary(r, q) {
			if boundaries == nil {
				boundaries = boundarySessions(events)
			}
			// Only a matched session can move an observation across an
			// edge. Orphans retain their raw interval and block comparison.
			if pair := boundaries[r.SessionID]; pair.matches(r) {
				sessionInWindow = pair.start.UnixMS < q.ToMS && pair.stop.UnixMS > q.FromMS
			}
		}
		// A claim touching either window must prove its own identity.
		// A copied session ID alone cannot excuse an unmatched claim.
		if !callbackInWindow && !sessionInWindow {
			continue
		}
		key := sha256.Sum256([]byte(r.SessionID))
		expected, err := r.Runtime().Binding()
		if err != nil || r.WorkspaceID != workspace || !bytes.Equal(id, key[:]) || !bytes.Equal(binding, expected[:]) {
			return pool.ErrConflict
		}
		if sessionInWindow {
			s.receipts[r.SessionID] = r
		}
	}
	return rows.Err()
}

const callbackSlackMS = 2

type boundarySession struct {
	start, stop *usage.Event
	ambiguous   bool
}

func nearBoundary(r usage.AuditReceipt, q usage.Query) bool {
	return r.ToMS >= q.FromMS-callbackSlackMS && r.FromMS <= q.ToMS+callbackSlackMS &&
		(r.FromMS <= q.FromMS+callbackSlackMS || r.ToMS >= q.ToMS-callbackSlackMS)
}

func withinSession(r usage.AuditReceipt, start, stop int64) bool {
	return r.FromMS >= start-callbackSlackMS && r.ToMS <= stop+callbackSlackMS &&
		r.ToMS-r.FromMS <= stop-start+callbackSlackMS
}

// Index only when the callback could be rounded across a query edge.
// The journal may be unordered. A bare stop is insufficient to move a
// receipt into a previous window, and a controller session cannot resume.
func boundarySessions(events []usage.Event) map[string]boundarySession {
	m := make(map[string]boundarySession)
	for i := range events {
		e := &events[i]
		b := m[e.SessionID]
		switch e.Kind {
		case usage.SessionStart:
			b.ambiguous = b.ambiguous || b.start != nil
			b.start = e
		case usage.SessionStop:
			b.ambiguous = b.ambiguous || b.stop != nil
			b.stop = e
		default:
			continue
		}
		m[e.SessionID] = b
	}
	return m
}

func (p boundarySession) matches(r usage.AuditReceipt) bool {
	a, b := p.start, p.stop
	if p.ambiguous || a == nil || b == nil || a.AttemptID != b.AttemptID || a.Sequence >= b.Sequence ||
		a.UnixMS >= b.UnixMS || !withinSession(r, a.UnixMS, b.UnixMS) ||
		b.UnixMS-a.UnixMS != b.MonotonicMS-a.MonotonicMS {
		return false
	}
	for _, e := range []*usage.Event{a, b} {
		if e.WorkerID != r.WorkerID || e.BootID != r.BootID || e.PlacementID != r.PlacementID ||
			e.Epoch != int64(r.Epoch) || e.WorkloadID != r.WorkloadID {
			return false
		}
	}
	return true
}

type auditKey struct {
	worker, boot, placement, workload string
	epoch                             int64
}

type auditEvents struct{ WorkloadStart, SessionStart, SessionStop, WorkloadStop *usage.Event }

// A controller assignment runs once. The meter takes distinct samples at
// both boundaries. Allow two milliseconds for truncation of the host wall
// and monotonic clocks. Preserve every original duration.
func (j *auditEvents) matches(r usage.AuditReceipt, active int64) bool {
	if j == nil {
		return false
	}
	w, a, b, z := j.WorkloadStart, j.SessionStart, j.SessionStop, j.WorkloadStop
	return w.Kind == usage.WorkloadStart && a.Kind == usage.SessionStart && b.Kind == usage.SessionStop && z.Kind == usage.WorkloadStop &&
		w.WorkerID == r.WorkerID && w.BootID == r.BootID && w.PlacementID == r.PlacementID && w.Epoch == int64(r.Epoch) && w.WorkloadID == r.WorkloadID &&
		w.AttemptID == z.AttemptID && a.AttemptID == b.AttemptID && a.SessionID == r.SessionID && b.SessionID == r.SessionID &&
		// Active time is projected from this exact pair on one anchored
		// journal clock. Only the callback sampled an independent clock.
		b.MonotonicMS-a.MonotonicMS == active && withinSession(r, a.UnixMS, b.UnixMS)
}

func (s auditSnapshot) reconcile(w WitnessedReport) (AuditPreview, error) {
	q := w.Report.Query
	traces := make(map[auditKey][]*usage.Event)
	for i := range s.events {
		e := &s.events[i]
		if e.Kind == usage.AllocationStart || e.Kind == usage.AllocationStop {
			continue
		}
		start := e.Kind == usage.WorkloadStart || e.Kind == usage.SessionStart
		if start && (e.UnixMS < q.FromMS || e.UnixMS >= q.ToMS) || !start && (e.UnixMS <= q.FromMS || e.UnixMS > q.ToMS) {
			continue
		}
		k := auditKey{e.WorkerID, e.BootID, e.PlacementID, e.WorkloadID, e.Epoch}
		traces[k] = append(traces[k], e)
	}
	// A placement may reuse a workload ID after an earlier job returns.
	// Busy placements cannot dispatch concurrent jobs under this key.
	jobs := make(map[string]*auditEvents)
	for _, trace := range traces {
		if len(trace)%4 != 0 {
			return AuditPreview{}, pool.ErrConflict
		}
		slices.SortFunc(trace, func(a, b *usage.Event) int { return cmp.Compare(a.Sequence, b.Sequence) })
		for len(trace) >= 4 {
			id := trace[1].SessionID
			if jobs[id] != nil {
				return AuditPreview{}, pool.ErrConflict
			}
			jobs[id] = &auditEvents{trace[0], trace[1], trace[2], trace[3]}
			trace = trace[4:]
		}
	}

	// Hash deterministic, session-ordered evidence. Exclude the snapshot
	// timestamp so a repeat over unchanged evidence is comparable.
	h := sha256.New()
	enc := json.NewEncoder(h)
	for _, v := range []any{usage.PlacementAudit, s.policy, w.Report, w.WitnessDigest} {
		if err := enc.Encode(v); err != nil {
			return AuditPreview{}, err
		}
	}
	var auditMS, running int64
	for _, session := range w.Report.Sessions {
		r, ok := s.receipts[session.SessionID]
		j := jobs[session.SessionID]
		if !ok || !j.matches(r, session.ActiveMS) {
			return AuditPreview{}, pool.ErrConflict
		}
		if err := enc.Encode(r); err != nil {
			return AuditPreview{}, err
		}
		if err := enc.Encode(j); err != nil {
			return AuditPreview{}, err
		}
		auditMS += r.ToMS - r.FromMS
		running += j.WorkloadStop.UnixMS - j.WorkloadStart.UnixMS
		delete(s.receipts, session.SessionID)
		delete(jobs, session.SessionID)
	}
	if len(jobs) > 0 || len(s.receipts) > 0 || running != w.Report.RunningMS {
		return AuditPreview{}, pool.ErrConflict
	}
	ms := w.Report.BuilderMS
	return AuditPreview{WitnessedReport: w, Kind: usage.PlacementAudit, Provisional: true,
		PayerRef: s.policy.PayerRef, PolicyRevision: s.policy.Revision, BuilderSeconds: fmt.Sprintf("%d.%03d", ms/1000, ms%1000),
		AuditMS: auditMS, RetainUntilMS: ((q.ToMS-1)/dayMS + 1 + int64(s.policy.KeepDays)) * dayMS,
		EvidenceDigest: hex.EncodeToString(h.Sum(nil))}, nil
}
