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
	"maps"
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
	pending  usage.Quarantine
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
func (s *auditSnapshot) read(ctx context.Context, tx pgx.Tx, q usage.Query, data projectionInput) error {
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
	s.events, s.pending = data.events, data.pending
	s.receipts = make(map[string]usage.AuditReceipt)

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
		// Include callback samples just outside the window until their
		// complete workload is known. Unrelated history still counts
		// against the replay cap but need not have a live placement.
		if r.ToMS < q.FromMS-callbackSlackMS || r.FromMS > q.ToMS+callbackSlackMS {
			continue
		}
		key := sha256.Sum256([]byte(r.SessionID))
		expected, err := r.Runtime().Binding()
		if err != nil || r.WorkspaceID != workspace || !bytes.Equal(id, key[:]) || !bytes.Equal(binding, expected[:]) {
			if overlapsAudit(q, r.FromMS, r.ToMS) {
				return pool.ErrConflict
			}
			// An invalid out-of-window claim cannot satisfy a job inside it.
			continue
		}
		s.receipts[r.SessionID] = r
	}
	return rows.Err()
}

const callbackSlackMS = 2

// A zero-duration interval belongs to the window opening at that instant.
func overlapsAudit(q usage.Query, start, stop int64) bool {
	return start < q.ToMS && (stop > q.FromMS || start == q.FromMS)
}

func withinSession(r usage.AuditReceipt, start, stop int64) bool {
	return r.FromMS >= start-callbackSlackMS && r.ToMS <= stop+callbackSlackMS &&
		r.ToMS-r.FromMS <= stop-start+callbackSlackMS
}

type auditKey struct {
	worker, boot, placement, workload string
	epoch                             int64
}

type auditEvents struct{ WorkloadStart, SessionStart, SessionStop, WorkloadStop *usage.Event }

// A controller assignment runs once. The meter takes distinct samples at
// both boundaries. Allow two milliseconds for truncation of the host wall
// and monotonic clocks. Preserve every original duration.
func (j *auditEvents) matches(r usage.AuditReceipt) bool {
	if j == nil {
		return false
	}
	w, a, b, z := j.WorkloadStart, j.SessionStart, j.SessionStop, j.WorkloadStop
	return w.Kind == usage.WorkloadStart && a.Kind == usage.SessionStart && b.Kind == usage.SessionStop && z.Kind == usage.WorkloadStop &&
		w.WorkerID == r.WorkerID && w.BootID == r.BootID && w.PlacementID == r.PlacementID && w.Epoch == int64(r.Epoch) && w.WorkloadID == r.WorkloadID &&
		w.AttemptID == z.AttemptID && a.AttemptID == b.AttemptID && a.SessionID == r.SessionID && b.SessionID == r.SessionID &&
		// Active time is projected from this exact pair on one anchored
		// journal clock. Only the callback sampled an independent clock.
		b.MonotonicMS-a.MonotonicMS == b.UnixMS-a.UnixMS && withinSession(r, a.UnixMS, b.UnixMS)
}

// Return the event count through the matching stop. Never cross
// another attempt or consume orphaned endpoints as a complete run.
func workloadSpan(trace []*usage.Event) int {
	if trace[0].Kind != usage.WorkloadStart {
		return 0
	}
	for i := 1; i < len(trace); i++ {
		switch trace[i].Kind {
		case usage.WorkloadStart:
			return 0
		case usage.WorkloadStop:
			if trace[0].AttemptID == trace[i].AttemptID {
				return i + 1
			}
			return 0
		}
	}
	return 0
}

