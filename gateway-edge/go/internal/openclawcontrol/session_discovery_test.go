package openclawcontrol

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const dashboardChannel = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
const dashboardNextChannel = "zzzzzzzzzzzzzzzzzzzzzzzzzz"
const dashboardSession = "agent:octogee-alice-coach:mattermost:group:" + dashboardChannel

const dashboardSID = "54135fa6-b48c-4919-a787-c116bc454adb"

func startDashboardBrowser(t *testing.T, client *http.Client, serve func(*ws.Conn), timeout ...time.Duration) (*ws.Conn, func() []byte) {
	t.Helper()
	ln := ws.NewPipeListener()
	t.Cleanup(func() { _ = ln.Close() })
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := ws.Accept(w, r, ws.AcceptOptions{})
		if err != nil {
			return
		}
		defer c.Close()
		_ = c.WriteText(`{"type":"event","event":"connect.challenge","payload":{"nonce":"n"}}`)
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteText(`{"type":"res","id":"c","ok":true,"payload":{"type":"hello-ok","features":{"methods":["sessions.list","chat.history"]}}}`)
		serve(c)
	})}
	go func() { _ = server.Serve(ln) }()
	t.Cleanup(func() { _ = server.Close() })

	getenv := func(k string) string {
		return map[string]string{"OPENCLAW_CONTROL_IDENTITY": "per-user", "OPENCLAW_GATEWAY_TOKEN": "test-gateway", "MM_INTERNAL_URL": "http://mattermost.test.svc.cluster.local:8065"}[k]
	}
	surf, err := NewSurface(SurfaceOptions{
		GatewayID: "gw-1", RevisionID: "gw-1", GatewayClass: "isolated",
		AppOrigin: "https://app.example.com", APIOrigin: "https://api.example.com",
		UpstreamBase: &url.URL{Scheme: "http", Host: "127.0.0.1:18789"},
		Broker:       NewHTTPBroker("https://broker.test", client, t.TempDir()+"/no-token", getenv),
		DialContext:  ln.DialContext, Getenv: getenv,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(timeout) > 0 {
		surf.opts.RPCTimeout = timeout[0]
	}
	sess, cookie, err := surf.opts.Sessions.Issue(dashboardSID, "owner", "gw-1", "alice", "gw-1", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "https://api.example.com/openclaw", nil)
	r.Header.Set("Cookie", cookie)
	left, right := net.Pipe()
	t.Cleanup(func() { _ = left.Close() })
	t.Cleanup(func() { _ = right.Close() })
	_ = left.SetDeadline(time.Now().Add(4 * time.Second))
	browser := ws.NewConn(left, false, MaxUpstreamWSFrameBytes)
	go surf.bridgeControlSocket(ws.NewConn(right, true, MaxBrowserWSFrameBytes), r, "/", sess, func() {}, nil)
	read := func() []byte {
		t.Helper()
		_, body, err := browser.ReadMessage()
		if err != nil {
			t.Fatal(err)
		}
		return body
	}
	read()
	if err := browser.WriteText(`{"type":"req","id":"c","method":"connect","params":{}}`); err != nil {
		t.Fatal(err)
	}
	read()
	return browser, read
}

func TestDashboardDiscoveryRefreshesOnlyAuthorizedNativeChannelMetadata(t *testing.T) {
	// Model a session created before a channel rename. Native grants alone determine
	// which rows this per-user socket sees, including direct and private threads.
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		var body string
		status := 200
		switch r.Method + " " + r.URL.String() {
		case "POST https://broker.test/internal/openclaw-control/mattermost/authorize":
			var b map[string]any
			if json.NewDecoder(r.Body).Decode(&b) != nil || len(b) != 5 || b["sessionId"] != dashboardSID || b["gatewayId"] != "gw-1" || b["revisionId"] != "gw-1" || (b["channelId"] != dashboardChannel && b["channelId"] != dashboardNextChannel) || b["requireActiveLedger"] != true {
				t.Error("channel authorization missing the active session binding")
			}
			body = dashboardGrant
			if b["channelId"] == dashboardNextChannel {
				status = 403
			}
		case "GET http://mattermost.test.svc.cluster.local:8065/api/v4/channels/" + dashboardChannel:
			if r.Header.Get("Authorization") != "Bearer fixture-only-token" {
				t.Error("wrong channel credential")
			}
			body = dashboardMetadata
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	browser, read := startDashboardBrowser(t, client, func(c *ws.Conn) {
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteText(`{"type":"res","id":"r","ok":true,"payload":{"count":2,"nextOffset":2,"hasMore":true,"sessions":[{"key":"` + dashboardSession + `","displayName":"Old","pinnedAt":17},{"key":"agent:octogee-alice-coach:main","displayName":"Home"}]}}`)
		_, raw, err := c.ReadMessage()
		if err != nil {
			return
		}
		var page struct{ Params struct{ Offset, Limit int } }
		if json.Unmarshal(raw, &page) != nil || page.Params.Offset != 2 || page.Params.Limit != 2 {
			t.Error("native offset or limit changed")
		}
		_ = c.WriteText(`{"type":"res","id":"next","ok":true,"payload":{"count":1,"offset":2,"nextOffset":null,"hasMore":false,"sessions":[{"key":"agent:octogee-alice-coach:mattermost:channel:` + dashboardNextChannel + `","displayName":"Native"}]}}`)
		_, _, _ = c.ReadMessage()
	})
	if err := browser.WriteText(`{"type":"req","id":"r","method":"sessions.list","params":{"source":"dashboard","limit":2}}`); err != nil {
		t.Fatal(err)
	}
	data := read()
	var reply struct {
		Payload struct {
			Count, NextOffset int
			HasMore           bool
			Sessions          []struct {
				Key, DisplayName, GroupChannel string
				PinnedAt                       int
			}
		}
	}
	if err := json.Unmarshal(data, &reply); err != nil {
		t.Fatal(err)
	}
	p := reply.Payload
	if len(p.Sessions) != 2 || p.Count != 2 || p.NextOffset != 2 || !p.HasMore || p.Sessions[1].DisplayName != "Home" {
		t.Fatal("native page changed")
	}
	if ch := p.Sessions[0]; ch.Key != dashboardSession || ch.DisplayName != "Engineering" || ch.GroupChannel != "eng" || ch.PinnedAt != 17 {
		t.Errorf("stale or damaged channel after rename: %+v", ch)
	}
	if strings.Contains(string(data), "fixture-only-token") {
		t.Fatal("internal grant reached the browser")
	}
	if err := browser.WriteText(`{"type":"req","id":"next","method":"sessions.list","params":{"source":"dashboard","offset":2,"limit":2}}`); err != nil {
		t.Fatal(err)
	}
	var next struct {
		Payload struct {
			Count, Offset int
			NextOffset    *int
			HasMore       bool
			Sessions      []struct{ DisplayName string }
		}
	}
	if err := json.Unmarshal(read(), &next); err != nil {
		t.Fatal(err)
	}
	q := next.Payload
	if q.Count != 1 || q.Offset != 2 || q.HasMore || q.NextOffset != nil || len(q.Sessions) != 1 || q.Sessions[0].DisplayName != "Native" {
		t.Fatal("the next page lost native membership or reused a grant")
	}
}

func TestDashboardDiscoveryKeepsNativeOrderAndStallsOnceWhenTheLabelLookupHangs(t *testing.T) {
	var lookups atomic.Int32
	client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
		lookups.Add(1)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}
	browser, read := startDashboardBrowser(t, client, func(c *ws.Conn) {
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteText(`{"type":"res","id":"list","ok":true,"payload":{"sessions":[{"key":"` + dashboardSession + `","displayName":"Native"}]}}`)
		_ = c.WriteText(`{"type":"event","event":"sessions.changed","payload":{"reason":"delete"}}`)
		if _, _, err := c.ReadMessage(); err != nil {
			return
		}
		_ = c.WriteText(`{"type":"res","id":"again","ok":true,"payload":{"sessions":[{"key":"` + dashboardSession + `","displayName":"Native"}]}}`)
		_, _, _ = c.ReadMessage()
	}, 200*time.Millisecond)
	if err := browser.WriteText(`{"type":"req","id":"list","method":"sessions.list","params":{}}`); err != nil {
		t.Fatal(err)
	}
	if page := string(read()); !strings.Contains(page, `"ok":true`) || !strings.Contains(page, `"displayName":"Native"`) {
		t.Fatalf("the native page was overtaken or replaced: %s", page)
	}
	if event := string(read()); !strings.Contains(event, "sessions.changed") {
		t.Fatalf("the frame after the native page changed: %s", event)
	}
	if err := browser.WriteText(`{"type":"req","id":"again","method":"sessions.list","params":{}}`); err != nil {
		t.Fatal(err)
	}
	if page := string(read()); !strings.Contains(page, `"id":"again"`) || !strings.Contains(page, `"ok":true`) || lookups.Load() != 1 {
		t.Fatalf("the next list waited on the hanging lookup again (%d lookups): %s", lookups.Load(), page)
	}
}

const dashboardGrant = `{"forbidden":false,"token":"fixture-only-token","callerMmUserId":"bbbbbbbbbbbbbbbbbbbbbbbbbb","target":{"ownerUid":"owner","workspaceSlug":"alice","agentId":"octogee-alice-coach","agentMmUserId":"cccccccccccccccccccccccccc"}}`
const dashboardMetadata = `{"id":"` + dashboardChannel + `","type":"P","name":"eng","display_name":"Engineering","team_id":"dddddddddddddddddddddddddd","delete_at":0}`

func TestDashboardDiscoveryLeavesNativeLabelWhenMetadataUnavailable(t *testing.T) {
	for _, tc := range []struct {
		name, grant, channel string
		status               int
	}{
		{"denied", strings.Replace(dashboardGrant, "false", "true", 1), "", 0},
		{"wrong workspace", strings.Replace(dashboardGrant, `"alice"`, `"another"`, 1), "", 0},
		{"different agent", strings.Replace(dashboardGrant, "alice-coach", "other-coach", 1), "", 0},
		{"archived", dashboardGrant, strings.Replace(dashboardMetadata, "delete_at\":0", "delete_at\":1", 1), 200},
		{"wrong channel", dashboardGrant, strings.Replace(dashboardMetadata, dashboardChannel, strings.Repeat("m", 26), 1), 200},
		{"private channel expected", dashboardGrant, strings.Replace(dashboardMetadata, `"P"`, `"O"`, 1), 200},
		{"redirect", dashboardGrant, "", 302},
		{"timeout", dashboardGrant, "", 408},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gets int
			client := &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
				body, status := tc.grant, 200
				hdr := make(http.Header)
				if r.Method == http.MethodGet {
					gets++
					if r.URL.Host != "mattermost.test.svc.cluster.local:8065" || gets != 1 {
						t.Error("unexpected follow-on request")
					}
					body, status = tc.channel, tc.status
					if status == 302 {
						hdr.Set("Location", "https://elsewhere.test/redirect")
					}
					if status == 408 {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
				}
				return &http.Response{StatusCode: status, Header: hdr, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			b := NewHTTPBroker("https://broker.test", client, t.TempDir()+"/no-token", func(k string) string {
				if k == "MM_INTERNAL_URL" {
					return "http://mattermost.test.svc.cluster.local:8065"
				}
				return ""
			})
			row := map[string]any{"key": dashboardSession, "displayName": "Old"}
			rows := dashboardChannelRows(map[string]any{"ok": true, "payload": map[string]any{"sessions": []any{
				map[string]any{"key": dashboardSession + ":thread:" + strings.Repeat("t", 26)}, row,
				map[string]any{"key": strings.Replace(dashboardSession, "group", "direct", 1)},
			}}})
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			b.refreshDashboardRows(ctx, Session{SessionID: "sid", GatewayID: "gw-1", RevisionID: "gw-1", WorkspaceSlug: "alice"}, rows)
			if len(rows) != 1 || row["displayName"] != "Old" || len(row) != 2 || ctx.Err() != nil {
				t.Fatal("failed refresh changed the native page or exceeded its budget")
			}
			if tc.status == 0 && gets != 0 || tc.status != 0 && gets != 1 {
				t.Errorf("metadata requests = %d", gets)
			}
		})
	}
}

func TestDashboardDiscoveryRequiresTheInternalMattermostOrigin(t *testing.T) {
	for _, base := range []string{"https://chat.example.org", "http://mattermost.test.svc.cluster.local:8066", "http://mattermost.test.svc.cluster.local:8065/path"} {
		b := NewHTTPBroker("https://broker.test", &http.Client{Transport: brokerTransport(func(r *http.Request) (*http.Response, error) {
			t.Error("an unsupported origin triggered a grant")
			return nil, context.Canceled
		})}, t.TempDir()+"/no-token", func(k string) string {
			if k == "MM_INTERNAL_URL" {
				return base
			}
			return ""
		})
		b.refreshDashboardRows(t.Context(), Session{WorkspaceSlug: "alice"}, []dashboardChannelRow{{agent: "octogee-alice-coach", peer: "group", channel: dashboardChannel}})
	}
}
