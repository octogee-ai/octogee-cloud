package openshellusage

import (
	"cmp"
	"context"
	"errors"
	"iter"
	"strings"
)

// Observation is a collector-authenticated journal row. The collector
// checks sequence order and collisions across all owners before projection.
// A conflict applies to the whole boot, a gap to every overlapping pair,
// and a late endpoint only to its own attempt.
type Observation struct {
	Event               Event
	Conflict, Gap, Late bool
}

// ProjectOrdered consumes visible facts in binary worker, boot, placement,
// epoch, attempt, activity order, compacting completed attempts as it goes.
// The caller bounds journal size. Never project a partial input or merge
// per-boot totals: sessions can move and overlap across workers.
func ProjectOrdered(ctx context.Context, q Query, stream iter.Seq2[Observation, error]) (Report, error) {
	if _, err := Project(nil, q); err != nil {
		return Report{}, err
	}
	r := projection{Report: Report{Query: q}}
	var source Source
	var anchor int64
	var key attempt
	var pair evidence
	var gap, blocked, late bool
	var baseSpans, baseActive, basePending, attempts int
	finishPair := func() {
		r.collect(pair, blocked, gap || late, Quarantine{})
		attempts++
		pair, late = evidence{}, false
	}
	finishBoot := func() {
		// The final observation may be the first incompatible witness.
		// Withdraw the entire boot including out-of-window endpoints.
		if blocked {
			clear(r.spans[baseSpans:])
			r.spans = r.spans[:baseSpans]
			r.active = r.active[:baseActive]
			r.Pending = basePending + attempts
		}
		baseSpans, baseActive, basePending, attempts = len(r.spans), len(r.active), r.Pending, 0
		gap, blocked = false, false
	}
	for row, err := range stream {
		if err != nil {
			return Report{}, err
		}
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}
		e := row.Event
		if err := Validate(e); err != nil {
			return Report{}, err
		}
		if e.Environment != q.Environment || e.TenantID != q.TenantID || e.BuilderID != q.BuilderID {
			return Report{}, errors.New("unexpected journal owner")
		}
		current := Source{e.WorkerID, e.BootID}
		activity, _, _ := strings.Cut(e.Kind, "_")
		next := attempt{e.PlacementID, e.AttemptID, activity, e.Epoch}
		if source != (Source{}) && (source != current || key != next) {
			if cmp.Or(cmp.Compare(source.WorkerID, current.WorkerID), cmp.Compare(source.BootID, current.BootID),
				cmp.Compare(key.placement, next.placement), cmp.Compare(key.epoch, next.epoch),
				cmp.Compare(key.id, next.id), cmp.Compare(key.activity, next.activity)) >= 0 {
				return Report{}, errors.New("journal order changed during compaction")
			}
			finishPair()
			if source != current {
				finishBoot()
			}
		}
		if source != current {
			anchor, gap = e.UnixMS-e.MonotonicMS, row.Gap
		} else if gap != row.Gap {
			return Report{}, errors.New("inconsistent boot gap in snapshot")
		}
		source, key = current, next
		blocked = blocked || row.Conflict || e.UnixMS-e.MonotonicMS != anchor
		late = late || row.Late
		pair.add(&e)
	}
	if source != (Source{}) {
		finishPair()
		finishBoot()
	}
	if err := ctx.Err(); err != nil {
		return Report{}, err
	}
	return r.summarize()
}
