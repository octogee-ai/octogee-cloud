package hobbyrecovery

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"github.com/octogee-ai/octogee-cloud/gateway-supervisor/go/internal/identity"
)

const (
	RecoveryStageName       = ".octogee-retained-home-restore"
	DefaultHomeDir          = "/home/node"
	claimPath               = "/var/run/octogee/checkpoint-claim/claim.json"
	liveOwnerPath           = "/var/run/octogee/checkpoint-owner/owner.json"
	recoveryPath            = "/var/run/octogee/checkpoint-credentials/recovery.json"
	maxHomeInputBytes       = 16384
	maxVerifyLineBytes      = 4096
	maxEnvelopeHeaderLength = 8192
	minEnvelopeHeaderLength = 64
	maxSealedArchiveBytes   = 5 * 1024 * 1024 * 1024
	restoreBudgetBytes      = 3 * 1024 * 1024 * 1024
	streamChunkSize         = 32 * 1024
)

var (
	attemptIDRe       = regexp.MustCompile(`^[0-9a-f]{64}$`)
	podUIDRe          = regexp.MustCompile(`^[a-f0-9]{8}(?:-[a-f0-9]{4}){3}-[a-f0-9]{12}$`)
	keyVersionRe      = regexp.MustCompile(`^projects/[a-z0-9-]+/locations/[a-z0-9-]+/keyRings/[a-zA-Z0-9_-]+/cryptoKeys/[a-zA-Z0-9_-]+/cryptoKeyVersions/[1-9]\d*$`)
	gatewayImageTagRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*@sha256:[0-9a-f]{64}$`)
	snapshotNameRe    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9.-]{0,251}[a-z0-9])?$`)
)

type EnvelopeInput struct {
	AttemptID  string `json:"attemptId"`
	PodUID     string `json:"podUid"`
	KeyVersion string `json:"keyVersion"`
	KeyPem     string `json:"keyPem"`
}

type EnvelopeHeader struct {
	Version        int    `json:"version"`
	AttemptID      string `json:"attemptId"`
	PodUID         string `json:"podUid"`
	KeyVersion     string `json:"keyVersion"`
	WrappedDataKey string `json:"wrappedDataKey"`
	Nonce          string `json:"nonce"`
}

type Proof struct {
	OwnerManifestSha256 string `json:"ownerManifestSha256"`
	CipherSha256        string `json:"cipherSha256"`
}

type ExpectedOperation struct {
	AttemptID  string
	PodUID     string
	KeyVersion string
}

type ExpectedHome struct {
	AttemptID           string
	PodUID              string
	KeyVersion          string
	OwnerManifestSha256 string
	CipherSha256        string
}

type VerifyControl struct {
	AttemptID           string `json:"attemptId"`
	PodUID              string `json:"podUid"`
	KeyVersion          string `json:"keyVersion"`
	DataKey             string `json:"dataKey"`
	Restore             bool   `json:"restore,omitempty"`
	OwnerManifestSha256 string `json:"ownerManifestSha256,omitempty"`
	CipherSha256        string `json:"cipherSha256,omitempty"`
}

type SealPaths struct {
	ClaimPath     string
	LiveOwnerPath string
	RecoveryPath  string
	MarkerPrefix  string
}

func defaultSealPaths(role string) SealPaths {
	return SealPaths{
		ClaimPath:     claimPath,
		LiveOwnerPath: liveOwnerPath,
		RecoveryPath:  recoveryPath,
		MarkerPrefix:  "/tmp/octogee-hobby-checkpoint-" + role,
	}
}

type liveRecoveryClaim struct {
	AttemptID       string
	Phase           string
	GatewayImageTag string
}

type parsedClaim struct {
	Version         int
	Mode            string
	Namespace       string
	SnapshotName    string
	SlotID          string
	GatewayID       string
	PodUID          string
	UID             string
	Slug            string
	AssignmentEpoch int64
}

