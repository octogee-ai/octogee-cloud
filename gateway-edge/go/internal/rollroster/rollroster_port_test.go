package rollroster

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type rosterGates struct {
	deliver func([]RosterEntry)
	http    http.Handler
	upgrade *UpgradeGate
}

func newRosterGates(t *testing.T, selfRevision string) *rosterGates {
	g := &rosterGates{}
	store := NewStore(StoreOptions{
		Subscribe: func(onDocs func([]RosterEntry), _ func(error)) func() {
			g.deliver = onDocs
			return func() {}
		},
		ScheduleReconnect: func(int, func()) {},
	})
	t.Cleanup(store.Stop)
	opts := GateOptions{Store: store, GatewayID: "gw-1", SelfRevisionID: selfRevision}
	g.http = HTTPMiddleware(opts, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) }))
	g.upgrade = NewUpgradeGate(opts)
	return g
}

func rosterRequest(uid string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/api/g/gw-1/workspace/files", nil)
	if uid != "" {
		req.Header.Set("Authorization", "Bearer "+makeFakeJWT(uid))
	}
	return req
}

func (g *rosterGates) through(uid string) (httpRec, upgradeRec *httptest.ResponseRecorder) {
	httpRec = httptest.NewRecorder()
	g.http.ServeHTTP(httpRec, rosterRequest(uid))
	upgradeRec = httptest.NewRecorder()
	if !g.upgrade.GuardUpgradeRequest(upgradeRec, rosterRequest(uid)) {
		upgradeRec.WriteHeader(http.StatusTeapot)
	}
	return httpRec, upgradeRec
}

func refusalBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") != "2" || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["error"] != "gateway_revision_unavailable" {
		t.Fatalf("not a retryable refusal: %d %q %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body)
	}
	return body
}

func TestRollRosterGatesAdmitOnlyServingOrUnlistedUsersOnceTheRosterLoads(t *testing.T) {
	g := newRosterGates(t, "gw-1")
	for _, uid := range []string{"", "serving", "moving", "unlisted"} {
		h, u := g.through(uid)
		for _, rec := range []*httptest.ResponseRecorder{h, u} {
			if body := refusalBody(t, rec); body["reason"] != "roster-loading" || body["code"] != nil {
				t.Fatalf("loading refusal for %q is typed: %v", uid, body)
			}
		}
	}
	if v := g.upgrade.CheckUnmappedIdentity(); v.Allow || v.Reason != "roster-loading" {
		t.Fatalf("unmapped identity while loading: %+v", v)
	}

	g.deliver([]RosterEntry{{UID: "serving", State: StateServing, Epoch: 1}, {UID: "moving", State: StateQuiescing, Epoch: 2}, {UID: "migrating", State: StateMigrating, Epoch: 3}})
	for _, uid := range []string{"", "serving", "unlisted"} {
		if h, u := g.through(uid); h.Code != http.StatusTeapot || u.Code != http.StatusTeapot {
			t.Fatalf("%q refused: http %d upgrade %d", uid, h.Code, u.Code)
		}
	}
	for _, uid := range []string{"moving", "migrating"} {
		h, u := g.through(uid)
		for _, rec := range []*httptest.ResponseRecorder{h, u} {
			if body := refusalBody(t, rec); body["reason"] != "customer-quiescing" || body["code"] != WorkspaceMovingCode || body["status_code"] != float64(503) {
				t.Fatalf("%q moving refusal: %v", uid, body)
			}
		}
	}
	if v := g.upgrade.CheckUnmappedIdentity(); v.Allow || v.Reason != "identity-unmapped" {
		t.Fatalf("an armed pod admitted an unmapped identity: %+v", v)
	}
	for _, mm := range []struct {
		uid   string
		found bool
		allow bool
	}{{"serving", true, true}, {"moving", true, false}, {"", false, false}} {
		v, err := MMRosterVerdictFor(context.Background(), g.upgrade, "mm-user", func(context.Context, string) (string, bool, error) { return mm.uid, mm.found, nil })
		if err != nil || v.Allow != mm.allow {
			t.Fatalf("chat identity %+v: %+v %v", mm, v, err)
		}
	}
}

func TestRollRosterGatesStayOpenOnAPodWithoutARevision(t *testing.T) {
	g := newRosterGates(t, "")
	if h, u := g.through("moving"); h.Code != http.StatusTeapot || u.Code != http.StatusTeapot {
		t.Fatalf("http %d upgrade %d", h.Code, u.Code)
	}
	if v := g.upgrade.CheckUnmappedIdentity(); !v.Allow {
		t.Fatalf("%+v", v)
	}
	var none *UpgradeGate
	if none.GuardUpgradeRequest(httptest.NewRecorder(), rosterRequest("moving")) {
		t.Fatal("a nil gate refused")
	}
}

func TestBrokerRollRosterRejectsAnythingButACompleteWellFormedRoster(t *testing.T) {
	for _, roster := range []string{
		`null`,
		`{}`,
		`[{"state":"serving","epoch":1}]`,
		`[{"uid":"","state":"serving","epoch":1}]`,
		`[{"uid":"u1","state":"serving","epoch":1},{"uid":"u1","state":"quiescing","epoch":2}]`,
		`[{"uid":"u1","state":"retired","epoch":1}]`,
		`[{"uid":"u1","epoch":1}]`,
		`[{"uid":"u1","state":"serving"}]`,
		`[{"uid":"u1","state":"serving","epoch":-1}]`,
	} {
		_, opts := newFakeFleetBroker(t, roster)
		if entries, err := ReadBrokerRollRoster(context.Background(), opts); err == nil {
			t.Errorf("%s accepted as %v", roster, entries)
		}
	}
	_, opts := newFakeFleetBroker(t, `[{"uid":"u1","state":"serving","epoch":1,"revisionId":"gw-1","extra":"x"},{"uid":"u2","state":"migrating","epoch":4}]`)
	entries, err := ReadBrokerRollRoster(context.Background(), opts)
	if err != nil || len(entries) != 2 || entries[1] != (RosterEntry{UID: "u2", State: StateMigrating, Epoch: 4}) {
		t.Fatalf("%v %v", entries, err)
	}
	opts.BrokerURL = "https://broker.example.com"
	if _, err := ReadBrokerRollRoster(context.Background(), opts); err == nil {
		t.Fatal("read the roster from an untrusted host")
	}
}

func TestBrokerRollRosterTimesOutABodyThatStallsAfterHeaders(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"assignments":[`)
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	_, opts := newFakeFleetBroker(t, `[]`)
	opts.BrokerURL = strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)
	opts.RequestTimeout = 100 * time.Millisecond
	start := time.Now()
	if _, err := ReadBrokerRollRoster(context.Background(), opts); err == nil || time.Since(start) > 2*time.Second {
		t.Fatalf("err=%v after %s", err, time.Since(start))
	}
}
