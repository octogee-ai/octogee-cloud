package egress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/auth"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	DefaultSocksHost = "127.0.0.1"
	DefaultSocksPort = 1080

	DataChunkBytes       = 64 * 1024
	MaxFrameBytes        = DataChunkBytes + 5
	HostMaxLength        = 255
	CloseNotSelected     = 4001
	CloseReplaced        = 4002
	wsTryAgainLater      = 1013
	maxHandshakeBytes    = 1024
	socksVersion         = 0x05
	methodNoAuth         = 0x00
	methodUnacceptable   = 0xff
	cmdConnect           = 0x01
	atypIPv4             = 0x01
	atypDomain           = 0x03
	atypIPv6             = 0x04
	nat64DiscoveryName   = "ipv4only.arpa"
	nat64UOctet          = 8
	ControlSecretHeader  = "x-octogee-control-secret"
	DefaultControlSecret = "/var/run/secrets/octogee-desktop-control/secret"
	BrokerEgressPath     = "/internal/fleet/computer-egress"
)

type Mode string

const (
	ModeCloud   Mode = "cloud"
	ModeDesktop Mode = "desktop"
)

func IsValidMode(m string) bool {
	return m == string(ModeCloud) || m == string(ModeDesktop)
}

type VmEgressState struct {
	Mode      Mode  `json:"mode"`
	UpdatedAt int64 `json:"updatedAt"`
}

type SocksReply byte

const (
	ReplySucceeded               SocksReply = 0x00
	ReplyGeneralFailure          SocksReply = 0x01
	ReplyNotAllowedByRuleset     SocksReply = 0x02
	ReplyNetworkUnreachable      SocksReply = 0x03
	ReplyHostUnreachable         SocksReply = 0x04
	ReplyConnectionRefused       SocksReply = 0x05
	ReplyTTLExpired              SocksReply = 0x06
	ReplyCommandNotSupported     SocksReply = 0x07
	ReplyAddressTypeNotSupported SocksReply = 0x08
)

func isSocksReply(b byte) bool {
	return b <= byte(ReplyAddressTypeNotSupported)
}

type FrameType byte

const (
	FrameOpen    FrameType = 1
	FrameOpened  FrameType = 2
	FrameRefused FrameType = 3
	FrameData    FrameType = 4
	FrameClose   FrameType = 5
	FrameReset   FrameType = 6
	FramePause   FrameType = 7
	FrameResume  FrameType = 8
)

type Frame struct {
	Type    FrameType
	ID      uint32
	Host    string
	Port    uint16
	Reason  SocksReply
	Message string
	Data    []byte
}

type ProtocolError struct {
	Message string
}

func (e *ProtocolError) Error() string {
	return e.Message
}

var printableHostRe = regexp.MustCompile(`^[\x21-\x7e]+$`)

func IsValidHost(host string) bool {
	return len(host) >= 1 && len(host) <= HostMaxLength && printableHostRe.MatchString(host)
}

func IsValidPort(port int) bool {
	return port >= 1 && port <= 65535
}

func EncodeFrame(f Frame) ([]byte, error) {
	switch f.Type {
	case FrameOpen:
		if !IsValidHost(f.Host) || !IsValidPort(int(f.Port)) {
			return nil, &ProtocolError{Message: "invalid open target"}
		}
		out := make([]byte, 5+2+len(f.Host))
		out[0] = byte(FrameOpen)
		binary.BigEndian.PutUint32(out[1:5], f.ID)
		binary.BigEndian.PutUint16(out[5:7], f.Port)
		copy(out[7:], f.Host)
		return out, nil
	case FrameRefused:
		if !isSocksReply(byte(f.Reason)) {
			return nil, &ProtocolError{Message: "invalid refusal reason"}
		}
		msg := jstext.Truncate(f.Message, 200)
		out := make([]byte, 5+1+len(msg))
		out[0] = byte(FrameRefused)
		binary.BigEndian.PutUint32(out[1:5], f.ID)
		out[5] = byte(f.Reason)
		copy(out[6:], msg)
		return out, nil
	case FrameData:
		if len(f.Data) > DataChunkBytes {
			return nil, &ProtocolError{Message: "data frame too large"}
		}
		out := make([]byte, 5+len(f.Data))
		out[0] = byte(FrameData)
		binary.BigEndian.PutUint32(out[1:5], f.ID)
		copy(out[5:], f.Data)
		return out, nil
	case FrameOpened, FrameClose, FrameReset, FramePause, FrameResume:
		out := make([]byte, 5)
		out[0] = byte(f.Type)
		binary.BigEndian.PutUint32(out[1:5], f.ID)
		return out, nil
	default:
		return nil, &ProtocolError{Message: fmt.Sprintf("unknown frame type %d", f.Type)}
	}
}

func DecodeFrame(input []byte) (Frame, error) {
	if len(input) < 5 || len(input) > MaxFrameBytes {
		return Frame{}, &ProtocolError{Message: "frame length out of range"}
	}
	ft := FrameType(input[0])
	id := binary.BigEndian.Uint32(input[1:5])
	payload := input[5:]
	switch ft {
	case FrameOpen:
		if len(payload) < 3 {
			return Frame{}, &ProtocolError{Message: "open frame truncated"}
		}
		port := binary.BigEndian.Uint16(payload[0:2])
		hostBytes := payload[2:]
		if !utf8.Valid(hostBytes) {
			return Frame{}, &ProtocolError{Message: "open host is not utf-8"}
		}
		host := string(hostBytes)
		if !IsValidHost(host) || !IsValidPort(int(port)) {
			return Frame{}, &ProtocolError{Message: "invalid open target"}
		}
		return Frame{Type: FrameOpen, ID: id, Host: host, Port: port}, nil
	case FrameRefused:
		if len(payload) < 1 || !isSocksReply(payload[0]) {
			return Frame{}, &ProtocolError{Message: "invalid refusal reason"}
		}
		msgBytes := payload[1:]
		if !utf8.Valid(msgBytes) {
			return Frame{}, &ProtocolError{Message: "refusal message is not utf-8"}
		}
		return Frame{Type: FrameRefused, ID: id, Reason: SocksReply(payload[0]), Message: string(msgBytes)}, nil
	case FrameData:
		copied := make([]byte, len(payload))
		copy(copied, payload)
		return Frame{Type: FrameData, ID: id, Data: copied}, nil
	case FrameOpened, FrameClose, FrameReset, FramePause, FrameResume:
		if len(payload) != 0 {
			return Frame{}, &ProtocolError{Message: fmt.Sprintf("frame type %d carries a payload", ft)}
		}
		return Frame{Type: ft, ID: id}, nil
	default:
		return Frame{}, &ProtocolError{Message: fmt.Sprintf("unknown frame type %d", input[0])}
	}
}

type VettedAddress struct {
	Address string
	Family  int
}

type EgressTarget struct {
	Allowed   bool
	Addresses []VettedAddress
	Reason    string
}

type AddressRecord struct {
	Address string
	Family  int
}

type AddressLookup func(ctx context.Context, host string) ([]AddressRecord, error)

func SystemLookup(ctx context.Context, host string) ([]AddressRecord, error) {
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return nil, err
	}
	out := make([]AddressRecord, 0, len(ips))
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip.IP)
		if !ok {
			continue
		}
		if ip.Zone != "" {
			addr = addr.WithZone(ip.Zone)
		}
		fam := 6
		if addr.Is4() {
			fam = 4
		}
		out = append(out, AddressRecord{Address: addr.String(), Family: fam})
	}
	return out, nil
}

type v4Block struct {
	prefix netip.Prefix
	reason string
}

