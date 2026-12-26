package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRejectUnsafeRequests(t *testing.T) {
	for _, input := range []string{"{}", `{"environment":"prod","op":"install"}`, `{"environment":"test","op":"prune","keepDays":0}`, `{"environment":"test","op":"install","billing":true}`, `{"environment":"test","op":"install"} {}`} {
		if _, err := decode(strings.NewReader(input)); err == nil {
			t.Fatal("unsafe input", input)
		}
	}
	if _, err := decode(bytes.NewReader(make([]byte, 4194305))); err == nil {
		t.Fatal("unbounded request")
	}
	if _, err := decode(strings.NewReader(`{"environment":"test","op":"install"}`)); err != nil {
		t.Fatal(err)
	}
}

func TestRejectAmbiguousOwner(t *testing.T) {
	for _, extra := range []string{`"KeepDays":30`, `"keepDays":30`, `"tenantId":"other"`, `"builderID":"other"`, `"\u006fp":"prune"`} {
		raw := `{"environment":"test","op":"prune","tenantId":"mine","builderId":"mine","keepDays":365,"expectedGeneration":0,` + extra + "}"
		if _, err := decode(strings.NewReader(raw)); err == nil {
			t.Error("ambiguous request accepted", extra)
		}
	}
}

func TestOpenRequestPipe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reader, writer := io.Pipe()
		defer writer.Close()
		done := make(chan error, 1)
		go func() { _, err := decode(reader); done <- err }()
		if _, err := io.WriteString(writer, `{"op":"install","environment":"test"}`); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute + time.Second)
		synctest.Wait()
		select {
		case err := <-done:
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatal(err)
			}
		default:
			t.Error("input still waiting on EOF after one minute")
		}
	})
}

func TestOversizeProofRequest(t *testing.T) {
	request := func(n int) string {
		return `{"op":"refresh","environment":"test","expectedRevision":0,"proofs":[` + strings.Repeat("{},", n-1) + "{}]}"
	}
	if _, err := decode(strings.NewReader(request(4097))); err == nil {
		t.Fatal("oversized bundle reached the database boundary")
	}
	if r, err := decode(strings.NewReader(request(4096))); err != nil || len(r.Proofs) != 4096 {
		t.Fatal("maximum bundle rejected while decoding", err)
	}
}

func TestPruneRequiresGeneration(t *testing.T) {
	raw := `{"op":"prune","environment":"test","tenantId":"owner","builderId":"builder","keepDays":30`
	if _, err := decode(strings.NewReader(raw + "}")); err == nil {
		t.Fatal("missing generation accepted")
	}
	if _, err := decode(strings.NewReader(raw + `,"expectedGeneration":0}`)); err != nil {
		t.Fatal(err)
	}
}

func TestScheduledAccountingGuard(t *testing.T) {
	job := `"op":"reconcile","tenantId":"owner","builderId":"builder","lookbackDays":2,"environment":"test"`
	if _, err := decode(strings.NewReader("{" + job + "}")); err != nil {
		t.Fatalf("job not recognized: %v", err)
	}
	for _, bad := range []string{job + `,"expectedGeneration":0`, job + `,"expectedRevision":0`, job + `,"toMs":5`, strings.Replace(job, "2", "4", 1), strings.Replace(job, "2", "0", 1), strings.Replace(job, "reconcile", "monitor", 1) + `,"proofs":[]`} {
		if _, err := decode(strings.NewReader("{" + bad + "}")); err == nil {
			t.Fatal("ambiguous job", bad)
		}
	}
}

func TestScheduledInvocationCannotEscalateToMaintenance(t *testing.T) {
	job := `{"op":"reconcile","tenantId":"owner","builderId":"builder","lookbackDays":2,"environment":"test"}`
	scheduled := []string{"--scheduled"}
	t.Setenv("OCTOGEE_TEST_ACCOUNTING_SCHEDULE", "")
	if _, err := invocation(strings.NewReader(job), scheduled); err == nil {
		t.Fatal("enabled by default")
	}
	t.Setenv("OCTOGEE_TEST_ACCOUNTING_SCHEDULE", "enabled")
	for _, input := range []string{`{"op":"install","environment":"test"}`, `{"op":"prune","environment":"test","tenantId":"owner","builderId":"builder","keepDays":30,"expectedGeneration":0}`} {
		if _, err := invocation(strings.NewReader(input), scheduled); err == nil {
			t.Fatal("silent maintenance", input)
		}
	}
	if _, err := invocation(strings.NewReader(job), nil); err == nil {
		t.Fatal("missing scheduled flag")
	}
	if _, err := invocation(strings.NewReader(job), scheduled); err != nil {
		t.Fatal("opted-in request rejected", err)
	}
}

func TestManualReindex(t *testing.T) {
	t.Setenv("OCTOGEE_TEST_ACCOUNTING_SCHEDULE", "enabled")
	job := `{"op":"reindex","environment":"test","tenantId":"owner","builderId":"builder","fromMs":1767225600000,"toMs":1767312000000,"proofs":[]`
	request := job + `,"expectedRevision":2}`
	if _, err := invocation(strings.NewReader(request), nil); err != nil {
		t.Fatal("manual migration rejected", err)
	}
	if _, err := invocation(strings.NewReader(request), []string{"--scheduled"}); err == nil {
		t.Fatal("scheduled migration accepted")
	}
	for _, suffix := range []string{`}`, `,"expectedRevision":0}`, `,"expectedRevision":65}`, `,"expectedRevision":1,"lookbackDays":1}`} {
		if _, err := decode(strings.NewReader(job + suffix)); err == nil {
			t.Fatal("invalid migration accepted", suffix)
		}
	}
}
