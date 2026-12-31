package provisioner

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	aliceCoach   = "octogee-alice-coach"
	aliceProject = "octogee-alice-proj-web-coach"
)

type cronGateway struct {
	GatewayRPCClient
	mu        sync.Mutex
	jobs      []scheduleRow
	scratch   map[string]scheduleRow
	calls     []string
	lists     int
	nextID    int
	listPage  func(page scheduleRow) scheduleRow
	running   func(lists int) bool
	failOn    func(method string, params scheduleRow) error
	scratchOK bool
}

func newCronGateway(jobs ...scheduleRow) *cronGateway {
	return &cronGateway{jobs: jobs, scratch: map[string]scheduleRow{}, scratchOK: true}
}

func (c *cronGateway) ConfigGet(context.Context) (ConfigGetResult, error) {
	return ConfigGetResult{Config: scheduleRow{"agents": scheduleRow{"entries": scheduleRow{aliceProject: scheduleRow{}, "octogee-bob-coach": scheduleRow{}}}}}, nil
}

func (c *cronGateway) CronRequest(_ context.Context, method string, b map[string]any) (any, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	id := jobText(b, "id")
	c.calls = append(c.calls, method+":"+id)
	if c.failOn != nil {
		if err := c.failOn(method, b); err != nil {
			return nil, err
		}
	}
	switch method {
	case "cron.list":
		c.lists++
		offset := b["offset"].(int)
		var jobs []any
		if offset < len(c.jobs) {
			j := maps.Clone(c.jobs[offset])
			if c.running != nil && c.running(c.lists) {
				j["runningAtMs"] = float64(1)
			}
			jobs = []any{j}
		}
		page := scheduleRow{"jobs": jobs, "hasMore": offset+1 < len(c.jobs), "nextOffset": offset + 1}
		if c.listPage != nil {
			page = c.listPage(page)
		}
		return page, nil
	case "cron.update":
		for _, j := range c.jobs {
			if j["id"] == id {
				maps.Copy(j, asMap(b["patch"]))
				if stamp, ok := jsonNumberFloat(j["updatedAtMs"]); ok {
					j["updatedAtMs"] = stamp + 1
				}
				return maps.Clone(j), nil
			}
		}
	case "cron.scratch.get":
		if s, ok := c.scratch[id]; ok {
			return scheduleRow{"scratch": s}, nil
		}
		return scheduleRow{"scratch": nil}, nil
	case "cron.scratch.set":
		c.scratch[id] = scheduleRow{"content": b["content"], "revision": 1}
		return scheduleRow{"ok": c.scratchOK}, nil
	case "cron.remove":
		c.jobs = slices.DeleteFunc(c.jobs, func(j scheduleRow) bool { return j["id"] == id })
	case "cron.add":
		c.nextID++
		row := maps.Clone(b)
		row["id"] = fmt.Sprintf("new-%d", c.nextID)
		c.jobs = append(c.jobs, row)
		return scheduleRow{"job": row, "created": true}, nil
	default:
		return nil, fmt.Errorf("unexpected %s", method)
	}
	return scheduleRow{"ok": true}, nil
}

func (c *cronGateway) job(id string) scheduleRow {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, j := range c.jobs {
		if j["id"] == id {
			return j
		}
	}
	return nil
}

func (c *cronGateway) writes() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []string
	for _, call := range c.calls {
		if !strings.HasPrefix(call, "cron.list") && !strings.HasPrefix(call, "cron.scratch.get") {
			out = append(out, call)
		}
	}
	return out
}

type scheduleHarness struct {
	t   *testing.T
	m   *MigrationHTTPState
	key ed25519.PrivateKey
}

func newScheduleHarness(t *testing.T, gw *cronGateway) *scheduleHarness {
	pub, key := testEd25519Pair(t)
	return &scheduleHarness{t: t, m: &MigrationHTTPState{GatewayID: "gw", OpenClawDir: t.TempDir(), RPC: gw, PublicKey: pub}, key: key}
}