func parseMountedClaim(raw []byte) (*parsedClaim, error) {
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	epoch, ok := m["assignmentEpoch"].(float64)
	gatewayID, _ := m["gatewayId"].(string)
	slotID, _ := m["slotId"].(string)
	podUID, _ := m["podUid"].(string)
	uid, _ := m["uid"].(string)
	slug, _ := m["slug"].(string)
	if !ok || epoch != 0 || !identity.IsValidGatewayID(gatewayID) || slotID != gatewayID ||
		!podUIDRe.MatchString(podUID) || !identity.IsUserOwnerUID(uid) || !identity.IsValidUsername(slug) {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	if _, hasRecovery := m["recovery"]; hasRecovery && m["recovery"] != nil {
		return nil, errors.New("Invalid gateway checkpoint claim projection")
	}
	version, _ := m["version"].(float64)
	mode, _ := m["mode"].(string)
	snap, hasSnap := m["snapshotName"].(string)
	ns, _ := m["namespace"].(string)

	if version == 1 && m["mode"] == nil && hasSnap && snapshotNameRe.MatchString(snap) {
		return &parsedClaim{
			Version: 1, SnapshotName: snap, SlotID: slotID, GatewayID: gatewayID,
			PodUID: podUID, UID: uid, Slug: slug, AssignmentEpoch: 0,
		}, nil
	}
	if version == 2 && mode == "live" && m["snapshotName"] == nil && snapshotNameRe.MatchString(ns) {
		return &parsedClaim{
			Version: 2, Mode: "live", Namespace: ns, SlotID: slotID, GatewayID: gatewayID,
			PodUID: podUID, UID: uid, Slug: slug, AssignmentEpoch: 0,
		}, nil
	}
	return nil, errors.New("Invalid gateway checkpoint claim projection")
}

func readMountedRecovery(path string, claim *parsedClaim) (*liveRecoveryClaim, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil || m == nil {
		return nil, errors.New("Hobby retained recovery projection does not match this exact owner and Pod")
	}
	attemptID, _ := m["attemptId"].(string)
	phase, _ := m["phase"].(string)
	tag, _ := m["gatewayImageTag"].(string)
	uid, _ := m["uid"].(string)
	slug, _ := m["slug"].(string)
	epoch, okEpoch := m["assignmentEpoch"].(float64)
	ns, _ := m["namespace"].(string)
	gwID, _ := m["gatewayId"].(string)
	slotID, _ := m["slotId"].(string)
	podUID, _ := m["podUid"].(string)

	if !attemptIDRe.MatchString(attemptID) || (phase != "seal" && phase != "install") ||
		!gatewayImageTagRe.MatchString(tag) || uid != claim.UID || slug != claim.Slug ||
		!okEpoch || epoch != float64(claim.AssignmentEpoch) || ns != claim.Namespace ||
		gwID != claim.GatewayID || slotID != claim.SlotID || podUID != claim.PodUID {
		return nil, errors.New("Hobby retained recovery projection does not match this exact owner and Pod")
	}
	return &liveRecoveryClaim{
		AttemptID:       attemptID,
		Phase:           phase,
		GatewayImageTag: tag,
	}, nil
}

func AssertRetainedHobbySeal(attemptID, role string, lookup func(string) string, paths SealPaths) (*liveRecoveryClaim, error) {
	if lookup == nil {
		lookup = os.Getenv
	}
	if paths.ClaimPath == "" {
		paths = defaultSealPaths(role)
	}
	rawClaim, err := os.ReadFile(paths.ClaimPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("Hobby retained seal has no original claim")
		}
		return nil, err
	}
	claim, err := parseMountedClaim(rawClaim)
	if err != nil {
		return nil, err
	}
	if claim.Version != 2 || claim.Namespace != lookup("K8S_NAMESPACE") || claim.PodUID != lookup("POD_UID") ||
		claim.GatewayID != lookup("GATEWAY_ID") || claim.SlotID != lookup("OCTOGEE_CHECKPOINT_SLOT_ID") {
		return nil, errors.New("Gateway live standby does not match this exact claimed pod")
	}
	recovery, err := readMountedRecovery(paths.RecoveryPath, claim)
	if err != nil {
		return nil, err
	}
	if recovery == nil || recovery.Phase != "seal" || recovery.AttemptID != attemptID {
		return nil, errors.New("Hobby retained seal is unavailable")
	}
	ownerBytes, err := json.Marshal([]any{claim.UID, claim.Slug, claim.AssignmentEpoch, claim.SlotID, claim.PodUID, claim.Namespace})
	if err != nil {
		return nil, err
	}
	actualOwner, err := os.ReadFile(paths.LiveOwnerPath)
	if err != nil {
		return nil, err
	}
	if string(actualOwner) != string(ownerBytes) {
		return nil, errors.New("Hobby retained recovery owner latch changed")
	}
	markerBytes, err := json.Marshal([]any{attemptID, claim.PodUID, recovery.GatewayImageTag})
	if err != nil {
		return nil, err
	}
	actualMarker, err := os.ReadFile(paths.MarkerPrefix + "-recovery-sealed")
	if err != nil {
		return nil, err
	}
	if string(actualMarker) != string(markerBytes) {
		return nil, errors.New("Hobby retained seal role is not confirmed")
	}
	return recovery, nil
}

