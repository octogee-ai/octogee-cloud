package internalroutes

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
)

func TestPlatformGatewayRead(t *testing.T) {
	owner, slug, release := "u-alice", "alice", 2
	root := &platformstate.GatewayRoot{
		GatewayID: "gw-1", GatewayClass: "shared", DesiredStatus: "running", OwnerUID: &owner, BuilderSlug: &slug,
		LatestRelease: 2, DesiredRelease: 2, LiveRelease: &release, CreatedAt: 1700000000001, UpdatedAt: 1700000000002,
	}
	fleet := &platformstate.FleetRegistryRecord{GatewayID: "gw-1", Release: 2, Lifecycle: "serving", CreatedAt: 1700000000000, Heartbeat: map[string]any{"healthy": true}}
	assignment := &platformstate.GatewayAssignment{GatewayID: "gw-1", UID: "u-alice", Slug: "alice", Source: "placement", State: "serving", Epoch: 0, CreatedAt: 1700000000010, UpdatedAt: 1700000000020}
	fields := func(v any) map[string]any {
		t.Helper()
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]any
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	// The root's fields are repeated at the top level, next to the three records.
	reply := func(root, fleet any, extra map[string]any) map[string]any {
		out := map[string]any{"gatewayId": "gw-1", "root": nil, "fleetRegistry": nil}
		if root != nil {
			maps.Copy(out, fields(root))
			out["root"] = fields(root)
		}
		if fleet != nil {
			out["fleetRegistry"] = fields(fleet)
		}
		maps.Copy(out, extra)
		return out
	}
	later := *assignment
	later.Epoch = 5
	assigned, unassigned := map[string]any{"assignment": fields(assignment)}, map[string]any{"assignment": nil}
	if epoch, present := fields(assignment)["epoch"]; !present || epoch != float64(0) {
		t.Fatalf("a first assignment's epoch reads %v, want an explicit 0", epoch)
	}
	down := errors.New("db down")
	unavailable := map[string]any{"error": "store_unavailable"}
	type store = mockPlatformStore
	for _, tc := range []struct {
		name, query string
		change      func(*store)
		want        int
		body        map[string]any
		lookups     int
	}{
		{"assigned user", "?uid=u-alice", nil, 200, reply(root, fleet, assigned), 1},
		{"assigned user with surrounding space", "?uid=%20u-alice%20", nil, 200, reply(root, fleet, assigned), 1},
		{"user assigned again", "?uid=u-alice", func(s *store) { s.assignments["gw-1/u-alice"] = &later }, 200, reply(root, fleet, map[string]any{"assignment": fields(&later)}), 1},
		{"user without an assignment", "?uid=u-missing", nil, 200, reply(root, fleet, unassigned), 1},
		{"no user", "", nil, 200, reply(root, fleet, nil), 0},
		{"empty user", "?uid=", nil, 200, reply(root, fleet, nil), 0},
		{"blank user", "?uid=%20%20", nil, 200, reply(root, fleet, nil), 0},
		{"two users", "?uid=u-alice&uid=b", nil, 200, reply(root, fleet, nil), 0},
		{"no root", "", func(s *store) { s.gateways = nil }, 200, reply(nil, fleet, nil), 0},
		{"no root, for a user", "?uid=u-missing", func(s *store) { s.gateways = nil }, 200, reply(nil, fleet, unassigned), 1},
		{"no fleet record", "", func(s *store) { s.fleetByID = nil }, 200, reply(root, nil, nil), 0},
		{"neither record", "?uid=u-alice", func(s *store) { s.gateways, s.fleetByID = nil, nil }, 404, map[string]any{"error": "not_found"}, 1},
		{"root unavailable", "", func(s *store) { s.gatewayRootErr = down }, 503, unavailable, 0},
		{"fleet record unavailable", "", func(s *store) { s.fleetRegistryErr = down }, 503, unavailable, 0},
		{"assignment unavailable", "?uid=u-alice", func(s *store) { s.assignmentErr = down }, 503, unavailable, 1},
		{"turn key unavailable", "", func(s *store) { s.turnKeyErr = down }, 503, unavailable, 0},
		{"registered turn key", "", func(s *store) {
			s.turnKeys = map[string]*platformstate.GatewayTurnCapabilityKey{"gw-1": {GatewayID: "gw-1", KID: "kid-1", PublicKeyPEM: "pem-1"}}
		}, 200, func() map[string]any {
			keyed, pem, kid := *root, "pem-1", "kid-1"
			keyed.TurnCapabilityPublicKey, keyed.TurnCapabilityKeyID = &pem, &kid
			return reply(&keyed, fleet, nil)
		}(), 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &store{
				gateways:    map[string]*platformstate.GatewayRoot{"gw-1": root},
				fleetByID:   map[string]*platformstate.FleetRegistryRecord{"gw-1": fleet},
				assignments: map[string]*platformstate.GatewayAssignment{"gw-1/u-alice": assignment},
			}
			if tc.change != nil {
				tc.change(s)
			}
			rec := productCall(NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: s}), http.MethodGet, "/gateways/gw-1"+tc.query, "")
			var got map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil || rec.Code != tc.want || !reflect.DeepEqual(got, tc.body) {
				t.Fatalf("%d %s\nwant %d %v", rec.Code, rec.Body.String(), tc.want, tc.body)
			}
			if s.assignmentCalls != tc.lookups {
				t.Fatalf("%d assignment lookups, want %d", s.assignmentCalls, tc.lookups)
			}
		})
	}
}

