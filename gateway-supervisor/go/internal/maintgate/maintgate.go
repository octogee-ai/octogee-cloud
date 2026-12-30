package maintgate

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	archiveHashRe = regexp.MustCompile(`^[a-f0-9]{64}$`)
	buildIDRe     = regexp.MustCompile(`^[a-f0-9]{40}$`)
	namespaceRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	imageDigestRe = regexp.MustCompile(`^sha256:[a-f0-9]{64}$`)
)

type StartupFiles struct {
	Enrollment         string
	Completion         string
	ProjectedToken     string
	EnrollmentOwnerUID uint32
}

var InstalledFiles = StartupFiles{
	Enrollment:         "/etc/octogee/shared-maintenance-startup.json",
	Completion:         "/home/node/.octogee-shared-maintenance-completion.json",
	ProjectedToken:     "/var/run/secrets/octogee-gateway-credentials/token",
	EnrollmentOwnerUID: 0,
}

type StartupScope struct {
	Namespace     string `json:"namespace"`
	GatewayID     string `json:"gatewayId"`
	PodUID        string `json:"podUid"`
	AttemptID     string `json:"attemptId"`
	BuildID       string `json:"buildId"`
	ArtifactSetID string `json:"artifactSetId"`
}

type Enrollment struct {
	StartupScope
	Role string `json:"role"`
}

type Request struct {
	Enrollment
	Nonce string `json:"nonce"`
}

type Proof struct {
	Raw       string `json:"raw"`
	Signature string `json:"signature"`
}

type inertStartupDoc struct {
	Version                 int    `json:"version"`
	Environment             string `json:"environment"`
	EnrolledIssuerPublicKey string `json:"enrolledIssuerPublicKey"`
	Namespace               string `json:"namespace"`
	GatewayID               string `json:"gatewayId"`
	PodUID                  string `json:"podUid"`
	AttemptID               string `json:"attemptId"`
	BuildID                 string `json:"buildId"`
	ArtifactSetID           string `json:"artifactSetId"`
}

func normalizeKeyMaterial(raw string) string {
	val := strings.ReplaceAll(strings.TrimSpace(raw), `\n`, "\n")
	if strings.Contains(val, "-----BEGIN ") {
		return val
	}
	for _, dec := range []*base64.Encoding{base64.RawURLEncoding, base64.StdEncoding} {
		decoded, err := dec.DecodeString(val)
		if err == nil {
			s := strings.ReplaceAll(strings.TrimSpace(string(decoded)), `\n`, "\n")
			if strings.Contains(s, "-----BEGIN ") {
				return s
			}
		}
	}
	return val
}

func parseEd25519PublicKey(pemStr string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(normalizeKeyMaterial(pemStr)))
	if block == nil {
		return nil, errors.New("invalid PEM public key")
	}
	pub, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	edPub, ok := pub.(ed25519.PublicKey)
	if !ok {
		return nil, errors.New("key is not ed25519")
	}
	return edPub, nil
}

func VerifyFleetRequest(publicKeyPEM, jobID, rawBody, sigStr string) bool {
	if sigStr == "" {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigStr)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return false
	}
	pub, err := parseEd25519PublicKey(publicKeyPEM)
	if err != nil {
		return false
	}
	payload := []byte(jobID + "\n" + rawBody)
	return ed25519.Verify(pub, payload, sig)
}

func signaturePurpose(req Request) string {
	return fmt.Sprintf("shared-maintenance-startup/%s/%s@%s", req.AttemptID, req.Role, req.GatewayID)
}

func completionPurpose(scope StartupScope) string {
	return fmt.Sprintf("shared-maintenance-completion/%s@%s", scope.AttemptID, scope.GatewayID)
}

func decodeExactRequest(raw any, req Request) bool {
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 8 {
		return false
	}
	return m["namespace"] == req.Namespace &&
		m["gatewayId"] == req.GatewayID &&
		m["podUid"] == req.PodUID &&
		m["attemptId"] == req.AttemptID &&
		m["buildId"] == req.BuildID &&
		m["artifactSetId"] == req.ArtifactSetID &&
		m["role"] == req.Role &&
		m["nonce"] == req.Nonce
}