func (h *scheduleHarness) send(body scheduleRow) (int, scheduleRow) {
	h.t.Helper()
	body["migrationId"], body["slug"] = "mig-fleet", "alice"
	data, err := json.Marshal(body)
	if err != nil {
		h.t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/schedules/gw", bytes.NewReader(data))
	req.Header.Set("X-Fleet-Controller-Signature", SignFleetHTTPRequest(h.key, FleetHTTPRequest{Method: "POST", Path: "/schedules/gw", JobID: "mig-fleet@gw", RawBody: string(data)}, time.Now().UnixMilli()))
	w := httptest.NewRecorder()
	h.m.HandleSchedulesTransfer(w, req, "gw")
	var out scheduleRow
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		h.t.Fatalf("status %d: %s", w.Code, w.Body)
	}
	return w.Code, out
}

func (h *scheduleHarness) snapshot() []any {
	h.t.Helper()
	code, out := h.send(scheduleRow{"op": "snapshot"})
	if code != 200 {
		h.t.Fatalf("snapshot %d %v", code, out)
	}
	return out["records"].([]any)
}

func agentTurn(id string, extra scheduleRow) scheduleRow {
	j := scheduleRow{
		"id": id, "name": "Brief " + id, "agentId": aliceCoach, "enabled": true,
		"schedule": scheduleRow{"kind": "cron", "expr": "0 8 * * *"}, "payload": scheduleRow{"kind": "agentTurn", "message": "brief"},
		"state": scheduleRow{"lastRunAtMs": float64(1)}, "createdAtMs": float64(1), "updatedAtMs": float64(2),
	}
	maps.Copy(j, extra)
	return j
}

func recordsByName(records []any) map[string]scheduleRow {
	out := map[string]scheduleRow{}
	for _, r := range records {
		out[jobText(asMap(asMap(r)["job"]), "name")] = asMap(r)
	}
	return out
}

