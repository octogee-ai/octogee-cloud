package openshellservice

import (
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

func TestWitnessReport(t *testing.T) {
	ctx := t.Context()
	s, q, events := journal(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	proof := func(offset int64) []ClockProof {
		sample := ClockSample{WorkerID: "node", BootID: "boot", MonotonicMS: 21000, UTCMS: events[0].UnixMS + 1000 + offset, UncertaintyMS: 10}
		raw, err := json.Marshal(sample)
		requireOK(t, err)
		return []ClockProof{{sample, ed25519.Sign(priv, append([]byte("openshell-test-clock-v1\n"), raw...))}}
	}
	proofs := proof(0)
	// Two jobs overlap for 750 ms. The first crosses the left boundary. A late
	// delivery leaves the worker journal temporarily gapped before replay.
	var rows []usage.Event
	add := func(kind, id string, elapsed int64) {
		e := events[0]
		e.Kind, e.WorkloadID, e.AttemptID, e.Sequence = kind, id, id, int64(len(rows)+1)
		if kind == usage.SessionStart || kind == usage.SessionStop {
			e.SessionID = id
		} else {
			e.SessionID = ""
		}
		e.UnixMS += elapsed
		e.MonotonicMS += elapsed
		rows = append(rows, e)
	}
	add(usage.WorkloadStart, "a", 0)
	add(usage.SessionStart, "a", 100)
	add(usage.WorkloadStart, "b", 400)
	add(usage.SessionStart, "b", 500)
	add(usage.SessionStop, "a", 1250)
	add(usage.WorkloadStop, "a", 1250)
	add(usage.SessionStop, "b", 2001)
	add(usage.WorkloadStop, "b", 2001)
	q.FromMS += 200
	requireOK(t, s.Collect(ctx, "node", rows[:3]))
	requireOK(t, s.Collect(ctx, "node", rows[4:]))
	if _, err := a.WitnessReport(ctx, q, proofs); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("gap accepted", err)
	}
	requireOK(t, s.Collect(ctx, "node", rows))
	requireOK(t, s.Collect(ctx, "node", rows))
	r, err := a.WitnessReport(ctx, q, proofs)
	requireOK(t, err)
	if r.Report.BuilderMS != 1801 || r.Report.SessionMS != 2551 || r.Report.RunningMS != 2651 || len(r.Report.Sessions) != 2 || r.WitnessDigest == "" {
		t.Fatal("incorrect witnessed durations", r)
	}
	for _, bad := range [][]ClockProof{proof(991), nil, append(proofs, proofs...)} {
		if _, err := a.WitnessReport(ctx, q, bad); err == nil {
			t.Fatal("invalid clock evidence accepted")
		}
	}
	future := q
	future.ToMS = time.Now().Add(time.Minute).UnixMilli()
	if _, err := a.WitnessReport(ctx, future, proofs); !errors.Is(err, pool.ErrStale) {
		t.Fatal("future window accepted", err)
	}
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_days(tenant,builder,day_ms,revision,summary) VALUES('owner','builder',0,2,'{}')`)
	if _, err := a.WitnessReport(ctx, q, proofs); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("unindexed correction accepted", err)
	}
	s.mustExec(t, ctx, `UPDATE openshell_test.usage_days SET witness_index='' WHERE revision=2`)
	_, err = a.WitnessReport(ctx, q, proofs)
	requireOK(t, err)
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_withdrawals(tenant,builder,day_ms,fingerprint) VALUES('owner','builder',0,decode($1,'hex'))`, r.WitnessDigest)
	if _, err := a.WitnessReport(ctx, q, proofs); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("withdrawal ignored", err)
	}
}