func decodeExactScope(raw any, scope StartupScope) bool {
	m, ok := raw.(map[string]any)
	if !ok || len(m) != 6 {
		return false
	}
	return m["namespace"] == scope.Namespace &&
		m["gatewayId"] == scope.GatewayID &&
		m["podUid"] == scope.PodUID &&
		m["attemptId"] == scope.AttemptID &&
		m["buildId"] == scope.BuildID &&
		m["artifactSetId"] == scope.ArtifactSetID
}

func AllowSharedMaintenanceLaunch(req Request, proof Proof, publicKeyPEM string, nowMs int64) bool {
	if len(proof.Raw) > 8192 || !VerifyFleetRequest(publicKeyPEM, signaturePurpose(req), proof.Raw, proof.Signature) {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(proof.Raw), &parsed); err != nil || parsed == nil {
		return false
	}
	if !decodeExactRequest(parsed["request"], req) {
		return false
	}
	restoredSha, _ := parsed["restoredArchiveSha256"].(string)
	observedImageID, _ := parsed["observedImageId"].(string)
	expFloat, ok := parsed["expiresAt"].(float64)
	if !ok || expFloat != float64(int64(expFloat)) || expFloat > 9007199254740991 {
		return false
	}
	expiresAt := int64(expFloat)
	return archiveHashRe.MatchString(restoredSha) &&
		imageDigestRe.MatchString(observedImageID) &&
		expiresAt > nowMs && expiresAt <= nowMs+15_000
}

func AllowSharedMaintenanceRestart(scope StartupScope, localBoundPodUID string, proof Proof, publicKeyPEM string, nowMs int64) bool {
	if localBoundPodUID == "" || localBoundPodUID != scope.PodUID ||
		len(proof.Raw) > 8192 || !VerifyFleetRequest(publicKeyPEM, completionPurpose(scope), proof.Raw, proof.Signature) {
		return false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(proof.Raw), &parsed); err != nil || parsed == nil {
		return false
	}
	if !decodeExactScope(parsed["scope"], scope) {
		return false
	}
	restoredSha, _ := parsed["restoredArchiveSha256"].(string)
	if !archiveHashRe.MatchString(restoredSha) {
		return false
	}
	pub, ok := parsed["publication"].(map[string]any)
	if !ok {
		return false
	}
	rel, relOk := pub["release"].(float64)
	pubAt, pubAtOk := pub["publishedAt"].(float64)
	payloadHash, _ := pub["payloadHash"].(string)
	if !relOk || rel <= 0 || rel != float64(int64(rel)) || !archiveHashRe.MatchString(payloadHash) ||
		!pubAtOk || pubAt <= 0 || pubAt != float64(int64(pubAt)) || int64(pubAt) > nowMs {
		return false
	}
	images, ok := parsed["images"].(map[string]any)
	if !ok {
		return false
	}
	gwImg, _ := images["gateway"].(string)
	edgeImg, _ := images["gateway-edge"].(string)
	return imageDigestRe.MatchString(gwImg) && imageDigestRe.MatchString(edgeImg) && gwImg != edgeImg
}

func ProjectedSharedMaintenancePodUID(token, namespace string) string {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) < 2 || parts[1] == "" || len(parts[1]) > 8192 {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return ""
	}
	var claims struct {
		Aud        []string `json:"aud"`
		Kubernetes struct {
			Namespace string `json:"namespace"`
			Pod       struct {
				UID string `json:"uid"`
			} `json:"pod"`
		} `json:"kubernetes.io"`
	}
	if err := json.Unmarshal(raw, &claims); err != nil {
		return ""
	}
	hasAud := false
	for _, a := range claims.Aud {
		if a == "octogee-api-gateway-credentials" {
			hasAud = true
			break
		}
	}
	if !hasAud || claims.Kubernetes.Namespace != namespace {
		return ""
	}
	return claims.Kubernetes.Pod.UID
}

func openNoFollowReadOnly(path string) (*os.File, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: path, Err: err}
	}
	return os.NewFile(uintptr(fd), path), nil
}