func TestScheduleSnapshotFencesOnlyTheUsersMovableJobsAndRecordsWhatRestoreNeeds(t *testing.T) {
	policy := scheduleRow{"allow": []any{"web_search"}}
	gw := newCronGateway(
		agentTurn("foreign", scheduleRow{"agentId": "octogee-bob-coach"}),
		agentTurn("a1", nil),
		agentTurn("off", scheduleRow{"enabled": false}),
		agentTurn("dflt", scheduleRow{"agentId": nil, "effectiveAgentId": aliceCoach}),
		agentTurn("mon", scheduleRow{"declarationKey": "octogee:coach-monitor:" + aliceCoach}),
		agentTurn("own", scheduleRow{"declarationKey": "octogee:owner-automation:" + aliceCoach + ":daily", "scheduledToolPolicy": policy, "toolsAllowProvenance": scheduleRow{"creator": "uid-alice"}}),
		agentTurn("declared", scheduleRow{"declarationKey": "octogee:platform:digest"}),
		agentTurn("plugin", scheduleRow{"payloadSource": scheduleRow{"plugin": "x"}}),
		agentTurn("stream", scheduleRow{"schedule": scheduleRow{"kind": "stream"}}),
		agentTurn("exit", scheduleRow{"schedule": scheduleRow{"kind": "on-exit"}}),
		agentTurn("script", scheduleRow{"payload": scheduleRow{"kind": "script"}}),
		agentTurn("dormant", scheduleRow{"payload": scheduleRow{"kind": "systemEvent"}, "scheduledToolPolicy": policy}),
	)
	gw.scratch["a1"] = scheduleRow{"content": "checkpoint", "revision": 3}
	h := newScheduleHarness(t, gw)

	code, out := h.send(scheduleRow{"op": "snapshot"})
	if code != 200 {
		t.Fatalf("%d %v", code, out)
	}
	records := recordsByName(out["records"].([]any))
	if len(records) != 5 || records["Brief foreign"] != nil {
		t.Fatalf("records %v", records)
	}
	var skipped []string
	for _, s := range out["skipped"].([]any) {
		skipped = append(skipped, jobText(asMap(s), "jobId"))
	}
	if want := []string{"declared", "plugin", "stream", "exit", "script", "dormant"}; !slices.Equal(skipped, want) {
		t.Fatalf("skipped %v, want %v", skipped, want)
	}

	a1 := records["Brief a1"]
	job := asMap(a1["job"])
	for _, k := range []string{"id", "state", "createdAtMs", "updatedAtMs", "runningAtMs"} {
		if _, ok := job[k]; ok {
			t.Errorf("record carries %s: %v", k, job)
		}
	}
	if a1["scratch"] != "checkpoint" || a1["sourceJobId"] != "a1" || job["agentId"] != aliceCoach || job["enabled"] != true {
		t.Errorf("a1 record %v", a1)
	}
	if job := asMap(records["Brief off"]["job"]); job["enabled"] != false {
		t.Errorf("disabled job recorded as %v", job)
	}
	if job := asMap(records["Brief dflt"]["job"]); job["agentId"] != aliceCoach {
		t.Errorf("default-agent job not pinned: %v", job)
	}
	if job := asMap(records["Brief mon"]["job"]); job["declarationKey"] != "octogee:coach-monitor:"+aliceCoach {
		t.Errorf("monitor key lost: %v", job)
	}
	if job := asMap(records["Brief own"]["job"]); job["declarationKey"] != "octogee:owner-automation:"+aliceCoach+":daily" ||
		asMap(job["toolsAllowProvenance"])["creator"] != "uid-alice" || asMap(job["scheduledToolPolicy"]) == nil {
		t.Errorf("owner automation authority lost: %v", job)
	}

	if got, want := gw.writes(), []string{"cron.update:a1", "cron.update:dflt", "cron.update:mon", "cron.update:own"}; !slices.Equal(got, want) {
		t.Fatalf("writes %v, want only the fences %v", got, want)
	}
	for _, id := range []string{"foreign", "declared", "plugin", "stream", "exit", "script", "dormant"} {
		if gw.job(id)["enabled"] != true {
			t.Errorf("%s was fenced", id)
		}
	}
	if n := slices.IndexFunc(gw.calls, func(c string) bool { return strings.HasPrefix(c, "cron.update") }); n < len(gw.jobs) {
		t.Fatalf("first fence after %d calls, before all %d pages were read: %v", n, len(gw.jobs), gw.calls)
	}
}

func TestScheduleSnapshotReadsScratchOnlyAfterARunThatStartedBeforeTheFenceFinishes(t *testing.T) {
	gw := newCronGateway(agentTurn("a1", nil))
	gw.scratch["a1"] = scheduleRow{"content": "after-run", "revision": 2}
	gw.running = func(lists int) bool { return lists == 2 }
	var records []any
	synctest.Test(t, func(t *testing.T) { records = newScheduleHarness(t, gw).snapshot() })
	if len(records) != 1 || asMap(records[0])["scratch"] != "after-run" {
		t.Fatalf("records %v", records)
	}
	scratchAt := slices.Index(gw.calls, "cron.scratch.get:a1")
	lists := 0
	for _, c := range gw.calls[:scratchAt] {
		if c == "cron.list:" {
			lists++
		}
	}
	if lists < 3 {
		t.Fatalf("scratch read while the run was still active: %v", gw.calls)
	}
}