var forbiddenV4Blocks = []v4Block{
	{prefix: netip.MustParsePrefix("0.0.0.0/8"), reason: "this network"},
	{prefix: netip.MustParsePrefix("10.0.0.0/8"), reason: "private"},
	{prefix: netip.MustParsePrefix("100.64.0.0/10"), reason: "carrier-grade NAT"},
	{prefix: netip.MustParsePrefix("127.0.0.0/8"), reason: "loopback"},
	{prefix: netip.MustParsePrefix("169.254.0.0/16"), reason: "link-local"},
	{prefix: netip.MustParsePrefix("172.16.0.0/12"), reason: "private"},
	{prefix: netip.MustParsePrefix("192.0.0.0/24"), reason: "IETF protocol assignments"},
	{prefix: netip.MustParsePrefix("192.168.0.0/16"), reason: "private"},
	{prefix: netip.MustParsePrefix("198.18.0.0/15"), reason: "benchmarking"},
	{prefix: netip.MustParsePrefix("224.0.0.0/4"), reason: "multicast"},
	{prefix: netip.MustParsePrefix("240.0.0.0/4"), reason: "reserved"},
}

var (
	forbiddenHosts        = map[string]bool{"localhost": true, "localhost.": true, "metadata": true, "metadata.google.internal": true}
	forbiddenHostSuffixes = []string{".localhost", ".local", ".internal", ".home.arpa", ".lan"}
)

func ForbiddenIPv4Reason(address string) string {
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is4() {
		return ""
	}
	for _, b := range forbiddenV4Blocks {
		if b.prefix.Contains(addr) {
			return b.reason
		}
	}
	return ""
}

func expandIPv6Groups(address string) ([8]uint16, bool) {
	var groups [8]uint16
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is6() {
		return groups, false
	}
	raw := addr.As16()
	for i := 0; i < 8; i++ {
		groups[i] = uint16(raw[i*2])<<8 | uint16(raw[i*2+1])
	}
	return groups, true
}

func embeddedV4String(high, low uint16) string {
	return fmt.Sprintf("%d.%d.%d.%d", high>>8, high&0xff, low>>8, low&0xff)
}

func ForbiddenIPv6Reason(address string) string {
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is6() {
		return ""
	}
	groups, ok := expandIPv6Groups(address)
	if !ok {
		return "unparseable IPv6"
	}
	allZero := groups == [8]uint16{}
	if allZero {
		return "unspecified"
	}
	if groups[0] == 0 && groups[1] == 0 && groups[2] == 0 && groups[3] == 0 && groups[4] == 0 && groups[5] == 0xffff {
		return ForbiddenIPv4Reason(embeddedV4String(groups[6], groups[7]))
	}
	if groups[0] == 0x64 && groups[1] == 0xff9b && groups[2] == 0 && groups[3] == 0 && groups[4] == 0 && groups[5] == 0 {
		return ForbiddenIPv4Reason(embeddedV4String(groups[6], groups[7]))
	}
	if groups[0] == 0x2002 {
		return ForbiddenIPv4Reason(embeddedV4String(groups[1], groups[2]))
	}
	if groups[0] == 0x64 && groups[1] == 0xff9b && groups[2] == 1 {
		return "local-use NAT64"
	}
	if groups[0] == 0 && groups[1] == 0 && groups[2] == 0 && groups[3] == 0 && groups[4] == 0 && groups[5] == 0 && groups[6] == 0 && groups[7] == 1 {
		return "loopback"
	}
	if groups[0] == 0 && groups[1] == 0 && groups[2] == 0 && groups[3] == 0 && groups[4] == 0 && groups[5] == 0 {
		return "IPv4-compatible"
	}
	if (groups[0] & 0xfe00) == 0xfc00 {
		return "unique local"
	}
	if (groups[0] & 0xffc0) == 0xfe80 {
		return "link-local"
	}
	if (groups[0] & 0xffc0) == 0xfec0 {
		return "site-local"
	}
	if (groups[0] & 0xff00) == 0xff00 {
		return "multicast"
	}
	if groups[0] == 0x2001 && groups[1] == 0x0db8 {
		return "documentation"
	}
	return ""
}

func ForbiddenAddressReason(address string) string {
	if r := ForbiddenIPv4Reason(address); r != "" {
		return r
	}
	return ForbiddenIPv6Reason(address)
}

func ForbiddenHostnameReason(host string) string {
	name := strings.TrimSuffix(strings.ToLower(host), ".")
	if forbiddenHosts[name] {
		return "local name"
	}
	for _, s := range forbiddenHostSuffixes {
		if strings.HasSuffix(name, s) {
			return "local name"
		}
	}
	return ""
}

type Nat64Prefix struct {
	Bytes  []byte
	Length int
}

var nat64Layouts = []struct {
	length    int
	ipv4Bytes [4]int
}{
	{96, [4]int{12, 13, 14, 15}},
	{64, [4]int{9, 10, 11, 12}},
	{56, [4]int{7, 9, 10, 11}},
	{48, [4]int{6, 7, 9, 10}},
	{40, [4]int{5, 6, 7, 9}},
	{32, [4]int{4, 5, 6, 7}},
}

func isNat64WellKnownIPv4(s string) bool {
	return s == "192.0.0.170" || s == "192.0.0.171"
}

func embeddedNat64IPv4(b [16]byte, idx [4]int) string {
	return fmt.Sprintf("%d.%d.%d.%d", b[idx[0]], b[idx[1]], b[idx[2]], b[idx[3]])
}

func Nat64PrefixesFrom(addresses []string) []Nat64Prefix {
	var prefixes []Nat64Prefix
	for _, raw := range addresses {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is6() {
			continue
		}
		rawBytes := addr.As16()
		for _, layout := range nat64Layouts {
			if layout.length != 96 && rawBytes[nat64UOctet] != 0 {
				continue
			}
			if !isNat64WellKnownIPv4(embeddedNat64IPv4(rawBytes, layout.ipv4Bytes)) {
				continue
			}
			pBytes := make([]byte, layout.length/8)
			copy(pBytes, rawBytes[:layout.length/8])
			dup := false
			for _, existing := range prefixes {
				if existing.Length == layout.length && bytes.Equal(existing.Bytes, pBytes) {
					dup = true
					break
				}
			}
			if !dup {
				prefixes = append(prefixes, Nat64Prefix{Bytes: pBytes, Length: layout.length})
			}
			break
		}
	}
	return prefixes
}

func nat64TranslatedReason(address string, prefixes []Nat64Prefix) string {
	if len(prefixes) == 0 {
		return ""
	}
	addr, err := netip.ParseAddr(address)
	if err != nil || !addr.Is6() {
		return ""
	}
	rawBytes := addr.As16()
	for _, prefix := range prefixes {
		if !bytes.Equal(rawBytes[:len(prefix.Bytes)], prefix.Bytes) {
			continue
		}
		for _, layout := range nat64Layouts {
			if layout.length == prefix.Length {
				if r := ForbiddenIPv4Reason(embeddedNat64IPv4(rawBytes, layout.ipv4Bytes)); r != "" {
					return "NAT64-translated " + r
				}
			}
		}
	}
	return ""
}

type Nat64Discovery struct {
	mu             sync.Mutex
	lookup         AddressLookup
	now            func() time.Time
	refreshTTL     time.Duration
	failureRetry   time.Duration
	hasCached      bool
	cachedAt       time.Time
	failed         bool
	cachedPrefixes []Nat64Prefix
}

func NewNat64Discovery(lookup AddressLookup, now func() time.Time, refreshTTL, failureRetry time.Duration) *Nat64Discovery {
	if lookup == nil {
		lookup = SystemLookup
	}
	if now == nil {
		now = time.Now
	}
	if refreshTTL <= 0 {
		refreshTTL = 10 * time.Minute
	}
	if failureRetry <= 0 {
		failureRetry = 30 * time.Second
	}
	return &Nat64Discovery{
		lookup:       lookup,
		now:          now,
		refreshTTL:   refreshTTL,
		failureRetry: failureRetry,
	}
}

