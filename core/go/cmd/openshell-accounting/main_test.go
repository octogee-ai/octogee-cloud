package main

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	service "github.com/octogee-ai/octogee-cloud/core/go/openshellservice"
	usage "github.com/octogee-ai/octogee-cloud/core/go/openshellusage"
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

func TestVerifyReportInvocation(t *testing.T) {
	base := `{"op":"verify","environment":"test","tenantId":"tenant","builderId":"b","fromMs":1,"toMs":1011,"proofs":[{}]`
	body := base + `,"report":{"environment":"test","tenantId":"tenant","builderId":"b","fromMs":1,"toMs":1011,"builderMs":1010,"sessionMs":1010,"runningMs":1010,"allocatedMs":2000,"sessions":[{"sessionId":"id","activeMs":1010}],"pending":0}}`
	r, err := invocation(strings.NewReader(body), nil)
	if err != nil {
		t.Fatal("read-only comparison request rejected", err)
	}
	witnessed := service.WitnessedReport{Report: usage.Report{Query: r.Query, BuilderMS: 1010, SessionMS: 1010, RunningMS: 1010, AllocatedMS: 2000, Sessions: []usage.Session{{SessionID: "id", ActiveMS: 1010}}}}
	// A JSON round trip through float64 would silently erase this change.
	fractional := strings.Replace(body, `"builderMs":1010`, `"builderMs":1010.00000000000001`, 1)
	altered, err := invocation(strings.NewReader(fractional), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := compareReport(altered.Report, witnessed); err == nil {
		t.Fatal("fractional change rounded away")
	}
	saved := string(r.Report)
	result, err := compareReport(r.Report, witnessed)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(result)
	if err != nil || !bytes.Contains(out, []byte(`"builderSeconds":"1.010"`)) || !bytes.Contains(out, []byte(`"provisional":true`)) {
		t.Fatal("missing exact provisional duration", err, string(out))
	}
	for _, substitution := range [][2]string{{`"sessionId":"id"`, `"sessionId":"other"`}, {`,"pending":0`, ""}, {`"builderMs":1010`, `"builderMs":1011`}, {`"builderId":"b"`, `"builderId":"caller"`}} {
		altered := strings.Replace(saved, substitution[0], substitution[1], 1)
		if _, err := compareReport(jsontext.Value(altered), witnessed); err == nil {
			t.Error("accepted altered report", substitution)
		}
	}
	for _, bad := range []string{base + "}", strings.Replace(body, `"verify"`, `"refresh","expectedRevision":1`, 1), strings.Replace(body, `"pending":0`, `"pending":1,"pending":0`, 1)} {
		if _, err := invocation(strings.NewReader(bad), nil); err == nil {
			t.Fatal("ambiguous report request accepted")
		}
	}
	if _, err := invocation(strings.NewReader(body), []string{"--scheduled"}); err == nil {
		t.Fatal("scheduled comparison accepted")
	}
}

// Exercise saved wire representations independently of ledger admission.
// The large timestamp and non-ASCII value test the comparator's precision.
func TestVerifyReportWireEquivalence(t *testing.T) {
	report := usage.Report{
		Query:     usage.Query{Environment: "test", TenantID: "<t>&", BuilderID: "a/b", FromMS: 9007199254740992, ToMS: 9007199254741992},
		BuilderMS: 1000, SessionMS: 1000, RunningMS: 1000,
		Sessions: []usage.Session{{SessionID: "café🚀", ActiveMS: 1000}},
	}
	witnessed := service.WitnessedReport{Report: report}
	encoded, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	const escaped = `{
        "toMs":9007199254741992, "fromMs":9007199254740992,
        "pending":0, "allocatedMs":0, "runningMs":1000,
        "sessions":[{"activeMs":1000,"sessionId":"caf\u00e9\uD83D\uDE80"}],
        "builderMs":1000, "sessionMs":1000,
        "builder\u0049d":"a\/b", "tenantId":"\u003Ct\u003e\u0026", "environment":"test"
    }`
	for _, saved := range []string{string(encoded), escaped} {
		if _, err := compareReport(jsontext.Value(saved), witnessed); err != nil {
			t.Errorf("equivalent wire report rejected: %v", err)
		}
	}
	for _, change := range [][2]string{
		{"9007199254740992", "9007199254740993"},
		{`"pending":0`, `"pending":0,"p\u0065nding":0`},
		{`\uD83D\uDE80`, `\uD83D`},
		{`caf\u00e9`, `cafe\u0301`},
	} {
		altered := strings.Replace(escaped, change[0], change[1], 1)
		if _, err := compareReport(jsontext.Value(altered), witnessed); err == nil {
			t.Errorf("altered wire report accepted: %s", change[1])
		}
	}
}

func TestPreviewUsesSeparateOperatorPolicy(t *testing.T) {
	request := `{"op":"preview","environment":"test","tenantId":"tenant","builderId":"builder","fromMs":1,"toMs":1000,"proofs":[{}],"report":{}}`
	policy := `{"environment":"test","tenantId":"tenant","builderId":"builder","payerRef":"candidate","revision":1,"fromMs":1,"toMs":1000,"keepDays":90}`
	t.Setenv("OCTOGEE_TEST_AUDIT_POLICY", policy)
	if _, err := invocation(strings.NewReader(request), nil); err != nil {
		t.Fatal("manual preview failed", err)
	}
	for _, bad := range []string{strings.Replace(request, `"op":`, `"payerRef":"other","op":`, 1), strings.Replace(request, `,"report":{}`, "", 1), strings.Replace(request, `[{}]`, "[]", 1)} {
		if _, err := invocation(strings.NewReader(bad), nil); err == nil {
			t.Fatal("unsafe preview", bad)
		}
	}
	if _, err := invocation(strings.NewReader(request), []string{"--scheduled"}); err == nil {
		t.Fatal("timer accepted a preview")
	}
	for _, bad := range []string{"", strings.Replace(policy, `"revision":1`, `"revision":1,"revision":2`, 1), strings.Replace(policy, `"keepDays":90`, `"charge":true`, 1)} {
		t.Setenv("OCTOGEE_TEST_AUDIT_POLICY", bad)
		if _, err := invocation(strings.NewReader(request), nil); err == nil {
			t.Fatal("untrusted policy", bad)
		}
	}
}
