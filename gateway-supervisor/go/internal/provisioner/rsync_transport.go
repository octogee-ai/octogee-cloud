package provisioner

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

const (
	migrationTransferTimeout = 330 * time.Second
	migrationServerName      = "octogee-migration"
	rsyncBin                 = "/usr/bin/rsync"
	rsyncFilesVanished       = 24
)

type transferCredentials struct{ user, key string }

func (c transferCredentials) valid() bool {
	return rsyncCredentialRe.MatchString(c.user) && rsyncCredentialRe.MatchString(c.key)
}

type transferListener struct {
	cert        string
	addr        netip.AddrPort
	done        chan struct{}
	contacted   atomic.Bool
	cancel      context.CancelFunc
	ctx         context.Context
	source      netip.Addr
	credentials transferCredentials
	config      string
	stopWatch   func() bool
	once        sync.Once
	err         error
}

func (l *transferListener) finish(err error) {
	l.once.Do(func() {
		l.err = err
		l.cancel()
		close(l.done)
	})
}

func (l *transferListener) stop() {
	l.cancel()
	<-l.done
}

type transferMux struct {
	mu             sync.Mutex
	addr           netip.AddrPort
	server         *net.TCPListener
	tlsConfig      *tls.Config
	certPEM        string
	serverGreeting string
	serverProto    int
	serverDigests  []string
	sessions       map[*transferListener]struct{}
	onEmpty        func()
	closed         bool
}

var (
	rsyncGreetingProbe = (&rsyncGreetingCache{probe: probeLocalRsyncGreeting}).get
	rsyncReceiverFn    = runAuthenticatedReceiver
)

func newTransferMux(bind netip.AddrPort, onEmpty func()) (*transferMux, error) {
	if _, err := exec.LookPath(rsyncBin); err != nil {
		return nil, err
	}
	greeting, proto, digests, err := rsyncGreetingProbe()
	if err != nil {
		return nil, err
	}
	cert, public, err := migrationCertificate()
	if err != nil {
		return nil, err
	}
	server, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(bind))
	if err != nil {
		return nil, err
	}
	mux := &transferMux{
		addr:           server.Addr().(*net.TCPAddr).AddrPort(),
		server:         server,
		tlsConfig:      &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13},
		certPEM:        public,
		serverGreeting: greeting,
		serverProto:    proto,
		serverDigests:  digests,
		sessions:       make(map[*transferListener]struct{}),
		onEmpty:        onEmpty,
	}
	go mux.acceptLoop()
	return mux, nil
}

func (mux *transferMux) addSession(l *transferListener) bool {
	mux.mu.Lock()
	if mux.closed {
		mux.mu.Unlock()
		return false
	}
	l.cert = mux.certPEM
	l.addr = mux.addr
	l.stopWatch = context.AfterFunc(l.ctx, func() {
		if mux.removeSession(l) {
			l.finish(l.ctx.Err())
		}
	})
	mux.sessions[l] = struct{}{}
	mux.mu.Unlock()
	return true
}

func (mux *transferMux) removeSession(l *transferListener) bool {
	mux.mu.Lock()
	if _, ok := mux.sessions[l]; !ok {
		mux.mu.Unlock()
		return false
	}
	delete(mux.sessions, l)
	callEmpty := false
	if len(mux.sessions) == 0 && !mux.closed {
		mux.closed = true
		_ = mux.server.Close()
		callEmpty = true
	}
	mux.mu.Unlock()
	if callEmpty && mux.onEmpty != nil {
		mux.onEmpty()
	}
	return true
}

func (mux *transferMux) hasMatchingSource(peer netip.Addr) bool {
	mux.mu.Lock()
	defer mux.mu.Unlock()
	for s := range mux.sessions {
		if !s.source.IsValid() || s.source.Unmap() == peer.Unmap() {
			return true
		}
	}
	return false
}