func validateEnvelopeIdentity(in EnvelopeInput) error {
	if !attemptIDRe.MatchString(in.AttemptID) ||
		!podUIDRe.MatchString(in.PodUID) ||
		!keyVersionRe.MatchString(in.KeyVersion) ||
		len(in.KeyPem) == 0 || len(in.KeyPem) > maxEnvelopeHeaderLength {
		return errors.New("Hobby home envelope requires exact Pod and KMS identities")
	}
	return nil
}

func parseRSAPublicKey(pemStr string) (*rsa.PublicKey, error) {
	block, _ := pem.Decode([]byte(pemStr))
	if block == nil {
		return nil, errors.New("Hobby home envelope requires an RSA OAEP 3072-bit or stronger wrapping key")
	}
	var pub *rsa.PublicKey
	if parsed, err := x509.ParsePKIXPublicKey(block.Bytes); err == nil {
		if r, ok := parsed.(*rsa.PublicKey); ok {
			pub = r
		}
	} else if r, err := x509.ParsePKCS1PublicKey(block.Bytes); err == nil {
		pub = r
	}
	if pub == nil || pub.N.BitLen() < 3072 {
		return nil, errors.New("Hobby home envelope requires an RSA OAEP 3072-bit or stronger wrapping key")
	}
	return pub, nil
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func SealHobbyHome(ctx context.Context, input EnvelopeInput, tarReader io.Reader, destination io.Writer, assertSeal func() error) (Proof, error) {
	if err := validateEnvelopeIdentity(input); err != nil {
		return Proof{}, err
	}
	pubKey, err := parseRSAPublicKey(input.KeyPem)
	if err != nil {
		return Proof{}, err
	}
	dataKey := make([]byte, 32)
	if _, err := rand.Read(dataKey); err != nil {
		return Proof{}, err
	}
	defer zeroBytes(dataKey)

	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return Proof{}, err
	}
	wrappedKey, err := rsa.EncryptOAEP(sha256.New(), rand.Reader, pubKey, dataKey, nil)
	if err != nil {
		return Proof{}, err
	}

	header := EnvelopeHeader{
		Version:        1,
		AttemptID:      input.AttemptID,
		PodUID:         input.PodUID,
		KeyVersion:     input.KeyVersion,
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrappedKey),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
	}
	encoded, err := json.Marshal(header)
	if err != nil {
		return Proof{}, err
	}
	if len(encoded) > 1<<24 {
		return Proof{}, fmt.Errorf("archive header too large")
	}
	authenticatedHeader := binary.BigEndian.AppendUint32(nil, uint32(len(encoded)))
	authenticatedHeader = append(authenticatedHeader, encoded...)

	gcm, err := newStreamGCM(dataKey, nonce, authenticatedHeader, true)
	if err != nil {
		return Proof{}, err
	}
	zeroBytes(dataKey)

	if err := assertSeal(); err != nil {
		return Proof{}, err
	}

	plaintextDigest := sha256.New()
	ciphertextDigest := sha256.New()

	if _, err := destination.Write(authenticatedHeader); err != nil {
		return Proof{}, err
	}
	_, _ = ciphertextDigest.Write(authenticatedHeader)

	plainBuf := make([]byte, streamChunkSize)
	cipherBuf := make([]byte, streamChunkSize)
	var totalPlain int64

	for {
		if err := ctx.Err(); err != nil {
			return Proof{}, err
		}
		n, readErr := tarReader.Read(plainBuf)
		if n > 0 {
			totalPlain += int64(n)
			if totalPlain > maxSealedArchiveBytes {
				return Proof{}, errors.New("Hobby home archive exceeds its four-GiB volume envelope")
			}
			_, _ = plaintextDigest.Write(plainBuf[:n])
			gcm.Process(cipherBuf[:n], plainBuf[:n])
			if _, err := destination.Write(cipherBuf[:n]); err != nil {
				return Proof{}, err
			}
			_, _ = ciphertextDigest.Write(cipherBuf[:n])
		}
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return Proof{}, readErr
		}
	}

	if err := assertSeal(); err != nil {
		return Proof{}, err
	}
	tag := gcm.Tag()
	if _, err := destination.Write(tag[:]); err != nil {
		return Proof{}, err
	}
	_, _ = ciphertextDigest.Write(tag[:])

	return Proof{
		OwnerManifestSha256: hex.EncodeToString(plaintextDigest.Sum(nil)),
		CipherSha256:        hex.EncodeToString(ciphertextDigest.Sum(nil)),
	}, nil
}