func readInertStartupDocument(files StartupFiles) (*inertStartupDoc, error) {
	f, err := openNoFollowReadOnly(files.Enrollment)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	st, stOk := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !stOk || st.Uid != files.EnrollmentOwnerUID ||
		info.Mode().Perm()&0o022 != 0 || info.Size() <= 0 || info.Size() > 8192 {
		return nil, errors.New("Shared maintenance startup enrollment is not an immutable image file")
	}
	contents, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	if int64(len(contents)) != info.Size() {
		return nil, errors.New("Shared maintenance startup enrollment changed")
	}
	var doc inertStartupDoc
	if err := json.Unmarshal(contents, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func validInstalledMaintenanceDocument(doc *inertStartupDoc) bool {
	if doc.Version != 1 || doc.Environment != "test" || !namespaceRe.MatchString(doc.Namespace) ||
		doc.GatewayID == "" || doc.AttemptID == "" || doc.PodUID == "" ||
		!buildIDRe.MatchString(doc.BuildID) || !archiveHashRe.MatchString(doc.ArtifactSetID) {
		return false
	}
	_, err := parseEd25519PublicKey(doc.EnrolledIssuerPublicKey)
	return err == nil
}

func hasSharedMaintenanceCompletion(scope StartupScope, publicKey string, files StartupFiles, stderr io.Writer) (bool, error) {
	f, err := openNoFollowReadOnly(files.Completion)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	if !info.Mode().IsRegular() || info.Size() <= 0 || info.Size() > 16_384 {
		return false, nil
	}
	tokenBytes, err := os.ReadFile(files.ProjectedToken)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	rawReceipt, err := io.ReadAll(f)
	if err != nil {
		return false, err
	}
	var proof Proof
	if err := json.Unmarshal(rawReceipt, &proof); err != nil {
		return false, nil
	}
	released := AllowSharedMaintenanceRestart(
		scope,
		ProjectedSharedMaintenancePodUID(string(tokenBytes), scope.Namespace),
		proof,
		publicKey,
		time.Now().UnixMilli(),
	)
	if !released && stderr != nil {
		fmt.Fprintln(stderr, "Shared maintenance completion receipt could not authorize this restart")
	}
	return released, nil
}

type permitSocket struct {
	Socket string
	dir    string
	srv    *http.Server
	mu     sync.Mutex
	pend   *pendingPermit
}

type pendingPermit struct {
	req Request
	ch  chan Proof
}

func OpenPermitSocket(publicKey string, directory string) (*permitSocket, error) {
	if directory == "" {
		directory = "/tmp"
	}
	privateDir, err := os.MkdirTemp(directory, "octogee-shared-held-")
	if err != nil {
		return nil, err
	}
	sockPath := filepath.Join(privateDir, "permit.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		_ = os.RemoveAll(privateDir)
		return nil, err
	}
	if err := os.Chmod(sockPath, 0o600); err != nil {
		_ = ln.Close()
		_ = os.RemoveAll(privateDir)
		return nil, err
	}

	ps := &permitSocket{
		Socket: sockPath,
		dir:    privateDir,
	}
	ps.srv = &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ps.mu.Lock()
			current := ps.pend
			ps.mu.Unlock()
			if current == nil {
				w.WriteHeader(http.StatusConflict)
				return
			}
			if r.Method == http.MethodGet && r.URL.Path == "/nonce" {
				w.Header().Set("Content-Type", "text/plain")
				w.Header().Set("Cache-Control", "no-store")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(current.req.Nonce))
				return
			}
			if r.Method != http.MethodPost || r.URL.Path != "/permit" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			rawBody, err := io.ReadAll(io.LimitReader(r.Body, 16_385))
			if err != nil || len(rawBody) > 16_384 {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			var proof Proof
			if err := json.Unmarshal(rawBody, &proof); err != nil || proof.Raw == "" || proof.Signature == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			ps.mu.Lock()
			stillCurrent := ps.pend == current
			valid := stillCurrent && AllowSharedMaintenanceLaunch(current.req, proof, publicKey, time.Now().UnixMilli())
			if !valid {
				ps.mu.Unlock()
				w.WriteHeader(http.StatusForbidden)
				return
			}
			ps.pend = nil
			ps.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			current.ch <- proof
		}),
	}
	go func() {
		_ = ps.srv.Serve(ln)
	}()
	return ps, nil
}

