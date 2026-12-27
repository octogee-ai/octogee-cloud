package webauthn

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	MaxPayloadBytes       = 64 * 1024
	DefaultTimeout        = 120 * time.Second
	OriginMaxLength       = 1024
	RpIDMaxLength         = 253
	ErrorNameMaxLength    = 64
	ErrorMessageMaxLength = 500
	LinkMaxMessageBytes   = MaxPayloadBytes + 1024
	CloseReplaced         = 4002
	BindingName           = "__octogeeWebAuthn"

	commandTimeout      = 5 * time.Second
	frameNotAllowed     = "This frame is not allowed to use passkeys."
	embeddedNotSupport  = "Passkeys in embedded cross-origin frames are not supported on this computer."
	deliverFunctionDecl = "function(name, seq, response) { const deliver = globalThis[name]; if (typeof deliver === 'function') deliver(seq, response); }"
)

type Kind string

const (
	KindGet    Kind = "get"
	KindCreate Kind = "create"
)

type Request struct {
	Origin  string         `json:"origin"`
	RpID    string         `json:"rpId"`
	Kind    Kind           `json:"kind"`
	Options map[string]any `json:"options"`
}

type Failure struct {
	Name    string `json:"name"`
	Message string `json:"message"`
}

type Response struct {
	OK         bool           `json:"ok"`
	Credential map[string]any `json:"credential,omitempty"`
	Error      *Failure       `json:"error,omitempty"`
}

type LinkMessage struct {
	Type                  string    `json:"type"`
	ID                    uint32    `json:"id,omitempty"`
	Request               *Request  `json:"request,omitempty"`
	Response              *Response `json:"response,omitempty"`
	PlatformAuthenticator *bool     `json:"platformAuthenticator,omitempty"`
}

type ProtocolError struct {
	Message string
}

func (e *ProtocolError) Error() string {
	return e.Message
}

func NewFailureResponse(name, message string) Response {
	name = jstext.Truncate(name, ErrorNameMaxLength)
	message = jstext.Truncate(message, ErrorMessageMaxLength)
	return Response{
		OK:    false,
		Error: &Failure{Name: name, Message: message},
	}
}

func IsValidRequest(req *Request) bool {
	if req == nil {
		return false
	}
	if len(req.Origin) < 1 || jstext.Length(req.Origin) > OriginMaxLength {
		return false
	}
	if len(req.RpID) < 1 || jstext.Length(req.RpID) > RpIDMaxLength {
		return false
	}
	if req.Kind != KindGet && req.Kind != KindCreate {
		return false
	}
	return req.Options != nil
}

func IsValidFailure(f *Failure) bool {
	if f == nil {
		return false
	}
	return len(f.Name) >= 1 && jstext.Length(f.Name) <= ErrorNameMaxLength && jstext.Length(f.Message) <= ErrorMessageMaxLength
}

func IsValidResponse(resp *Response) bool {
	if resp == nil {
		return false
	}
	if resp.OK {
		return resp.Credential != nil
	}
	return IsValidFailure(resp.Error)
}

func IsValidLinkMessage(m LinkMessage) bool {
	switch m.Type {
	case "hello":
		return m.PlatformAuthenticator != nil
	case "request":
		return m.ID >= 1 && IsValidRequest(m.Request)
	case "cancel":
		return m.ID >= 1
	case "response":
		return m.ID >= 1 && IsValidResponse(m.Response)
	default:
		return false
	}
}

func EncodePasskeyMessage(m LinkMessage) (string, error) {
	if !IsValidLinkMessage(m) {
		return "", &ProtocolError{Message: "invalid passkey message"}
	}
	b, err := json.Marshal(m)
	if err != nil {
		return "", err
	}
	if len(b) > LinkMaxMessageBytes {
		return "", &ProtocolError{Message: "passkey message too large"}
	}
	return string(b), nil
}

func DecodePasskeyMessage(text string) (LinkMessage, error) {
	if len(text) > LinkMaxMessageBytes {
		return LinkMessage{}, &ProtocolError{Message: "passkey message too large"}
	}
	var m LinkMessage
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return LinkMessage{}, &ProtocolError{Message: "passkey message is not json"}
	}
	if m.Type == "response" && m.Response != nil && !m.Response.OK && !bytesHasOKFalse(text) {
		return LinkMessage{}, &ProtocolError{Message: "invalid passkey message"}
	}
	if !IsValidLinkMessage(m) {
		return LinkMessage{}, &ProtocolError{Message: "invalid passkey message"}
	}
	return m, nil
}

func bytesHasOKFalse(raw string) bool {
	var top map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &top); err != nil {
		return false
	}
	respRaw, ok := top["response"]
	if !ok {
		return false
	}
	var respMap map[string]any
	if err := json.Unmarshal(respRaw, &respMap); err != nil {
		return false
	}
	v, has := respMap["ok"]
	b, isBool := v.(bool)
	return has && isBool && !b
}

type PasskeyLinkSocket interface {
	ReadText(ctx context.Context) (string, error)
	WriteText(text string) error
	Close(code uint16, reason string) error
}

type wsPasskeySocket struct {
	conn *ws.Conn
}

func NewWSPasskeySocket(conn *ws.Conn) PasskeyLinkSocket {
	return &wsPasskeySocket{conn: conn}
}

func (s *wsPasskeySocket) ReadText(_ context.Context) (string, error) {
	op, payload, err := s.conn.ReadMessage()
	if err != nil {
		return "", err
	}
	if op != ws.OpcodeText && op != ws.OpcodeBinary {
		return "", errors.New("unsupported message opcode")
	}
	return string(payload), nil
}

func (s *wsPasskeySocket) WriteText(text string) error {
	return s.conn.WriteText(text)
}

func (s *wsPasskeySocket) Close(code uint16, reason string) error {
	_ = s.conn.WriteClose(code, reason)
	return s.conn.Close()
}

