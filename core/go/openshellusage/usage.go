// Package openshellusage projects trusted lifecycle facts to owner-scoped
// runtime reports. It has no pricing, settlement or credit side effects.
package openshellusage

import (
	"cmp"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
)

const (
	SessionStart    = "session_start"
	SessionStop     = "session_stop"
	WorkloadStart   = "workload_start"
	WorkloadStop    = "workload_stop"
	AllocationStart = "allocation_start"
	AllocationStop  = "allocation_stop"
)

// Event represents a confirmed transition. A restart or resume requires a
// fresh AttemptID. Derive UnixMS from a reconciled UTC anchor and the worker's
// monotonic clock. Never generate a stop on UI disconnect or lease expiry
// without an authoritative observation of termination.
type Event struct {
	Version     int    `json:"version"`
	Environment string `json:"environment"`
	TenantID    string `json:"tenantId"`
	BuilderID   string `json:"builderId"`
	WorkerID    string `json:"workerId"`
	BootID      string `json:"bootId"`
	Sequence    int64  `json:"sequence"`
	PlacementID string `json:"placementId"`
	Epoch       int64  `json:"epoch"`
	WorkloadID  string `json:"workloadId,omitempty"`
	SessionID   string `json:"sessionId,omitempty"`
	AttemptID   string `json:"attemptId"`
	Kind        string `json:"kind"`
	UnixMS      int64  `json:"unixMs"`
	MonotonicMS int64  `json:"monotonicMs"`
}

// Key identifies a journal entry. A different payload at the same key
// must be retained as conflicting evidence and must never overwrite a fact.
func (e Event) Key() string {
	return e.Environment + "\x1f" + e.WorkerID + "\x1f" + e.BootID + "\x1f" + strconv.FormatInt(e.Sequence, 10)
}

func validID(id string) bool {
	if len(id) == 0 || len(id) > 256 {
		return false
	}
	// Restrict opaque IDs to visible ASCII. This excludes the journal
	// separator and avoids normalization across the JSON and SQL boundaries.
	for i := 0; i < len(id); i++ {
		if id[i] < '!' || id[i] > '~' {
			return false
		}
	}
	return true
}

// Validate checks wire invariants. Before appending, authenticate the source,
// verify the clock anchor and resolve the owner against the recorded placement
// generation. These checks cannot be inferred from the payload alone.
func Validate(e Event) error {
	if e.Version != 1 || e.Epoch <= 0 || e.Sequence <= 0 || e.UnixMS < 0 || e.MonotonicMS < 0 {
		return errors.New("invalid OpenShell event version, epoch, sequence or timestamp")
	}
	if !validID(e.Environment) || !validID(e.TenantID) || !validID(e.BuilderID) || !validID(e.WorkerID) || !validID(e.BootID) || !validID(e.PlacementID) || !validID(e.AttemptID) {
		return errors.New("invalid OpenShell event binding")
	}
	switch e.Kind {
	case SessionStart, SessionStop:
		if validID(e.SessionID) && validID(e.WorkloadID) {
			return nil
		}
	case WorkloadStart, WorkloadStop:
		if e.SessionID == "" && validID(e.WorkloadID) {
			return nil
		}
	case AllocationStart, AllocationStop:
		if e.SessionID == "" && e.WorkloadID == "" {
			return nil
		}
	}
	return errors.New("invalid OpenShell transition or activity identifiers")
}

type Query struct {
	Environment string `json:"environment"`
	TenantID    string `json:"tenantId"`
	BuilderID   string `json:"builderId"`
	FromMS      int64  `json:"fromMs"`
	ToMS        int64  `json:"toMs"`
}

type Session struct {
	SessionID string `json:"sessionId"`
	ActiveMS  int64  `json:"activeMs"`
}

// Report uses exact integer milliseconds. Divide by 1000 only for display.
// Pending counts unresolved attempts that may intersect the requested window.
// They never contribute duration. AllocatedMS includes retained placements.
type Report struct {
	Query
	SessionMS   int64     `json:"sessionMs"`
	BuilderMS   int64     `json:"builderMs"`
	RunningMS   int64     `json:"runningMs"`
	AllocatedMS int64     `json:"allocatedMs"`
	Pending     int       `json:"pending"`
	Sessions    []Session `json:"sessions"`
}

type attempt struct {
	placement, id, activity string
	epoch                   int64
}

type evidence struct {
	start, stop *Event
	ambiguous   bool
}