func TestScheduleSnapshotFailsOnAnInvalidJobPageAndLiftsTheFenceWhenScratchIsUnreadable(t *testing.T) {
	for _, page := range []func(scheduleRow) scheduleRow{
		func(scheduleRow) scheduleRow { return scheduleRow{"ok": true} },
		func(p scheduleRow) scheduleRow { p["hasMore"], p["nextOffset"] = true, 0; return p },
	} {
		gw := newCronGateway(agentTurn("a1", nil))
		gw.listPage = page
		code, out := newScheduleHarness(t, gw).send(scheduleRow{"op": "snapshot"})
		if code != 500 || len(gw.writes()) != 0 {
			t.Fatalf("invalid page answered %d %v after writes %v", code, out, gw.writes())
		}
	}

	gw := newCronGateway(agentTurn("a1", nil), agentTurn("off", scheduleRow{"enabled": false}), agentTurn("a2", nil))
	gw.failOn = func(method string, b scheduleRow) error {
		if method == "cron.scratch.get" && jobText(b, "id") != "a2" {
			return errors.New("scratch store unavailable")
		}
		return nil
	}
	code, out := newScheduleHarness(t, gw).send(scheduleRow{"op": "snapshot"})
	if code != 200 || len(out["records"].([]any)) != 1 || len(out["skipped"].([]any)) != 2 {
		t.Fatalf("%d %v", code, out)
	}
	if gw.job("a1")["enabled"] != true || gw.job("off")["enabled"] != false || gw.job("a2")["enabled"] != false {
		t.Fatalf("fences after unreadable scratch: a1=%v off=%v a2=%v", gw.job("a1")["enabled"], gw.job("off")["enabled"], gw.job("a2")["enabled"])
	}
}

func snapshotRecords(t *testing.T, jobs ...scheduleRow) []any {
	t.Helper()
	return newScheduleHarness(t, newCronGateway(jobs...)).snapshot()
}

func TestScheduleRestoreRecreatesEachDistinctJobOnceAndKeepsItsState(t *testing.T) {
	records := snapshotRecords(t,
		agentTurn("a1", nil),
		agentTurn("a2", scheduleRow{"name": "Brief a1"}),
		agentTurn("off", scheduleRow{"enabled": false}),
		agentTurn("p1", scheduleRow{"name": "Brief a1", "agentId": aliceProject}),
	)
	asMap(records[2])["scratch"] = "kept"
	forgedBody := maps.Clone(asMap(records[0]))
	forgedBody["job"] = maps.Clone(asMap(forgedBody["job"]))
	asMap(forgedBody["job"])["agentId"] = "octogee-bob-coach"
	records[0] = forgedBody
	records = append(records, records[1])

	gw := newCronGateway()
	h := newScheduleHarness(t, gw)
	code, out := h.send(scheduleRow{"op": "restore", "records": records})
	if code != 200 || out["created"] != float64(4) || out["existing"] != float64(1) || len(out["failed"].([]any)) != 0 {
		t.Fatalf("%d %v", code, out)
	}
	keys := map[string]bool{}
	for _, j := range gw.jobs {
		keys[jobText(j, "declarationKey")] = true
		if j["agentId"] == "octogee-bob-coach" {
			t.Fatalf("job runs as the agent its body names: %v", j)
		}
		for _, k := range []string{"state", "createdAtMs", "updatedAtMs"} {
			if _, ok := j[k]; ok {
				t.Fatalf("cron.add received %s: %v", k, j)
			}
		}
	}
	if len(gw.jobs) != 4 || len(keys) != 4 {
		t.Fatalf("jobs %v", gw.jobs)
	}
	off := gw.jobs[2]
	if off["enabled"] != false || gw.scratch[jobText(off, "id")]["content"] != "kept" || slices.Contains(gw.writes(), "cron.update:"+jobText(off, "id")) {
		t.Fatalf("disabled job after scratch restore: %v writes %v", off, gw.writes())
	}

	code, out = h.send(scheduleRow{"op": "restore", "records": records})
	if code != 200 || out["created"] != float64(0) || len(gw.jobs) != 4 {
		t.Fatalf("second restore %d %v jobs %d", code, out, len(gw.jobs))
	}
}

