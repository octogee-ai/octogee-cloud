package egress

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

func TestFrameEncodeDecode(t *testing.T) {
	openBytes, err := EncodeFrame(Frame{Type: FrameOpen, ID: 42, Host: "example.com", Port: 443})
	if err != nil {
		t.Fatalf("encode open: %v", err)
	}
	f, err := DecodeFrame(openBytes)
	if err != nil || f.Type != FrameOpen || f.ID != 42 || f.Host != "example.com" || f.Port != 443 {
		t.Fatalf("decode open: %+v err=%v", f, err)
	}
	refBytes, err := EncodeFrame(Frame{Type: FrameRefused, ID: 7, Reason: ReplyConnectionRefused, Message: "denied"})
	if err != nil {
		t.Fatalf("encode refused: %v", err)
	}
	f2, err := DecodeFrame(refBytes)
	if err != nil || f2.Type != FrameRefused || f2.Reason != ReplyConnectionRefused || f2.Message != "denied" {
		t.Fatalf("decode refused: %+v err=%v", f2, err)
	}
	dataBytes, err := EncodeFrame(Frame{Type: FrameData, ID: 9, Data: []byte("hello")})
	if err != nil {
		t.Fatalf("encode data: %v", err)
	}
	f3, err := DecodeFrame(dataBytes)
	if err != nil || f3.Type != FrameData || string(f3.Data) != "hello" {
		t.Fatalf("decode data: %+v err=%v", f3, err)
	}
	if _, err := DecodeFrame([]byte{1, 2, 3}); err == nil {
		t.Fatalf("expected truncated error")
	}
}

func TestDenylistAndNAT64(t *testing.T) {
	for _, bad := range []string{"127.0.0.1", "10.0.0.5", "169.254.169.254", "172.16.0.1", "192.168.1.1", "::1", "::ffff:127.0.0.1", "fe80::1", "fc00::1"} {
		if ForbiddenAddressReason(bad) == "" {
			t.Fatalf("expected %s to be forbidden", bad)
		}
	}
	if ForbiddenAddressReason("93.184.216.34") != "" {
		t.Fatalf("expected public IP allowed")
	}
	if ForbiddenHostnameReason("metadata.google.internal") == "" || ForbiddenHostnameReason("foo.localhost") == "" {
		t.Fatalf("expected local hostname forbidden")
	}
	prefixes := Nat64PrefixesFrom([]string{"2001:db8:64::192.0.0.170"})
	if len(prefixes) != 1 || prefixes[0].Length != 96 {
		t.Fatalf("unexpected nat64 prefixes: %+v", prefixes)
	}
	res := ResolveEgressTarget(context.Background(), "2001:db8:64::10.0.0.1", nil, prefixes, true)
	if res.Allowed {
		t.Fatalf("expected NAT64-translated private address to be refused")
	}
	resUnavail := ResolveEgressTarget(context.Background(), "2606:2800:220:1::248", nil, nil, false)
	if resUnavail.Allowed {
		t.Fatalf("expected literal IPv6 refused when NAT64 unavailable")
	}
}

