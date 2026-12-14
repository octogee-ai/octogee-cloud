package provisioner

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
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
	"sync/atomic"
	"syscall"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/sourcetransferstage"
)

const (
	migrationTransferTimeout = 330 * time.Second
	migrationServerName      = "octogee-migration"
	rsyncBin                 = "/usr/bin/rsync"
)

type transferCredentials struct{ user, key string }

func (c transferCredentials) valid() bool {
	return rsyncCredentialRe.MatchString(c.user) && rsyncCredentialRe.MatchString(c.key)
}

type transferListener struct {
	cert      string
	addr      netip.AddrPort
	done      chan struct{}
	contacted atomic.Bool
	cancel    context.CancelFunc
	err       error // published by closing done
}

func (l *transferListener) stop() {
	l.cancel()
	<-l.done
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

func openTransfer(tmp, stage string, bind netip.AddrPort, source netip.Addr, credentials transferCredentials) (*transferListener, error) {
	if !credentials.valid() || !bind.IsValid() || !filepath.IsAbs(tmp) || !filepath.IsAbs(stage) || strings.ContainsAny(tmp+stage, "\x00\r\n") {
		return nil, errors.New("invalid transfer parameters")
	}
	if _, err := exec.LookPath(rsyncBin); err != nil {
		return nil, err
	}
	cert, public, err := migrationCertificate()
	if err != nil {
		return nil, err
	}
	secrets := filepath.Join(tmp, "rsyncd.secrets")
	config := filepath.Join(tmp, "rsyncd.conf")
	if err := os.WriteFile(secrets, []byte(credentials.user+":"+credentials.key+"\n"), 0600); err != nil {
		return nil, err
	}
	// Each TLS connection uses rsync's inetd mode. The child only sees a
	// connected loopback socket, never a public, unencrypted daemon port.
	conf := strings.Join([]string{
		"use chroot = no", "munge symlinks = yes", "reverse lookup = no",
		"max connections = 1", "lock file = " + filepath.Join(tmp, "rsyncd.lock"),
		"[state]", "path = " + stage, "read only = false", "write only = true", "list = false",
		"auth users = " + credentials.user, "secrets file = " + secrets, "hosts allow = 127.0.0.1", "",
	}, "\n")
	if err := os.WriteFile(config, []byte(conf), 0600); err != nil {
		return nil, err
	}
	server, err := net.ListenTCP("tcp", net.TCPAddrFromAddrPort(bind))
	if err != nil {
		return nil, err
	}
	// Prepare is an independent RPC. Abort, timeout, or an owned finish ends
	// the listener, never the normal close of the prepare request.
	ctx, cancel := context.WithTimeout(context.Background(), migrationTransferTimeout)
	l := &transferListener{cert: public, addr: server.Addr().(*net.TCPAddr).AddrPort(), cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(l.done)
		defer cancel()
		defer server.Close()
		configTLS := &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}
		l.err = l.receiveTransfer(ctx, server, configTLS, source, config)
	}()
	return l, nil
}

func (l *transferListener) receiveTransfer(ctx context.Context, listener *net.TCPListener, configTLS *tls.Config, source netip.Addr, config string) error {
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	for {
		raw, err := listener.AcceptTCP()
		if err != nil {
			return err
		}
		if source.IsValid() && raw.RemoteAddr().(*net.TCPAddr).AddrPort().Addr().Unmap() != source.Unmap() {
			_ = raw.Close()
			continue
		}
		l.contacted.Store(true)
		conn := tls.Server(raw, configTLS)
		handshake, cancel := context.WithTimeout(ctx, 8*time.Second)
		err = conn.HandshakeContext(handshake)
		cancel()
		if err != nil {
			_ = raw.Close()
			continue
		}
		_ = listener.Close()
		defer conn.Close()
		return runReceiver(ctx, conn, config)
	}
}

// Accept a private socket pair with TCP peer metadata for rsync's host check.
// Reject a foreign connection racing the ephemeral loopback socket.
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

func runReceiver(ctx context.Context, conn *tls.Conn, config string) error {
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
	copied := make(chan struct{})
	go func() {
		defer close(copied)
		_, _ = io.Copy(local, conn)
		_ = local.CloseWrite()
	}()
	_, sendErr := io.Copy(conn, local)
	_ = conn.Close()
	_ = local.Close()
	<-copied
	return errors.Join(sendErr, cmd.Wait())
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
	// RSYNC_CONNECT_PROG is a command string. Only literal TLS options and
	// strictly validated generated paths, host and port are allowed.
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
	// The TLS connector owns the actual peer address. Use a fixed module URL
	// and let rsync read the validated daemon username from its environment.
	args := sourcetransferstage.RsyncTransferOptions(mode)
	args = append(args, "--recursive", "--from0", "--files-from=-", "--filter=merge "+filter, "--password-file", pass, "--", "./", "rsync://localhost/state/")
	ctx, cancel := context.WithTimeout(ctx, migrationTransferTimeout)
	defer cancel()
	cmd := rsyncCommand(ctx, args...)
	cmd.Stdin = strings.NewReader(list)
	cmd.Dir = root
	cmd.Env = []string{"PATH=/usr/bin:/bin", "USER=" + d.credentials.user, "LOGNAME=" + d.credentials.user, "RSYNC_CONNECT_PROG=" + sourcetransferstage.RsyncTLSConnectProgram(cert, d.host, d.port)}
	return cmd.Run()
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