func (mux *transferMux) claimSession(peer netip.Addr, user, algo, challenge, digest string) *transferListener {
	mux.mu.Lock()
	var matched *transferListener
	for s := range mux.sessions {
		if s.source.IsValid() && s.source.Unmap() != peer.Unmap() {
			continue
		}
		if s.credentials.user != user {
			continue
		}
		expected, ok := rsyncAuthDigest(algo, s.credentials.key, challenge)
		if !ok {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(expected), []byte(digest)) == 1 {
			matched = s
			break
		}
	}
	callEmpty := false
	if matched != nil {
		matched.contacted.Store(true)
		delete(mux.sessions, matched)
		if len(mux.sessions) == 0 && !mux.closed {
			mux.closed = true
			_ = mux.server.Close()
			callEmpty = true
		}
	}
	mux.mu.Unlock()
	if callEmpty && mux.onEmpty != nil {
		mux.onEmpty()
	}
	return matched
}

func (mux *transferMux) failSoleSession(peer netip.Addr, cause error) {
	mux.mu.Lock()
	var sole *transferListener
	if len(mux.sessions) == 1 {
		for s := range mux.sessions {
			if !s.source.IsValid() || s.source.Unmap() == peer.Unmap() {
				sole = s
			}
		}
	}
	callEmpty := false
	if sole != nil {
		sole.contacted.Store(true)
		delete(mux.sessions, sole)
		if !mux.closed {
			mux.closed = true
			_ = mux.server.Close()
			callEmpty = true
		}
	}
	mux.mu.Unlock()
	if callEmpty && mux.onEmpty != nil {
		mux.onEmpty()
	}
	if sole != nil {
		if sole.stopWatch != nil {
			sole.stopWatch()
		}
		sole.finish(cause)
	}
}

func (mux *transferMux) acceptLoop() {
	for {
		raw, err := mux.server.AcceptTCP()
		if err != nil {
			return
		}
		go mux.handleConn(raw)
	}
}

func (mux *transferMux) handleConn(raw *net.TCPConn) {
	peer := raw.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap()
	if !mux.hasMatchingSource(peer) {
		_ = raw.Close()
		return
	}
	conn := tls.Server(raw, mux.tlsConfig)
	handshakeCtx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	err := conn.HandshakeContext(handshakeCtx)
	cancel()
	if err != nil {
		_ = raw.Close()
		return
	}
	_ = conn.SetDeadline(time.Now().Add(8 * time.Second))
	if _, err := io.WriteString(conn, mux.serverGreeting); err != nil {
		_ = conn.Close()
		mux.failSoleSession(peer, err)
		return
	}
	br := bufio.NewReader(conn)
	clientGreet, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		mux.failSoleSession(peer, err)
		return
	}
	clientProto, clientDigests, ok := parseRsyncGreeting(clientGreet)
	if !ok {
		_ = conn.Close()
		mux.failSoleSession(peer, errors.New("invalid rsync client greeting"))
		return
	}
	moduleLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		mux.failSoleSession(peer, err)
		return
	}
	if strings.TrimRight(moduleLine, "\r\n") != "state" {
		_, _ = io.WriteString(conn, "@ERROR: Unknown module\n")
		_ = conn.Close()
		return
	}
	algo := chooseRsyncAuthAlgo(mux.serverProto, mux.serverDigests, clientProto, clientDigests)
	if algo == "" {
		_, _ = io.WriteString(conn, "@ERROR: auth failed on module state\n")
		_ = conn.Close()
		return
	}
	challenge, err := randomRsyncChallenge()
	if err != nil {
		_ = conn.Close()
		return
	}
	if _, err := io.WriteString(conn, rsyncGreetingPrefix+"AUTHREQD "+challenge+"\n"); err != nil {
		_ = conn.Close()
		mux.failSoleSession(peer, err)
		return
	}
	authLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		mux.failSoleSession(peer, err)
		return
	}
	user, digest, hasSep := strings.Cut(strings.TrimRight(authLine, "\r\n"), " ")
	if !hasSep || user == "" || digest == "" {
		_, _ = io.WriteString(conn, "@ERROR: auth failed on module state\n")
		_ = conn.Close()
		return
	}
	session := mux.claimSession(peer, user, algo, challenge, digest)
	if session == nil {
		_, _ = io.WriteString(conn, "@ERROR: auth failed on module state\n")
		_ = conn.Close()
		return
	}
	if session.stopWatch != nil {
		session.stopWatch()
	}
	_ = conn.SetDeadline(time.Time{})
	defer conn.Close()
	session.finish(rsyncReceiverFn(session.ctx, conn, br, strings.TrimRight(clientGreet, "\r\n"), session.config))
}