func (p evidence) confirmed() bool {
	a, b := p.start, p.stop
	return !p.ambiguous && a != nil && b != nil &&
		a.SessionID == b.SessionID && a.WorkloadID == b.WorkloadID &&
		b.Sequence > a.Sequence && b.MonotonicMS >= a.MonotonicMS &&
		b.UnixMS-a.UnixMS == b.MonotonicMS-a.MonotonicMS
}

// pairBoot processes one source in journal order. Apply the owner filter
// after detecting collisions so a retried sequence with a different tenant
// cannot silently become a valid event. Quarantine contradictory clock
// anchors across all owners without suppressing other boots.
func pairBoot(boot []*Event, q Query) (map[attempt]evidence, bool, error) {
	if !slices.ContainsFunc(boot, func(e *Event) bool { return e.TenantID == q.TenantID && e.BuilderID == q.BuilderID }) {
		return nil, false, nil
	}
	pairs := make(map[attempt]evidence, len(boot)/2)
	var anchor, previous int64
	var clockConflict, anchored bool
	for len(boot) > 0 {
		end := 1
		collision := false
		for end < len(boot) && boot[end].Sequence == boot[0].Sequence {
			if *boot[end] != *boot[0] {
				collision = true
			}
			end++
		}
		deliveries := boot[:end]
		boot = boot[end:]
		if !collision {
			deliveries = deliveries[:1]
		}
		// Even disputed payloads may agree about the source clock.
		// Keep a shared anchor and the earliest possible monotonic sample.
		// A disagreement must not select a winner by delivery order.
		var sharedAnchor, earliest, latest int64
		agree := true
		for i, e := range deliveries {
			if err := Validate(*e); err != nil {
				return nil, false, err
			}
			if i == 0 {
				sharedAnchor = e.UnixMS - e.MonotonicMS
				earliest = e.MonotonicMS
			}
			agree = agree && sharedAnchor == e.UnixMS-e.MonotonicMS
			earliest = min(earliest, e.MonotonicMS)
			latest = max(latest, e.MonotonicMS)
			if e.TenantID != q.TenantID || e.BuilderID != q.BuilderID {
				continue
			}
			activity, transition, _ := strings.Cut(e.Kind, "_")
			key := attempt{e.PlacementID, e.AttemptID, activity, e.Epoch}
			p := pairs[key]
			endpoint := &p.start
			if transition == "stop" {
				endpoint = &p.stop
			}
			if collision || *endpoint != nil {
				p.ambiguous = true
			}
			*endpoint = e
			pairs[key] = p
		}
		if agree {
			if !anchored {
				anchor = sharedAnchor
				anchored = true
			}
			if anchor != sharedAnchor || latest < previous {
				clockConflict = true
			}
			previous = max(previous, earliest)
		}
	}
	return pairs, clockConflict, nil
}

type projection struct {
	Report
	spans  []span
	active []interval
}

func (r *projection) collect(k attempt, p evidence, clockConflict, gap bool, pending Quarantine) {
	if clockConflict || !p.confirmed() {
		// An unmatched start can affect every subsequent window. The
		// converse holds for an unmatched stop. Contradictory clocks and
		// conflicting observations cannot establish a time bound.
		if clockConflict || p.ambiguous || (p.start != nil && p.stop != nil) ||
			(p.start != nil && p.start.UnixMS < r.ToMS) || (p.stop != nil && p.stop.UnixMS > r.FromMS) {
			r.Pending++
		}
		return
	}
	period := interval{max(r.FromMS, p.start.UnixMS), min(r.ToMS, p.stop.UnixMS)}
	if period.start >= period.end {
		return
	}
	// A missing sequence holds the boot pending. A late endpoint only
	// disqualifies its own attempt within the known interval.
	if gap || (len(pending.Starts) > 0 && pending.Starts[p.start.Key()]) ||
		(len(pending.Stops) > 0 && pending.Stops[p.stop.Key()]) {
		r.Pending++
		return
	}
	key := group{activity: k.activity}
	switch p.start.Kind {
	case SessionStart:
		key.id = p.start.SessionID
		r.active = append(r.active, period)
	case WorkloadStart:
		key.placement, key.epoch = k.placement, k.epoch
		key.worker, key.boot, key.id = p.start.WorkerID, p.start.BootID, p.start.WorkloadID
	case AllocationStart:
		key.id, key.epoch = k.placement, k.epoch
	}
	r.spans = append(r.spans, span{key, period})
}

// Source identifies a worker journal within the requested environment.
type Source struct{ WorkerID, BootID string }