func TestScheduleRestoreKeepsIdentityAndScratchThroughASecondMove(t *testing.T) {
	records := snapshotRecords(t, agentTurn("a1", nil))
	asMap(records[0])["scratch"] = "checkpoint"
	middle := newCronGateway()
	if code, out := newScheduleHarness(t, middle).send(scheduleRow{"op": "restore", "records": records}); code != 200 || out["created"] != float64(1) {
		t.Fatalf("%d %v", code, out)
	}
	key := jobText(middle.jobs[0], "declarationKey")
	again := newScheduleHarness(t, middle).snapshot()
	final := newCronGateway()
	if code, out := newScheduleHarness(t, final).send(scheduleRow{"op": "restore", "records": again}); code != 200 || out["created"] != float64(1) {
		t.Fatalf("%d %v", code, out)
	}
	if got := final.jobs[0]; got["declarationKey"] != key || final.scratch[jobText(got, "id")]["content"] != "checkpoint" || got["enabled"] != true {
		t.Fatalf("second move %v scratch %v, want key %s", got, final.scratch, key)
	}
}

func TestScheduleRestoreReportsEachFailedRecordAndWhetherARetryCanHelp(t *testing.T) {
	jobs := []scheduleRow{}
	for _, id := range []string{"a1", "a2", "a3", "a4", "a5", "a6", "ok"} {
		jobs = append(jobs, agentTurn(id, nil))
	}
	records := snapshotRecords(t, jobs...)
	host := maps.Clone(asMap(records[5]))
	host["job"] = maps.Clone(asMap(host["job"]))
	asMap(host["job"])["payload"] = scheduleRow{"kind": "script"}
	records[5] = host
	foreign := maps.Clone(asMap(records[4]))
	foreign["agentId"] = "octogee-bob-coach"
	records[4] = foreign
	scratchLost := maps.Clone(asMap(records[3]))
	scratchLost["scratch"] = "checkpoint"
	records[3] = scratchLost

	gw := newCronGateway()
	failures := map[string]error{
		"Brief a1": &OpenclawWireError{Code: "timeout", Message: "cron.add response timed out after 30000ms"},
		"Brief a2": &OpenclawWireError{Code: "rpc-error", Message: `invalid cron.add params: Auth profile "platform-openai:default" is temporarily unavailable for platform-openai/gpt-6.1-terra.`},
		"Brief a3": &OpenclawWireError{Code: "rpc-error", Message: "invalid cron.add params: schedule.expr is invalid"},
	}
	gw.failOn = func(method string, b scheduleRow) error {
		if method == "cron.add" {
			return failures[jobText(b, "name")]
		}
		return nil
	}
	gw.scratchOK = false
	code, out := newScheduleHarness(t, gw).send(scheduleRow{"op": "restore", "records": records})
	if code != 200 || out["created"] != float64(1) {
		t.Fatalf("%d %v", code, out)
	}
	got := map[string]scheduleRow{}
	for _, f := range out["failed"].([]any) {
		got[jobText(asMap(f), "sourceJobId")] = asMap(f)
	}
	for id, retryable := range map[string]bool{"a1": true, "a2": true, "a3": false, "a4": false, "a5": false, "a6": false} {
		f := got[id]
		if f == nil || f["retryable"] != retryable || jobText(f, "name") != "Brief "+id || f["agentId"] == nil {
			t.Errorf("%s: failure %v, want retryable=%v", id, f, retryable)
		}
	}
	for _, j := range gw.jobs {
		if j["agentId"] == "octogee-bob-coach" || asMap(j["payload"])["kind"] == "script" {
			t.Errorf("refused record was created: %v", j)
		}
		if j["name"] == "Brief a4" && j["enabled"] != false {
			t.Errorf("job whose scratch was not restored is enabled: %v", j)
		}
	}
}

