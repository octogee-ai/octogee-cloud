package chatproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
)

const (
	ch            = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	mainID        = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	coachID       = "cccccccccccccccccccccccccc"
	answerID      = "dddddddddddddddddddddddddd"
	uploadID      = "eeeeeeeeeeeeeeeeeeeeeeeeee"
	fileID        = "ffffffffffffffffffffffffff"
	activityAgent = "octogee-alice-coach"
	doc           = "workspaces/alice/channels/general"
)

type activityFixture struct {
	sync.Mutex
	t               *testing.T
	posts, receipts fields
	order           []string
	uploaded        string
}

func (f *activityFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	var data fields
	if r.Header.Get("Content-Type") == "application/json" {
		if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
			f.t.Error(err)
		}
	}
	write := func(out any) { json.NewEncoder(w).Encode(out) }
	path := r.URL.Path
	if strings.HasPrefix(path, "/internal/openclaw/activity/") {
		if data["gatewayId"] != "gw" {
			f.t.Error("wrong gateway")
		}
		switch path {
		case "/internal/openclaw/activity/agent-identity":
			if r.Header.Get(auth.SidecarBrokerTokenHeader) != "sidecar-jwt" {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			write(fields{"identity": fields{"agentId": activityAgent, "coachMmUserId": coachID, "coachToken": "test", "workspaceSlug": "alice"}})
		case "/internal/openclaw/activity/conversation-target":
			write(fields{"target": fields{"primaryChannelId": ch, "expectedChannelType": "P", "channelDocPath": doc, "expectedChannelTeamId": "team", "expectedChannelName": "general"}})
		default:
			if data["channelDocPath"] != doc {
				f.t.Error("wrong ledger")
			}
			key := field(data, "eventKey")
			receipt := object(f.receipts, key)
			switch strings.TrimPrefix(path, "/internal/openclaw/activity/write-receipts/") {
			case "read":
				if receipt == nil {
					w.WriteHeader(404)
					return
				}
				write(fields{"receipt": receipt})
				return
			case "claim":
				input := object(data, "input")
				key = field(input, "eventKey")
				receipt = object(f.receipts, key)
				if num(input, "leaseMs") != 30000 || !required(input, "historyAnchorPostId leaseOwner payloadDigest eventKey") {
					f.t.Error("bad claim")
				}
				if receipt != nil && receipt["payloadDigest"] != input["payloadDigest"] {
					nativeJSON(w, 409, fields{"error": "receipt_conflict"})
					return
				}
				recovered := receipt != nil
				if receipt == nil {
					receipt = maps.Clone(input)
					receipt["attachment"] = fields{"state": "none"}
					receipt["leaseToken"] = "lease"
					receipt["state"] = "claimed"
					f.receipts[key] = receipt
				}
				outcome := "claimed"
				if receipt["state"] == "committed" {
					outcome = "duplicate"
				}
				write(fields{"receipt": receipt, "recovered": recovered, "outcome": outcome})
				return
			case "mark-posted":
				receipt["state"] = "posted"
				receipt["postId"] = data["postId"]
			case "attachment":
				receipt["attachment"] = data["attachment"]
			case "commit":
				receipt["state"] = "committed"
			default:
				f.t.Errorf("unexpected path %s", path)
			}
			if data["leaseToken"] != "lease" || num(data, "now") <= 0 {
				f.t.Error("bad lease mutation")
			}
			w.WriteHeader(204)
		}
		return
	}
	if r.Header.Get("Authorization") != "Bearer test" {
		f.t.Error("incorrect chat identity")
	}
	switch {
	case path == "/api/v4/channels/"+ch:
		write(fields{"id": ch, "type": "P", "name": "general", "team_id": "team", "create_at": 1})
	case path == "/api/v4/channels/"+ch+"/posts":
		write(fields{"order": f.order, "posts": f.posts})
	case path == "/api/v4/posts":
		key := object(object(data, "props"), "octogee")["eventKey"]
		if key != data["pending_post_id"] || r.URL.Query().Get("silent") != "true" {
			f.t.Error("bad journal post")
		}
		id := fmt.Sprintf("%026d", len(f.posts))
		data["user_id"], data["id"], data["create_at"], data["edit_at"], data["delete_at"] = coachID, id, 5, 0, 0
		f.posts[id] = data
		f.order = append([]string{id}, f.order...)
		write(data)
	case path == "/api/v4/uploads":
		write(fields{"id": uploadID, "file_offset": 0})
	case path == "/api/v4/uploads/"+uploadID:
		raw, _ := io.ReadAll(r.Body)
		f.uploaded = string(raw)
		write(fields{"id": fileID, "size": len(raw)})
	case path == "/api/v4/files/"+fileID+"/info":
		write(fields{"id": fileID, "size": len(f.uploaded)})
	case strings.HasSuffix(path, "/files/info"):
		write([]fields{{"id": fileID, "size": len(f.uploaded)}})
	case strings.HasPrefix(path, "/api/v4/posts/"):
		write(f.posts[strings.TrimPrefix(path, "/api/v4/posts/")])
	default:
		f.t.Errorf("unexpected chat path %s", path)
		w.WriteHeader(500)
	}
}
func testEvent(variant, item string, ordinal int) fields {
	r := fields{"conversationId": ch, "turnId": mainID, "runId": "run", "agentId": activityAgent, "sessionKey": "agent:" + activityAgent + ":mattermost:group:" + ch, "origin": "human", "mainChannelId": ch, "mainRootPostId": mainID, "inputPostId": mainID, "itemId": item, "ordinal": ordinal, "semanticVersion": 1}
	return fields{"schemaVersion": 1, "ref": r, "eventKey": eventKey(r, item, 1), "type": variant, "redaction": fields{"policy": "octogee-v1", "appliedAt": "producer"}, "emittedAt": "2026-11-01T00:00:00Z"}
}
func TestActivityWorkflow(t *testing.T) {
	f := &activityFixture{t: t, receipts: fields{}, posts: fields{mainID: fields{"id": mainID, "channel_id": ch, "user_id": "user", "root_id": ""}, answerID: fields{"id": answerID, "channel_id": ch, "root_id": mainID, "user_id": coachID, "create_at": 3, "delete_at": 0, "edit_at": 0}}, order: []string{mainID}}
	s := httptest.NewServer(f)
	defer s.Close()
	sidecar := sidecarBrokerTokenFile(t)
	env := func(k string) string {
		switch k {
		case "OPENCLAW_GATEWAY_TOKEN":
			return "test-token"
		case "OCTOGEE_SIDECAR_BROKER_TOKEN_PATH":
			return sidecar
		}
		return ""
	}
	proxy := NewChatProxy(ProxyConfig{MMInternalURL: s.URL, Getenv: env, RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env)})
	send := func(e fields, detail string, want int) fields {
		t.Helper()
		body := bytes.NewBuffer(canonical(e))
		media := "application/json"
		if detail != "" {
			body.Reset()
			mw := multipart.NewWriter(body)
			media = mw.FormDataContentType()
			mw.WriteField("envelope", string(canonical(e)))
			part, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"text/plain"}, "Content-Disposition": {"form-data; name=\"detail\"; filename=\"event.txt\""}})
			if err != nil {
				t.Fatal(err)
			}
			io.WriteString(part, detail)
			mw.Close()
		}
		req := httptest.NewRequest("POST", ActivityIntakePath, body)
		req.RemoteAddr = "[::1]:444"
		req.Header.Set("Authorization", "Bearer test-token")
		req.Header.Set("Content-Type", media)
		w := httptest.NewRecorder()
		if !proxy.HandleHTTP(w, req) || w.Code != want {
			t.Fatalf("status %d want %d: %s", w.Code, want, w.Body)
		}
		var result fields
		json.Unmarshal(w.Body.Bytes(), &result)
		return result
	}
	rootEvent := testEvent(started, rootItem, 0)
	root := field(send(rootEvent, "", 201), "activityRootPostId")
	if root == "" || send(rootEvent, "", 200)["activityRootPostId"] != root {
		t.Fatal("root duplicate mismatch")
	}
	step := testEvent(completed, "step", 1)
	step["item"] = fields{"status": "completed", "kind": "tool", "summary": "api_key=privatevalue"}
	send(step, "", 201)
	f.Lock()
	last := object(f.posts, f.order[0])
	if strings.Contains(field(last, "message"), "privatevalue") {
		t.Error("sensitive summary")
	}
	lastReceipt := object(f.receipts, field(step, "eventKey"))
	lastReceipt["state"] = "claimed"
	delete(lastReceipt, "postId")
	f.Unlock()
	if send(step, "", 200)["outcome"] != "duplicate" {
		t.Fatal("history recovery")
	}
	object(step, "item")["summary"] = "changed"
	send(step, "", 409)
	object(step, "ref")["sessionKey"] = "changed"
	send(step, "", 403)
	step["eventKey"] = "wrong"
	send(step, "", 422)
	attachment := testEvent(completed, "attach", 2)
	detail := "password=privatevalue"
	attachment["item"] = fields{"status": "completed", "kind": "tool", "summary": "Output", "attachment": fields{"filename": "event.txt", "mediaType": "text/plain", "multipartField": "detail", "byteLength": len(detail), "sha256": digest([]byte(detail))}}
	send(attachment, "truncated", 422)
	send(attachment, detail, 201)
	send(attachment, detail, 200)
	f.Lock()
	if !strings.HasPrefix(f.uploaded, "[redacted:") || object(object(f.receipts, field(attachment, "eventKey")), "attachment")["state"] != "attached" {
		t.Error("attachment verification")
	}
	f.Unlock()
	end := testEvent(finalized, finalizedItem, 4)
	end["outcome"] = "completed"
	send(end, "", 503)
	marker := testEvent(committed, answerItem, 3)
	marker["answer"] = fields{"terminalOutcome": "completed", "deliveryOutcome": "delivered", "postIds": []string{answerID}, "parts": []fields{{"index": 0, "kind": "text", "postId": answerID}}}
	send(marker, "", 201)
	f.Lock()
	object(f.posts, answerID)["edit_at"] = 7
	f.Unlock()
	send(end, "", 503)
	f.Lock()
	object(f.posts, answerID)["edit_at"] = 0
	f.Unlock()
	send(end, "", 201)
	send(end, "", 200)
	f.Lock()
	defer f.Unlock()
	if len(f.posts) != 6 || len(f.receipts) != 5 || proxy.activityRuns.get("run") != nil {
		t.Fatalf("unexpected post or receipt count %d %d", len(f.posts), len(f.receipts))
	}
}