func openEnvelopeHeader(aad []byte, expected ExpectedOperation, dataKey []byte) (*streamGCM, error) {
	var header EnvelopeHeader
	if err := json.Unmarshal(aad[4:], &header); err != nil {
		return nil, errors.New("Hobby home envelope does not match its exact operation")
	}
	nonce, err := base64.StdEncoding.DecodeString(header.Nonce)
	if err != nil || header.Version != 1 || header.AttemptID != expected.AttemptID ||
		header.PodUID != expected.PodUID || header.KeyVersion != expected.KeyVersion || len(nonce) != 12 {
		return nil, errors.New("Hobby home envelope does not match its exact operation")
	}
	return newStreamGCM(dataKey, nonce, aad, false)
}

func VerifyHobbyHomeEnvelope(ctx context.Context, src io.Reader, expected ExpectedOperation, dataKey []byte, assertSeal func() error, stage func([]byte) error) (Proof, error) {
	if len(dataKey) != 32 {
		return Proof{}, errors.New("Invalid Hobby home envelope data key")
	}
	if err := assertSeal(); err != nil {
		return Proof{}, err
	}

	clearDigest := sha256.New()
	cipherDigest := sha256.New()
	var gcm *streamGCM
	pending := make([]byte, 0, streamChunkSize)
	readBuf := make([]byte, streamChunkSize)
	decBuf := make([]byte, streamChunkSize)

	recordCleartext := func(chunk []byte) error {
		if len(chunk) == 0 {
			return nil
		}
		_, _ = clearDigest.Write(chunk)
		if stage != nil {
			return stage(chunk)
		}
		return nil
	}

	for {
		if err := ctx.Err(); err != nil {
			return Proof{}, err
		}
		n, readErr := src.Read(readBuf)
		if n > 0 {
			_, _ = cipherDigest.Write(readBuf[:n])
			pending = append(pending, readBuf[:n]...)
			if gcm == nil {
				if len(pending) < 4 {
					goto checkEOF
				}
				headerLen := int(binary.BigEndian.Uint32(pending[:4]))
				if headerLen < minEnvelopeHeaderLength || headerLen > maxEnvelopeHeaderLength {
					return Proof{}, errors.New("Invalid Hobby home envelope header length")
				}
				if len(pending) < 4+headerLen {
					goto checkEOF
				}
				aad := pending[:4+headerLen]
				var err error
				gcm, err = openEnvelopeHeader(aad, expected, dataKey)
				if err != nil {
					return Proof{}, err
				}
				pending = append(pending[:0], pending[4+headerLen:]...)
			}
			if len(pending) > 16 {
				ctLen := len(pending) - 16
				if cap(decBuf) < ctLen {
					decBuf = make([]byte, ctLen)
				}
				gcm.Process(decBuf[:ctLen], pending[:ctLen])
				if err := recordCleartext(decBuf[:ctLen]); err != nil {
					return Proof{}, err
				}
				copy(pending[:16], pending[ctLen:])
				pending = pending[:16]
			}
		}
	checkEOF:
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return Proof{}, readErr
		}
	}

	if gcm == nil || len(pending) != 16 {
		return Proof{}, errors.New("Incomplete Hobby home envelope")
	}
	if err := gcm.VerifyTag(pending); err != nil {
		return Proof{}, err
	}
	if err := assertSeal(); err != nil {
		return Proof{}, err
	}
	return Proof{
		OwnerManifestSha256: hex.EncodeToString(clearDigest.Sum(nil)),
		CipherSha256:        hex.EncodeToString(cipherDigest.Sum(nil)),
	}, nil
}