func TestScheduleRestoreRefusesADisabledExistingJobOnlyWhenItsScratchIsKnownIncomplete(t *testing.T) {
	key := "octogee:transfer:existing"
	record := scheduleRow{"sourceJobId": "src", "agentId": aliceCoach, "scratch": "checkpoint",
		"job": scheduleRow{"name": "Brief", "agentId": aliceCoach, "enabled": false, "declarationKey": key, "payload": scheduleRow{"kind": "agentTurn"}}}
	for _, tc := range []struct {
		name      string
		scratch   scheduleRow
		readErr   error
		wantFail  bool
		retryable bool
	}{
		{"scratch restored", scheduleRow{"content": "checkpoint", "revision": 1}, nil, false, false},
		{"scratch missing", nil, nil, true, false},
		{"scratch read timed out", nil, &OpenclawWireError{Code: "timeout", Message: "cron.scratch.get response timed out"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gw := newCronGateway(scheduleRow{"id": "other", "name": "Brief", "agentId": aliceCoach, "enabled": false, "declarationKey": key})
			if tc.scratch != nil {
				gw.scratch["other"] = tc.scratch
			}
			gw.failOn = func(method string, _ scheduleRow) error {
				if method == "cron.scratch.get" {
					return tc.readErr
				}
				return nil
			}
			code, out := newScheduleHarness(t, gw).send(scheduleRow{"op": "restore", "records": []any{record}})
			failed := out["failed"].([]any)
			if code != 200 || (len(failed) == 1) != tc.wantFail || out["created"] != float64(0) {
				t.Fatalf("%d %v", code, out)
			}
			if tc.wantFail && asMap(failed[0])["retryable"] != tc.retryable {
				t.Fatalf("failure %v, want retryable=%v", failed[0], tc.retryable)
			}
		})
	}
}

func TestScheduleSnapshotSurvivesLostAcknowledgment(t *testing.T) {
	gw := newCronGateway(agentTurn("on", nil), agentTurn("off", scheduleRow{"enabled": false}))
	gw.scratch["on"] = scheduleRow{"content": "first"}
	h := newScheduleHarness(t, gw)
	snapshot := func(claim string) []any {
		t.Helper()
		code, out := h.send(scheduleRow{"op": "snapshot", "schedulerMigrationId": claim})
		if code != 200 {
			t.Fatalf("snapshot %d %v", code, out)
		}
		return out["records"].([]any)
	}
	snapshot("first")
	root := h.m.OpenClawDir
	h = newScheduleHarness(t, gw)
	h.m.OpenClawDir = root
	gw.scratch["on"] = scheduleRow{"content": "latest"}
	records := snapshot("first")
	if !slices.Equal(gw.writes(), []string{"cron.update:on"}) {
		t.Fatal(gw.calls)
	}
	dst := newCronGateway()
	if code, out := newScheduleHarness(t, dst).send(scheduleRow{"op": "restore", "records": records}); code != 200 || len(out["failed"].([]any)) != 0 || len(dst.jobs) != 2 || dst.jobs[0]["enabled"] != true || dst.jobs[1]["enabled"] != false || dst.scratch["new-1"]["content"] != "latest" {
		t.Fatal(code, out, dst.jobs, dst.scratch)
	}
	env := &SignedMigrationEnvelope{MigrationID: "mig-fleet", Slug: "alice"}
	for _, claim := range []string{"other", "first", "first"} {
		if err := h.m.releaseScheduleFence(t.Context(), env, claim); err != nil {
			t.Fatal(err)
		}
		if gw.job("on")["enabled"] != (claim == "first") || gw.job("off")["enabled"] != false {
			t.Fatal(claim, gw.jobs)
		}
	}
	snapshot("second")
	if status, ack := h.send(scheduleRow{"op": "snapshot", "schedulerMigrationId": "third"}); status != 409 || ack["retryable"] != true {
		t.Errorf("conflicting claim accepted: %d %v", status, ack)
	}
	if err := h.m.releaseScheduleFence(t.Context(), env, "second"); err != nil || gw.job("on")["enabled"] != true || gw.job("off")["enabled"] != false {
		t.Fatalf("lost the original claim after a conflicting snapshot: %v %v", err, gw.jobs)
	}
	snapshot("third")
	if code, out := h.send(scheduleRow{"op": "remove", "jobIds": []string{"on", "off"}}); code != 200 || len(out["failed"].([]any)) > 0 {
		t.Fatal(code, out)
	}
	if rows := snapshot("next"); len(rows) != 0 {
		t.Fatal(rows)
	}
}