type PasskeyLinkHostOptions struct {
	Timeout     time.Duration
	MaxInFlight int
	Log         func(msg string, meta map[string]any)
}

type linkSession struct {
	socket                PasskeyLinkSocket
	mu                    sync.Mutex
	pending               map[uint32]chan Response
	nextID                uint32
	closed                bool
	platformAuthenticator bool
}

type PasskeyLinkHost struct {
	timeout     time.Duration
	maxInFlight int
	log         func(msg string, meta map[string]any)

	mu      sync.Mutex
	current *linkSession
}

func NewPasskeyLinkHost(opts PasskeyLinkHostOptions) *PasskeyLinkHost {
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	maxInFlight := opts.MaxInFlight
	if maxInFlight <= 0 {
		maxInFlight = 4
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	return &PasskeyLinkHost{
		timeout:     timeout,
		maxInFlight: maxInFlight,
		log:         logFn,
	}
}

func (h *PasskeyLinkHost) Connected() bool {
	h.mu.Lock()
	sess := h.current
	h.mu.Unlock()
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	closed := sess.closed
	sess.mu.Unlock()
	return !closed
}

func (h *PasskeyLinkHost) PlatformAuthenticator() bool {
	h.mu.Lock()
	sess := h.current
	h.mu.Unlock()
	if sess == nil {
		return false
	}
	sess.mu.Lock()
	ok := !sess.closed && sess.platformAuthenticator
	sess.mu.Unlock()
	return ok
}

func (h *PasskeyLinkHost) Attach(socket PasskeyLinkSocket) {
	h.mu.Lock()
	prev := h.current
	sess := &linkSession{
		socket:  socket,
		pending: make(map[uint32]chan Response),
		nextID:  1,
	}
	h.current = sess
	h.mu.Unlock()

	if prev != nil {
		_ = prev.socket.Close(CloseReplaced, "Replaced by a newer desktop connection")
		h.endSession(prev, "replaced by a newer desktop connection")
	}

	go h.readLoop(sess)
}

func (h *PasskeyLinkHost) endSession(sess *linkSession, reason string) {
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	waiters := make([]chan Response, 0, len(sess.pending))
	for _, ch := range sess.pending {
		waiters = append(waiters, ch)
	}
	sess.pending = make(map[uint32]chan Response)
	sess.mu.Unlock()

	failResp := NewFailureResponse("NotAllowedError", fmt.Sprintf("the desktop disconnected before answering the passkey request (%s)", reason))
	for _, ch := range waiters {
		select {
		case ch <- failResp:
		default:
		}
	}

	h.mu.Lock()
	if h.current == sess {
		h.current = nil
	}
	h.mu.Unlock()
}

func (h *PasskeyLinkHost) readLoop(sess *linkSession) {
	for {
		text, err := sess.socket.ReadText(context.Background())
		if err != nil {
			h.endSession(sess, "desktop disconnected")
			return
		}
		msg, derr := DecodePasskeyMessage(text)
		if derr != nil || (msg.Type != "response" && msg.Type != "hello") {
			errMsg := "request from the desktop"
			if derr != nil {
				errMsg = derr.Error()
			}
			h.log("passkey link protocol violation", map[string]any{"error": errMsg})
			_ = sess.socket.Close(1008, "Invalid passkey message")
			h.endSession(sess, "protocol violation")
			return
		}
		if msg.Type == "hello" {
			sess.mu.Lock()
			sess.platformAuthenticator = *msg.PlatformAuthenticator
			sess.mu.Unlock()
			continue
		}
		sess.mu.Lock()
		ch, ok := sess.pending[msg.ID]
		if ok {
			delete(sess.pending, msg.ID)
		}
		sess.mu.Unlock()
		if !ok {
			h.log("passkey answer for an unknown request", map[string]any{"id": msg.ID})
			continue
		}
		select {
		case ch <- *msg.Response:
		default:
		}
	}
}

func (h *PasskeyLinkHost) Request(ctx context.Context, req Request) Response {
	if ctx.Err() != nil {
		return NewFailureResponse("AbortError", "The passkey request was aborted.")
	}
	h.mu.Lock()
	sess := h.current
	h.mu.Unlock()
	if sess == nil {
		return NewFailureResponse("NotAllowedError", "no desktop is linked to answer passkey requests")
	}

	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return NewFailureResponse("NotAllowedError", "no desktop is linked to answer passkey requests")
	}
	if len(sess.pending) >= h.maxInFlight {
		sess.mu.Unlock()
		return NewFailureResponse("NotAllowedError", "too many passkey requests are waiting on the desktop")
	}
	id := sess.nextID
	if sess.nextID == ^uint32(0) {
		sess.nextID = 1
	} else {
		sess.nextID++
	}
	ch := make(chan Response, 1)
	sess.pending[id] = ch
	sess.mu.Unlock()

	msgText, err := EncodePasskeyMessage(LinkMessage{Type: "request", ID: id, Request: &req})
	if err != nil {
		sess.mu.Lock()
		delete(sess.pending, id)
		sess.mu.Unlock()
		return NewFailureResponse("NotAllowedError", err.Error())
	}
	if err := sess.socket.WriteText(msgText); err != nil {
		sess.mu.Lock()
		delete(sess.pending, id)
		sess.mu.Unlock()
		return NewFailureResponse("NotAllowedError", "no desktop is linked to answer passkey requests")
	}

	timer := time.NewTimer(h.timeout)
	defer timer.Stop()
	select {
	case resp := <-ch:
		return resp
	case <-timer.C:
		sess.mu.Lock()
		delete(sess.pending, id)
		sess.mu.Unlock()
		return NewFailureResponse("NotAllowedError", "the desktop did not answer the passkey request in time")
	case <-ctx.Done():
		sess.mu.Lock()
		_, stillPending := sess.pending[id]
		delete(sess.pending, id)
		closed := sess.closed
		sess.mu.Unlock()
		if stillPending && !closed {
			if cancelText, cerr := EncodePasskeyMessage(LinkMessage{Type: "cancel", ID: id}); cerr == nil {
				_ = sess.socket.WriteText(cancelText)
			}
		}
		return NewFailureResponse("AbortError", "The passkey request was aborted.")
	}
}