func readSortedHomeEntries(home string, excludeStage bool) ([]string, error) {
	dirEntries, err := os.ReadDir(home)
	if err != nil {
		return nil, err
	}
	names := make([]string, 0, len(dirEntries))
	for _, entry := range dirEntries {
		if entry.Name() == RecoveryStageName {
			if !excludeStage {
				return nil, errors.New("Hobby home archive contains the reserved restore path")
			}
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	return names, nil
}

type homeTarStream struct {
	cmd    *exec.Cmd
	reader io.ReadCloser
	done   chan error
}

func startHomeTar(ctx context.Context, home string, excludeStage bool) (*homeTarStream, error) {
	entries, err := readSortedHomeEntries(home, excludeStage)
	if err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/tar",
		"--one-file-system", "--sort=name", "--numeric-owner", "-C", home, "-cf", "-", "--null", "-T", "-",
	)
	var nullList bytes.Buffer
	for _, entry := range entries {
		nullList.WriteString(entry)
		nullList.WriteByte(0)
	}
	cmd.Stdin = &nullList
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}

	pr, pw := io.Pipe()
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, streamChunkSize)
		var received int64
		var copyErr error
		for {
			n, rerr := stdoutPipe.Read(buf)
			if n > 0 {
				received += int64(n)
				if _, werr := pw.Write(buf[:n]); werr != nil {
					copyErr = werr
					break
				}
			}
			if errors.Is(rerr, io.EOF) {
				break
			}
			if rerr != nil {
				copyErr = rerr
				break
			}
		}
		waitErr := cmd.Wait()
		if copyErr != nil {
			_ = pw.CloseWithError(copyErr)
			done <- copyErr
			return
		}
		if waitErr != nil {
			err := errors.New("Hobby home tar did not finish successfully")
			_ = pw.CloseWithError(err)
			done <- err
			return
		}
		if received < 1024 || received%512 != 0 {
			err := errors.New("Hobby home tar did not produce a complete archive")
			_ = pw.CloseWithError(err)
			done <- err
			return
		}
		_ = pw.Close()
		done <- nil
	}()

	return &homeTarStream{
		cmd:    cmd,
		reader: pr,
		done:   done,
	}, nil
}

func (s *homeTarStream) Kill() {
	if s != nil && s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Kill()
	}
}