func TestActivityAcceptsEverySharedEnvelopeFixture(t *testing.T) {
	raw, err := os.ReadFile("../../../../tests/fixtures/agent-conversation/agent-activity-envelopes.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct{ Envelopes []fields }
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	seen, approvals := map[any]bool{}, 0
	for _, envelope := range fixture.Envelopes {
		if err := validateActivity(envelope); err != nil {
			t.Errorf("%v %v: %v", envelope["type"], object(envelope, "ref")["itemId"], err)
		}
		seen[envelope["type"]] = true
		item := object(envelope, "item")
		seen[item["kind"]] = true
		if item != nil {
			seen[fmt.Sprintf("item:%v", item["status"])] = true
		}
		if item["kind"] == "approval" {
			approvals++
			if item["status"] != "waiting" || object(envelope, "ref")["semanticVersion"] != 1. {
				t.Errorf("approval %v does not start waiting at version 1", object(envelope, "ref")["itemId"])
			}
		}
		seen[envelope["outcome"]] = true
	}
	for _, want := range strings.Fields("turn.started item.completed turn.finalized commentary tool plan patch checkpoint compaction fallback approval error completed failed stopped item:completed item:failed item:waiting") {
		if !seen[want] {
			t.Errorf("no fixture covers %s", want)
		}
	}
	if approvals != 3 {
		t.Errorf("the fixtures cover %d approvals, want one for each of the three decisions", approvals)
	}
}

func TestActivityCanonicalVectors(t *testing.T) {
	if string(canonical(fields{"b": "\\u2028", "a": "<>&\u2028\u2029"})) != "{\"a\":\"<>&\u2028\u2029\",\"b\":\"\\\\u2028\"}" {
		t.Fatal("JS canonical encoding changed")
	}
	for _, tc := range []struct {
		name   string
		change fields
		ok     bool
	}{
		{"scheduled", fields{"origin": "scheduled", "sessionKey": "agent:" + activityAgent + ":cron:today"}, true},
		{"parent", fields{"parentRunId": "other"}, false},
		{"retry self", fields{"origin": "retry", "retryOfRunId": "run"}, false},
		{"retry", fields{"origin": "retry", "retryOfRunId": "prior"}, true},
		{"direct", fields{"sessionKey": "agent:" + activityAgent + ":mattermost:direct:" + coachID + ":thread:" + mainID}, true},
		{"direct thread", fields{"sessionKey": "agent:" + activityAgent + ":mattermost:direct:" + coachID + ":thread:" + ch}, false},
		{"subagent", fields{"origin": "subagent", "sessionKey": "agent:" + activityAgent + ":subagent:1", "parentRunId": "parent"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := object(testEvent(started, rootItem, 0), "ref")
			maps.Copy(r, tc.change)
			_, _, err := activityRoute(r)
			if (err == nil) != tc.ok {
				t.Fatalf("route error %v", err)
			}
		})
	}
}

func TestActivityAttachmentSensitivityAcrossChunkBoundaries(t *testing.T) {
	filler := func(n int) string { return strings.Repeat("lorem ipsum dolor sit amet ", n/27+1)[:n] }
	secret := " ghp_ABCDEFGHIJKLMNOPQRSTUVWX0123 "
	cases := []struct {
		name      string
		body      string
		sensitive bool
		err       string
	}{
		{"plain text over several chunks", filler(3*attachmentChunk + 100), false, ""},
		{"secret straddling the first chunk boundary", filler(attachmentChunk-10) + secret + filler(attachmentChunk), true, ""},
		{"secret straddling a later chunk boundary", filler(2*attachmentChunk-5) + secret + filler(100), true, ""},
		{"secret after a rune split across the boundary", filler(attachmentChunk-1) + "é " + secret + filler(100), true, ""},
		{"private key marker split across the boundary", filler(attachmentChunk-6) + "PRIVATE KEY-----" + filler(100), true, ""},
		{"invalid encoding", filler(attachmentChunk-1) + "\xff" + filler(10), false, "invalid_attachment_encoding"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var d activityDetail
			defer d.close()
			err := d.read(bytes.NewReader([]byte(tc.body)))
			if tc.err != "" {
				var problem activityProblem
				if !errors.As(err, &problem) || problem.code != tc.err {
					t.Fatalf("read error = %v, want %s", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("read: %v", err)
			}
			if d.sensitive != tc.sensitive {
				t.Fatalf("sensitive = %v, want %v", d.sensitive, tc.sensitive)
			}
			if d.length != int64(len(tc.body)) || d.digest != digest([]byte(tc.body)) {
				t.Fatalf("length %d digest %s do not match the body", d.length, d.digest)
			}
		})
	}
}