func DeliverName(bindingName string) string {
	if bindingName == "" {
		bindingName = BindingName
	}
	return bindingName + "$deliver"
}

func PageScriptSource(bindingName string) string {
	if bindingName == "" {
		bindingName = BindingName
	}
	quoted, _ := json.Marshal(bindingName)
	return `(function(globalObj, bindingName) {
  var binding = globalObj[bindingName];
  if (typeof binding !== "function") return;
  delete globalObj[bindingName];
  var navigatorObj = globalObj.navigator;
  var credentials = navigatorObj && navigatorObj.credentials;
  if (!credentials || typeof credentials.get !== "function" || typeof credentials.create !== "function") return;
  var nativeKey = bindingName + "$native";
  var deliverKey = bindingName + "$deliver";
  var stored = credentials[nativeKey];
  var native = stored || { get: credentials.get.bind(credentials), create: credentials.create.bind(credentials) };
  if (!stored) Object.defineProperty(credentials, nativeKey, { value: native, enumerable: false, configurable: false, writable: false });
  var maxChars = 60000;
  var pending = new Map();
  var seq = 0;
  var abandonKey = bindingName + "$abandon";
  var queries = new Map();
  var fail = function(name, message) {
    var DomException = globalObj.DOMException;
    if (typeof DomException === "function") return new DomException(message, name);
    var error = new Error(message);
    error.name = name;
    return error;
  };
  var toBase64Url = function(value) {
    var bytes = value instanceof ArrayBuffer ? new Uint8Array(value) : new Uint8Array(value.buffer, value.byteOffset, value.byteLength);
    var binary = "";
    for (var i = 0; i < bytes.length; i += 1) binary += String.fromCharCode(bytes[i]);
    var encoded = btoa(binary).replace(/\+/g, "-").replace(new RegExp("/", "g"), "_");
    while (encoded.endsWith("=")) encoded = encoded.slice(0, -1);
    return encoded;
  };
  var fromBase64Url = function(value) {
    if (typeof value !== "string") throw new Error("expected base64url");
    var padded = value.replace(/-/g, "+").replace(/_/g, "/") + "=".repeat((4 - (value.length % 4)) % 4);
    var binary = atob(padded);
    var bytes = new Uint8Array(binary.length);
    for (var i = 0; i < binary.length; i += 1) bytes[i] = binary.charCodeAt(i);
    return bytes.buffer;
  };
  var optionalBuffer = function(value) { return (value === undefined || value === null ? null : fromBase64Url(value)); };
  var encode = function(value) {
    if (value instanceof ArrayBuffer || ArrayBuffer.isView(value)) return toBase64Url(value);
    if (Array.isArray(value)) return value.map(encode);
    if (value && typeof value === "object") {
      var out = {};
      for (var k = 0, keys = Object.keys(value); k < keys.length; k++) {
        var key = keys[k];
        var entry = value[key];
        if (entry !== undefined && typeof entry !== "function") out[key] = encode(entry);
      }
      return out;
    }
    return value;
  };
  var decodeExtensions = function(results) {
    var out = {};
    for (var k = 0, keys = Object.keys(results); k < keys.length; k++) out[keys[k]] = results[keys[k]];
    var prf = results.prf;
    if (prf && prf.results && typeof prf.results === "object") {
      var decoded = {};
      if (prf.results.first !== undefined) decoded.first = fromBase64Url(prf.results.first);
      if (prf.results.second !== undefined) decoded.second = fromBase64Url(prf.results.second);
      out.prf = Object.assign({}, prf, { results: decoded });
    }
    var largeBlob = results.largeBlob;
    if (largeBlob && typeof largeBlob.blob === "string") out.largeBlob = Object.assign({}, largeBlob, { blob: fromBase64Url(largeBlob.blob) });
    return out;
  };
  var build = function(kind, json) {
    var raw = json.response || {};
    var response = { clientDataJSON: fromBase64Url(raw.clientDataJSON) };
    if (kind === "get") {
      response.authenticatorData = fromBase64Url(raw.authenticatorData);
      response.signature = fromBase64Url(raw.signature);
      response.userHandle = optionalBuffer(raw.userHandle);
    } else {
      var attestationObject = fromBase64Url(raw.attestationObject);
      var authenticatorData = optionalBuffer(raw.authenticatorData);
      var publicKey = optionalBuffer(raw.publicKey);
      var transports = Array.isArray(raw.transports) ? raw.transports.slice() : [];
      response.attestationObject = attestationObject;
      response.getAuthenticatorData = function() { return authenticatorData; };
      response.getPublicKey = function() { return publicKey; };
      response.getPublicKeyAlgorithm = function() { return raw.publicKeyAlgorithm; };
      response.getTransports = function() { return transports.slice(); };
    }
    var ResponseType = globalObj[kind === "get" ? "AuthenticatorAssertionResponse" : "AuthenticatorAttestationResponse"];
    if (ResponseType && ResponseType.prototype) Object.setPrototypeOf(response, ResponseType.prototype);
    var extensions = json.clientExtensionResults || {};
    var credential = {
      id: json.id,
      rawId: fromBase64Url(json.rawId),
      type: typeof json.type === "string" ? json.type : "public-key",
      authenticatorAttachment: typeof json.authenticatorAttachment === "string" ? json.authenticatorAttachment : null,
      response: response,
      getClientExtensionResults: function() { return decodeExtensions(extensions); },
      toJSON: function() { return json; }
    };
    var PublicKeyCredential = globalObj.PublicKeyCredential;
    if (PublicKeyCredential && PublicKeyCredential.prototype) Object.setPrototypeOf(credential, PublicKeyCredential.prototype);
    return credential;
  };
  var deliver = function(id, response) {
    var query = queries.get(id);
    if (query) {
      queries.delete(id);
      query(Boolean(response && response.available === true));
      return;
    }
    var entry = pending.get(id);
    if (!entry) return;
    pending.delete(id);
    var answer = response || {};
    if (answer.ok === true && answer.credential && typeof answer.credential === "object") {
      try { entry.resolve(build(entry.kind, answer.credential)); } catch (e) { entry.reject(fail("NotAllowedError", "The desktop returned an unreadable passkey response.")); }
      return;
    }
    var error = answer.error || {};
    entry.reject(fail(typeof error.name === "string" && error.name ? error.name : "NotAllowedError", typeof error.message === "string" ? error.message : "The operation either timed out or was not allowed."));
  };
  Object.defineProperty(globalObj, deliverKey, { value: deliver, enumerable: false, configurable: true, writable: false });
  var previousAbandon = globalObj[abandonKey];
  if (typeof previousAbandon === "function") previousAbandon();
  var abandon = function() {
    pending.forEach(function(entry) { entry.reject(fail("NotAllowedError", "The passkey request was interrupted; try again.")); });
    pending.clear();
    queries.forEach(function(query) { query(false); });
    queries.clear();
  };
  Object.defineProperty(globalObj, abandonKey, { value: abandon, enumerable: false, configurable: true, writable: false });
  var send = function(payload) {
    try { binding(payload); return true; } catch (e) { return false; }
  };
  var proxied = function(kind, options) {
    if (!options || typeof options !== "object" || !options.publicKey || typeof options.publicKey !== "object") return native[kind](options);
    var signal = options.signal;
    if (signal && signal.aborted) return Promise.reject(fail("AbortError", "The operation was aborted."));
    if (options.mediation === "conditional") return Promise.reject(fail("NotSupportedError", "Conditional passkey mediation is not available on this computer."));
    return new Promise(function(resolve, reject) {
      seq += 1;
      var id = seq;
      var request = { seq: id, kind: kind, options: encode(options.publicKey) };
      if (typeof options.mediation === "string") request.mediation = options.mediation;
      var payload = JSON.stringify(request);
      if (payload.length > maxChars) { reject(fail("NotAllowedError", "The passkey request is too large to relay.")); return; }
      pending.set(id, { kind: kind, resolve: resolve, reject: reject });
      if (signal && typeof signal.addEventListener === "function") {
        signal.addEventListener("abort", function() {
          if (!pending.has(id)) return;
          pending.delete(id);
          reject(fail("AbortError", "The operation was aborted."));
          send(JSON.stringify({ seq: id, cancel: true }));
        });
      }
      if (!send(payload)) {
        pending.delete(id);
        reject(fail("NotAllowedError", "The operation either timed out or was not allowed."));
      }
    });
  };
  var platformAvailable = function() {
    return new Promise(function(resolve) {
      seq += 1;
      var id = seq;
      var timer = setTimeout(function() { if (queries.delete(id)) resolve(false); }, 5000);
      queries.set(id, function(available) { clearTimeout(timer); resolve(available); });
      if (!send(JSON.stringify({ seq: id, query: "platform" }))) { queries.delete(id); clearTimeout(timer); resolve(false); }
    });
  };
  var publicKeyCredential = globalObj.PublicKeyCredential;
  if (publicKeyCredential && (typeof publicKeyCredential === "object" || typeof publicKeyCredential === "function")) {
    publicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable = platformAvailable;
    publicKeyCredential.isConditionalMediationAvailable = function() { return Promise.resolve(false); };
  }
  credentials.get = function(options) { return proxied("get", options); };
  credentials.create = function(options) { return proxied("create", options); };
})(globalThis, ` + string(quoted) + `);`
}