type releasingCron struct {
	*cronGateway
	afterEnable func()
}

func (r *releasingCron) CronRequest(ctx context.Context, method string, args map[string]any) (any, error) {
	result, err := r.cronGateway.CronRequest(ctx, method, args)
	if err == nil && method == "cron.update" && asMap(args["patch"])["enabled"] == true {
		r.afterEnable()
	}
	return result, err
}

func TestScheduleReleaseExcludesSnapshotUntilReceiptRemoval(t *testing.T) {
	h := newControlHarness(t)
	h.state.Lifecycle = &LifecycleService{}
	snapshot := func(claim string) int {
		code, _ := h.signed("schedules", scheduleRow{"migrationId": "move", "slug": "alice", "op": "snapshot", "schedulerMigrationId": claim})
		return code
	}
	gw := newCronGateway(agentTurn("job", nil))
	during := 0
	h.state.RPC = &releasingCron{gw, func() { during = snapshot("next") }}
	if code := snapshot("first"); code != 200 {
		t.Fatalf("initial snapshot: %d", code)
	}
	code, out := h.signed("resume", scheduleRow{"migrationId": "move", "slug": "alice", "releaseScheduleFence": "first"})
	if code != 200 || during != 409 || gw.job("job")["enabled"] != true {
		t.Fatalf("resume %d %v, concurrent snapshot %d, job %v", code, out, during, gw.job("job"))
	}
	if code := snapshot("next"); code != 200 || gw.job("job")["enabled"] != false {
		t.Fatalf("snapshot after release: %d %v", code, gw.job("job"))
	}
}

func TestScheduleLegacyClaimRecovery(t *testing.T) {
	gw := newCronGateway(agentTurn("on", nil), agentTurn("off", scheduleRow{"enabled": false}))
	h := newScheduleHarness(t, gw)
	h.snapshot() // The old controller sent no scheduler claim and lost this reply.
	env := &SignedMigrationEnvelope{MigrationID: "mig-fleet", Slug: "alice"}
	for _, migration := range []string{"unrelated", "mig-fleet"} {
		if err := h.m.releaseScheduleFence(t.Context(), &SignedMigrationEnvelope{MigrationID: migration, Slug: "alice"}, "first"); err != nil || gw.job("on")["enabled"] != (migration == "mig-fleet") || gw.job("off")["enabled"] != false {
			t.Fatalf("legacy release %s: %v %v", migration, err, gw.jobs)
		}
	}
	h.snapshot()
	if code, out := h.send(scheduleRow{"op": "snapshot", "schedulerMigrationId": "first"}); code != 200 || asMap(recordsByName(out["records"].([]any))["Brief on"]["job"])["enabled"] != true {
		t.Fatalf("claimed retry: %d %v", code, out)
	}
	if err := h.m.releaseScheduleFence(t.Context(), env, "other"); err != nil || gw.job("on")["enabled"] != false {
		t.Fatalf("unrelated release adopted an already claimed snapshot: %v %v", err, gw.jobs)
	}
}