func migrationCertificate() (tls.Certificate, string, error) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	now := time.Now()
	tmpl := x509.Certificate{
		SerialNumber: big.NewInt(now.UnixNano()), Subject: pkix.Name{CommonName: migrationServerName},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(24 * time.Hour), DNSNames: []string{migrationServerName},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &priv.PublicKey, priv)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})), nil
}

func prepareSessionConfig(tmp, stage string, credentials transferCredentials) (string, error) {
	if !credentials.valid() || !filepath.IsAbs(tmp) || !filepath.IsAbs(stage) || strings.ContainsAny(tmp+stage, "\x00\r\n") {
		return "", errors.New("invalid transfer parameters")
	}
	config := filepath.Join(tmp, "rsyncd.conf")
	conf := strings.Join([]string{
		"use chroot = no", "munge symlinks = yes", "reverse lookup = no",
		"max connections = 1", "lock file = " + filepath.Join(tmp, "rsyncd.lock"),
		"[state]", "path = " + stage, "read only = false", "write only = true", "list = false",
		"hosts allow = 127.0.0.1", "",
	}, "\n")
	if err := os.WriteFile(config, []byte(conf), 0600); err != nil {
		return "", err
	}
	return config, nil
}

func newTransferListener(config string, source netip.Addr, credentials transferCredentials) *transferListener {
	ctx, cancel := context.WithTimeout(context.Background(), migrationTransferTimeout)
	return &transferListener{
		done:        make(chan struct{}),
		cancel:      cancel,
		ctx:         ctx,
		source:      source,
		credentials: credentials,
		config:      config,
	}
}

func openTransfer(tmp, stage string, bind netip.AddrPort, source netip.Addr, credentials transferCredentials) (*transferListener, error) {
	if !bind.IsValid() {
		return nil, errors.New("invalid transfer parameters")
	}
	config, err := prepareSessionConfig(tmp, stage, credentials)
	if err != nil {
		return nil, err
	}
	mux, err := newTransferMux(bind, nil)
	if err != nil {
		return nil, err
	}
	l := newTransferListener(config, source, credentials)
	if !mux.addSession(l) {
		return nil, errors.New("transfer listener unavailable")
	}
	return l, nil
}

func rsyncSocketPair() (*net.TCPConn, *os.File, error) {
	loop, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, nil, err
	}
	defer loop.Close()
	local, err := net.DialTCP("tcp4", nil, loop.Addr().(*net.TCPAddr))
	if err != nil {
		return nil, nil, err
	}
	remote, err := loop.AcceptTCP()
	if err != nil {
		_ = local.Close()
		return nil, nil, err
	}
	defer remote.Close()
	if remote.RemoteAddr().String() != local.LocalAddr().String() {
		_ = local.Close()
		return nil, nil, errors.New("unexpected receive peer")
	}
	file, err := remote.File()
	if err != nil {
		_ = local.Close()
		return nil, nil, err
	}
	return local, file, nil
}

func rsyncCommand(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, rsyncBin, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 3 * time.Second
	return cmd
}

func runAuthenticatedReceiver(ctx context.Context, conn *tls.Conn, clientBR *bufio.Reader, clientGreet, config string) error {
	local, file, err := rsyncSocketPair()
	if err != nil {
		return err
	}
	defer local.Close()
	cmd := rsyncCommand(ctx, "--daemon", "--no-detach", "--config="+config)
	cmd.Stdin = file
	cmd.Stdout = file
	err = cmd.Start()
	_ = file.Close()
	if err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = conn.NetConn().Close(); _ = local.Close() })
	defer stop()

	localBR := bufio.NewReader(local)
	if _, err := localBR.ReadString('\n'); err != nil {
		_ = local.Close()
		return errors.Join(err, cmd.Wait())
	}
	if _, err := io.WriteString(local, clientGreet+"\nstate\n"); err != nil {
		_ = local.Close()
		return errors.Join(err, cmd.Wait())
	}
	okLine, err := localBR.ReadString('\n')
	if err != nil || strings.TrimRight(okLine, "\r\n") != rsyncGreetingPrefix+"OK" {
		_ = local.Close()
		if err == nil {
			err = errors.New("local rsync daemon refused module")
		}
		return errors.Join(err, cmd.Wait())
	}
	if _, err := io.WriteString(conn, rsyncGreetingPrefix+"OK\n"); err != nil {
		_ = local.Close()
		return errors.Join(err, cmd.Wait())
	}

	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(local, clientBR)
		_ = local.CloseWrite()
	}()
	_, sendErr := io.Copy(conn, localBR)
	_ = conn.Close()
	_ = local.Close()
	<-copied
	if sendErr != nil {
		return errors.Join(sendErr, cmd.Wait())
	}
	return cmd.Wait()
}