func (d *Nat64Discovery) Prefixes(ctx context.Context) ([]Nat64Prefix, bool) {
	d.mu.Lock()
	at := d.now()
	ttl := d.refreshTTL
	if d.failed {
		ttl = d.failureRetry
	}
	if d.hasCached && at.Sub(d.cachedAt) <= ttl {
		res := d.cachedPrefixes
		ok := !d.failed
		d.mu.Unlock()
		return res, ok
	}
	d.mu.Unlock()

	answers, err := d.lookup(ctx, nat64DiscoveryName)
	d.mu.Lock()
	defer d.mu.Unlock()
	d.hasCached = true
	d.cachedAt = at
	if err != nil {
		d.failed = true
		d.cachedPrefixes = nil
		return nil, false
	}
	v6 := make([]string, 0, len(answers))
	for _, ans := range answers {
		if ans.Family == 6 {
			v6 = append(v6, ans.Address)
		}
	}
	d.failed = false
	d.cachedPrefixes = Nat64PrefixesFrom(v6)
	return d.cachedPrefixes, true
}

func addressReason(address string, prefixes []Nat64Prefix) string {
	if r := ForbiddenAddressReason(address); r != "" {
		return r
	}
	return nat64TranslatedReason(address, prefixes)
}

func ResolveEgressTarget(ctx context.Context, host string, lookup AddressLookup, prefixes []Nat64Prefix, nat64Available bool) EgressTarget {
	if lookup == nil {
		lookup = SystemLookup
	}
	literal := strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if addr, err := netip.ParseAddr(literal); err == nil {
		if r := addressReason(literal, prefixes); r != "" {
			return EgressTarget{Allowed: false, Reason: r + " address"}
		}
		if !nat64Available && addr.Is6() {
			return EgressTarget{Allowed: false, Reason: "IPv6 address while NAT64 discovery is unavailable"}
		}
		fam := 6
		if addr.Is4() {
			fam = 4
		}
		return EgressTarget{Allowed: true, Addresses: []VettedAddress{{Address: literal, Family: fam}}}
	}
	if r := ForbiddenHostnameReason(host); r != "" {
		return EgressTarget{Allowed: false, Reason: r}
	}
	answers, err := lookup(ctx, host)
	if err != nil {
		return EgressTarget{Allowed: false, Reason: "unresolvable: " + lookupErrCode(err)}
	}
	if len(answers) == 0 {
		return EgressTarget{Allowed: false, Reason: "unresolvable: no addresses"}
	}
	for _, ans := range answers {
		if ans.Family != 4 && ans.Family != 6 {
			return EgressTarget{Allowed: false, Reason: "resolves to a unknown address"}
		}
		if r := addressReason(ans.Address, prefixes); r != "" {
			return EgressTarget{Allowed: false, Reason: "resolves to a " + r + " address"}
		}
	}
	usable := make([]VettedAddress, 0, len(answers))
	for _, ans := range answers {
		if !nat64Available && ans.Family == 6 {
			continue
		}
		usable = append(usable, VettedAddress{Address: ans.Address, Family: ans.Family})
	}
	if len(usable) == 0 {
		return EgressTarget{Allowed: false, Reason: "resolves only to IPv6 while NAT64 discovery is unavailable"}
	}
	return EgressTarget{Allowed: true, Addresses: usable}
}

func lookupErrCode(err error) string {
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return "ENOTFOUND"
	}
	return "lookup failed"
}

type DialError struct {
	Reply   SocksReply
	Message string
}

func (e *DialError) Error() string {
	return e.Message
}

type Dialer func(ctx context.Context, host string, port int) (net.Conn, error)

func NewDirectDialer(lookup AddressLookup) Dialer {
	if lookup == nil {
		lookup = SystemLookup
	}
	discovery := NewNat64Discovery(lookup, nil, 0, 0)
	return func(ctx context.Context, host string, port int) (net.Conn, error) {
		prefixes, available := discovery.Prefixes(ctx)
		if err := ctx.Err(); err != nil {
			return nil, &DialError{Reply: ReplyHostUnreachable, Message: "dial aborted"}
		}
		target := ResolveEgressTarget(ctx, host, lookup, prefixes, available)
		if err := ctx.Err(); err != nil {
			return nil, &DialError{Reply: ReplyHostUnreachable, Message: "dial aborted"}
		}
		if !target.Allowed {
			return nil, &DialError{Reply: ReplyNotAllowedByRuleset, Message: fmt.Sprintf("refused %s: %s", host, target.Reason)}
		}
		var lastErr error
		var d net.Dialer
		for _, vetted := range target.Addresses {
			addr := net.JoinHostPort(vetted.Address, fmt.Sprintf("%d", port))
			conn, err := d.DialContext(ctx, "tcp", addr)
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

func SocksReplyForError(err error) SocksReply {
	if err == nil {
		return ReplySucceeded
	}
	var dialErr *DialError
	if errors.As(err, &dialErr) {
		return dialErr.Reply
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return ReplyHostUnreachable
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return ReplyHostUnreachable
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) {
		if opErr.Timeout() {
			return ReplyHostUnreachable
		}
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return ReplyConnectionRefused
	}
	if errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ETIMEDOUT) {
		return ReplyHostUnreachable
	}
	if errors.Is(err, syscall.ENETUNREACH) {
		return ReplyNetworkUnreachable
	}
	return ReplyGeneralFailure
}

type Greeting struct {
	NoAuth bool
}

func ParseGreeting(buf []byte) (Greeting, int, int, error) {
	if len(buf) < 2 {
		return Greeting{}, 0, 1, nil
	}
	if buf[0] != socksVersion {
		return Greeting{}, 0, -1, errors.New("not socks5")
	}
	count := int(buf[1])
	if len(buf) < 2+count {
		return Greeting{}, 0, 1, nil
	}
	methods := buf[2 : 2+count]
	noAuth := bytes.IndexByte(methods, methodNoAuth) >= 0
	return Greeting{NoAuth: noAuth}, 2 + count, 0, nil
}

type ConnectRequest struct {
	Host string
	Port int
}

func ParseConnectRequest(buf []byte) (ConnectRequest, int, SocksReply, int, error) {
	if len(buf) < 4 {
		return ConnectRequest{}, 0, 0, 1, nil
	}
	if buf[0] != socksVersion {
		return ConnectRequest{}, 0, 0, -1, errors.New("not socks5")
	}
	if buf[1] != cmdConnect {
		return ConnectRequest{}, 0, ReplyCommandNotSupported, 2, nil
	}
	atyp := buf[3]
	var host string
	var end int
	switch atyp {
	case atypIPv4:
		end = 4 + 4
		if len(buf) < end+2 {
			return ConnectRequest{}, 0, 0, 1, nil
		}
		host = fmt.Sprintf("%d.%d.%d.%d", buf[4], buf[5], buf[6], buf[7])
	case atypIPv6:
		end = 4 + 16
		if len(buf) < end+2 {
			return ConnectRequest{}, 0, 0, 1, nil
		}
		var parts [8]string
		for i := 0; i < 8; i++ {
			v := binary.BigEndian.Uint16(buf[4+i*2 : 4+i*2+2])
			parts[i] = fmt.Sprintf("%x", v)
		}
		host = strings.Join(parts[:], ":")
	case atypDomain:
		if len(buf) < 5 {
			return ConnectRequest{}, 0, 0, 1, nil
		}
		length := int(buf[4])
		end = 5 + length
		if len(buf) < end+2 {
			return ConnectRequest{}, 0, 0, 1, nil
		}
		host = string(buf[5:end])
		if length == 0 || !printableHostRe.MatchString(host) {
			return ConnectRequest{}, 0, 0, -1, errors.New("invalid domain")
		}
	default:
		return ConnectRequest{}, 0, ReplyAddressTypeNotSupported, 2, nil
	}
	port := int(binary.BigEndian.Uint16(buf[end : end+2]))
	if port == 0 {
		return ConnectRequest{}, 0, 0, -1, errors.New("port zero")
	}
	return ConnectRequest{Host: host, Port: port}, end + 2, 0, 0, nil
}

func SocksReplyBytes(reply SocksReply) []byte {
	return []byte{socksVersion, byte(reply), 0x00, atypIPv4, 0, 0, 0, 0, 0, 0}
}

type Socks5Options struct {
	Dial             Dialer
	HandshakeTimeout time.Duration
	DialTimeout      time.Duration
	Log              func(msg string, meta map[string]any)
}

type Socks5Server struct {
	dial             Dialer
	handshakeTimeout time.Duration
	dialTimeout      time.Duration
	log              func(msg string, meta map[string]any)

	mu       sync.Mutex
	listener net.Listener
	clients  map[net.Conn]struct{}
	closed   bool
}

func NewSocks5Server(opts Socks5Options) *Socks5Server {
	hsTimeout := opts.HandshakeTimeout
	if hsTimeout <= 0 {
		hsTimeout = 10 * time.Second
	}
	dialTimeout := opts.DialTimeout
	if dialTimeout <= 0 {
		dialTimeout = 30 * time.Second
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	return &Socks5Server{
		dial:             opts.Dial,
		handshakeTimeout: hsTimeout,
		dialTimeout:      dialTimeout,
		log:              logFn,
		clients:          make(map[net.Conn]struct{}),
	}
}

func (s *Socks5Server) Listening() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listener != nil && !s.closed
}

func (s *Socks5Server) Addr() net.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listener == nil {
		return nil
	}
	return s.listener.Addr()
}

func (s *Socks5Server) TerminateRelays() int {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.clients))
	for c := range s.clients {
		conns = append(conns, c)
	}
	s.clients = make(map[net.Conn]struct{})
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	return len(conns)
}