type CdpSocket interface {
	SendText(text string) error
	ReadText(ctx context.Context) (string, error)
	Close() error
}

type wsCdpSocket struct {
	conn *ws.Conn
}

func (s *wsCdpSocket) SendText(text string) error {
	return s.conn.WriteText(text)
}

func (s *wsCdpSocket) ReadText(_ context.Context) (string, error) {
	_, data, err := s.conn.ReadMessage()
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *wsCdpSocket) Close() error {
	return s.conn.Close()
}

func DialWSCdpSocket(ctx context.Context, wsURL string, dialOpts ws.DialOptions) (CdpSocket, error) {
	if dialOpts.MaxPayloadBytes <= 0 {
		dialOpts.MaxPayloadBytes = 16 * 1024 * 1024
	}
	c, _, err := ws.Dial(ctx, wsURL, dialOpts)
	if err != nil {
		return nil, err
	}
	return &wsCdpSocket{conn: c}, nil
}

type CdpProxyOptions struct {
	CdpURL            string
	Handle            func(ctx context.Context, req Request) Response
	PlatformAvailable func() bool
	BindingName       string
	HTTPClient        *http.Client
	Connect           func(ctx context.Context, wsURL string) (CdpSocket, error)
	ConnectTimeout    time.Duration
	RetryBase         time.Duration
	RetryMax          time.Duration
	Log               func(msg string, meta map[string]any)
}

type pageContext struct {
	origin  string
	frameID string
}

type cdpCommand struct {
	ID        int64          `json:"id"`
	SessionID string         `json:"sessionId,omitempty"`
	Method    string         `json:"method"`
	Params    map[string]any `json:"params,omitempty"`
}