var transferHost = regexp.MustCompile("^[A-Za-z0-9.-]{1,253}$")
var transferScratch = regexp.MustCompile("^/[A-Za-z0-9_./-]+$")

type transferDestination struct {
	host        string
	port        int
	cert        string
	credentials transferCredentials
}

func (d transferDestination) valid() bool {
	if !d.credentials.valid() || d.port < 1 || d.port > 65535 || !transferHost.MatchString(d.host) && net.ParseIP(d.host) == nil || len(d.cert) > 8192 || !certPemBlockRe.MatchString(d.cert) {
		return false
	}
	block, rest := pem.Decode([]byte(d.cert))
	if block == nil || len(rest) > 0 {
		return false
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	return err == nil && cert.VerifyHostname(migrationServerName) == nil
}

func (d transferDestination) push(ctx context.Context, mode string, sources []sourcetransferstage.TransferSource) error {
	if !d.valid() || len(sources) == 0 {
		return errors.New("invalid transfer")
	}
	scratch, err := os.MkdirTemp("", "migration-rsync-push-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(scratch)
	if !transferScratch.MatchString(scratch) {
		return errors.New("invalid scratch path")
	}
	pass := filepath.Join(scratch, "rsync.pass")
	cert := filepath.Join(scratch, "target.crt")
	if err = os.WriteFile(pass, []byte(d.credentials.key+"\n"), 0600); err != nil {
		return err
	}
	if err = os.WriteFile(cert, []byte(d.cert), 0600); err != nil {
		return err
	}
	root, list, rules, err := sourcetransferstage.NativeRsyncList(sources)
	if err != nil {
		return err
	}
	filter := filepath.Join(scratch, "rsync.rules")
	if err := os.WriteFile(filter, []byte(rules), 0600); err != nil {
		return err
	}
	args := sourcetransferstage.RsyncTransferOptions(mode)
	args = append(args, "--recursive", "--from0", "--files-from=-", "--filter=merge "+filter, "--password-file", pass, "--", "./", "rsync://localhost/state/")
	ctx, cancel := context.WithTimeout(ctx, migrationTransferTimeout)
	defer cancel()
	cmd := rsyncCommand(ctx, args...)
	cmd.Stdin = strings.NewReader(list)
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "USER=" + d.credentials.user, "LOGNAME=" + d.credentials.user, "RSYNC_CONNECT_PROG=" + sourcetransferstage.RsyncTLSConnectProgram(cert, d.host, d.port)}
	err = cmd.Run()
	if mode == "pre" && filesVanished(err) {
		return nil
	}
	return err
}

// Rsync reports this code only when everything else was copied. The owner still
// works during a pre-copy, and the final copy settles what changed.
func filesVanished(err error) bool {
	exit, ok := err.(*exec.ExitError)
	return ok && exit.ExitCode() == rsyncFilesVanished
}

func transferBind(local net.Addr, port string) (netip.AddrPort, error) {
	addr := netip.MustParseAddr("127.0.0.1")
	if tcp, ok := local.(*net.TCPAddr); ok && !tcp.IP.IsUnspecified() {
		addr = tcp.AddrPort().Addr().Unmap()
	}
	p := uint64(DefaultRsyncPort)
	if port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return netip.AddrPort{}, errors.New("invalid migration port")
		}
		p = n
	}
	return netip.AddrPortFrom(addr, uint16(p)), nil
}