func (s *Socks5Server) Close() error {
	s.mu.Lock()
	s.closed = true
	ln := s.listener
	s.listener = nil
	s.mu.Unlock()
	var err error
	if ln != nil {
		err = ln.Close()
	}
	s.TerminateRelays()
	return err
}

func (s *Socks5Server) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	s.listener = ln
	s.mu.Unlock()
	for {
		conn, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			s.listener = nil
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		go s.ServeConn(conn)
	}
}

func (s *Socks5Server) ServeConn(client net.Conn) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = client.Close()
		return
	}
	s.clients[client] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.clients, client)
		s.mu.Unlock()
		_ = client.Close()
	}()

	_ = client.SetDeadline(time.Now().Add(s.handshakeTimeout))
	buf := make([]byte, 0, 64)
	tmp := make([]byte, 512)
	reader := bufio.NewReader(client)

	for {
		n, err := reader.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) > maxHandshakeBytes {
				return
			}
			g, consumed, state, perr := ParseGreeting(buf)
			if perr != nil || state < 0 {
				return
			}
			if state == 0 {
				if !g.NoAuth {
					_, _ = client.Write([]byte{socksVersion, methodUnacceptable})
					return
				}
				if _, werr := client.Write([]byte{socksVersion, methodNoAuth}); werr != nil {
					return
				}
				buf = append([]byte(nil), buf[consumed:]...)
				break
			}
		}
		if err != nil {
			return
		}
	}

	var req ConnectRequest
	for {
		r, consumed, rep, state, perr := ParseConnectRequest(buf)
		if perr != nil || state < 0 {
			return
		}
		if state == 2 {
			_, _ = client.Write(SocksReplyBytes(rep))
			return
		}
		if state == 0 {
			req = r
			buf = append([]byte(nil), buf[consumed:]...)
			break
		}
		n, err := reader.Read(tmp)
		if n > 0 {
			buf = append(buf, tmp[:n]...)
			if len(buf) > maxHandshakeBytes {
				return
			}
		}
		if err != nil {
			return
		}
	}

	_ = client.SetDeadline(time.Time{})
	ctx, cancel := context.WithTimeout(context.Background(), s.dialTimeout)
	defer cancel()
	upstream, err := s.dial(ctx, req.Host, req.Port)
	if err != nil {
		s.log("egress dial refused", map[string]any{"host": req.Host, "port": req.Port, "error": err.Error()})
		_, _ = client.Write(SocksReplyBytes(SocksReplyForError(err)))
		return
	}
	defer upstream.Close()

	if _, werr := client.Write(SocksReplyBytes(ReplySucceeded)); werr != nil {
		return
	}
	if len(buf) > 0 {
		if _, werr := upstream.Write(buf); werr != nil {
			return
		}
	}
	if reader.Buffered() > 0 {
		buffered := make([]byte, reader.Buffered())
		if _, rerr := io.ReadFull(reader, buffered); rerr != nil {
			return
		}
		if _, werr := upstream.Write(buffered); werr != nil {
			return
		}
	}

	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, client)
		if cw, ok := upstream.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(client, upstream)
		if cw, ok := client.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	_ = client.Close()
	_ = upstream.Close()
	<-done
}

type TunnelSocket interface {
	ReadMessage(ctx context.Context) (opcode byte, payload []byte, err error)
	WriteBinary(payload []byte) error
	Close(code uint16, reason string) error
}

type wsTunnelSocket struct {
	conn *ws.Conn
}

func NewWSTunnelSocket(conn *ws.Conn) TunnelSocket {
	return &wsTunnelSocket{conn: conn}
}

func (s *wsTunnelSocket) ReadMessage(_ context.Context) (byte, []byte, error) {
	op, payload, err := s.conn.ReadMessage()
	return byte(op), payload, err
}

func (s *wsTunnelSocket) WriteBinary(payload []byte) error {
	return s.conn.WriteBinary(payload)
}

func (s *wsTunnelSocket) Close(code uint16, reason string) error {
	_ = s.conn.WriteClose(code, reason)
	return s.conn.Close()
}

type TunnelHostOptions struct {
	OpenTimeout     time.Duration
	MaxStreams      int
	StreamHighWater int
	Log             func(msg string, meta map[string]any)
}

type pendingDial struct {
	ch chan dialResult
}

type dialResult struct {
	stream *tunnelStream
	err    error
}

type tunnelSession struct {
	socket  TunnelSocket
	host    *EgressTunnelHost
	mu      sync.Mutex
	streams map[uint32]*tunnelStream
	pending map[uint32]*pendingDial
	nextID  uint32
	closed  bool
}

type EgressTunnelHost struct {
	openTimeout   time.Duration
	maxStreams    int
	highWaterMark int
	log           func(msg string, meta map[string]any)

	mu        sync.Mutex
	current   *tunnelSession
	listeners map[int]func()
	nextSub   int
}

func NewEgressTunnelHost(opts TunnelHostOptions) *EgressTunnelHost {
	openTimeout := opts.OpenTimeout
	if openTimeout <= 0 {
		openTimeout = 30 * time.Second
	}
	maxStreams := opts.MaxStreams
	if maxStreams <= 0 {
		maxStreams = 512
	}
	hwm := opts.StreamHighWater
	if hwm <= 0 {
		hwm = 256 * 1024
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	return &EgressTunnelHost{
		openTimeout:   openTimeout,
		maxStreams:    maxStreams,
		highWaterMark: hwm,
		log:           logFn,
		listeners:     make(map[int]func()),
	}
}

func (h *EgressTunnelHost) OnChange(fn func()) func() {
	h.mu.Lock()
	id := h.nextSub
	h.nextSub++
	h.listeners[id] = fn
	h.mu.Unlock()
	return func() {
		h.mu.Lock()
		delete(h.listeners, id)
		h.mu.Unlock()
	}
}

func (h *EgressTunnelHost) notify() {
	h.mu.Lock()
	fns := make([]func(), 0, len(h.listeners))
	for _, fn := range h.listeners {
		fns = append(fns, fn)
	}
	h.mu.Unlock()
	for _, fn := range fns {
		fn()
	}
}

func (h *EgressTunnelHost) Connected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.current == nil {
		return false
	}
	h.current.mu.Lock()
	closed := h.current.closed
	h.current.mu.Unlock()
	return !closed
}