type cdpEvent struct {
	ID        *int64         `json:"id"`
	SessionID string         `json:"sessionId"`
	Method    string         `json:"method"`
	Params    map[string]any `json:"params"`
	Result    map[string]any `json:"result"`
	Error     *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type commandWaiter struct {
	result map[string]any
	err    error
}

type bindingPayload struct {
	Seq       int64
	Kind      Kind
	Mediation *string
	Options   map[string]any
}

var (
	injectedTargetTypes = map[string]bool{
		"page":            true,
		"iframe":          true,
		"webview":         true,
		"background_page": true,
		"app":             true,
	}
	hostnameLabelRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	policyFeature   = map[Kind]string{
		KindGet:    "publickey-credentials-get",
		KindCreate: "publickey-credentials-create",
	}
)

func isValidRpIDHostname(s string) bool {
	if len(s) < 1 || len(s) > RpIDMaxLength {
		return false
	}
	lower := strings.ToLower(s)
	labels := strings.Split(lower, ".")
	for _, lbl := range labels {
		if !hostnameLabelRe.MatchString(lbl) {
			return false
		}
	}
	return true
}

func requestedRpID(p bindingPayload, originURL *url.URL) (string, bool) {
	if p.Kind == KindGet {
		if raw, ok := p.Options["rpId"]; ok && raw != nil {
			s, isStr := raw.(string)
			return s, isStr
		}
		return originURL.Hostname(), true
	}
	if rpRaw, ok := p.Options["rp"]; ok && rpRaw != nil {
		if rp, isMap := rpRaw.(map[string]any); isMap {
			if raw, has := rp["id"]; has && raw != nil {
				s, isStr := raw.(string)
				return s, isStr
			}
		}
	}
	return originURL.Hostname(), true
}

func BuildWebAuthnRequest(origin string, p bindingPayload) (*Request, *Response) {
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		fail := NewFailureResponse("NotAllowedError", "Passkeys need a secure (https) page.")
		return nil, &fail
	}
	rpID, ok := requestedRpID(p, u)
	if !ok || !isValidRpIDHostname(rpID) {
		fail := NewFailureResponse("SecurityError", "The relying party ID is not a valid domain.")
		return nil, &fail
	}
	opts := make(map[string]any, len(p.Options)+1)
	for k, v := range p.Options {
		opts[k] = v
	}
	if p.Mediation != nil {
		opts["mediation"] = *p.Mediation
	}
	req := Request{
		Origin:  u.Scheme + "://" + u.Host,
		RpID:    strings.ToLower(rpID),
		Kind:    p.Kind,
		Options: opts,
	}
	if !IsValidRequest(&req) {
		fail := NewFailureResponse("NotAllowedError", "The passkey request is malformed.")
		return nil, &fail
	}
	encoded, err := json.Marshal(req)
	if err != nil || len(encoded) > MaxPayloadBytes {
		fail := NewFailureResponse("NotAllowedError", "The passkey request is too large to relay.")
		return nil, &fail
	}
	return &req, nil
}

type cdpSession struct {
	sock   CdpSocket
	sendCh chan string
	done   chan struct{}
	once   sync.Once
}

func newCdpSession(sock CdpSocket) *cdpSession {
	return &cdpSession{
		sock:   sock,
		sendCh: make(chan string, 128),
		done:   make(chan struct{}),
	}
}

func (s *cdpSession) enqueue(msg string) bool {
	select {
	case s.sendCh <- msg:
		return true
	case <-s.done:
		return false
	}
}

func (s *cdpSession) close() {
	s.once.Do(func() {
		close(s.done)
		_ = s.sock.Close()
	})
}

func (s *cdpSession) writeLoop() {
	for {
		select {
		case <-s.done:
			return
		case msg := <-s.sendCh:
			if err := s.sock.SendText(msg); err != nil {
				s.close()
				return
			}
		}
	}
}

type CdpProxy struct {
	opts        CdpProxyOptions
	bindingName string
	deliverName string
	source      string
	httpClient  *http.Client

	mu               sync.Mutex
	running          bool
	attempt          int
	session          *cdpSession
	retryTimer       *time.Timer
	nextID           int64
	lastFailure      string
	contexts         map[string]map[int64]pageContext
	embeddedSessions map[string]bool
	pendingCmds      map[int64]chan commandWaiter
	inFlight         map[string]context.CancelFunc
	generation       int64
}

func NewCdpProxy(opts CdpProxyOptions) *CdpProxy {
	if opts.ConnectTimeout <= 0 {
		opts.ConnectTimeout = 10 * time.Second
	}
	if opts.RetryBase <= 0 {
		opts.RetryBase = 2 * time.Second
	}
	if opts.RetryMax <= 0 {
		opts.RetryMax = 30 * time.Second
	}
	if opts.BindingName == "" {
		opts.BindingName = BindingName
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	if opts.HTTPClient == nil {
		opts.HTTPClient = http.DefaultClient
	}
	if opts.Connect == nil {
		opts.Connect = func(ctx context.Context, wsURL string) (CdpSocket, error) {
			return DialWSCdpSocket(ctx, wsURL, ws.DialOptions{HandshakeTimeout: opts.ConnectTimeout})
		}
	}
	return &CdpProxy{
		opts:             opts,
		bindingName:      opts.BindingName,
		deliverName:      DeliverName(opts.BindingName),
		source:           PageScriptSource(opts.BindingName),
		httpClient:       opts.HTTPClient,
		contexts:         make(map[string]map[int64]pageContext),
		embeddedSessions: make(map[string]bool),
		pendingCmds:      make(map[int64]chan commandWaiter),
		inFlight:         make(map[string]context.CancelFunc),
	}
}

func (p *CdpProxy) Start() {
	p.mu.Lock()
	if p.running {
		p.mu.Unlock()
		return
	}
	p.running = true
	p.attempt = 0
	gen := p.generation
	p.mu.Unlock()
	go p.attach(gen)
}

func (p *CdpProxy) Stop() {
	p.mu.Lock()
	p.running = false
	p.generation++
	if p.retryTimer != nil {
		p.retryTimer.Stop()
		p.retryTimer = nil
	}
	sess := p.session
	p.session = nil
	p.contexts = make(map[string]map[int64]pageContext)
	p.embeddedSessions = make(map[string]bool)
	cancels := make([]context.CancelFunc, 0, len(p.inFlight))
	for _, fn := range p.inFlight {
		cancels = append(cancels, fn)
	}
	p.inFlight = make(map[string]context.CancelFunc)
	waiters := p.drainCmdsLocked()
	p.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	for _, w := range waiters {
		select {
		case w <- commandWaiter{err: errors.New("the webauthn proxy stopped")}:
		default:
		}
	}
	if sess != nil {
		sess.close()
	}
}

func (p *CdpProxy) Connected() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.session != nil
}