type projectReadStore struct {
	*mockPlatformStore
	project *platformstate.WorkspaceProject
	err     error
}

func (s projectReadStore) GetWorkspaceProject(context.Context, string, string) (*platformstate.WorkspaceProject, error) {
	return s.project, s.err
}

func TestProjectReadTellsAFailedReadFromAMissingProject(t *testing.T) {
	for name, c := range map[string]struct {
		store projectReadStore
		code  int
		body  string
	}{
		"stored":      {projectReadStore{project: &platformstate.WorkspaceProject{WorkspaceSlug: "alice", ProjectSlug: "app"}}, http.StatusOK, `"projectSlug":"app"`},
		"missing":     {projectReadStore{}, http.StatusNotFound, `"not_found"`},
		"failed read": {projectReadStore{err: errors.New("db down")}, http.StatusServiceUnavailable, `"store_unavailable"`},
	} {
		t.Run(name, func(t *testing.T) {
			c.store.mockPlatformStore = &mockPlatformStore{}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: c.store})
			rec := productCall(h, http.MethodGet, "/workspaces/alice/projects/app", "")
			if rec.Code != c.code || !strings.Contains(rec.Body.String(), c.body) {
				t.Fatalf("want %d with %s, got %d %s", c.code, c.body, rec.Code, rec.Body.String())
			}
		})
	}
}

type sudoStore struct {
	*mockPlatformStore
	fences      []string // the revision each write was fenced on
	beforePatch func(root *platformstate.GatewayRoot, attempt int)
}

func (s *sudoStore) PatchGatewayRoot(ctx context.Context, gwID string, patch map[string]any, fence *platformstate.GatewayRootFence) error {
	s.fences = append(s.fences, fence.Revision)
	if s.beforePatch != nil {
		s.beforePatch(s.gateways[gwID], len(s.fences))
	}
	return s.mockPlatformStore.PatchGatewayRoot(ctx, gwID, patch, fence)
}