func (h *EgressTunnelHost) StreamCount() int {
	h.mu.Lock()
	sess := h.current
	h.mu.Unlock()
	if sess == nil {
		return 0
	}
	sess.mu.Lock()
	n := len(sess.streams)
	sess.mu.Unlock()
	return n
}

func (h *EgressTunnelHost) Detach(code uint16, reason string) {
	h.mu.Lock()
	sess := h.current
	h.mu.Unlock()
	if sess == nil {
		return
	}
	_ = sess.socket.Close(code, reason)
	h.endSession(sess, reason)
}

func (h *EgressTunnelHost) endSession(sess *tunnelSession, reason string) {
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return
	}
	sess.closed = true
	pends := make([]*pendingDial, 0, len(sess.pending))
	for _, p := range sess.pending {
		pends = append(pends, p)
	}
	sess.pending = make(map[uint32]*pendingDial)
	streams := make([]*tunnelStream, 0, len(sess.streams))
	for _, st := range sess.streams {
		streams = append(streams, st)
	}
	sess.streams = make(map[uint32]*tunnelStream)
	sess.mu.Unlock()

	for _, p := range pends {
		p.ch <- dialResult{err: &DialError{Reply: ReplyGeneralFailure, Message: reason}}
	}
	for _, st := range streams {
		st.destroyFromSession()
	}

	h.mu.Lock()
	wasCurrent := h.current == sess
	if wasCurrent {
		h.current = nil
	}
	h.mu.Unlock()
	if wasCurrent {
		h.notify()
	}
}

func (h *EgressTunnelHost) Attach(socket TunnelSocket) {
	h.mu.Lock()
	prev := h.current
	sess := &tunnelSession{
		socket:  socket,
		host:    h,
		streams: make(map[uint32]*tunnelStream),
		pending: make(map[uint32]*pendingDial),
		nextID:  1,
	}
	h.current = sess
	h.mu.Unlock()

	if prev != nil {
		_ = prev.socket.Close(CloseReplaced, "Replaced by a newer desktop connection")
		h.endSession(prev, "replaced by a newer desktop connection")
	}
	h.notify()

	go h.readLoop(sess)
}

func (h *EgressTunnelHost) readLoop(sess *tunnelSession) {
	for {
		opcode, data, err := sess.socket.ReadMessage(context.Background())
		if err != nil {
			h.endSession(sess, "desktop disconnected")
			return
		}
		if opcode != byte(ws.OpcodeBinary) {
			h.log("egress tunnel protocol violation", map[string]any{"error": "text frame"})
			_ = sess.socket.Close(1008, "Invalid egress frame")
			h.endSession(sess, "egress protocol violation")
			return
		}
		frame, ferr := DecodeFrame(data)
		if ferr != nil || frame.Type == FrameOpen {
			errMsg := "open from desktop"
			if ferr != nil {
				errMsg = ferr.Error()
			}
			h.log("egress tunnel protocol violation", map[string]any{"error": errMsg})
			_ = sess.socket.Close(1008, "Invalid egress frame")
			h.endSession(sess, "egress protocol violation")
			return
		}
		h.dispatchFrame(sess, frame)
	}
}

func (h *EgressTunnelHost) dispatchFrame(sess *tunnelSession, frame Frame) {
	sess.mu.Lock()
	pend, hasPend := sess.pending[frame.ID]
	if hasPend {
		if frame.Type == FrameOpened {
			delete(sess.pending, frame.ID)
			st := sess.streams[frame.ID]
			sess.mu.Unlock()
			if st != nil {
				pend.ch <- dialResult{stream: st}
			}
			return
		}
		if frame.Type == FrameRefused {
			delete(sess.pending, frame.ID)
			delete(sess.streams, frame.ID)
			sess.mu.Unlock()
			msg := frame.Message
			if msg == "" {
				msg = "refused by the desktop"
			}
			pend.ch <- dialResult{err: &DialError{Reply: frame.Reason, Message: msg}}
			return
		}
		sess.mu.Unlock()
		return
	}
	st := sess.streams[frame.ID]
	sess.mu.Unlock()
	if st != nil {
		st.receive(frame)
	}
}

func (h *EgressTunnelHost) Dial(ctx context.Context, host string, port int) (net.Conn, error) {
	h.mu.Lock()
	sess := h.current
	h.mu.Unlock()
	if sess == nil {
		return nil, &DialError{Reply: ReplyGeneralFailure, Message: "desktop egress is not connected"}
	}
	sess.mu.Lock()
	if sess.closed {
		sess.mu.Unlock()
		return nil, &DialError{Reply: ReplyGeneralFailure, Message: "desktop egress is not connected"}
	}
	if len(sess.streams) >= h.maxStreams {
		sess.mu.Unlock()
		return nil, &DialError{Reply: ReplyGeneralFailure, Message: "too many desktop egress streams"}
	}
	id := sess.nextID
	for {
		if _, exists := sess.streams[id]; !exists {
			break
		}
		id++
		if id == 0 {
			id = 1
		}
	}
	next := id + 1
	if next == 0 {
		next = 1
	}
	sess.nextID = next
	st := newTunnelStream(id, sess, h.highWaterMark)
	pend := &pendingDial{ch: make(chan dialResult, 1)}
	sess.streams[id] = st
	sess.pending[id] = pend
	sess.mu.Unlock()

	openBytes, err := EncodeFrame(Frame{Type: FrameOpen, ID: id, Host: host, Port: uint16(port)})
	if err != nil {
		sess.mu.Lock()
		delete(sess.streams, id)
		delete(sess.pending, id)
		sess.mu.Unlock()
		return nil, err
	}
	if err := sess.socket.WriteBinary(openBytes); err != nil {
		sess.mu.Lock()
		delete(sess.streams, id)
		delete(sess.pending, id)
		sess.mu.Unlock()
		return nil, &DialError{Reply: ReplyGeneralFailure, Message: "desktop egress send failed"}
	}

	timer := time.NewTimer(h.openTimeout)
	defer timer.Stop()
	select {
	case res := <-pend.ch:
		if res.err != nil {
			return nil, res.err
		}
		return res.stream, nil
	case <-timer.C:
		h.abandonDial(sess, id)
		return nil, &DialError{Reply: ReplyHostUnreachable, Message: "desktop did not answer the open in time"}
	case <-ctx.Done():
		h.abandonDial(sess, id)
		return nil, &DialError{Reply: ReplyHostUnreachable, Message: "dial aborted"}
	}
}

func (h *EgressTunnelHost) abandonDial(sess *tunnelSession, id uint32) {
	sess.mu.Lock()
	_, ok := sess.pending[id]
	if ok {
		delete(sess.pending, id)
		delete(sess.streams, id)
	}
	closed := sess.closed
	sess.mu.Unlock()
	if ok && !closed {
		if b, err := EncodeFrame(Frame{Type: FrameReset, ID: id}); err == nil {
			_ = sess.socket.WriteBinary(b)
		}
	}
}

type tunnelAddr string

func (a tunnelAddr) Network() string { return "tunnel" }
func (a tunnelAddr) String() string  { return string(a) }

type tunnelStream struct {
	id            uint32
	session       *tunnelSession
	highWaterMark int

	mu           sync.Mutex
	cond         *sync.Cond
	readBuf      []byte
	localPaused  bool
	peerPaused   bool
	closedByPeer bool
	peerReset    bool
	writeClosed  bool
	destroyed    bool
}