func (p *CdpProxy) drainCmdsLocked() []chan commandWaiter {
	waiters := make([]chan commandWaiter, 0, len(p.pendingCmds))
	for _, ch := range p.pendingCmds {
		waiters = append(waiters, ch)
	}
	p.pendingCmds = make(map[int64]chan commandWaiter)
	return waiters
}

func (p *CdpProxy) send(sessionID, method string, params map[string]any) (int64, bool) {
	p.mu.Lock()
	sess := p.session
	if sess == nil {
		p.mu.Unlock()
		return 0, false
	}
	p.nextID++
	id := p.nextID
	p.mu.Unlock()

	raw, err := json.Marshal(cdpCommand{ID: id, SessionID: sessionID, Method: method, Params: params})
	if err != nil {
		return 0, false
	}
	if !sess.enqueue(string(raw)) {
		return 0, false
	}
	return id, true
}

func (p *CdpProxy) call(sessionID, method string, params map[string]any) (map[string]any, error) {
	p.mu.Lock()
	sess := p.session
	if sess == nil {
		p.mu.Unlock()
		return nil, errors.New("the VM's Chromium is not attached")
	}
	p.nextID++
	id := p.nextID
	ch := make(chan commandWaiter, 1)
	p.pendingCmds[id] = ch
	p.mu.Unlock()

	raw, err := json.Marshal(cdpCommand{ID: id, SessionID: sessionID, Method: method, Params: params})
	if err != nil {
		p.mu.Lock()
		delete(p.pendingCmds, id)
		p.mu.Unlock()
		return nil, err
	}
	if !sess.enqueue(string(raw)) {
		p.mu.Lock()
		delete(p.pendingCmds, id)
		p.mu.Unlock()
		return nil, errors.New("the VM's Chromium is not attached")
	}
	timer := time.NewTimer(commandTimeout)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.result, res.err
	case <-timer.C:
		p.mu.Lock()
		delete(p.pendingCmds, id)
		p.mu.Unlock()
		return nil, errors.New("CDP command timed out")
	}
}

func (p *CdpProxy) scheduleRetry(gen int64, reason string, meta map[string]any) {
	p.mu.Lock()
	if !p.running || p.generation != gen {
		p.mu.Unlock()
		return
	}
	if p.lastFailure != reason {
		p.lastFailure = reason
		p.opts.Log(reason, meta)
	}
	p.attempt++
	shift := p.attempt - 1
	if shift > 10 {
		shift = 10
	}
	delay := p.opts.RetryBase * (1 << shift)
	if delay > p.opts.RetryMax {
		delay = p.opts.RetryMax
	}
	p.retryTimer = time.AfterFunc(delay, func() {
		p.mu.Lock()
		p.retryTimer = nil
		p.mu.Unlock()
		p.attach(gen)
	})
	p.mu.Unlock()
}