func TestScheduleReleasePreservesSubsequentDisable(t *testing.T) {
	for _, versioned := range []bool{true, false} {
		t.Run(fmt.Sprintf("timestamp=%v", versioned), func(t *testing.T) {
			gw := newCronGateway(agentTurn("a", nil), agentTurn("b", nil))
			if !versioned {
				delete(gw.job("a"), "updatedAtMs")
			}
			h := newScheduleHarness(t, gw)
			if code, out := h.send(scheduleRow{"op": "snapshot", "schedulerMigrationId": "first"}); code != 200 {
				t.Fatal(code, out)
			}
			gw.failOn = func(method string, params scheduleRow) error {
				if method == "cron.update" && params["id"] == "b" {
					return errors.New("disconnected")
				}
				return nil
			}
			env := &SignedMigrationEnvelope{MigrationID: "mig-fleet", Slug: "alice"}
			if err := h.m.releaseScheduleFence(t.Context(), env, "first"); err == nil || gw.job("a")["enabled"] != true || gw.job("b")["enabled"] != false {
				t.Fatalf("release not interrupted after first enable: %v %v", err, gw.jobs)
			}
			gw.failOn = nil
			gw.job("a")["enabled"] = false
			if versioned {
				gw.job("a")["updatedAtMs"] = float64(4)
			}
			restart := newScheduleHarness(t, gw)
			restart.m.OpenClawDir = h.m.OpenClawDir
			if code, _ := restart.send(scheduleRow{"op": "snapshot", "schedulerMigrationId": "first"}); code != 409 {
				t.Errorf("stale snapshot reopened release: %d", code)
			}
			if err := restart.m.releaseScheduleFence(t.Context(), env, "first"); err != nil || gw.job("a")["enabled"] != false || gw.job("b")["enabled"] != true {
				t.Fatalf("release retry lost user edit: %v %v", err, gw.jobs)
			}
		})
	}
}

func TestScheduleReleaseKeepsEditsAfterPause(t *testing.T) {
	gw := newCronGateway(agentTurn("edited", nil), agentTurn("paused", nil))
	h := newScheduleHarness(t, gw)
	if code, out := h.send(scheduleRow{"op": "snapshot", "schedulerMigrationId": "first"}); code != 200 {
		t.Fatal(code, out)
	}
	for _, enabled := range []bool{true, false} {
		if _, err := gw.CronRequest(t.Context(), "cron.update", scheduleRow{"id": "edited", "patch": scheduleRow{"enabled": enabled}}); err != nil {
			t.Fatal(err)
		}
	}
	env := &SignedMigrationEnvelope{MigrationID: "mig-fleet", Slug: "alice"}
	if err := h.m.releaseScheduleFence(t.Context(), env, "first"); err != nil || gw.job("edited")["enabled"] != false || gw.job("paused")["enabled"] != true {
		t.Fatalf("original pause no longer matches edited job: %v %v", err, gw.jobs)
	}
}

func TestScheduleReleaseClosesOnlyThatClaim(t *testing.T) {
	for _, captured := range []bool{true, false} {
		t.Run(fmt.Sprintf("captured=%v", captured), func(t *testing.T) {
			gw := newCronGateway(agentTurn("on", nil))
			h := newScheduleHarness(t, gw)
			request := scheduleRow{"op": "snapshot", "schedulerMigrationId": "first"}
			if captured {
				if code, out := h.send(request); code != 200 {
					t.Fatal(code, out)
				}
			}
			env := &SignedMigrationEnvelope{MigrationID: "mig-fleet", Slug: "alice"}
			for range 2 {
				if err := h.m.releaseScheduleFence(t.Context(), env, "first"); err != nil {
					t.Fatal(err)
				}
			}
			restart := newScheduleHarness(t, gw)
			restart.m.OpenClawDir = h.m.OpenClawDir
			if code, _ := restart.send(request); code != 409 || gw.job("on")["enabled"] != true {
				t.Fatalf("late snapshot reopened a released claim: %d %v", code, gw.jobs)
			}
			request["schedulerMigrationId"] = "next"
			if code, _ := restart.send(request); code != 200 || gw.job("on")["enabled"] != false {
				t.Fatalf("fresh claim refused: %d %v", code, gw.jobs)
			}
		})
	}
}