func (ps *permitSocket) Read(ctx context.Context, req Request) (Proof, error) {
	if ctx.Err() != nil {
		return Proof{}, ctx.Err()
	}
	ps.mu.Lock()
	if ps.pend != nil {
		ps.mu.Unlock()
		return Proof{}, errors.New("Shared maintenance already has an outstanding nonce")
	}
	p := &pendingPermit{req: req, ch: make(chan Proof, 1)}
	ps.pend = p
	ps.mu.Unlock()

	select {
	case proof := <-p.ch:
		return proof, nil
	case <-ctx.Done():
		ps.mu.Lock()
		if ps.pend == p {
			ps.pend = nil
		}
		ps.mu.Unlock()
		return Proof{}, ctx.Err()
	}
}

func (ps *permitSocket) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = ps.srv.Shutdown(ctx)
	_ = os.RemoveAll(ps.dir)
}

func holdInstalledMaintenance(ctx context.Context, enrollment Enrollment, publicKey string, stderr io.Writer) error {
	ps, err := OpenPermitSocket(publicKey, "/tmp")
	if err != nil {
		return err
	}
	defer ps.Close()
	if stderr != nil {
		fmt.Fprintf(stderr, "Shared maintenance %s local permit socket: %s\n", enrollment.Role, ps.Socket)
	}

	healthMux := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/healthz" {
			w.WriteHeader(http.StatusOK)
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	})
	healthLn, err := net.Listen("tcp", "0.0.0.0:18789")
	if err != nil {
		return err
	}
	healthSrv := &http.Server{Handler: healthMux, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = healthSrv.Serve(healthLn) }()
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = healthSrv.Shutdown(c)
	}()

	readyLn, err := net.Listen("tcp", "0.0.0.0:3003")
	if err != nil {
		return err
	}
	readySrv := &http.Server{
		ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
		}),
	}
	go func() { _ = readySrv.Serve(readyLn) }()
	defer func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = readySrv.Shutdown(c)
	}()

	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var nonceBytes [32]byte
		if _, err := rand.Read(nonceBytes[:]); err != nil {
			return err
		}
		req := Request{
			Enrollment: enrollment,
			Nonce:      hex.EncodeToString(nonceBytes[:]),
		}
		proof, err := ps.Read(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if stderr != nil {
				fmt.Fprintln(stderr, "Shared maintenance retained launch authority is unavailable")
			}
		} else if AllowSharedMaintenanceLaunch(req, proof, publicKey, time.Now().UnixMilli()) {
			return nil
		}
		t := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		case <-t.C:
		}
	}
}

func WaitForInstalledSharedMaintenanceGate(
	ctx context.Context,
	lookup func(string) string,
	files StartupFiles,
	hold func(context.Context, Enrollment, string) error,
	stderr io.Writer,
) error {
	if lookup("GATEWAY_CLASS") != "shared" {
		return nil
	}
	doc, err := readInertStartupDocument(files)
	if err != nil {
		return err
	}
	if doc == nil {
		return nil
	}
	if !validInstalledMaintenanceDocument(doc) {
		return errors.New("Shared maintenance startup enrollment is malformed")
	}
	if doc.Namespace != lookup("K8S_NAMESPACE") || doc.GatewayID != lookup("GATEWAY_ID") {
		return nil
	}
	scope := StartupScope{
		Namespace:     doc.Namespace,
		GatewayID:     doc.GatewayID,
		PodUID:        doc.PodUID,
		AttemptID:     doc.AttemptID,
		BuildID:       doc.BuildID,
		ArtifactSetID: doc.ArtifactSetID,
	}
	completed, err := hasSharedMaintenanceCompletion(scope, doc.EnrolledIssuerPublicKey, files, stderr)
	if err != nil || completed {
		return err
	}
	return hold(ctx, Enrollment{StartupScope: scope, Role: "gateway"}, doc.EnrolledIssuerPublicKey)
}

func RunWithEnv(ctx context.Context, lookup func(string) string) int {
	if lookup == nil {
		lookup = os.Getenv
	}
	err := WaitForInstalledSharedMaintenanceGate(
		ctx,
		lookup,
		InstalledFiles,
		func(c context.Context, enrollment Enrollment, pubKey string) error {
			return holdInstalledMaintenance(c, enrollment, pubKey, os.Stderr)
		},
		os.Stderr,
	)
	if err != nil {
		fmt.Fprintln(os.Stderr, err.Error())
		return 1
	}
	return 0
}

func Run(_ []string) int {
	ctx, cancel := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	return RunWithEnv(ctx, os.Getenv)
}