func TestSocks5OverPipe(t *testing.T) {
	srv := NewSocks5Server(Socks5Options{
		Dial: func(ctx context.Context, host string, port int) (net.Conn, error) {
			if host != "example.com" || port != 8443 {
				return nil, &DialError{Reply: ReplyNotAllowedByRuleset, Message: "blocked"}
			}
			a, b := net.Pipe()
			go func() {
				defer b.Close()
				buf := make([]byte, 5)
				_, _ = io.ReadFull(b, buf)
				_, _ = b.Write([]byte("PONG:" + string(buf)))
			}()
			return a, nil
		},
	})
	clientConn, serverConn := net.Pipe()
	go srv.ServeConn(serverConn)

	_, _ = clientConn.Write([]byte{0x05, 0x01, 0x00})
	authReply := make([]byte, 2)
	if _, err := io.ReadFull(clientConn, authReply); err != nil {
		t.Fatalf("read auth reply: %v", err)
	}
	if authReply[0] != 0x05 || authReply[1] != 0x00 {
		t.Fatalf("unexpected auth reply: %v", authReply)
	}

	req := []byte{0x05, 0x01, 0x00, 0x03, byte(len("example.com"))}
	req = append(req, []byte("example.com")...)
	portBytes := make([]byte, 2)
	binary.BigEndian.PutUint16(portBytes, 8443)
	req = append(req, portBytes...)
	_, _ = clientConn.Write(req)

	connReply := make([]byte, 10)
	if _, err := io.ReadFull(clientConn, connReply); err != nil {
		t.Fatalf("read conn reply: %v", err)
	}
	if connReply[1] != byte(ReplySucceeded) {
		t.Fatalf("unexpected socks reply: %v", connReply)
	}
	_, _ = clientConn.Write([]byte("hello"))
	resp := make([]byte, 10)
	if _, err := io.ReadFull(clientConn, resp); err != nil {
		t.Fatalf("read relay: %v", err)
	}
	if string(resp) != "PONG:hello" {
		t.Fatalf("unexpected relay payload: %q", string(resp))
	}
	_ = clientConn.Close()
}

type memStore struct {
	mu    sync.Mutex
	state *VmEgressState
	reads int
	err   error
}

func (m *memStore) Read(context.Context) (*VmEgressState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reads++
	if m.err != nil {
		return nil, m.err
	}
	if m.state == nil {
		return nil, nil
	}
	cp := *m.state
	return &cp, nil
}

func (m *memStore) Write(_ context.Context, mode Mode) (VmEgressState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := VmEgressState{Mode: mode, UpdatedAt: time.Now().UnixMilli()}
	m.state = &st
	return st, nil
}

func TestTunnelHostAndVmEgressService(t *testing.T) {
	store := &memStore{state: &VmEgressState{Mode: ModeDesktop, UpdatedAt: 1000}}
	ln := ws.NewPipeListener()
	defer ln.Close()
	svc := NewVmEgressService(ServiceOptions{
		Store:      store,
		ListenFn:   func(string, string) (net.Listener, error) { return ln, nil },
		ListenHost: "pipe.local",
		ListenPort: 1080,
	})
	addr, err := svc.Boot(context.Background(), BootOptions{BaseDelay: 5 * time.Millisecond})
	if err != nil {
		t.Fatalf("boot: %v", err)
	}
	if addr == "" || svc.Status().Mode != ModeDesktop || svc.Status().Listener != ListenerListening {
		t.Fatalf("unexpected status: %+v", svc.Status())
	}

	wsLn := ws.NewPipeListener()
	defer wsLn.Close()
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c, err := ws.Accept(w, r, ws.AcceptOptions{})
			if err != nil {
				return
			}
			svc.AttachShell(NewWSTunnelSocket(c))
		}),
	}
	go srv.Serve(wsLn)
	defer srv.Close()

	desktopConn, _, err := ws.Dial(context.Background(), "ws://pipe.local/egress", ws.DialOptions{DialContext: wsLn.DialContext})
	if err != nil {
		t.Fatalf("dial desktop ws: %v", err)
	}
	defer desktopConn.Close()

	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		for {
			_, msg, err := desktopConn.ReadMessage()
			if err != nil {
				return
			}
			f, err := DecodeFrame(msg)
			if err != nil {
				return
			}
			switch f.Type {
			case FrameOpen:
				b, _ := EncodeFrame(Frame{Type: FrameOpened, ID: f.ID})
				_ = desktopConn.WriteMessage(ws.OpcodeBinary, b)
			case FrameData:
				b, _ := EncodeFrame(Frame{Type: FrameData, ID: f.ID, Data: bytes.ToUpper(f.Data)})
				_ = desktopConn.WriteMessage(ws.OpcodeBinary, b)
			case FrameClose:
				b, _ := EncodeFrame(Frame{Type: FrameClose, ID: f.ID})
				_ = desktopConn.WriteMessage(ws.OpcodeBinary, b)
			}
		}
	}()

	for i := 0; i < 40 && svc.Status().Shell != ShellConnected; i++ {
		time.Sleep(5 * time.Millisecond)
	}
	if svc.Status().Shell != ShellConnected {
		t.Fatalf("expected desktop shell connected")
	}

	stream, err := svc.Dial(context.Background(), "example.com", 443)
	if err != nil {
		t.Fatalf("tunnel dial: %v", err)
	}
	_, _ = stream.Write([]byte("ping"))
	buf := make([]byte, 4)
	if _, err := io.ReadFull(stream, buf); err != nil {
		t.Fatalf("stream read: %v", err)
	}
	if string(buf) != "PING" {
		t.Fatalf("unexpected tunnel reply: %q", string(buf))
	}
	_ = stream.Close()

	_, err = svc.SetMode(context.Background(), ModeCloud)
	if err != nil {
		t.Fatalf("set mode cloud: %v", err)
	}
	if svc.Status().Shell != ShellDisconnected {
		t.Fatalf("expected desktop shell detached after cloud mode")
	}
	_ = svc.Stop()
	desktopConn.Close()
	<-doneCh
}