func (p *CdpProxy) attach(gen int64) {
	p.mu.Lock()
	if !p.running || p.generation != gen || p.session != nil {
		p.mu.Unlock()
		return
	}
	p.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), p.opts.ConnectTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(p.opts.CdpURL, "/")+"/json/version", nil)
	if err != nil {
		p.scheduleRetry(gen, "webauthn proxy cannot reach the VM's Chromium", map[string]any{"cdpUrl": p.opts.CdpURL, "error": err.Error()})
		return
	}
	resp, err := p.httpClient.Do(req)
	if err != nil {
		p.scheduleRetry(gen, "webauthn proxy cannot reach the VM's Chromium", map[string]any{"cdpUrl": p.opts.CdpURL, "error": err.Error()})
		return
	}
	var version struct {
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	status := resp.StatusCode
	_ = json.NewDecoder(resp.Body).Decode(&version)
	resp.Body.Close()
	if status < 200 || status >= 300 || version.WebSocketDebuggerURL == "" {
		p.scheduleRetry(gen, "webauthn proxy cannot reach the VM's Chromium", map[string]any{"cdpUrl": p.opts.CdpURL, "error": fmt.Sprintf("CDP version endpoint status %d", status)})
		return
	}

	sock, err := p.opts.Connect(ctx, version.WebSocketDebuggerURL)
	if err != nil {
		p.scheduleRetry(gen, "webauthn proxy could not open the CDP browser socket", map[string]any{"error": err.Error()})
		return
	}

	sess := newCdpSession(sock)
	p.mu.Lock()
	if !p.running || p.generation != gen {
		p.mu.Unlock()
		sess.close()
		return
	}
	p.session = sess
	p.attempt = 0
	p.lastFailure = ""
	p.mu.Unlock()

	p.opts.Log("webauthn proxy attached to the VM's Chromium", map[string]any{"cdpUrl": p.opts.CdpURL})
	go sess.writeLoop()
	p.send("", "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true})

	go p.readLoop(gen, sess)
}

func (p *CdpProxy) readLoop(gen int64, sess *cdpSession) {
	for {
		text, err := sess.sock.ReadText(context.Background())
		if err != nil {
			break
		}
		var ev cdpEvent
		if json.Unmarshal([]byte(text), &ev) != nil {
			continue
		}
		if ev.Method != "" {
			p.onEvent(ev)
			continue
		}
		if ev.ID != nil {
			p.mu.Lock()
			ch, ok := p.pendingCmds[*ev.ID]
			if ok {
				delete(p.pendingCmds, *ev.ID)
			}
			p.mu.Unlock()
			if ok {
				if ev.Error != nil {
					msg := ev.Error.Message
					if msg == "" {
						msg = "CDP command failed"
					}
					ch <- commandWaiter{err: errors.New(msg)}
				} else {
					res := ev.Result
					if res == nil {
						res = map[string]any{}
					}
					ch <- commandWaiter{result: res}
				}
				continue
			}
			if ev.Error != nil {
				p.opts.Log("webauthn proxy CDP command failed", map[string]any{"id": *ev.ID, "error": ev.Error.Message})
			}
		}
	}

	p.mu.Lock()
	if p.session != sess {
		p.mu.Unlock()
		return
	}
	p.session = nil
	sess.close()
	p.contexts = make(map[string]map[int64]pageContext)
	p.embeddedSessions = make(map[string]bool)
	cancels := make([]context.CancelFunc, 0, len(p.inFlight))
	for _, fn := range p.inFlight {
		cancels = append(cancels, fn)
	}
	p.inFlight = make(map[string]context.CancelFunc)
	waiters := p.drainCmdsLocked()
	p.mu.Unlock()

	for _, fn := range cancels {
		fn()
	}
	for _, w := range waiters {
		select {
		case w <- commandWaiter{err: errors.New("the VM's Chromium went away")}:
		default:
		}
	}
	p.scheduleRetry(gen, "webauthn proxy lost the VM's Chromium", map[string]any{"cdpUrl": p.opts.CdpURL})
}

func (p *CdpProxy) abortFlights(prefix string) {
	p.mu.Lock()
	var cancels []context.CancelFunc
	for k, fn := range p.inFlight {
		if prefix == "" || strings.HasPrefix(k, prefix) {
			cancels = append(cancels, fn)
			delete(p.inFlight, k)
		}
	}
	p.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func (p *CdpProxy) deliver(sessionID string, contextID, seq int64, response any) {
	p.send(sessionID, "Runtime.callFunctionOn", map[string]any{
		"functionDeclaration": deliverFunctionDecl,
		"executionContextId":  contextID,
		"arguments": []map[string]any{
			{"value": p.deliverName},
			{"value": seq},
			{"value": response},
		},
		"returnByValue": true,
	})
}

func (p *CdpProxy) onEvent(ev cdpEvent) {
	params := ev.Params
	if params == nil {
		params = map[string]any{}
	}
	switch ev.Method {
	case "Target.attachedToTarget":
		p.onAttached(params)
		return
	case "Target.detachedFromTarget":
		if sid, ok := params["sessionId"].(string); ok && sid != "" {
			p.mu.Lock()
			delete(p.contexts, sid)
			delete(p.embeddedSessions, sid)
			p.mu.Unlock()
			p.abortFlights(sid + ":")
		}
		return
	}
	if ev.SessionID == "" {
		return
	}
	p.mu.Lock()
	_, hasSession := p.contexts[ev.SessionID]
	p.mu.Unlock()
	if !hasSession {
		return
	}
	switch ev.Method {
	case "Runtime.executionContextCreated":
		ctxObj, _ := params["context"].(map[string]any)
		if ctxObj == nil {
			return
		}
		idFloat, ok := ctxObj["id"].(float64)
		if !ok {
			return
		}
		aux, _ := ctxObj["auxData"].(map[string]any)
		if aux != nil {
			if isDef, has := aux["isDefault"].(bool); has && !isDef {
				return
			}
		}
		origin, _ := ctxObj["origin"].(string)
		frameID := ""
		if aux != nil {
			frameID, _ = aux["frameId"].(string)
		}
		ctxID := int64(idFloat)
		p.mu.Lock()
		if sessCtxs := p.contexts[ev.SessionID]; sessCtxs != nil {
			sessCtxs[ctxID] = pageContext{origin: origin, frameID: frameID}
		}
		p.mu.Unlock()
		p.send(ev.SessionID, "Runtime.evaluate", map[string]any{"expression": p.source, "contextId": ctxID, "returnByValue": true})
	case "Runtime.executionContextDestroyed":
		if idFloat, ok := params["executionContextId"].(float64); ok {
			ctxID := int64(idFloat)
			p.mu.Lock()
			if sessCtxs := p.contexts[ev.SessionID]; sessCtxs != nil {
				delete(sessCtxs, ctxID)
			}
			p.mu.Unlock()
			p.abortFlights(fmt.Sprintf("%s:%d:", ev.SessionID, ctxID))
		}
	case "Runtime.executionContextsCleared":
		p.mu.Lock()
		p.contexts[ev.SessionID] = make(map[int64]pageContext)
		p.mu.Unlock()
		p.abortFlights(ev.SessionID + ":")
	case "Runtime.bindingCalled":
		go p.onBindingCalled(ev.SessionID, params)
	}
}

func (p *CdpProxy) onAttached(params map[string]any) {
	sid, ok := params["sessionId"].(string)
	if !ok || sid == "" {
		return
	}
	info, _ := params["targetInfo"].(map[string]any)
	targetType, _ := info["type"].(string)
	if injectedTargetTypes[targetType] {
		p.mu.Lock()
		p.contexts[sid] = make(map[int64]pageContext)
		if targetType == "iframe" {
			p.embeddedSessions[sid] = true
		}
		p.mu.Unlock()
		p.send(sid, "Runtime.enable", nil)
		p.send(sid, "Runtime.addBinding", map[string]any{"name": p.bindingName})
		p.send(sid, "Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": p.source, "runImmediately": true})
		p.send(sid, "Target.setAutoAttach", map[string]any{"autoAttach": true, "waitForDebuggerOnStart": true, "flatten": true})
	}
	if waiting, _ := params["waitingForDebugger"].(bool); waiting {
		p.send(sid, "Runtime.runIfWaitingForDebugger", nil)
	}
}

func (p *CdpProxy) onBindingCalled(sessionID string, params map[string]any) {
	if name, _ := params["name"].(string); name != p.bindingName {
		return
	}
	ctxFloat, ok := params["executionContextId"].(float64)
	rawPayload, strOk := params["payload"].(string)
	if !ok || !strOk {
		p.opts.Log("webauthn binding payload rejected", map[string]any{"sessionId": sessionID, "contextId": params["executionContextId"]})
		return
	}
	contextID := int64(ctxFloat)

	var decoded map[string]any
	if json.Unmarshal([]byte(rawPayload), &decoded) != nil || decoded == nil {
		p.opts.Log("webauthn binding payload rejected", map[string]any{"sessionId": sessionID, "contextId": contextID})
		return
	}
	seqFloat, seqOk := decoded["seq"].(float64)
	if !seqOk || seqFloat != float64(int64(seqFloat)) {
		p.opts.Log("webauthn binding payload rejected", map[string]any{"sessionId": sessionID, "contextId": contextID})
		return
	}
	seq := int64(seqFloat)
	if cancelBool, _ := decoded["cancel"].(bool); cancelBool {
		key := fmt.Sprintf("%s:%d:%d", sessionID, contextID, seq)
		p.mu.Lock()
		fn := p.inFlight[key]
		p.mu.Unlock()
		if fn != nil {
			fn()
		}
		return
	}
	if q, _ := decoded["query"].(string); q == "platform" {
		avail := false
		if p.opts.PlatformAvailable != nil {
			avail = p.opts.PlatformAvailable()
		}
		p.deliver(sessionID, contextID, seq, map[string]any{"available": avail})
		return
	}

	kindStr, _ := decoded["kind"].(string)
	if kindStr != string(KindGet) && kindStr != string(KindCreate) {
		p.opts.Log("webauthn binding payload rejected", map[string]any{"sessionId": sessionID, "contextId": contextID})
		return
	}
	optsMap, _ := decoded["options"].(map[string]any)
	if optsMap == nil {
		p.opts.Log("webauthn binding payload rejected", map[string]any{"sessionId": sessionID, "contextId": contextID})
		return
	}
	var med *string
	if mRaw, has := decoded["mediation"]; has && mRaw != nil {
		ms, isStr := mRaw.(string)
		if !isStr {
			p.opts.Log("webauthn binding payload rejected", map[string]any{"sessionId": sessionID, "contextId": contextID})
			return
		}
		med = &ms
	}

	p.mu.Lock()
	sessCtxs := p.contexts[sessionID]
	var pageCtx pageContext
	var found bool
	if sessCtxs != nil {
		pageCtx, found = sessCtxs[contextID]
	}
	embedded := p.embeddedSessions[sessionID]
	p.mu.Unlock()
	if !found {
		p.opts.Log("webauthn binding called from an unknown context", map[string]any{"sessionId": sessionID, "contextId": contextID})
		return
	}

	bp := bindingPayload{Seq: seq, Kind: Kind(kindStr), Mediation: med, Options: optsMap}
	req, failResp := BuildWebAuthnRequest(pageCtx.origin, bp)
	if failResp != nil {
		p.deliver(sessionID, contextID, seq, failResp)
		return
	}

	key := fmt.Sprintf("%s:%d:%d", sessionID, contextID, seq)
	flightCtx, cancel := context.WithCancel(context.Background())
	p.mu.Lock()
	p.inFlight[key] = cancel
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.inFlight, key)
		p.mu.Unlock()
		cancel()
	}()

	refusal := ""
	if embedded {
		refusal = embeddedNotSupport
	} else {
		refusal = p.frameRefusal(sessionID, pageCtx, req.Kind)
	}
	if flightCtx.Err() != nil {
		return
	}
	var response Response
	if refusal != "" {
		response = NewFailureResponse("NotAllowedError", refusal)
	} else {
		response = p.opts.Handle(flightCtx, *req)
	}
	if flightCtx.Err() != nil {
		return
	}
	p.deliver(sessionID, contextID, seq, response)
}