func HomeTarDigest(ctx context.Context, home string, excludeStage bool) (string, error) {
	stream, err := startHomeTar(ctx, home, excludeStage)
	if err != nil {
		return "", err
	}
	hash := sha256.New()
	buf := make([]byte, streamChunkSize)
	_, copyErr := io.CopyBuffer(hash, stream.reader, buf)
	_ = stream.reader.Close()
	waitErr := <-stream.done
	if copyErr != nil {
		return "", copyErr
	}
	if waitErr != nil {
		return "", waitErr
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func HobbyHomeSpoolLimit(ctx context.Context, home string) (int64, error) {
	out, err := exec.CommandContext(ctx, "/usr/bin/du", "--one-file-system", "--block-size=1", "-s", home).Output()
	if err != nil {
		return 0, err
	}
	tabIdx := bytes.IndexByte(out, '\t')
	rawNum := string(out)
	if tabIdx >= 0 {
		rawNum = string(out[:tabIdx])
	}
	occupied, err := strconv.ParseInt(strings.TrimSpace(rawNum), 10, 64)
	if err != nil || occupied < 0 || occupied >= restoreBudgetBytes {
		return 0, errors.New("Hobby home needs more headroom for an isolated staged rollback")
	}
	return (restoreBudgetBytes - occupied) / 9, nil
}

func withHomeMountLock(home string, op func() error) error {
	f, err := os.OpenFile(home, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("Hobby home is not a directory")
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("Hobby home already has an active restoration")
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return op()
}

func restoreStaged(ctx context.Context, home, tarFile string, expected ExpectedHome, assertSeal func() error) error {
	if err := assertSeal(); err != nil {
		return err
	}
	curDigest, err := HomeTarDigest(ctx, home, true)
	if err != nil {
		return err
	}
	stage := filepath.Join(home, RecoveryStageName)
	if curDigest == expected.OwnerManifestSha256 {
		return os.RemoveAll(stage)
	}
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.Mkdir(stage, 0o700); err != nil {
		return err
	}
	if err := exec.CommandContext(ctx, "/usr/bin/tar", "-xf", tarFile, "--same-permissions", "--same-owner", "-C", stage).Run(); err != nil {
		return err
	}
	stageDigest, err := HomeTarDigest(ctx, stage, false)
	if err != nil {
		return err
	}
	if stageDigest != expected.OwnerManifestSha256 {
		return errors.New("Hobby staged home differs from authenticated archive")
	}
	if err := assertSeal(); err != nil {
		return err
	}
	entries, err := os.ReadDir(home)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Name() == RecoveryStageName {
			continue
		}
		if err := assertSeal(); err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Join(home, entry.Name())); err != nil {
			return err
		}
	}
	stagedEntries, err := os.ReadDir(stage)
	if err != nil {
		return err
	}
	for _, entry := range stagedEntries {
		if err := assertSeal(); err != nil {
			return err
		}
		if err := os.Rename(filepath.Join(stage, entry.Name()), filepath.Join(home, entry.Name())); err != nil {
			return err
		}
	}
	return os.RemoveAll(stage)
}

func sameRootStat(a, b os.FileInfo) bool {
	sa, oka := a.Sys().(*syscall.Stat_t)
	sb, okb := b.Sys().(*syscall.Stat_t)
	if !oka || !okb {
		return a.Mode() == b.Mode()
	}
	return sa.Ino == sb.Ino && a.Mode() == b.Mode() && sa.Uid == sb.Uid && sa.Gid == sb.Gid
}

func RestoreHobbyHome(ctx context.Context, home, temporaryRoot string, chunks io.Reader, expected ExpectedHome, dataKey []byte, assertSeal func() error) (Proof, error) {
	var result Proof
	err := withHomeMountLock(home, func() error {
		if err := assertSeal(); err != nil {
			return err
		}
		mountRoot, err := os.Stat(home)
		if err != nil {
			return err
		}
		if err := os.RemoveAll(filepath.Join(home, RecoveryStageName)); err != nil {
			return err
		}
		spoolLimit, err := HobbyHomeSpoolLimit(ctx, home)
		if err != nil {
			return err
		}
		tmpDir, err := os.MkdirTemp(temporaryRoot, "octogee-rollback-")
		if err != nil {
			return err
		}
		defer func() { _ = os.RemoveAll(tmpDir) }()

		tarPath := filepath.Join(tmpDir, "sealed.tar")
		tarFile, err := os.OpenFile(tarPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		var written int64
		proof, verifyErr := VerifyHobbyHomeEnvelope(ctx, chunks, ExpectedOperation{
			AttemptID:  expected.AttemptID,
			PodUID:     expected.PodUID,
			KeyVersion: expected.KeyVersion,
		}, dataKey, assertSeal, func(chunk []byte) error {
			written += int64(len(chunk))
			if written > spoolLimit {
				return errors.New("Hobby rollback staging would exceed its safe volume headroom")
			}
			_, werr := tarFile.Write(chunk)
			return werr
		})
		closeErr := tarFile.Close()
		if verifyErr != nil {
			return verifyErr
		}
		if closeErr != nil {
			return closeErr
		}
		if proof.OwnerManifestSha256 != expected.OwnerManifestSha256 || proof.CipherSha256 != expected.CipherSha256 {
			return errors.New("Hobby rollback archive differs from the immutable sealed receipt")
		}
		if err := restoreStaged(ctx, home, tarPath, expected, assertSeal); err != nil {
			return err
		}
		if err := exec.CommandContext(ctx, "/usr/bin/sync", "-f", home).Run(); err != nil {
			return err
		}
		if err := assertSeal(); err != nil {
			return err
		}
		resultingRoot, err := os.Stat(home)
		if err != nil {
			return err
		}
		if !sameRootStat(mountRoot, resultingRoot) {
			return errors.New("Hobby restore changed the original mounted home root")
		}
		finalDigest, err := HomeTarDigest(ctx, home, false)
		if err != nil {
			return err
		}
		if finalDigest != expected.OwnerManifestSha256 {
			return errors.New("Hobby restored live home differs from the sealed source")
		}
		result = Proof{
			OwnerManifestSha256: expected.OwnerManifestSha256,
			CipherSha256:        expected.CipherSha256,
		}
		return nil
	})
	return result, err
}

type HomeOptions struct {
	Home       string
	LookupEnv  func(string) string
	AssertSeal func(attemptID string) error
	SealPaths  SealPaths
}

func RunHomeWithIO(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, opts HomeOptions) error {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	home := opts.Home
	if home == "" {
		home = DefaultHomeDir
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, maxHomeInputBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxHomeInputBytes {
		return errors.New("Hobby recovery envelope input exceeds limit")
	}
	var inputs EnvelopeInput
	if err := json.Unmarshal(raw, &inputs); err != nil {
		return err
	}
	if inputs.PodUID != lookup("POD_UID") {
		return errors.New("Hobby archive does not name this exact Pod")
	}
	assertSeal := func() error {
		if opts.AssertSeal != nil {
			return opts.AssertSeal(inputs.AttemptID)
		}
		_, err := AssertRetainedHobbySeal(inputs.AttemptID, "gateway", lookup, opts.SealPaths)
		return err
	}
	if err := assertSeal(); err != nil {
		return err
	}

	tarStream, err := startHomeTar(ctx, home, false)
	if err != nil {
		return err
	}
	var tarDoneOnce sync.Once
	var tarDoneErr error
	awaitTarDone := func() error {
		tarDoneOnce.Do(func() {
			tarDoneErr = <-tarStream.done
		})
		return tarDoneErr
	}
	eofWrapped := &eofCheckedReader{
		r: tarStream.reader,
		onEOF: func() error {
			return awaitTarDone()
		},
	}

	proof, sealErr := SealHobbyHome(ctx, inputs, eofWrapped, stdout, func() error {
		if err := assertSeal(); err != nil {
			return err
		}
		if eofWrapped.ended {
			return awaitTarDone()
		}
		return nil
	})
	if sealErr != nil {
		tarStream.Kill()
		_ = tarStream.reader.Close()
		return sealErr
	}
	if err := awaitTarDone(); err != nil {
		return err
	}
	if err := assertSeal(); err != nil {
		return err
	}
	digest, err := HomeTarDigest(ctx, home, false)
	if err != nil {
		return err
	}
	if digest != proof.OwnerManifestSha256 {
		return errors.New("Hobby encrypted archive does not match the complete sealed home")
	}
	if err := assertSeal(); err != nil {
		return err
	}
	proofJSON, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stderr, "OCTOGEE_HOBBY_HOME_ARCHIVE:%s\n", string(proofJSON))
	return err
}

type eofCheckedReader struct {
	r     io.Reader
	ended bool
	onEOF func() error
}

func (e *eofCheckedReader) Read(p []byte) (int, error) {
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		e.ended = true
		if e.onEOF != nil {
			if eofErr := e.onEOF(); eofErr != nil {
				return n, eofErr
			}
		}
	}
	return n, err
}

type VerifyOptions struct {
	Home          string
	TemporaryRoot string
	LookupEnv     func(string) string
	AssertSeal    func(attemptID string) error
	SealPaths     SealPaths
}

func RunVerifyWithIO(ctx context.Context, stdin io.Reader, stdout io.Writer, opts VerifyOptions) error {
	lookup := opts.LookupEnv
	if lookup == nil {
		lookup = os.Getenv
	}
	home := opts.Home
	if home == "" {
		home = DefaultHomeDir
	}
	tmpRoot := opts.TemporaryRoot
	if tmpRoot == "" {
		tmpRoot = os.TempDir()
	}

	br := bufio.NewReaderSize(stdin, maxVerifyLineBytes+1)
	line, isPrefix, err := br.ReadLine()
	if err != nil {
		return errors.New("Missing Hobby archive verification control")
	}
	if isPrefix || len(line) > maxVerifyLineBytes {
		return errors.New("Invalid Hobby archive verification input")
	}
	var input VerifyControl
	if err := json.Unmarshal(line, &input); err != nil {
		return err
	}
	if input.PodUID != lookup("POD_UID") {
		return errors.New("Hobby verification does not name this exact Pod")
	}
	dataKey, err := base64.StdEncoding.DecodeString(input.DataKey)
	if err != nil {
		return err
	}
	defer zeroBytes(dataKey)

	assertSeal := func() error {
		if opts.AssertSeal != nil {
			return opts.AssertSeal(input.AttemptID)
		}
		_, err := AssertRetainedHobbySeal(input.AttemptID, "gateway", lookup, opts.SealPaths)
		return err
	}

	if input.Restore {
		proof, err := RestoreHobbyHome(ctx, home, tmpRoot, br, ExpectedHome{
			AttemptID:           input.AttemptID,
			PodUID:              input.PodUID,
			KeyVersion:          input.KeyVersion,
			OwnerManifestSha256: input.OwnerManifestSha256,
			CipherSha256:        input.CipherSha256,
		}, dataKey, assertSeal)
		if err != nil {
			return err
		}
		out := struct {
			OwnerManifestSha256 string `json:"ownerManifestSha256"`
			CipherSha256        string `json:"cipherSha256"`
			Restored            bool   `json:"restored"`
		}{
			OwnerManifestSha256: proof.OwnerManifestSha256,
			CipherSha256:        proof.CipherSha256,
			Restored:            true,
		}
		encoded, err := json.Marshal(out)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(stdout, "%s\n", string(encoded))
		return err
	}

	limit, err := HobbyHomeSpoolLimit(ctx, home)
	if err != nil {
		return err
	}
	var decoded int64
	proof, err := VerifyHobbyHomeEnvelope(ctx, br, ExpectedOperation{
		AttemptID:  input.AttemptID,
		PodUID:     input.PodUID,
		KeyVersion: input.KeyVersion,
	}, dataKey, assertSeal, func(chunk []byte) error {
		decoded += int64(len(chunk))
		if decoded > limit {
			return errors.New("Hobby backup cannot be safely staged within the original home volume")
		}
		return nil
	})
	if err != nil {
		return err
	}
	if decoded < 1024 || decoded%512 != 0 {
		return errors.New("Hobby backup does not archive the complete sealed home")
	}
	digest, err := HomeTarDigest(ctx, home, false)
	if err != nil {
		return err
	}
	if digest != proof.OwnerManifestSha256 {
		return errors.New("Hobby backup does not archive the complete sealed home")
	}
	if err := assertSeal(); err != nil {
		return err
	}
	encoded, err := json.Marshal(proof)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(stdout, "%s\n", string(encoded))
	return err
}

func RunHome(args []string) int {
	if err := RunHomeWithIO(context.Background(), os.Stdin, os.Stdout, os.Stderr, HomeOptions{}); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}

func RunVerify(args []string) int {
	if err := RunVerifyWithIO(context.Background(), os.Stdin, os.Stdout, VerifyOptions{}); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}
