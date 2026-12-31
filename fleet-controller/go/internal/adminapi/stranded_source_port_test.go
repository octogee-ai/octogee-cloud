package adminapi

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"
)

type strandedSourcePort struct {
	*placementFixture
	rpcs int
}

func (p *strandedSourcePort) call(method, path, body string) (int, map[string]any) {
	p.t.Helper()
	return adminCall(p.t, ServerDeps{Store: p.db, Now: func() time.Time { return time.UnixMilli(p.now) },
		StrandedSourceRPC: func(context.Context, string, string, string, string, map[string]any) (map[string]any, error) {
			p.rpcs++
			return nil, nil
		}}, method, path, body)
}

func (p *strandedSourcePort) audits() int {
	p.t.Helper()
	_, audits, err := p.db.Journal.RecentHistory(p.t.Context(), "", 50)
	p.check(err)
	return len(audits)
}

func TestPostgresStrandedSourceRoutesRefuseBeforeJournalingOrCallingTheGateway(t *testing.T) {
	p := &strandedSourcePort{placementFixture: &placementFixture{t: t, db: postgresAdminFixture(t), now: 9_000_000}}
	p.root("shared-blue", nil)
	p.user("u2", "bob", "shared-blue", nil)
	release := `{"expectedAuditId":"audit-1"}`
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/users/u-missing/restore-serving", "{}"},
		{"POST", "/users/u-missing/restore-serving?dryRun=true", "{}"},
		{"GET", "/users/u-missing/schedule-restore", ""},
		{"POST", "/users/u-missing/schedule-restore/retry", "{}"},
		{"POST", "/users/u-missing/schedule-restore/release", release},
	} {
		if status, body := p.call(tc.method, tc.path, tc.body); status != 404 {
			t.Fatalf("%s %s: %d %v", tc.method, tc.path, status, body)
		}
	}
	for _, body := range []string{"{}", `{"expectedAuditId":""}`, `{"expectedAuditId":42}`} {
		if status, out := p.call("POST", "/users/u2/schedule-restore/release", body); status != 400 {
			t.Fatalf("release %s: %d %v", body, status, out)
		}
	}
	dryStatus, dry := p.call("POST", "/users/u2/restore-serving?dryRun=true", "{}")
	status, real := p.call("POST", "/users/u2/restore-serving", "{}")
	if dryStatus != 409 || status != 409 || !reflect.DeepEqual(dry, real) || !strings.Contains(asString(real["code"])+asString(real["reasonCode"])+asString(real["error"]), "not-stranded") {
		t.Fatalf("serving user: dry run %d %v, request %d %v", dryStatus, dry, status, real)
	}
	if p.audits() != 0 || p.rpcs != 0 {
		t.Fatalf("refusals journaled %d audits and made %d gateway calls", p.audits(), p.rpcs)
	}
	if a, err := p.db.Gateways.GetAssignment(t.Context(), "shared-blue", "u2"); err != nil || a == nil || a.State != "serving" || a.Epoch != 1 {
		t.Fatalf("refusal changed the assignment: %+v %v", a, err)
	}
}