func TestBrowserModeSyncAndControlPoster(t *testing.T) {
	var posted []Mode
	var mu sync.Mutex
	var callNum int
	syncer := NewBrowserModeSync(
		func(_ context.Context, mode Mode) error {
			mu.Lock()
			callNum++
			n := callNum
			posted = append(posted, mode)
			mu.Unlock()
			if n == 1 {
				return errors.New("temporary")
			}
			return nil
		},
		nil, nil,
		[]time.Duration{5 * time.Millisecond},
	)
	syncer.Apply(ModeDesktop)
	for i := 0; i < 40; i++ {
		mu.Lock()
		n := len(posted)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	mu.Lock()
	if len(posted) < 2 || posted[0] != ModeDesktop || posted[1] != ModeDesktop {
		t.Fatalf("expected retry, got %v", posted)
	}
	mu.Unlock()

	pipeLn := ws.NewPipeListener()
	defer pipeLn.Close()
	apiSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/egress" || r.Header.Get(ControlSecretHeader) != "secret-value-1234567890" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
	})}
	go apiSrv.Serve(pipeLn)
	defer apiSrv.Close()
	client := &http.Client{Transport: &http.Transport{DialContext: pipeLn.DialContext}}
	poster := ControlAPIModePoster("http://pipe.local", client, func() string { return "secret-value-1234567890" }, nil)
	if err := poster(context.Background(), ModeCloud); err != nil {
		t.Fatalf("poster failed: %v", err)
	}
}