func newTunnelStream(id uint32, session *tunnelSession, highWaterMark int) *tunnelStream {
	st := &tunnelStream{
		id:            id,
		session:       session,
		highWaterMark: highWaterMark,
	}
	st.cond = sync.NewCond(&st.mu)
	return st
}

func (s *tunnelStream) sendFrame(f Frame) error {
	s.session.mu.Lock()
	closed := s.session.closed
	s.session.mu.Unlock()
	if closed {
		return errors.New("desktop disconnected")
	}
	b, err := EncodeFrame(f)
	if err != nil {
		return err
	}
	return s.session.socket.WriteBinary(b)
}

func (s *tunnelStream) Read(p []byte) (int, error) {
	s.mu.Lock()
	for len(s.readBuf) == 0 && !s.closedByPeer && !s.peerReset && !s.destroyed {
		s.cond.Wait()
	}
	if len(s.readBuf) == 0 {
		s.mu.Unlock()
		return 0, io.EOF
	}
	n := copy(p, s.readBuf)
	s.readBuf = s.readBuf[n:]
	shouldResume := s.localPaused && len(s.readBuf) <= s.highWaterMark/2
	if shouldResume {
		s.localPaused = false
	}
	s.mu.Unlock()
	if shouldResume {
		_ = s.sendFrame(Frame{Type: FrameResume, ID: s.id})
	}
	return n, nil
}

func (s *tunnelStream) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	total := 0
	for total < len(p) {
		s.mu.Lock()
		for s.peerPaused && !s.destroyed && !s.peerReset && !s.writeClosed {
			s.cond.Wait()
		}
		if s.destroyed || s.peerReset || s.writeClosed {
			s.mu.Unlock()
			return total, net.ErrClosed
		}
		s.mu.Unlock()

		end := total + DataChunkBytes
		if end > len(p) {
			end = len(p)
		}
		if err := s.sendFrame(Frame{Type: FrameData, ID: s.id, Data: p[total:end]}); err != nil {
			return total, err
		}
		total = end
	}
	return total, nil
}

func (s *tunnelStream) CloseWrite() error {
	s.mu.Lock()
	if s.writeClosed || s.destroyed || s.peerReset {
		s.mu.Unlock()
		return nil
	}
	s.writeClosed = true
	s.cond.Broadcast()
	s.mu.Unlock()
	return s.sendFrame(Frame{Type: FrameClose, ID: s.id})
}

func (s *tunnelStream) Close() error {
	s.mu.Lock()
	if s.destroyed {
		s.mu.Unlock()
		return nil
	}
	sendReset := !s.peerReset && !(s.closedByPeer && s.writeClosed)
	s.destroyed = true
	s.cond.Broadcast()
	s.mu.Unlock()

	if sendReset {
		_ = s.sendFrame(Frame{Type: FrameReset, ID: s.id})
	}
	s.session.mu.Lock()
	delete(s.session.streams, s.id)
	s.session.mu.Unlock()
	return nil
}

