package openshellservice

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"testing"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
)

const auditBoot = "d0a0a1b4-7f51-4d2e-9004-01b178e175ce"

func TestWitnessReport(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	s, q, events := journal(t)
	pub, priv, err := ed25519.GenerateKey(nil)
	requireOK(t, err)
	a := UsageArchive{DB: s.db, Authority: pub}
	requireOK(t, a.Install(ctx))
	proof := func(offset int64) []ClockProof {
		sample := ClockSample{WorkerID: "node", BootID: auditBoot, MonotonicMS: 21000, UTCMS: events[0].UnixMS + 1000 + offset, UncertaintyMS: 10}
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
		e.BootID = auditBoot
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
	t.Run("controller preview", func(t *testing.T) {
		previewAudits(t, s, a, q, proofs, rows)
	})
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

// Two independent observations inside the actual metered sessions.
// Check both directions of the match, including facts outside the report.
func previewAudits(t *testing.T, s *Service, a UsageArchive, q usage.Query, proofs []ClockProof, rows []usage.Event) {
	ctx := t.Context()
	s.mustExec(t, ctx, `CREATE TABLE openshell_test.runtime_claims(id bytea PRIMARY KEY,binding bytea,completed boolean,result jsonb);
 INSERT INTO openshell_test.runtime_claims SELECT sha256(i::text::bytea),NULL,true,'{"tenantId":"other","builderId":"builder"}' FROM generate_series(1,5000) i`)
	q.FromMS -= 200
	p := AuditPolicy{Environment: "test", TenantID: q.TenantID, BuilderID: q.BuilderID, FromMS: q.FromMS, ToMS: q.ToMS, Revision: 1, PayerRef: "future-team", KeepDays: 90}
	add := func(session string, from, to int64) {
		workload := session
		if session == "c" {
			workload = "a"
		}
		r := usage.AuditReceipt{Kind: usage.PlacementAudit, WorkerID: "node", BootID: auditBoot, FromMS: q.FromMS + from, ToMS: q.FromMS + to, TrustedAssignment: usage.TrustedAssignment{TenantID: q.TenantID, BuilderID: q.BuilderID, PlacementID: "lease", WorkspaceID: "uid", Epoch: 3, WorkloadID: workload, SessionID: session}}
		id := sha256.Sum256([]byte(session))
		binding, err := r.Runtime().Binding()
		requireOK(t, err)
		s.mustExec(t, ctx, `INSERT INTO openshell_test.runtime_claims VALUES($1,$2,true,$3)
 ON CONFLICT(id) DO UPDATE SET result=excluded.result`, id[:], binding[:], r)
	}
	reject := func(reason string) {
		t.Helper()
		if r, err := a.PreviewAudit(ctx, q, proofs, p); err == nil || r.PayerRef != "" {
			t.Fatal(reason, r, err)
		}
	}
	add("a", 200, 1200)
	reject("missing result")
	add("b", 511, 1800)
	r, err := a.PreviewAudit(ctx, q, proofs, p)
	requireOK(t, err)
	if !r.Provisional || r.Billable || r.PayerRef != p.PayerRef || r.AuditMS != 2289 || r.BuilderSeconds != "1.901" || r.Report.SessionMS != 2651 || r.Report.RunningMS != 2851 || r.RetainUntilMS < q.ToMS+90*dayMS || len(r.EvidenceDigest) != 64 {
		t.Fatal("wrong audit projection", r)
	}
	repeat, err := a.PreviewAudit(ctx, q, proofs, p)
	requireOK(t, err)
	if repeat.EvidenceDigest != r.EvidenceDigest {
		t.Fatal("identical evidence changed")
	}
	p.TenantID = "wrong"
	reject("another tenant's payer")
	p.TenantID = q.TenantID
	p.FromMS++
	reject("mapping starts partway through query")
	p.FromMS--
	q.FromMS += 200
	reject("incomplete session window")
	q.FromMS -= 200
	add("a", 200, 1500)
	reject("callback outlasted dispatch")
	add("a", 200, 1100)
	changed, err := a.PreviewAudit(ctx, q, proofs, p)
	requireOK(t, err)
	if changed.EvidenceDigest == r.EvidenceDigest {
		t.Fatal("controller correction invisible")
	}
	s.mustExec(t, ctx, `UPDATE openshell_test.runtime_claims SET binding='stale' WHERE result->>'sessionId'='a'`)
	reject("substituted claim")
	s.mustExec(t, ctx, `DELETE FROM openshell_test.runtime_claims WHERE result->>'sessionId'='a'`)
	add("a", 200, 1200)
	add("omitted", 200, 1200)
	reject("omitted work")
	s.mustExec(t, ctx, `DELETE FROM openshell_test.runtime_claims WHERE result->>'sessionId'='omitted'`)
	s.mustExec(t, ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{workerId}','"other"')`)
	reject("rebound placement")
	s.mustExec(t, ctx, `UPDATE openshell_test.placements SET body=jsonb_set(body,'{workerId}','"node"')`)

	// Repeat workload a with a new session and two new attempt IDs.
	var again []usage.Event
	for _, i := range []int{0, 1, 4, 5} {
		e := rows[i]
		e.UnixMS += 3000
		e.MonotonicMS += 3000
		if i == 0 {
			// Allow the next report to open exactly at both starts.
			e.UnixMS = rows[1].UnixMS + 3000
			e.MonotonicMS = rows[1].MonotonicMS + 3000
		}
		e.Sequence = int64(len(rows) + len(again) + 1)
		e.AttemptID = "run-c"
		if e.SessionID != "" {
			e.SessionID = "c"
			e.AttemptID = "dispatch-c"
		}
		again = append(again, e)
	}
	requireOK(t, s.Collect(ctx, "node", again))
	add("c", 3300, 3300)
	resumed, err := a.PreviewAudit(ctx, q, proofs, p)
	requireOK(t, err)
	if resumed.AuditMS != 2289 || resumed.BuilderSeconds != "3.051" {
		t.Fatal("repeated workload or sub-ms callback", resumed)
	}
	t.Run("outside placement", func(t *testing.T) {
		add("retired", -100, 0)
		t.Cleanup(func() {
			s.mustExec(t, ctx, `DELETE FROM openshell_test.runtime_claims WHERE result->>'sessionId'='retired'`)
		})
		s.mustExec(t, ctx, `UPDATE openshell_test.runtime_claims SET result=jsonb_set(result,'{placementId}','"retired-lease"'),binding='old' WHERE result->>'sessionId'='retired'`)
		got, err := a.PreviewAudit(ctx, q, proofs, p)
		if err != nil || got.EvidenceDigest != resumed.EvidenceDigest {
			t.Fatal("out-of-window retired placement affected current evidence", err)
		}
	})
	t.Run("separate clocks", func(t *testing.T) {
		t.Cleanup(func() { add("a", 200, 1200) })
		// The wall-clock callback spans 1,151 ms. The meter records
		// 1,150 ms for this session on its single monotonic anchor.
		add("a", 99, 1250)
		got, err := a.PreviewAudit(ctx, q, proofs, p)
		if err != nil || got.AuditMS != 2440 || got.Report.SessionMS != resumed.Report.SessionMS || got.BuilderSeconds != resumed.BuilderSeconds {
			t.Fatal("independent rounding changed metered time", got, err)
		}
		add("a", 97, 1250)
		if _, err := a.PreviewAudit(ctx, q, proofs, p); err == nil {
			t.Fatal("excessive callback drift accepted")
		}
	})
	t.Run("rounded edges", func(t *testing.T) {
		t.Cleanup(func() {
			add("b", 511, 1800)
			add("c", 3300, 3300)
		})
		add("b", 1700, 2002)
		add("c", 3099, 3300)
		for _, edge := range []int64{rows[6].UnixMS, again[1].UnixMS} {
			left, right := q, q
			left.ToMS, right.FromMS = edge, edge
			previous, err := a.PreviewAudit(ctx, left, proofs, p)
			if err != nil || previous.AuditMS != 1302 || previous.BuilderSeconds != "1.901" {
				t.Errorf("closing report at %d lost measured operation: %v", edge, err)
			}
			next, err := a.PreviewAudit(ctx, right, proofs, p)
			if err != nil || next.AuditMS != 201 || next.BuilderSeconds != "1.150" {
				t.Errorf("opening report at %d lost measured operation: %v", edge, err)
			}
		}
	})
	t.Run("adjacent windows", func(t *testing.T) {
		left, right := q, q
		left.ToMS = rows[6].UnixMS
		right.FromMS = left.ToMS
		add("b", 2001, 2001)
		t.Cleanup(func() {
			add("b", 511, 1800)
			s.mustExec(t, ctx, `DELETE FROM openshell_test.runtime_claims WHERE result->>'sessionId'='orphan'`)
		})
		previous, err := a.PreviewAudit(ctx, left, proofs, p)
		if err != nil || previous.AuditMS != 1000 || previous.BuilderSeconds != "1.901" {
			t.Fatal("closing session lost its boundary receipt", err)
		}
		next, err := a.PreviewAudit(ctx, right, proofs, p)
		if err != nil || next.AuditMS != 0 || next.BuilderSeconds != "1.150" {
			t.Fatal("prior boundary receipt rejected following window", err)
		}
		// A different claim cannot borrow the previous session to move
		// its own point observation out of the opening window.
		s.mustExec(t, ctx, `INSERT INTO openshell_test.runtime_claims
			SELECT sha256('copy'::bytea),binding,completed,result FROM openshell_test.runtime_claims
			WHERE id=sha256('b'::bytea)`)
		if _, err := a.PreviewAudit(ctx, right, proofs, p); !errors.Is(err, pool.ErrConflict) {
			t.Errorf("duplicate boundary result under another claim: %v", err)
		}
		s.mustExec(t, ctx, `DELETE FROM openshell_test.runtime_claims WHERE id=sha256('copy'::bytea)`)
		s.mustExec(t, ctx, `UPDATE openshell_test.runtime_claims SET binding='wrong' WHERE id=sha256('b'::bytea)`)
		if _, err := a.PreviewAudit(ctx, right, proofs, p); !errors.Is(err, pool.ErrConflict) {
			t.Errorf("boundary claim with mismatched assignment: %v", err)
		}
		s.mustExec(t, ctx, `DELETE FROM openshell_test.runtime_claims WHERE id=sha256('b'::bytea)`)
		add("b", 2001, 2001)
		add("orphan", 2001, 2001)
		if _, err := a.PreviewAudit(ctx, right, proofs, p); err == nil {
			t.Fatal("unmatched boundary receipt ignored")
		}
	})
	s.mustExec(t, ctx, `INSERT INTO openshell_test.usage_retention(tenant,builder,floor_ms,keep_days,generation) VALUES ('owner','builder',0,30,1)`)
	reject("retention too short")
	// Cover exactly two UTC dates even during a run close to midnight.
	// The earlier date needs one extra day to reach the common horizon.
	window, policy := q, p
	endDay := time.UnixMilli(q.ToMS - 1).UTC().Truncate(24 * time.Hour)
	window.FromMS = endDay.AddDate(0, 0, -1).UnixMilli()
	policy.FromMS = window.FromMS
	s.mustExec(t, ctx, `UPDATE openshell_test.usage_retention SET keep_days=90 WHERE tenant='owner' AND builder='builder'`)
	if _, err := a.PreviewAudit(ctx, window, proofs, policy); !errors.Is(err, pool.ErrConflict) {
		t.Fatal("90 days cannot preserve both dates through the common horizon", err)
	}
	s.mustExec(t, ctx, `UPDATE openshell_test.usage_retention SET keep_days=91 WHERE tenant='owner' AND builder='builder'`)
	covered, err := a.PreviewAudit(ctx, window, proofs, policy)
	requireOK(t, err)
	if covered.RetainUntilMS != endDay.AddDate(0, 0, 91).UnixMilli() || covered.BuilderSeconds != resumed.BuilderSeconds {
		t.Fatal("unexpected two-day retention horizon or usage", covered)
	}
	t.Run("zero length session at shared edge", func(t *testing.T) {
		var extra []usage.Event
		appendJob := func(id, attempt string, at [4]int64) {
			for i, kind := range []string{usage.WorkloadStart, usage.SessionStart, usage.SessionStop, usage.WorkloadStop} {
				if (i == 1 || i == 2) && at[i] < 0 {
					continue
				}
				e := rows[0]
				e.Sequence = int64(len(rows) + len(again) + len(extra) + 1)
				e.UnixMS += at[i]
				e.MonotonicMS += at[i]
				e.Kind, e.WorkloadID, e.AttemptID = kind, id, "work-"+attempt
				if i == 1 || i == 2 {
					e.SessionID, e.AttemptID = id, "session-"+attempt
				}
				extra = append(extra, e)
			}
		}
		appendJob("instant", "instant", [4]int64{5000, 5000, 5000, 5001})
		appendJob("later", "later", [4]int64{5010, 5011, 5031, 5032})
		requireOK(t, s.Collect(ctx, "node", extra))
		add("later", 5012, 5030)
		left, right := q, q
		left.ToMS, right.FromMS = extra[0].UnixMS, extra[0].UnixMS
		if _, err := a.PreviewAudit(ctx, right, proofs, p); !errors.Is(err, pool.ErrConflict) {
			t.Fatal("unwitnessed point accepted", err)
		}
		add("instant", 5000, 5000)
		before, err := a.PreviewAudit(ctx, left, proofs, p)
		if err != nil || before.BuilderSeconds != resumed.BuilderSeconds || before.AuditMS != resumed.AuditMS {
			t.Errorf("point affected preceding report: %v", err)
		}
		after, err := a.PreviewAudit(ctx, right, proofs, p)
		if err != nil || after.BuilderSeconds != "0.020" || after.Report.SessionMS != 20 || after.Report.RunningMS != 23 || after.AuditMS != 18 {
			t.Errorf("point changed measured duration: %+v %v", after, err)
		}
		first := len(extra)
		appendJob("failed", "failed", [4]int64{6000, -1, -1, 6000})
		appendJob("post", "post", [4]int64{6100, 6100, 6110, 6110})
		appendJob("reuse", "one", [4]int64{7000, 7000, 7010, 7010})
		appendJob("reuse", "two", [4]int64{7011, 7011, 7021, 7021})
		requireOK(t, s.Collect(ctx, "node", extra[first:]))
		add("post", 6101, 6109)
		add("reuse", 7010, 7011)
		preview := func(from, to int64) (AuditPreview, error) {
			w := q
			w.FromMS, w.ToMS = q.FromMS+from, q.FromMS+to
			return a.PreviewAudit(ctx, w, proofs, p)
		}
		t.Run("preflight", func(t *testing.T) {
			if r, err := preview(5000, 6000); err != nil || r.BuilderSeconds != "0.020" {
				t.Errorf("failed preflight affected preceding report: %v %v", r.BuilderSeconds, err)
			}
			if _, err := preview(6000, 6500); !errors.Is(err, pool.ErrConflict) {
				t.Errorf("failed preflight ignored in its own report: %v", err)
			}
			if r, err := preview(6001, 6500); err != nil || r.BuilderSeconds != "0.010" {
				t.Errorf("failed preflight affected later report: %v %v", r.BuilderSeconds, err)
			}
		})
		t.Run("reuse", func(t *testing.T) {
			for _, from := range []int64{7000, 7011} {
				if _, err := preview(from, from+10); !errors.Is(err, pool.ErrConflict) {
					t.Errorf("shared receipt accepted for attempt at %d: %v", from, err)
				}
			}
		})
		t.Run("multiple sessions", func(t *testing.T) {
			appendJob("prior", "prior", [4]int64{8100, 8100, 8110, 8110})
			requireOK(t, s.Collect(ctx, "node", extra[len(extra)-4:]))
			add("prior", 8101, 8109)
			first := len(extra)
			appendJob("multi", "multi", [4]int64{9000, 9000, 9000, 9020})
			stop := extra[first+3]
			extra = extra[:first+3]
			for i, kind := range []string{usage.SessionStart, usage.SessionStop} {
				e := extra[first+1]
				e.Sequence += 2 + int64(i)
				e.Kind, e.SessionID, e.AttemptID = kind, "another", "another"
				e.UnixMS += int64(i+1) * 10
				e.MonotonicMS += int64(i+1) * 10
				extra = append(extra, e)
			}
			stop.Sequence += 2
			extra = append(extra, stop)
			requireOK(t, s.Collect(ctx, "node", extra[first:]))
			if r, err := preview(8000, 9000); err != nil || r.BuilderSeconds != "0.010" {
				t.Errorf("subsequent sessions affected previous report: %v %v", r.BuilderSeconds, err)
			}
			if _, err := preview(9000, 9100); !errors.Is(err, pool.ErrConflict) {
				t.Errorf("multiple sessions accepted: %v", err)
			}
		})
	})
}
