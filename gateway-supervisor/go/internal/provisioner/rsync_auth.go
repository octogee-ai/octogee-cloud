package provisioner

import (
	"bufio"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/bits"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

const rsyncGreetingPrefix = "@RSYNCD: "

type rsyncGreeting struct {
	line    string
	proto   int
	digests []string
}

// rsyncGreetingCache keeps the installed rsync's greeting for the life of the
// process. A failed probe is not kept, so the next import can succeed.
type rsyncGreetingCache struct {
	mu    sync.Mutex
	known *rsyncGreeting
	probe func() (rsyncGreeting, error)
}

func (c *rsyncGreetingCache) get() (string, int, []string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.known == nil {
		greeting, err := c.probe()
		if err != nil {
			return "", 0, nil, err
		}
		c.known = &greeting
	}
	return c.known.line, c.known.proto, c.known.digests, nil
}

func probeLocalRsyncGreeting() (rsyncGreeting, error) {
	tmp, err := os.MkdirTemp("", "migration-rsync-probe-")
	if err != nil {
		return rsyncGreeting{}, err
	}
	defer os.RemoveAll(tmp)
	cfg := filepath.Join(tmp, "rsyncd.conf")
	conf := strings.Join([]string{
		"use chroot = no", "munge symlinks = yes", "reverse lookup = no",
		"[state]", "path = " + tmp, "read only = true", "list = false", "hosts allow = 127.0.0.1", "",
	}, "\n")
	if err := os.WriteFile(cfg, []byte(conf), 0600); err != nil {
		return rsyncGreeting{}, err
	}
	local, file, err := rsyncSocketPair()
	if err != nil {
		return rsyncGreeting{}, err
	}
	defer local.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := rsyncCommand(ctx, "--daemon", "--no-detach", "--config="+cfg)
	cmd.Stdin = file
	cmd.Stdout = file
	if err := cmd.Start(); err != nil {
		_ = file.Close()
		return rsyncGreeting{}, err
	}
	_ = file.Close()
	_ = local.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(local).ReadString('\n')
	_ = local.Close()
	_ = cmd.Wait()
	if err != nil {
		return rsyncGreeting{}, fmt.Errorf("rsync greeting: %w", err)
	}
	proto, digests, ok := parseRsyncGreeting(line)
	if !ok {
		return rsyncGreeting{}, errors.New("unexpected rsync daemon greeting")
	}
	version := rsyncGreetingPrefix + strconv.Itoa(proto)
	switch {
	case proto >= 31 && slices.Contains(digests, "sha256"):
		return rsyncGreeting{line: version + ".0 sha256\n", proto: proto, digests: []string{"sha256"}}, nil
	case proto >= 30:
		return rsyncGreeting{line: version + ".0\n", proto: proto}, nil
	default:
		return rsyncGreeting{line: version + "\n", proto: proto}, nil
	}
}

func parseRsyncGreeting(line string) (int, []string, bool) {
	trimmed := strings.TrimRight(line, "\r\n")
	if !strings.HasPrefix(trimmed, rsyncGreetingPrefix) {
		return 0, nil, false
	}
	fields := strings.Fields(strings.TrimPrefix(trimmed, rsyncGreetingPrefix))
	if len(fields) == 0 {
		return 0, nil, false
	}
	majorText, _, _ := strings.Cut(fields[0], ".")
	proto, err := strconv.Atoi(majorText)
	if err != nil || proto < 20 || proto > 99 {
		return 0, nil, false
	}
	return proto, fields[1:], true
}

func chooseRsyncAuthAlgo(serverProto int, serverDigests []string, clientProto int, clientDigests []string) string {
	proto := min(serverProto, clientProto)
	if proto < 30 {
		return "md4"
	}
	if len(serverDigests) > 0 && len(clientDigests) > 0 {
		for _, algo := range serverDigests {
			if slices.Contains(clientDigests, algo) && supportedRsyncAuthAlgo(algo) {
				return algo
			}
		}
		return ""
	}
	return "md5"
}

func supportedRsyncAuthAlgo(algo string) bool {
	switch algo {
	case "sha512", "sha256", "sha1", "md5", "md4":
		return true
	default:
		return false
	}
}

func randomRsyncChallenge() (string, error) {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawStdEncoding.EncodeToString(raw[:]), nil
}

func rsyncAuthDigest(algo, key, challenge string) (string, bool) {
	switch algo {
	case "sha512":
		sum := sha512.Sum512([]byte(key + challenge))
		return base64.RawStdEncoding.EncodeToString(sum[:]), true
	case "sha256":
		sum := sha256.Sum256([]byte(key + challenge))
		return base64.RawStdEncoding.EncodeToString(sum[:]), true
	case "sha1":
		sum := sha1.Sum([]byte(key + challenge))
		return base64.RawStdEncoding.EncodeToString(sum[:]), true
	case "md5":
		sum := md5.Sum([]byte(key + challenge))
		return base64.RawStdEncoding.EncodeToString(sum[:]), true
	case "md4":
		payload := make([]byte, 4+len(key)+len(challenge))
		copy(payload[4:], key)
		copy(payload[4+len(key):], challenge)
		sum := md4Sum(payload)
		return base64.RawStdEncoding.EncodeToString(sum[:]), true
	default:
		return "", false
	}
}

func md4Sum(data []byte) [16]byte {
	var a, b, c, d uint32 = 0x67452301, 0xefcdab89, 0x98badcfe, 0x10325476
	bitLen := uint64(len(data)) * 8
	padded := make([]byte, len(data)+1, len(data)+72)
	copy(padded, data)
	padded[len(data)] = 0x80
	for len(padded)%64 != 56 {
		padded = append(padded, 0)
	}
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], bitLen)
	padded = append(padded, lenBuf[:]...)

	var x [16]uint32
	for off := 0; off < len(padded); off += 64 {
		for i := range x {
			x[i] = binary.LittleEndian.Uint32(padded[off+i*4 : off+(i+1)*4])
		}
		aa, bb, cc, dd := a, b, c, d

		for i := 0; i < 16; i += 4 {
			a = bits.RotateLeft32(a+((b&c)|(^b&d))+x[i], 3)
			d = bits.RotateLeft32(d+((a&b)|(^a&c))+x[i+1], 7)
			c = bits.RotateLeft32(c+((d&a)|(^d&b))+x[i+2], 11)
			b = bits.RotateLeft32(b+((c&d)|(^c&a))+x[i+3], 19)
		}
		for i := 0; i < 4; i++ {
			a = bits.RotateLeft32(a+((b&c)|(b&d)|(c&d))+x[i]+0x5a827999, 3)
			d = bits.RotateLeft32(d+((a&b)|(a&c)|(b&c))+x[i+4]+0x5a827999, 5)
			c = bits.RotateLeft32(c+((d&a)|(d&b)|(a&b))+x[i+8]+0x5a827999, 9)
			b = bits.RotateLeft32(b+((c&d)|(c&a)|(d&a))+x[i+12]+0x5a827999, 13)
		}
		order := [4]int{0, 2, 1, 3}
		for _, i := range order {
			a = bits.RotateLeft32(a+(b^c^d)+x[i]+0x6ed9eba1, 3)
			d = bits.RotateLeft32(d+(a^b^c)+x[i+8]+0x6ed9eba1, 9)
			c = bits.RotateLeft32(c+(d^a^b)+x[i+4]+0x6ed9eba1, 11)
			b = bits.RotateLeft32(b+(c^d^a)+x[i+12]+0x6ed9eba1, 15)
		}

		a += aa
		b += bb
		c += cc
		d += dd
	}

	var out [16]byte
	binary.LittleEndian.PutUint32(out[0:4], a)
	binary.LittleEndian.PutUint32(out[4:8], b)
	binary.LittleEndian.PutUint32(out[8:12], c)
	binary.LittleEndian.PutUint32(out[12:16], d)
	return out
}