func (s *tunnelStream) destroyFromSession() {
	s.mu.Lock()
	s.destroyed = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

func (s *tunnelStream) receive(frame Frame) {
	sendPause := false
	s.mu.Lock()
	switch frame.Type {
	case FrameData:
		if !s.destroyed {
			s.readBuf = append(s.readBuf, frame.Data...)
			if len(s.readBuf) > s.highWaterMark && !s.localPaused {
				s.localPaused = true
				sendPause = true
			}
			s.cond.Broadcast()
		}
	case FrameClose:
		s.closedByPeer = true
		s.cond.Broadcast()
	case FrameReset:
		s.peerReset = true
		s.destroyed = true
		s.cond.Broadcast()
	case FramePause:
		s.peerPaused = true
	case FrameResume:
		s.peerPaused = false
		s.cond.Broadcast()
	}
	s.mu.Unlock()

	if frame.Type == FrameReset {
		s.session.mu.Lock()
		delete(s.session.streams, s.id)
		s.session.mu.Unlock()
	}
	if sendPause {
		_ = s.sendFrame(Frame{Type: FramePause, ID: s.id})
	}
}

func (s *tunnelStream) LocalAddr() net.Addr              { return tunnelAddr("local") }
func (s *tunnelStream) RemoteAddr() net.Addr             { return tunnelAddr("desktop") }
func (s *tunnelStream) SetDeadline(time.Time) error      { return nil }
func (s *tunnelStream) SetReadDeadline(time.Time) error  { return nil }
func (s *tunnelStream) SetWriteDeadline(time.Time) error { return nil }

var controlSecretPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{16,256}$`)

func validControlSecret(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if controlSecretPattern.MatchString(trimmed) {
		return trimmed
	}
	return ""
}

func ResolveDesktopControlSecret(explicit func() string, getenv func(string) string) string {
	if explicit != nil {
		return validControlSecret(explicit())
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	if s := validControlSecret(getenv("GATEWAY_COMPUTER_CONTROL_SECRET")); s != "" {
		return s
	}
	path := strings.TrimSpace(getenv("GATEWAY_COMPUTER_CONTROL_SECRET_FILE"))
	if path == "" {
		path = DefaultControlSecret
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return validControlSecret(string(data))
}

func BuildDesktopControlHeaders(explicit func() string, getenv func(string) string) http.Header {
	secret := ResolveDesktopControlSecret(explicit, getenv)
	if secret == "" {
		return nil
	}
	h := make(http.Header)
	h.Set("Content-Type", "application/json")
	h.Set(ControlSecretHeader, secret)
	return h
}

type BrowserModeUnsupportedError struct {
	Message string
}

func (e *BrowserModeUnsupportedError) Error() string {
	return e.Message
}

type ControlSecretUnavailableError struct {
	Message string
}

func (e *ControlSecretUnavailableError) Error() string {
	return e.Message
}

const defaultMissingSecretRetryDelay = 5 * time.Minute

type BrowserModeSync struct {
	post               func(ctx context.Context, mode Mode) error
	warnLog            func(msg string, meta map[string]any)
	errorLog           func(msg string, meta map[string]any)
	retryDelays        []time.Duration
	missingSecretDelay time.Duration

	mu                  sync.Mutex
	hasDes              bool
	desired             Mode
	busy                bool
	failures            int
	secretMissingLogged bool
	timer               *time.Timer
	backoff             Mode
}

func NewBrowserModeSync(
	post func(ctx context.Context, mode Mode) error,
	warnLog, errorLog func(msg string, meta map[string]any),
	retryDelays []time.Duration,
) *BrowserModeSync {
	missingSecretDelay := defaultMissingSecretRetryDelay
	if len(retryDelays) == 0 {
		retryDelays = []time.Duration{time.Second, 2 * time.Second, 5 * time.Second, 10 * time.Second, 30 * time.Second}
	} else {
		missingSecretDelay = retryDelays[len(retryDelays)-1]
	}
	if warnLog == nil {
		warnLog = func(string, map[string]any) {}
	}
	if errorLog == nil {
		errorLog = func(string, map[string]any) {}
	}
	return &BrowserModeSync{
		post:               post,
		warnLog:            warnLog,
		errorLog:           errorLog,
		retryDelays:        retryDelays,
		missingSecretDelay: missingSecretDelay,
	}
}

func (s *BrowserModeSync) Apply(mode Mode) {
	s.mu.Lock()
	s.desired = mode
	s.hasDes = true
	if s.timer != nil && s.backoff != mode {
		s.timer.Stop()
		s.timer = nil
		s.failures = 0
		s.secretMissingLogged = false
		s.mu.Unlock()
		go s.deliver()
		return
	}
	if !s.busy {
		s.mu.Unlock()
		go s.deliver()
		return
	}
	s.mu.Unlock()
}

func (s *BrowserModeSync) deliver() {
	s.mu.Lock()
	if s.busy || !s.hasDes {
		s.mu.Unlock()
		return
	}
	s.timer = nil
	mode := s.desired
	s.busy = true
	s.mu.Unlock()

	err := s.post(context.Background(), mode)

	s.mu.Lock()
	if err == nil {
		s.failures = 0
		s.secretMissingLogged = false
		s.busy = false
		if s.hasDes && s.desired != mode {
			s.mu.Unlock()
			s.deliver()
			return
		}
		s.hasDes = false
		s.mu.Unlock()
		return
	}
	var unsup *BrowserModeUnsupportedError
	if errors.As(err, &unsup) {
		s.busy = false
		s.failures = 0
		s.secretMissingLogged = false
		s.errorLog("computer browser cannot follow the egress mode on this desktop image", map[string]any{"mode": string(mode), "error": err.Error()})
		if s.hasDes && s.desired != mode {
			s.mu.Unlock()
			s.deliver()
			return
		}
		s.hasDes = false
		s.mu.Unlock()
		return
	}
	if s.hasDes && s.desired != mode {
		s.failures = 0
		s.secretMissingLogged = false
		s.busy = false
		s.mu.Unlock()
		s.deliver()
		return
	}
	var secretMissing *ControlSecretUnavailableError
	if errors.As(err, &secretMissing) && s.failures >= len(s.retryDelays) {
		delay := s.missingSecretDelay
		if delay <= 0 {
			delay = defaultMissingSecretRetryDelay
		}
		if !s.secretMissingLogged {
			s.secretMissingLogged = true
			s.errorLog("computer browser cannot follow the egress mode; desktop control secret is unavailable", map[string]any{"mode": string(mode), "retryInMs": delay.Milliseconds(), "error": err.Error()})
		}
		s.failures++
		s.busy = false
		s.backoff = mode
		s.timer = time.AfterFunc(delay, func() { s.deliver() })
		s.mu.Unlock()
		return
	}
	s.secretMissingLogged = false
	idx := s.failures
	if idx >= len(s.retryDelays) {
		idx = len(s.retryDelays) - 1
	}
	delay := s.retryDelays[idx]
	s.failures++
	s.busy = false
	s.backoff = mode
	s.warnLog("computer browser did not take the egress mode; retrying", map[string]any{"mode": string(mode), "retryInMs": delay.Milliseconds(), "error": err.Error()})
	s.timer = time.AfterFunc(delay, func() { s.deliver() })
	s.mu.Unlock()
}

func ControlAPIModePoster(controlURL string, client *http.Client, secretFn func() string, getenv func(string) string) func(context.Context, Mode) error {
	if client == nil {
		client = http.DefaultClient
	}
	return func(ctx context.Context, mode Mode) error {
		headers := BuildDesktopControlHeaders(secretFn, getenv)
		if headers == nil {
			return &ControlSecretUnavailableError{Message: "desktop control secret is unavailable"}
		}
		body, _ := json.Marshal(map[string]any{"mode": string(mode)})
		reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, controlURL+"/egress", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header = headers
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 200))
		detail := fmt.Sprintf("desktop control answered %d: %s", resp.StatusCode, string(raw))
		if resp.StatusCode == http.StatusNotFound {
			return &BrowserModeUnsupportedError{Message: detail}
		}
		return errors.New(detail)
	}
}

type Store interface {
	Read(ctx context.Context) (*VmEgressState, error)
	Write(ctx context.Context, mode Mode) (VmEgressState, error)
}

type BrokerStoreOptions struct {
	Getenv    func(string) string
	Client    *http.Client
	TokenPath string
}

type BrokerStore struct {
	opts BrokerStoreOptions
}

func NewBrokerStore(opts BrokerStoreOptions) *BrokerStore {
	return &BrokerStore{opts: opts}
}

func (s *BrokerStore) post(ctx context.Context, body map[string]any) (*VmEgressState, error) {
	getenv := s.opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	rawURL := getenv("OPENCLAW_RUNTIME_BROKER_URL")
	if rawURL == "" {
		return nil, errors.New("OPENCLAW_RUNTIME_BROKER_URL is required")
	}
	base, err := auth.TrustedBrokerBaseURL(rawURL, getenv)
	if err != nil {
		return nil, err
	}
	payload, _ := json.Marshal(body)
	hdr := make(http.Header)
	hdr.Set("Content-Type", "application/json")
	resp, err := auth.InternalFetch(ctx, http.MethodPost, base+BrokerEgressPath, hdr, payload, auth.InternalFetchOptions{
		TokenPath:             s.opts.TokenPath,
		Client:                s.opts.Client,
		RequireProjectedToken: true,
		Timeout:               10 * time.Second,
	})
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("VM egress broker refused (%d)", resp.StatusCode)
	}
	var decoded struct {
		Egress *VmEgressState `json:"egress"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&decoded); err != nil {
		return nil, err
	}
	if decoded.Egress == nil {
		return nil, nil
	}
	if !IsValidMode(string(decoded.Egress.Mode)) || decoded.Egress.UpdatedAt <= 0 {
		return nil, errors.New("VM egress broker returned an invalid record")
	}
	return decoded.Egress, nil
}

func (s *BrokerStore) Read(ctx context.Context) (*VmEgressState, error) {
	return s.post(ctx, map[string]any{})
}

func (s *BrokerStore) Write(ctx context.Context, mode Mode) (VmEgressState, error) {
	st, err := s.post(ctx, map[string]any{"mode": string(mode)})
	if err != nil {
		return VmEgressState{}, err
	}
	if st == nil || st.Mode != mode {
		return VmEgressState{}, errors.New("VM egress broker did not record the requested mode")
	}
	return *st, nil
}

type ShellState string
type ListenerState string

const (
	ShellConnected            ShellState    = "connected"
	ShellDisconnected         ShellState    = "disconnected"
	ListenerListening         ListenerState = "listening"
	ListenerOff               ListenerState = "off"
	ListenerClosedPendingMode ListenerState = "closed-pending-mode"
)

type Status struct {
	Mode      Mode          `json:"mode"`
	Shell     ShellState    `json:"shell"`
	Listener  ListenerState `json:"listener"`
	UpdatedAt *int64        `json:"updatedAt"`
	Streams   int           `json:"streams"`
}

type BootOptions struct {
	BaseDelay time.Duration
	MaxDelay  time.Duration
}

type ServiceOptions struct {
	Store      Store
	ListenHost string
	ListenPort int
	ListenFn   func(network, address string) (net.Listener, error)
	DirectDial Dialer
	Tunnel     *EgressTunnelHost
	Browser    func(mode Mode)
	Log        func(msg string, meta map[string]any)
}

type VmEgressService struct {
	store      Store
	listenHost string
	listenPort int
	listenFn   func(network, address string) (net.Listener, error)
	direct     Dialer
	tunnel     *EgressTunnelHost
	browser    func(mode Mode)
	log        func(msg string, meta map[string]any)

	opMu        sync.Mutex
	mu          sync.Mutex
	mode        Mode
	updatedAt   *int64
	socks       *Socks5Server
	pendingMode bool
	bootSettled bool
	bootWakeCh  chan struct{}
	listeners   map[int]func(Status)
	nextSub     int
}

func NewVmEgressService(opts ServiceOptions) *VmEgressService {
	host := opts.ListenHost
	if host == "" {
		host = DefaultSocksHost
	}
	port := opts.ListenPort
	if port == 0 && opts.ListenHost == "" {
		port = DefaultSocksPort
	}
	listenFn := opts.ListenFn
	if listenFn == nil {
		listenFn = net.Listen
	}
	logFn := opts.Log
	if logFn == nil {
		logFn = func(string, map[string]any) {}
	}
	tunnel := opts.Tunnel
	if tunnel == nil {
		tunnel = NewEgressTunnelHost(TunnelHostOptions{Log: logFn})
	}
	direct := opts.DirectDial
	if direct == nil {
		direct = NewDirectDialer(nil)
	}
	svc := &VmEgressService{
		store:      opts.Store,
		listenHost: host,
		listenPort: port,
		listenFn:   listenFn,
		direct:     direct,
		tunnel:     tunnel,
		browser:    opts.Browser,
		log:        logFn,
		mode:       ModeCloud,
		listeners:  make(map[int]func(Status)),
	}
	tunnel.OnChange(svc.notify)
	return svc
}

