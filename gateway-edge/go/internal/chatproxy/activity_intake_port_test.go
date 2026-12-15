package chatproxy

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"sync"
	"testing"
)

type countingActivityFixture struct {
	*activityFixture
	mu    sync.Mutex
	calls []string
}

func (c *countingActivityFixture) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	c.calls = append(c.calls, r.URL.Path)
	c.mu.Unlock()
	c.activityFixture.ServeHTTP(w, r)
}

func (c *countingActivityFixture) seen() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.calls...)
}

func newActivityIntake(t *testing.T) (*ChatProxy, *countingActivityFixture) {
	t.Helper()
	f := &countingActivityFixture{activityFixture: &activityFixture{t: t, receipts: fields{}, posts: fields{mainID: fields{"id": mainID, "channel_id": ch, "user_id": "user", "root_id": ""}}, order: []string{mainID}}}
	s := httptest.NewServer(f)
	t.Cleanup(s.Close)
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
	return NewChatProxy(ProxyConfig{MMInternalURL: s.URL, Getenv: env, RuntimeBroker: NewHTTPRuntimeBroker(s.URL, "gw", nil, "", env)}), f
}

func activityRequest(t *testing.T, envelope []byte, detail string) *http.Request {
	t.Helper()
	body := bytes.NewBuffer(envelope)
	media := "application/json"
	if detail != "" {
		body = &bytes.Buffer{}
		mw := multipart.NewWriter(body)
		media = mw.FormDataContentType()
		_ = mw.WriteField("envelope", string(envelope))
		part, err := mw.CreatePart(textproto.MIMEHeader{"Content-Type": {"text/plain"}, "Content-Disposition": {`form-data; name="detail"; filename="event.txt"`}})
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.WriteString(part, detail)
		_ = mw.Close()
	}
	req := httptest.NewRequest(http.MethodPost, ActivityIntakePath, body)
	req.RemoteAddr = "[::1]:444"
	req.Header.Set("Authorization", "Bearer test-token")
	req.Header.Set("Content-Type", media)
	return req
}

func TestActivityIntakeRefusesCallersOutsideTheLocalRuntimeBeforeAnyBrokerCall(t *testing.T) {
	envelope := canonical(testEvent(started, rootItem, 0))
	for name, edit := range map[string]func(*http.Request){
		"a remote peer":      func(r *http.Request) { r.RemoteAddr = "10.0.0.5:444" },
		"a mapped remote":    func(r *http.Request) { r.RemoteAddr = "[::ffff:10.0.0.5]:444" },
		"no token":           func(r *http.Request) { r.Header.Del("Authorization") },
		"another token":      func(r *http.Request) { r.Header.Set("Authorization", "Bearer test-tokenx") },
		"a non-bearer token": func(r *http.Request) { r.Header.Set("Authorization", "Basic test-token") },
	} {
		t.Run(name, func(t *testing.T) {
			proxy, f := newActivityIntake(t)
			req := activityRequest(t, envelope, "")
			edit(req)
			w := httptest.NewRecorder()
			if !proxy.HandleHTTP(w, req) || w.Code != http.StatusUnauthorized || len(f.seen()) != 0 {
				t.Fatalf("%d %s calls=%v", w.Code, w.Body, f.seen())
			}
		})
	}
}

func TestActivityIntakeRejectsMalformedEventsBeforeAnyWrite(t *testing.T) {
	valid := func() fields { return testEvent(started, rootItem, 0) }
	attachment := func(detail, sha string, length int) fields {
		e := testEvent(completed, "attach", 2)
		e["item"] = fields{"status": "completed", "kind": "tool", "summary": "Output", "attachment": fields{"filename": "event.txt", "mediaType": "text/plain", "multipartField": "detail", "byteLength": length, "sha256": sha}}
		return e
	}
	invalidUTF8 := "ok \xff\xfe trailing"
	for _, tc := range []struct {
		name   string
		event  fields
		detail string
	}{
		{"an unknown envelope field", func() fields { e := valid(); e["tenant"] = "bob"; return e }(), ""},
		{"an unknown schema version", func() fields { e := valid(); e["schemaVersion"] = 2; return e }(), ""},
		{"a retired approval transition", func() fields { e := valid(); e["type"] = "approval.transition"; return e }(), ""},
		{"an unsafe integer ordinal", func() fields { e := valid(); object(e, "ref")["ordinal"] = 9007199254740993; return e }(), ""},
		{"another redaction policy", func() fields {
			e := valid()
			e["redaction"] = fields{"policy": "none", "appliedAt": "producer"}
			return e
		}(), ""},
		{"a detail with the wrong digest", attachment("password=x", digest([]byte("other")), len("password=x")), "password=x"},
		{"a detail with the wrong length", attachment("password=x", digest([]byte("password=x")), 3), "password=x"},
		{"a detail that is not UTF-8", attachment(invalidUTF8, digest([]byte(invalidUTF8)), len(invalidUTF8)), invalidUTF8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy, f := newActivityIntake(t)
			w := httptest.NewRecorder()
			if !proxy.HandleHTTP(w, activityRequest(t, canonical(tc.event), tc.detail)) || w.Code != http.StatusUnprocessableEntity {
				t.Fatalf("%d %s", w.Code, w.Body)
			}
			for _, path := range f.seen() {
				if strings.HasSuffix(path, "/claim") || strings.HasPrefix(path, "/api/v4/posts") || strings.HasPrefix(path, "/api/v4/uploads") {
					t.Fatalf("wrote %s before rejecting", path)
				}
			}
		})
	}
}