// Quarantine distinguishes disputed Sources with untrusted timestamps
// from sequence Gaps with intact clocks. Starts and Stops are indexed by Event.Key
// within the report scope.
type Quarantine struct {
	Sources map[Source]bool
	Gaps    map[Source]bool
	Starts  map[string]bool
	Stops   map[string]bool
}

// Project accepts unordered, at-least-once delivery. Supply all evidence for
// intersecting attempts including both endpoints beyond [FromMS, ToMS) and
// conflicting deliveries. Reproject after late evidence. Do not limit the
// journal to events whose timestamps fall inside the reporting window.
// Sequence numbers are worker-wide. A scoped projection cannot infer
// missing journal entries. Reconcile source gaps before finalizing a period.
func Project(events []Event, q Query) (Report, error) {
	return ProjectWithQuarantine(events, q, Quarantine{})
}

// ProjectWithQuarantine keeps attempts from incomplete or disputed worker
// journals pending. The collector is responsible for detecting worker-wide
// sequence gaps before applying the owner filter.
func ProjectWithQuarantine(events []Event, q Query, pending Quarantine) (Report, error) {
	if !validID(q.Environment) || !validID(q.TenantID) || !validID(q.BuilderID) || q.FromMS < 0 || q.FromMS >= q.ToMS {
		return Report{}, errors.New("invalid OpenShell scope or period")
	}
	// Sort pointers only. Keep callers' journals immutable.
	rows := make([]*Event, 0, len(events))
	for i := range events {
		if events[i].Environment == q.Environment {
			rows = append(rows, &events[i])
		}
	}
	slices.SortFunc(rows, func(a, b *Event) int {
		return cmp.Or(cmp.Compare(a.WorkerID, b.WorkerID), cmp.Compare(a.BootID, b.BootID), cmp.Compare(a.Sequence, b.Sequence))
	})
	r := projection{Report: Report{Query: q}, spans: make([]span, 0, len(rows)/2), active: make([]interval, 0, len(rows)/2)}
	for len(rows) > 0 {
		end := 1
		for end < len(rows) && rows[0].WorkerID == rows[end].WorkerID && rows[0].BootID == rows[end].BootID {
			end++
		}
		pairs, clockConflict, err := pairBoot(rows[:end], q)
		if err != nil {
			return Report{}, err
		}
		source := Source{rows[0].WorkerID, rows[0].BootID}
		blocked, gap := pending.Sources[source], pending.Gaps[source]
		for k, p := range pairs {
			r.collect(k, p, clockConflict || blocked, gap, pending)
		}
		rows = rows[end:]
	}
	return r.summarize()
}

func (r *projection) summarize() (Report, error) {
	active, spans := r.active, r.spans
	report := r.Report
	report.Sessions = make([]Session, 0, len(active))

	slices.SortFunc(active, func(a, b interval) int { return cmp.Compare(a.start, b.start) })
	var builder union
	for _, t := range active {
		builder.add(t)
	}
	report.BuilderMS = builder.total

	// Sort once by group and time instead of allocating one history per
	// session. Output order is deterministic even for out-of-order delivery.
	slices.SortFunc(spans, func(a, b span) int {
		return cmp.Or(
			cmp.Compare(a.activity, b.activity), cmp.Compare(a.id, b.id),
			cmp.Compare(a.worker, b.worker), cmp.Compare(a.boot, b.boot),
			cmp.Compare(a.placement, b.placement), cmp.Compare(a.epoch, b.epoch), cmp.Compare(a.start, b.start),
		)
	})
	for len(spans) > 0 {
		key := spans[0].group
		var elapsed union
		for len(spans) > 0 && spans[0].group == key {
			elapsed.add(spans[0].interval)
			spans = spans[1:]
		}
		var total *int64
		switch key.activity {
		case "session":
			report.Sessions = append(report.Sessions, Session{key.id, elapsed.total})
			total = &report.SessionMS
		case "workload":
			total = &report.RunningMS
		case "allocation":
			total = &report.AllocatedMS
		default:
			return Report{}, errors.New("unrecognized OpenShell activity")
		}
		if elapsed.total > math.MaxInt64-*total {
			return Report{}, errors.New("OpenShell duration overflow")
		}
		*total += elapsed.total
	}
	return report, nil
}

type group struct {
	activity, id, worker, boot, placement string
	epoch                                 int64
}

type interval struct{ start, end int64 }
type span struct {
	group
	interval
}

type union struct{ right, total int64 }

// Intervals arrive in ascending start order. Accumulate the uncovered tail.
func (u *union) add(t interval) {
	if t.end > u.right {
		u.total += t.end - max(t.start, u.right)
		u.right = t.end
	}
}