func TestPatchGatewayBuilderSudo(t *testing.T) {
	const now = 1_700_000_000_000
	type access = map[string]any
	// at is what a gateway stores after generation gen set sudo to allow. Generation 0 predates the fence.
	at := func(allow bool, gen any) access {
		out := access{"controlUiEnabled": true, "allowPasswordlessSudo": allow}
		if gen != 0 {
			out["verifiedAt"] = gen
		}
		return out
	}
	written := func(allow bool, gen int64) access {
		out := at(allow, gen)
		out["verifiedBy"] = "u-alice"
		return out
	}
	body := func(allow bool, generation string) string {
		out := fmt.Sprintf(`{"ownerUid":"u-alice","allowPasswordlessSudo":%t`, allow)
		if generation != "" {
			out += `,"generation":` + generation
		}
		return out + "}"
	}
	const invalid, stale = "invalid_builder_sudo_input", "stale_builder_sudo_generation"
	for _, tc := range []struct {
		name, gateway string
		stored        access
		revision      string
		body          string
		beforePatch   func(*platformstate.GatewayRoot, int)
		want          int
		code          string
		after         access // nil when nothing is written
		generation    int64
		fences        []string
	}{
		{name: "first enable", stored: access{"controlUiEnabled": true}, body: body(true, "1"), want: 200, after: written(true, 1), generation: 1},
		{name: "enable without stored access", body: body(true, "1"), want: 200, after: access{"allowPasswordlessSudo": true, "verifiedAt": int64(1), "verifiedBy": "u-alice"}, generation: 1},
		{name: "higher generation disables", stored: at(true, int64(100)), body: body(false, "101"), want: 200, after: written(false, 101), generation: 101},
		{name: "higher generation repeats the value", stored: at(true, int64(100)), body: body(true, "101"), want: 200, after: written(true, 101), generation: 101},
		{name: "the highest generation", stored: at(false, int64(100)), body: body(true, "9007199254740991"), want: 200, after: written(true, 9007199254740991), generation: 9007199254740991},
		{name: "same generation, same value", stored: at(false, int64(200)), body: body(false, "200"), want: 200, generation: 200},
		{name: "same generation, other value", stored: at(false, int64(200)), body: body(true, "200"), want: 409, code: stale},
		{name: "same generation, no stored value", stored: access{"verifiedAt": int64(200)}, body: body(false, "200"), want: 409, code: stale},
		{name: "lower generation", stored: at(false, int64(200)), body: body(true, "199"), want: 409, code: stale},
		{name: "lower generation than one read from JSON", stored: at(false, float64(200)), body: body(true, "199"), want: 409, code: stale},
		{name: "disable without a generation", stored: at(true, 0), body: body(false, ""), want: 200, after: written(false, now), generation: now},
		{name: "enable before a disable that had no generation", stored: at(false, int64(now)), body: body(true, "1"), want: 409, code: stale},
		{name: "disable without a generation after one was stored", stored: at(true, int64(1)), body: body(false, ""), want: 409, code: stale},
		{name: "enable without a generation", stored: at(false, 0), body: body(true, ""), want: 400, code: "builder_sudo_generation_required"},

		{name: "zero generation", body: body(true, "0"), want: 400, code: invalid},
		{name: "negative generation", body: body(true, "-1"), want: 400, code: invalid},
		{name: "fractional generation", body: body(true, "1.5"), want: 400, code: invalid},
		{name: "text generation", body: body(true, `"10"`), want: 400, code: invalid},
		{name: "null generation", body: body(true, "null"), want: 400, code: invalid},
		{name: "boolean generation", body: body(true, "true"), want: 400, code: invalid},
		{name: "generation beyond exact JSON integers", body: body(true, "9007199254740992"), want: 400, code: invalid},
		{name: "value that is not a boolean", body: `{"ownerUid":"u-alice","allowPasswordlessSudo":"yes","generation":1}`, want: 400, code: invalid},
		{name: "value that is not a boolean, without a generation", body: `{"ownerUid":"u-alice","allowPasswordlessSudo":"yes"}`, want: 400, code: invalid},
		{name: "another owner", body: `{"ownerUid":"u-bob","allowPasswordlessSudo":true,"generation":1}`, want: 403, code: "forbidden"},
		{name: "missing gateway", gateway: "gw-missing", body: body(true, "1"), want: 404, code: "not_found"},

		{name: "no revision", stored: access{"allowPasswordlessSudo": false}, revision: "none", body: body(true, "1"), want: 409, code: "revision_required"},
		{name: "no revision, without stored access", revision: "none", body: body(true, "1"), want: 409, code: "revision_required"},
		{name: "blank revision", stored: access{"allowPasswordlessSudo": false}, revision: "   ", body: body(true, "1"), want: 409, code: "revision_required"},
		{name: "blank revision, without stored access", revision: "   ", body: body(true, "1"), want: 409, code: "revision_required"},
		{name: "ownership moves during the write", stored: access{"allowPasswordlessSudo": false}, body: body(true, "1"), beforePatch: func(root *platformstate.GatewayRoot, _ int) {
			root.OwnerUID, root.Revision = new("u-bob"), "rev-2"
		}, want: 403, code: "forbidden", fences: []string{"rev-1"}},
		{name: "ownership moves during the write, without stored access", body: body(true, "1"), beforePatch: func(root *platformstate.GatewayRoot, _ int) {
			root.OwnerUID, root.Revision = new("u-bob"), "rev-2"
		}, want: 403, code: "forbidden", fences: []string{"rev-1"}},
		{name: "an unrelated write lands first", stored: at(false, 0), body: body(true, "10"), beforePatch: func(root *platformstate.GatewayRoot, attempt int) {
			if attempt == 1 {
				root.Revision = "rev-2"
			}
		}, want: 200, after: written(true, 10), generation: 10, fences: []string{"rev-1", "rev-2"}},
		{name: "other writes keep landing first", stored: access{"allowPasswordlessSudo": false}, body: body(true, "20"), beforePatch: func(root *platformstate.GatewayRoot, attempt int) {
			root.Revision = fmt.Sprintf("rev-%d", attempt+1)
		}, want: 409, code: "conflict", fences: []string{"rev-1", "rev-2", "rev-3", "rev-4"}},
		{name: "other writes keep landing first, without stored access", body: body(true, "20"), beforePatch: func(root *platformstate.GatewayRoot, attempt int) {
			root.Revision = fmt.Sprintf("rev-%d", attempt+1)
		}, want: 409, code: "conflict", fences: []string{"rev-1", "rev-2", "rev-3", "rev-4"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			revision := cmp.Or(tc.revision, "rev-1")
			if revision == "none" {
				revision = ""
			}
			root := &platformstate.GatewayRoot{GatewayID: "gw-1", OwnerUID: new("u-alice"), BuilderAccess: maps.Clone(tc.stored), Revision: revision}
			// A failing turn key table must not stop an owner from turning sudo off.
			store := &sudoStore{beforePatch: tc.beforePatch, mockPlatformStore: &mockPlatformStore{
				gateways: map[string]*platformstate.GatewayRoot{"gw-1": root}, turnKeyErr: errors.New("turn key table unavailable"),
			}}
			h := NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store, Now: func() time.Time { return time.UnixMilli(now) }})
			rec := productCall(h, http.MethodPatch, "/gateways/"+cmp.Or(tc.gateway, "gw-1")+"/builder-sudo", tc.body)

			var got map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			want := map[string]any{"error": tc.code}
			if tc.want == http.StatusOK {
				want = map[string]any{"ok": true, "allowPasswordlessSudo": strings.Contains(tc.body, `Sudo":true`), "generation": float64(tc.generation)}
			}
			if rec.Code != tc.want || !reflect.DeepEqual(got, want) {
				t.Errorf("%d %s, want %d %v", rec.Code, rec.Body.String(), tc.want, want)
			}
			after, fences := tc.after, tc.fences
			if after == nil {
				after = tc.stored
			} else if fences == nil {
				fences = []string{"rev-1"}
			}
			if !reflect.DeepEqual(root.BuilderAccess, after) {
				t.Errorf("stored %v, want %v", root.BuilderAccess, after)
			}
			if store.turnKeyCalls != 0 {
				t.Errorf("%d turn key lookups, want none", store.turnKeyCalls)
			}
			if !slices.Equal(store.fences, fences) {
				t.Errorf("writes fenced on %v, want %v", store.fences, fences)
			}
		})
	}
	t.Run("disable without a generation, by the system clock", func(t *testing.T) {
		root := &platformstate.GatewayRoot{GatewayID: "gw-1", OwnerUID: new("u-alice"), BuilderAccess: at(true, 0), Revision: "rev-1"}
		store := &sudoStore{mockPlatformStore: &mockPlatformStore{gateways: map[string]*platformstate.GatewayRoot{"gw-1": root}}}
		before := time.Now().UnixMilli()
		rec := productCall(NewPlatformStateAPIHandler(PlatformStateAPIDeps{Store: store}), http.MethodPatch, "/gateways/gw-1/builder-sudo", body(false, ""))
		generation, _ := root.BuilderAccess["verifiedAt"].(int64)
		if rec.Code != http.StatusOK || generation < before || generation > time.Now().UnixMilli() {
			t.Errorf("%d %s, stored generation %d, want the time of the request", rec.Code, rec.Body.String(), generation)
		}
		if allowed, stored := root.BuilderAccess["allowPasswordlessSudo"].(bool); !stored || allowed {
			t.Errorf("stored %v, want passwordless sudo off", root.BuilderAccess)
		}
	})
}