func TestBrowserModeSyncQuietlyRetriesMissingControlSecretAndDeliversWhenAvailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pipeLn := ws.NewPipeListener()
		defer pipeLn.Close()
		var (
			mu        sync.Mutex
			attempts  int
			warns     int
			errLogs   []string
			secret    string
			delivered Mode
		)
		apiSrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body struct {
				Mode Mode `json:"mode"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			delivered = body.Mode
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})}
		go apiSrv.Serve(pipeLn)
		defer apiSrv.Close()

		client := &http.Client{Transport: &http.Transport{DialContext: pipeLn.DialContext}}
		poster := ControlAPIModePoster("http://pipe.local", client, func() string {
			mu.Lock()
			defer mu.Unlock()
			attempts++
			return secret
		}, nil)
		syncer := NewBrowserModeSync(
			poster,
			func(_ string, _ map[string]any) {
				mu.Lock()
				warns++
				mu.Unlock()
			},
			func(msg string, _ map[string]any) {
				mu.Lock()
				errLogs = append(errLogs, msg)
				mu.Unlock()
			},
			[]time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
		)

		syncer.Apply(ModeCloud)
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			done := attempts >= 6
			mu.Unlock()
			if done {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}

		mu.Lock()
		gotAttempts := attempts
		gotWarns := warns
		gotErrs := append([]string(nil), errLogs...)
		mu.Unlock()

		if gotAttempts < 6 {
			t.Fatalf("expected quiet retries to continue past delay table, got attempts=%d", gotAttempts)
		}
		if len(gotErrs) != 1 || !strings.Contains(gotErrs[0], "desktop control secret is unavailable") {
			t.Fatalf("expected single error log across quiet missing-secret retries, got %v (attempts=%d warns=%d)", gotErrs, gotAttempts, gotWarns)
		}
		if gotWarns != 2 {
			t.Fatalf("expected 2 initial warning logs before quiet retries, got warns=%d", gotWarns)
		}

		mu.Lock()
		secret = "secret-value-1234567890"
		mu.Unlock()

		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := delivered == ModeCloud
			mu.Unlock()
			if ok {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		mu.Lock()
		if delivered != ModeCloud {
			mu.Unlock()
			t.Fatalf("expected late-arriving secret to deliver ModeCloud, got %q", delivered)
		}
		mu.Unlock()

		var startupCalls int
		startupPoster := ControlAPIModePoster("http://pipe.local", client, func() string {
			mu.Lock()
			defer mu.Unlock()
			startupCalls++
			if startupCalls < 2 {
				return ""
			}
			return "secret-value-1234567890"
		}, nil)
		var startupErrs int
		startupSync := NewBrowserModeSync(
			startupPoster,
			nil,
			func(_ string, _ map[string]any) {
				mu.Lock()
				startupErrs++
				mu.Unlock()
			},
			[]time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
		)
		startupSync.Apply(ModeDesktop)
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			mu.Lock()
			ok := delivered == ModeDesktop
			mu.Unlock()
			if ok {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		mu.Lock()
		if delivered != ModeDesktop || startupErrs != 0 {
			mu.Unlock()
			t.Fatalf("expected startup race to deliver ModeDesktop without error logs, delivered=%q errs=%d", delivered, startupErrs)
		}
		mu.Unlock()

		var (
			transientMu    sync.Mutex
			transientCalls int
		)
		transientSync := NewBrowserModeSync(
			func(_ context.Context, _ Mode) error {
				transientMu.Lock()
				defer transientMu.Unlock()
				transientCalls++
				if transientCalls < 5 {
					return errors.New("connection refused")
				}
				return nil
			},
			nil, nil,
			[]time.Duration{5 * time.Millisecond, 5 * time.Millisecond},
		)
		transientSync.Apply(ModeCloud)
		deadline = time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			transientMu.Lock()
			n := transientCalls
			transientMu.Unlock()
			if n >= 5 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		transientMu.Lock()
		if transientCalls < 5 {
			transientMu.Unlock()
			t.Fatalf("expected non-secret transient error to keep retrying past delay table, got %d calls", transientCalls)
		}
		transientMu.Unlock()
	})
}

func TestDenylistEdgeCasesAndDNSRebinding(t *testing.T) {
	for _, tc := range []struct {
		addr, want string
	}{
		{"100.64.0.1", "carrier-grade NAT"},
		{"224.0.0.1", "multicast"},
		{"255.255.255.255", "reserved"},
		{"fe80::1%en0", "link-local"},
		{"64:ff9b::10.0.0.1", "private"},
		{"::127.0.0.1", "IPv4-compatible"},
		{"64:ff9b:1::808:808", "local-use NAT64"},
		{"2002:c0a8:101::1", "private"},
	} {
		if got := ForbiddenAddressReason(tc.addr); got != tc.want {
			t.Fatalf("ForbiddenAddressReason(%q) = %q, want %q", tc.addr, got, tc.want)
		}
	}
	for _, okAddr := range []string{"172.32.0.1", "100.128.0.1", "::ffff:8.8.8.8", "64:ff9b::8.8.8.8", "2002:808:808::1"} {
		if got := ForbiddenAddressReason(okAddr); got != "" {
			t.Fatalf("ForbiddenAddressReason(%q) = %q, want empty", okAddr, got)
		}
	}

	rebind := ResolveEgressTarget(context.Background(), "rebinder.example", func(context.Context, string) ([]AddressRecord, error) {
		return []AddressRecord{
			{Address: "34.160.111.145", Family: 4},
			{Address: "10.0.0.8", Family: 4},
		}, nil
	}, nil, true)
	if rebind.Allowed || rebind.Reason != "resolves to a private address" {
		t.Fatalf("DNS rebinding result = %+v, want refused private", rebind)
	}
}