func (s *VmEgressService) OnChange(fn func(Status)) func() {
	s.mu.Lock()
	id := s.nextSub
	s.nextSub++
	s.listeners[id] = fn
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

func (s *VmEgressService) Status() Status {
	s.mu.Lock()
	mode := s.mode
	updated := s.updatedAt
	pending := s.pendingMode
	socks := s.socks
	s.mu.Unlock()

	shell := ShellDisconnected
	if s.tunnel.Connected() {
		shell = ShellConnected
	}
	listener := ListenerOff
	if socks != nil && socks.Listening() {
		listener = ListenerListening
	} else if pending {
		listener = ListenerClosedPendingMode
	}
	return Status{
		Mode:      mode,
		Shell:     shell,
		Listener:  listener,
		UpdatedAt: updated,
		Streams:   s.tunnel.StreamCount(),
	}
}

func (s *VmEgressService) notify() {
	st := s.Status()
	s.mu.Lock()
	fns := make([]func(Status), 0, len(s.listeners))
	for _, fn := range s.listeners {
		fns = append(fns, fn)
	}
	s.mu.Unlock()
	for _, fn := range fns {
		fn(st)
	}
}

func (s *VmEgressService) Dial(ctx context.Context, host string, port int) (net.Conn, error) {
	s.mu.Lock()
	mode := s.mode
	s.mu.Unlock()
	if mode == ModeCloud {
		return s.direct(ctx, host, port)
	}
	if !s.tunnel.Connected() {
		return nil, &DialError{Reply: ReplyGeneralFailure, Message: "desktop egress is selected but no desktop is connected"}
	}
	return s.tunnel.Dial(ctx, host, port)
}

func (s *VmEgressService) applyState(state VmEgressState) {
	s.mu.Lock()
	changed := state.Mode != s.mode
	s.mode = state.Mode
	ts := state.UpdatedAt
	s.updatedAt = &ts
	pending := s.pendingMode
	socks := s.socks
	s.mu.Unlock()

	if changed {
		if !pending && s.browser != nil {
			s.browser(state.Mode)
		}
		if state.Mode == ModeCloud {
			s.tunnel.Detach(CloseNotSelected, "Cloud egress selected")
		}
		terminated := 0
		if socks != nil {
			terminated = socks.TerminateRelays()
		}
		s.log("VM egress mode applied", map[string]any{"mode": string(state.Mode), "terminatedRelays": terminated})
	}
	s.notify()
}

func (s *VmEgressService) AttachShell(socket TunnelSocket) {
	s.mu.Lock()
	pending := s.pendingMode
	mode := s.mode
	s.mu.Unlock()
	if pending {
		s.log("VM egress asked a desktop to retry; the stored mode is still loading", map[string]any{})
		_ = socket.Close(wsTryAgainLater, "Desktop egress mode is still loading")
		return
	}
	if mode != ModeDesktop {
		s.log("VM egress refused a desktop connection; desktop mode is not selected", map[string]any{"mode": string(mode), "pendingMode": pending})
		_ = socket.Close(CloseNotSelected, "Desktop egress is not selected")
		return
	}
	s.tunnel.Attach(socket)
}

func (s *VmEgressService) Load(ctx context.Context) error {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	stored, err := s.store.Read(ctx)
	if err != nil {
		return err
	}
	if stored != nil {
		s.applyState(*stored)
	} else {
		s.log("VM egress mode defaults to cloud; nothing stored", map[string]any{})
	}
	return nil
}

func (s *VmEgressService) SetMode(ctx context.Context, mode Mode) (Status, error) {
	s.mu.Lock()
	pending := s.pendingMode
	s.mu.Unlock()
	if pending {
		stored, err := s.store.Write(ctx, mode)
		if err != nil {
			return Status{}, err
		}
		s.applyState(stored)
		s.mu.Lock()
		s.bootSettled = true
		ch := s.bootWakeCh
		s.mu.Unlock()
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
		return s.Status(), nil
	}
	s.opMu.Lock()
	defer s.opMu.Unlock()
	stored, err := s.store.Write(ctx, mode)
	if err != nil {
		return Status{}, err
	}
	s.applyState(stored)
	return s.Status(), nil
}

func (s *VmEgressService) Boot(ctx context.Context, opts BootOptions) (string, error) {
	base := opts.BaseDelay
	if base <= 0 {
		base = 2 * time.Second
	}
	maxDelay := opts.MaxDelay
	if maxDelay <= 0 {
		maxDelay = 60 * time.Second
	}

	s.mu.Lock()
	s.pendingMode = true
	s.bootSettled = false
	wakeCh := make(chan struct{}, 1)
	s.bootWakeCh = wakeCh
	s.mu.Unlock()
	s.notify()

	attempt := 0
	for {
		s.mu.Lock()
		settled := s.bootSettled
		s.mu.Unlock()
		if settled {
			break
		}
		attempt++
		stored, err := s.store.Read(ctx)
		if err == nil {
			s.mu.Lock()
			stillPending := !s.bootSettled
			s.mu.Unlock()
			if stillPending {
				if stored != nil {
					s.applyState(*stored)
				} else {
					s.log("VM egress mode defaults to cloud; nothing stored", map[string]any{})
				}
			}
			break
		}
		s.mu.Lock()
		settled = s.bootSettled
		s.mu.Unlock()
		if settled {
			break
		}
		shift := attempt - 1
		if shift > 10 {
			shift = 10
		}
		delay := base * (1 << shift)
		if delay > maxDelay {
			delay = maxDelay
		}
		s.log("VM egress mode could not be loaded; egress listener still closed, Chromium has no egress until it loads", map[string]any{
			"attempt":   attempt,
			"retryInMs": delay.Milliseconds(),
			"error":     err.Error(),
		})
		t := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", ctx.Err()
		case <-wakeCh:
			t.Stop()
		case <-t.C:
		}
	}

	s.mu.Lock()
	s.bootWakeCh = nil
	s.pendingMode = false
	mode := s.mode
	s.mu.Unlock()

	if s.browser != nil {
		s.browser(mode)
	}
	return s.Start()
}

func (s *VmEgressService) Start() (string, error) {
	s.mu.Lock()
	if s.socks != nil && s.socks.Listening() {
		addr := s.socks.Addr()
		s.mu.Unlock()
		if addr != nil {
			return addr.String(), nil
		}
		return "", nil
	}
	s.mu.Unlock()

	ln, err := s.listenFn("tcp", net.JoinHostPort(s.listenHost, fmt.Sprintf("%d", s.listenPort)))
	if err != nil {
		return "", err
	}
	srv := NewSocks5Server(Socks5Options{
		Dial: s.Dial,
		Log:  s.log,
	})
	srv.mu.Lock()
	srv.listener = ln
	srv.mu.Unlock()
	s.mu.Lock()
	s.socks = srv
	s.mu.Unlock()
	go func() {
		_ = srv.Serve(ln)
		s.notify()
	}()
	addr := ln.Addr().String()
	s.log("VM egress SOCKS5 listener ready", map[string]any{"address": addr})
	s.notify()
	return addr, nil
}

func (s *VmEgressService) Stop() error {
	s.mu.Lock()
	srv := s.socks
	s.socks = nil
	s.mu.Unlock()
	if srv == nil {
		return nil
	}
	err := srv.Close()
	s.notify()
	return err
}