// Pair a whole dispatch before choosing its window. A session can
// round to zero while its enclosing workload occupies a millisecond.
func (s auditSnapshot) dispatches(q usage.Query) (map[string]*auditEvents, error) {
	traces := make(map[auditKey][]*usage.Event)
	// A receipt names a session, not an attempt. Require its single
	// start and stop across the replay, even outside the chosen window.
	endpoints := make(map[string]int, len(s.receipts))
	for i := range s.events {
		e := &s.events[i]
		if e.Kind == usage.AllocationStart || e.Kind == usage.AllocationStop {
			continue
		}
		if e.Kind == usage.SessionStart || e.Kind == usage.SessionStop {
			if _, ok := s.receipts[e.SessionID]; ok {
				endpoints[e.SessionID]++
			}
		}
		k := auditKey{e.WorkerID, e.BootID, e.PlacementID, e.WorkloadID, e.Epoch}
		traces[k] = append(traces[k], e)
	}
	jobs := make(map[string]*auditEvents)
	for _, trace := range traces {
		slices.SortFunc(trace, func(a, b *usage.Event) int { return cmp.Compare(a.Sequence, b.Sequence) })
		for len(trace) > 0 {
			// Keep the entire workload together, including failed preflights
			// and multi-session runs. A session can stop at the opening
			// instant of a workload outside the report.
			n := workloadSpan(trace)
			if n == 0 {
				e := trace[0]
				start := e.Kind == usage.WorkloadStart || e.Kind == usage.SessionStart
				if (start && e.UnixMS >= q.FromMS && e.UnixMS < q.ToMS) || (!start && e.UnixMS > q.FromMS && e.UnixMS <= q.ToMS) {
					return nil, pool.ErrConflict
				}
				trace = trace[1:]
				continue
			}
			run := trace[:n]
			trace = trace[n:]
			if len(run) != 4 || run[1].Kind != usage.SessionStart || run[2].Kind != usage.SessionStop {
				if overlapsAudit(q, run[0].UnixMS, run[n-1].UnixMS) {
					return nil, pool.ErrConflict
				}
				continue
			}
			j := &auditEvents{run[0], run[1], run[2], run[3]}
			id := j.SessionStart.SessionID
			from, to := j.WorkloadStart.UnixMS, j.WorkloadStop.UnixMS
			r, ok := s.receipts[id]

			// Avoid allocating a journal key per event when no endpoints
			// are quarantined, as in the ordinary report projection.
			matches := ok && endpoints[id] == 2 && j.matches(r) &&
				(len(s.pending.Starts) == 0 || (!s.pending.Starts[j.WorkloadStart.Key()] && !s.pending.Starts[j.SessionStart.Key()])) &&
				(len(s.pending.Stops) == 0 || (!s.pending.Stops[j.SessionStop.Key()] && !s.pending.Stops[j.WorkloadStop.Key()]))
			if !overlapsAudit(q, from, to) {
				// A verified callback can round across an edge. Only its
				// own dispatch may move it out of the raw callback window.
				if matches && overlapsAudit(q, r.FromMS, r.ToMS) {
					delete(s.receipts, id)
				}
				continue
			}
			if jobs[id] != nil || from < q.FromMS || to > q.ToMS || !matches {
				return nil, pool.ErrConflict
			}
			jobs[id] = j
		}
	}
	return jobs, nil
}

func (s auditSnapshot) reconcile(w WitnessedReport) (AuditPreview, error) {
	q := w.Report.Query
	jobs, err := s.dispatches(q)
	if err != nil {
		return AuditPreview{}, err
	}
	// The projection only lists positive sessions. Check zero length
	// dispatches too, without adding them to the metered report.
	active := make(map[string]int64, len(w.Report.Sessions))
	for _, session := range w.Report.Sessions {
		active[session.SessionID] = session.ActiveMS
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
	for _, id := range slices.Sorted(maps.Keys(jobs)) {
		r, ok := s.receipts[id]
		j := jobs[id]
		if !ok || j.SessionStop.MonotonicMS-j.SessionStart.MonotonicMS != active[id] {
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
		delete(s.receipts, id)
		delete(active, id)
	}
	if len(active) > 0 || running != w.Report.RunningMS {
		return AuditPreview{}, pool.ErrConflict
	}
	for _, r := range s.receipts {
		if overlapsAudit(q, r.FromMS, r.ToMS) {
			return AuditPreview{}, pool.ErrConflict
		}
	}
	ms := w.Report.BuilderMS
	return AuditPreview{WitnessedReport: w, Kind: usage.PlacementAudit, Provisional: true,
		PayerRef: s.policy.PayerRef, PolicyRevision: s.policy.Revision, BuilderSeconds: fmt.Sprintf("%d.%03d", ms/1000, ms%1000),
		AuditMS: auditMS, RetainUntilMS: ((q.ToMS-1)/dayMS + 1 + int64(s.policy.KeepDays)) * dayMS,
		EvidenceDigest: hex.EncodeToString(h.Sum(nil))}, nil
}