func (p *CdpProxy) frameRefusal(sessionID string, ctx pageContext, kind Kind) string {
	if ctx.frameID == "" {
		return frameNotAllowed
	}
	polRes, err := p.call(sessionID, "Page.getPermissionsPolicyState", map[string]any{"frameId": ctx.frameID})
	if err != nil || !policyAllows(polRes, policyFeature[kind]) {
		if err != nil {
			p.opts.Log("webauthn frame check failed; refusing the request", map[string]any{"sessionId": sessionID, "frameId": ctx.frameID, "error": err.Error()})
		}
		return frameNotAllowed
	}
	treeRes, err := p.call(sessionID, "Page.getFrameTree", nil)
	if err != nil {
		p.opts.Log("webauthn frame check failed; refusing the request", map[string]any{"sessionId": sessionID, "frameId": ctx.frameID, "error": err.Error()})
		return frameNotAllowed
	}
	origins, ok := frameOrigins(treeRes["frameTree"], ctx.frameID)
	if !ok {
		return embeddedNotSupport
	}
	for _, anc := range origins {
		if anc != ctx.origin {
			return embeddedNotSupport
		}
	}
	return ""
}

func policyAllows(result map[string]any, feature string) bool {
	states, ok := result["states"].([]any)
	if !ok {
		return false
	}
	for _, s := range states {
		m, ok := s.(map[string]any)
		if !ok {
			continue
		}
		f, _ := m["feature"].(string)
		allowed, _ := m["allowed"].(bool)
		if f == feature && allowed {
			return true
		}
	}
	return false
}

func frameOrigins(node any, frameID string) ([]string, bool) {
	m, ok := node.(map[string]any)
	if !ok {
		return nil, false
	}
	frame, _ := m["frame"].(map[string]any)
	id, _ := frame["id"].(string)
	secOrigin, _ := frame["securityOrigin"].(string)
	if id == frameID {
		return []string{secOrigin}, true
	}
	children, ok := m["childFrames"].([]any)
	if !ok {
		return nil, false
	}
	for _, ch := range children {
		below, found := frameOrigins(ch, frameID)
		if found {
			return append([]string{secOrigin}, below...), true
		}
	}
	return nil, false
}