func TestLoadGatewayRootWithTurnKeyPropagatesDBErrors(t *testing.T) {
	ctx := t.Context()
	dbErr := errors.New("postgres unavailable")
	getRoot := func(_ context.Context, gwID string) (*platformstate.GatewayRoot, error) {
		return &platformstate.GatewayRoot{GatewayID: gwID}, nil
	}

	// Real DB error from GetTurnCapabilityKey must be propagated instead of masquerading as unregistered.
	got, err := loadGatewayRootWithTurnKey(ctx, "gw-1", getRoot, func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, dbErr
	})
	if !errors.Is(err, dbErr) || got != nil {
		t.Fatalf("expected (nil, dbErr), got (%+v, %v)", got, err)
	}

	// MissingRecordError and (nil, nil) both mean no registered key (return root without error).
	got, err = loadGatewayRootWithTurnKey(ctx, "gw-1", getRoot, func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, &platformstate.MissingRecordError{}
	})
	if err != nil || got == nil || got.TurnCapabilityPublicKey != nil || got.TurnCapabilityKeyID != nil {
		t.Fatalf("MissingRecordError expected root without key fields, got (%+v, %v)", got, err)
	}

	got, err = loadGatewayRootWithTurnKey(ctx, "gw-1", getRoot, func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return nil, nil
	})
	if err != nil || got == nil || got.TurnCapabilityPublicKey != nil || got.TurnCapabilityKeyID != nil {
		t.Fatalf("nil key expected root without key fields, got (%+v, %v)", got, err)
	}

	// Present key populates both PublicKeyPEM and KID.
	got, err = loadGatewayRootWithTurnKey(ctx, "gw-1", getRoot, func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
		return &platformstate.GatewayTurnCapabilityKey{GatewayID: "gw-1", KID: "kid-1", PublicKeyPEM: "pem-1"}, nil
	})
	if err != nil || got == nil || got.TurnCapabilityPublicKey == nil || *got.TurnCapabilityPublicKey != "pem-1" || got.TurnCapabilityKeyID == nil || *got.TurnCapabilityKeyID != "kid-1" {
		t.Fatalf("present key expected populated fields, got (%+v, %v)", got, err)
	}

	// Stale root key fields MUST be cleared on cloned root when registry record is missing, nil, or partial,
	// without mutating the original GatewayRoot returned by getRoot.
	stalePEM := "stale-pem"
	staleKID := "stale-kid"
	staleRoot := &platformstate.GatewayRoot{
		GatewayID:               "gw-stale",
		TurnCapabilityPublicKey: &stalePEM,
		TurnCapabilityKeyID:     &staleKID,
	}
	getStaleRoot := func(context.Context, string) (*platformstate.GatewayRoot, error) { return staleRoot, nil }

	for _, tc := range []struct {
		name    string
		key     *platformstate.GatewayTurnCapabilityKey
		keyErr  error
		wantPEM string
		wantKID string
	}{
		{name: "missing record clears stale fields", keyErr: &platformstate.MissingRecordError{}},
		{name: "nil record clears stale fields"},
		{name: "partial record clears missing KID", key: &platformstate.GatewayTurnCapabilityKey{GatewayID: "gw-stale", PublicKeyPEM: "fresh-pem"}, wantPEM: "fresh-pem"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := loadGatewayRootWithTurnKey(ctx, "gw-stale", getStaleRoot, func(context.Context, string) (*platformstate.GatewayTurnCapabilityKey, error) {
				return tc.key, tc.keyErr
			})
			if err != nil || got == nil {
				t.Fatalf("unexpected (%+v, %v)", got, err)
			}
			gotPEM := ""
			if got.TurnCapabilityPublicKey != nil {
				gotPEM = *got.TurnCapabilityPublicKey
			}
			gotKID := ""
			if got.TurnCapabilityKeyID != nil {
				gotKID = *got.TurnCapabilityKeyID
			}
			if gotPEM != tc.wantPEM || gotKID != tc.wantKID {
				t.Fatalf("got (pem=%q, kid=%q), want (pem=%q, kid=%q)", gotPEM, gotKID, tc.wantPEM, tc.wantKID)
			}
			// Original root pointer must stay unmutated.
			if staleRoot.TurnCapabilityPublicKey == nil || *staleRoot.TurnCapabilityPublicKey != "stale-pem" || staleRoot.TurnCapabilityKeyID == nil || *staleRoot.TurnCapabilityKeyID != "stale-kid" {
				t.Fatalf("original root was mutated: %+v", staleRoot)
			}
		})
	}
}
