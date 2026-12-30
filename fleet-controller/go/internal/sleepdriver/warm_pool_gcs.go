package sleepdriver

import (
	"bytes"
	"context"
	"crypto"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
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
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/turncap"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/compute"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/heartbeat"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/kube"
)

const (
	WarmPoolGCSDriverName      = "warm-pool-gcs"
	DefaultSupervisorPort      = 3003
	DefaultWarmSignedURLTTL    = 5 * time.Minute
	WarmPoolStandbySelector    = "app=octogee-gateway-warm,octogee.ai/warm-pool=s,octogee.ai/pool-state=standby"
	WarmSlotLabelKey           = "octogee.ai/warm-slot"
	WarmPoolStateLabelKey      = "octogee.ai/pool-state"
	WarmSlotPodPrefix          = "octogee-warm-"
	WarmSlotSAPrefix           = "octogee-slot-"
	WarmSlotTurnCapPrefix      = "gateway-turn-capability-slot-"
	archiveHomeLifecyclePath   = "/internal/lifecycle/archive-home"
	claimSupervisorPath        = "/internal/lifecycle/claim"
	claimEdgePath              = "/internal/lifecycle/claim-edge"
	defaultSupervisorHealthURL = "/health"
)

// SignedURLMinter mints short-lived GCS V4 signed URLs for home archive upload
// and download during warm-pool freeze and restore.
type SignedURLMinter interface {
	SignURL(ctx context.Context, method, bucket, object string, expires time.Duration) (string, error)
}

// GCSV4URLMinterConfig configures GCSV4URLMinter.
type GCSV4URLMinterConfig struct {
	ServiceAccountEmail string
	PrivateKeyPEM       string
	TokenProvider       compute.TokenProvider
	HTTPClient          *http.Client
	MetadataEmailURL    string
	IAMSignBlobBaseURL  string
	Now                 func() time.Time
}

// GCSV4URLMinter generates Google Cloud Storage V4 signed URLs using either a
// local RSA service account private key or Workload Identity / GCE metadata
// credentials via IAM Credentials API :signBlob.
type GCSV4URLMinter struct {
	saEmail         string
	rsaKey          *rsa.PrivateKey
	tokens          compute.TokenProvider
	httpClient      *http.Client
	metadataEmailEP string
	iamSignBaseURL  string
	now             func() time.Time
	loadErr         error

	emailMu     sync.Mutex
	cachedEmail string
}

func NewGCSV4URLMinter(cfg GCSV4URLMinterConfig) (*GCSV4URLMinter, error) {
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	m := &GCSV4URLMinter{
		saEmail:         strings.TrimSpace(cfg.ServiceAccountEmail),
		tokens:          cfg.TokenProvider,
		httpClient:      httpClient,
		metadataEmailEP: strings.TrimSpace(cfg.MetadataEmailURL),
		iamSignBaseURL:  strings.TrimSpace(cfg.IAMSignBlobBaseURL),
		now:             nowFn,
	}
	if m.metadataEmailEP == "" {
		m.metadataEmailEP = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/email"
	}
	if m.iamSignBaseURL == "" {
		m.iamSignBaseURL = "https://iamcredentials.googleapis.com/v1"
	}

	privPEM := strings.TrimSpace(cfg.PrivateKeyPEM)
	if privPEM == "" {
		if credPath := strings.TrimSpace(os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")); credPath != "" {
			if raw, err := os.ReadFile(credPath); err == nil {
				var creds compute.ServiceAccountCredentials
				if jsonErr := json.Unmarshal(raw, &creds); jsonErr == nil {
					if m.saEmail == "" {
						m.saEmail = strings.TrimSpace(creds.ClientEmail)
					}
					privPEM = strings.TrimSpace(creds.PrivateKey)
				}
			}
		}
	}
	if privPEM != "" {
		key, err := parseRSAPrivateKeyPEM(privPEM)
		if err != nil {
			return nil, fmt.Errorf("parse GCS signing RSA private key: %w", err)
		}
		m.rsaKey = key
	} else if m.tokens == nil {
		m.tokens = &compute.MetadataTokenProvider{Transport: httpClient.Transport}
	}
	return m, nil
}

func parseRSAPrivateKeyPEM(raw string) (*rsa.PrivateKey, error) {
	normalized := strings.ReplaceAll(strings.TrimSpace(raw), `\n`, "\n")
	block, _ := pem.Decode([]byte(normalized))
	if block == nil {
		return nil, errors.New("invalid PEM private key")
	}
	if k, err := x509.ParsePKCS8PrivateKey(block.Bytes); err == nil {
		rk, ok := k.(*rsa.PrivateKey)
		if !ok {
			return nil, errors.New("PKCS8 private key is not RSA")
		}
		return rk, nil
	}
	if rk, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		return rk, nil
	}
	return nil, errors.New("unsupported RSA private key format")
}

func (m *GCSV4URLMinter) resolveEmail(ctx context.Context) (string, error) {
	if m.saEmail != "" {
		return m.saEmail, nil
	}
	m.emailMu.Lock()
	if m.cachedEmail != "" {
		email := m.cachedEmail
		m.emailMu.Unlock()
		return email, nil
	}
	m.emailMu.Unlock()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, m.metadataEmailEP, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch service account email from metadata: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return "", err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("metadata email returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	email := strings.TrimSpace(string(body))
	if email == "" {
		return "", errors.New("metadata server returned empty service account email")
	}
	m.emailMu.Lock()
	m.cachedEmail = email
	m.emailMu.Unlock()
	return email, nil
}

func (m *GCSV4URLMinter) signBytes(ctx context.Context, email string, payload []byte) ([]byte, error) {
	if m.rsaKey != nil {
		sum := sha256.Sum256(payload)
		return rsa.SignPKCS1v15(rand.Reader, m.rsaKey, crypto.SHA256, sum[:])
	}
	if m.tokens == nil {
		return nil, errors.New("no signing key or token provider configured for GCS V4 signed URL")
	}
	tok, err := m.tokens.AccessToken(ctx)
	if err != nil {
		return nil, fmt.Errorf("get IAM signBlob token: %w", err)
	}
	endpoint := strings.TrimRight(m.iamSignBaseURL, "/") + "/projects/-/serviceAccounts/" + url.PathEscape(email) + ":signBlob"
	reqBody, _ := json.Marshal(map[string]string{
		"payload": base64.StdEncoding.EncodeToString(payload),
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("IAM signBlob request: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("IAM signBlob returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	var out struct {
		SignedBlob string `json:"signedBlob"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("decode IAM signBlob response: %w", err)
	}
	sig, err := base64.StdEncoding.DecodeString(out.SignedBlob)
	if err != nil {
		return nil, fmt.Errorf("decode signedBlob base64: %w", err)
	}
	return sig, nil
}

func escapeGCSObjectPath(object string) string {
	parts := strings.Split(strings.TrimLeft(object, "/"), "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

func (m *GCSV4URLMinter) SignURL(ctx context.Context, method, bucket, object string, expires time.Duration) (string, error) {
	if m.loadErr != nil {
		return "", m.loadErr
	}
	method = strings.ToUpper(strings.TrimSpace(method))
	bucket = strings.TrimSpace(bucket)
	object = strings.TrimLeft(strings.TrimSpace(object), "/")
	if method == "" || bucket == "" || object == "" {
		return "", errors.New("SignURL requires non-empty method, bucket, and object")
	}
	if expires <= 0 {
		expires = DefaultWarmSignedURLTTL
	}
	expSec := int64(expires.Seconds())
	if expSec < 1 {
		expSec = 1
	}
	if expSec > 7*24*3600 {
		expSec = 7 * 24 * 3600
	}
	email, err := m.resolveEmail(ctx)
	if err != nil {
		return "", err
	}

	now := m.now().UTC()
	dateStamp := now.Format("20060102")
	amzDate := now.Format("20060102T150405Z")
	credScope := dateStamp + "/auto/storage/goog4_request"
	credential := email + "/" + credScope

	canonicalURI := "/" + url.PathEscape(bucket) + "/" + escapeGCSObjectPath(object)
	params := []struct{ k, v string }{
		{"X-Goog-Algorithm", "GOOG4-RSA-SHA256"},
		{"X-Goog-Credential", credential},
		{"X-Goog-Date", amzDate},
		{"X-Goog-Expires", strconv.FormatInt(expSec, 10)},
		{"X-Goog-SignedHeaders", "host"},
	}
	var qParts []string
	for _, p := range params {
		qParts = append(qParts, url.QueryEscape(p.k)+"="+url.QueryEscape(p.v))
	}
	canonicalQuery := strings.Join(qParts, "&")
	canonicalHeaders := "host:storage.googleapis.com\n"
	signedHeaders := "host"
	canonicalRequest := strings.Join([]string{
		method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		"UNSIGNED-PAYLOAD",
	}, "\n")

	reqDigest := sha256.Sum256([]byte(canonicalRequest))
	stringToSign := strings.Join([]string{
		"GOOG4-RSA-SHA256",
		amzDate,
		credScope,
		hex.EncodeToString(reqDigest[:]),
	}, "\n")

	sig, err := m.signBytes(ctx, email, []byte(stringToSign))
	if err != nil {
		return "", err
	}
	return "https://storage.googleapis.com" + canonicalURI + "?" + canonicalQuery + "&X-Goog-Signature=" + hex.EncodeToString(sig), nil
}

// WarmPodBindInfo carries the slot identity and turn-capability public key that
// must be committed to Postgres BEFORE claiming a warm pod over HTTP.
type WarmPodBindInfo struct {
	GatewayID                  string
	SlotID                     string
	ServiceAccountName         string
	PodName                    string
	PodUID                     string
	TurnCapabilityPublicKeyPEM string
	TurnCapabilityKeyID        string
}

// WarmPoolGCSConfig configures WarmPoolGCSDriver.
type WarmPoolGCSConfig struct {
	Client                    KubeRESTClient
	Bucket                    string
	FleetControllerPrivateKey string
	URLMinter                 SignedURLMinter
	GCSDeleter                func(ctx context.Context, bucket, prefix string) error
	PreBindHook               func(ctx context.Context, info WarmPodBindInfo) error
	PostFreezeHook            func(ctx context.Context, gatewayID, slotID string) error
	EdgePort                  int
	SupervisorPort            int
	ControlPlaneNamespace     string
	HTTPClient                *http.Client
	PollInterval              time.Duration
	SignedURLTTL              time.Duration
	Now                       func() time.Time
}

// WarmPoolGCSDriver implements SandboxSleepDriver by archiving /home/node to
// GCS on Freeze and atomically claiming pre-warmed bare "S" standby pods on
// Restore.
type WarmPoolGCSDriver struct {
	client            KubeRESTClient
	bucket            string
	privateKey        string
	urlMinter         SignedURLMinter
	customGCSDeleter  func(ctx context.Context, bucket, prefix string) error
	defaultGCSDeleter *defaultGCSObjectDeleter
	edgePort          int
	supervisorPort    int
	controlPlaneNS    string
	httpClient        *http.Client
	pollInterval      time.Duration
	signedURLTTL      time.Duration
	now               func() time.Time

	hooksMu        sync.RWMutex
	preBindHook    func(ctx context.Context, info WarmPodBindInfo) error
	postFreezeHook func(ctx context.Context, gatewayID, slotID string) error
}

func NewWarmPoolGCSDriver(cfg WarmPoolGCSConfig) (*WarmPoolGCSDriver, error) {
	if cfg.Client == nil {
		return nil, errors.New("warm-pool-gcs driver requires a Kubernetes client")
	}
	edgePort := cfg.EdgePort
	if edgePort <= 0 {
		edgePort = DefaultEdgePort
	}
	supPort := cfg.SupervisorPort
	if supPort <= 0 {
		supPort = DefaultSupervisorPort
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	signedTTL := cfg.SignedURLTTL
	if signedTTL <= 0 {
		signedTTL = DefaultWarmSignedURLTTL
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	httpClient := cfg.HTTPClient
	if httpClient == nil {
		httpClient = &http.Client{
			Timeout: 30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	minter := cfg.URLMinter
	if minter == nil {
		defaultMinter, err := NewGCSV4URLMinter(GCSV4URLMinterConfig{
			HTTPClient: httpClient,
			Now:        nowFn,
		})
		if err != nil {
			return nil, fmt.Errorf("init default GCS V4 URL minter: %w", err)
		}
		minter = defaultMinter
	}
	var defaultDeleter *defaultGCSObjectDeleter
	if cfg.GCSDeleter == nil {
		defaultDeleter = newDefaultGCSObjectDeleter(httpClient)
	}
	return &WarmPoolGCSDriver{
		client:            cfg.Client,
		bucket:            strings.TrimSpace(cfg.Bucket),
		privateKey:        strings.TrimSpace(cfg.FleetControllerPrivateKey),
		urlMinter:         minter,
		customGCSDeleter:  cfg.GCSDeleter,
		defaultGCSDeleter: defaultDeleter,
		edgePort:          edgePort,
		supervisorPort:    supPort,
		controlPlaneNS:    strings.TrimSpace(cfg.ControlPlaneNamespace),
		httpClient:        httpClient,
		pollInterval:      pollInterval,
		signedURLTTL:      signedTTL,
		now:               nowFn,
		preBindHook:       cfg.PreBindHook,
		postFreezeHook:    cfg.PostFreezeHook,
	}, nil
}

func (*WarmPoolGCSDriver) Name() string {
	return WarmPoolGCSDriverName
}

// SetLifecycleHooks configures Postgres pre-bind and post-freeze hooks after
// driver construction (e.g. when constructed via NewFromConfig).
func (d *WarmPoolGCSDriver) SetLifecycleHooks(
	preBind func(ctx context.Context, info WarmPodBindInfo) error,
	postFreeze func(ctx context.Context, gatewayID, slotID string) error,
) {
	d.hooksMu.Lock()
	d.preBindHook = preBind
	d.postFreezeHook = postFreeze
	d.hooksMu.Unlock()
}

// SetControlPlaneNamespace configures the control-plane namespace used to build
// default Mattermost interaction callback URLs when not explicitly provided.
func (d *WarmPoolGCSDriver) SetControlPlaneNamespace(ns string) {
	d.hooksMu.Lock()
	d.controlPlaneNS = strings.TrimSpace(ns)
	d.hooksMu.Unlock()
}

func (d *WarmPoolGCSDriver) hooks() (
	preBind func(ctx context.Context, info WarmPodBindInfo) error,
	postFreeze func(ctx context.Context, gatewayID, slotID string) error,
	controlNS string,
) {
	d.hooksMu.RLock()
	preBind = d.preBindHook
	postFreeze = d.postFreezeHook
	controlNS = d.controlPlaneNS
	d.hooksMu.RUnlock()
	return preBind, postFreeze, controlNS
}

func warmHomeArchiveObject(gatewayID string, sleepEpoch int64) string {
	return fmt.Sprintf("homes/%s/sleep-e%d.tar.zst", strings.TrimSpace(gatewayID), sleepEpoch)
}

func parseGCSURI(uri, fallbackBucket string) (bucket, object string, ok bool) {
	trimmed := strings.TrimSpace(uri)
	if trimmed == "" {
		return "", "", false
	}
	if strings.HasPrefix(trimmed, "gs://") {
		rest := strings.TrimPrefix(trimmed, "gs://")
		b, obj, found := strings.Cut(rest, "/")
		b = strings.TrimSpace(b)
		obj = strings.TrimLeft(strings.TrimSpace(obj), "/")
		if !found || b == "" || obj == "" {
			return "", "", false
		}
		return b, obj, true
	}
	b := strings.TrimSpace(fallbackBucket)
	obj := strings.TrimLeft(trimmed, "/")
	if b == "" || obj == "" {
		return "", "", false
	}
	return b, obj, true
}

func slotIDFromPod(pod kube.K8sObject) string {
	if slot := strings.TrimSpace(pod.Metadata.Labels[WarmSlotLabelKey]); slot != "" {
		return slot
	}
	if slot, ok := strings.CutPrefix(pod.Metadata.Name, WarmSlotPodPrefix); ok && strings.TrimSpace(slot) != "" {
		return strings.TrimSpace(slot)
	}
	if sa, _ := pod.Spec["serviceAccountName"].(string); strings.HasPrefix(sa, WarmSlotSAPrefix) {
		return strings.TrimPrefix(sa, WarmSlotSAPrefix)
	}
	return ""
}

func podContainerImages(pod kube.K8sObject) (gatewayImage, edgeImage string) {
	containers, _ := pod.Spec["containers"].([]any)
	for _, raw := range containers {
		c, _ := raw.(map[string]any)
		if c == nil {
			continue
		}
		name, _ := c["name"].(string)
		img, _ := c["image"].(string)
		switch name {
		case DefaultGatewayContainerName:
			gatewayImage = strings.TrimSpace(img)
		case "gateway-edge":
			edgeImage = strings.TrimSpace(img)
		}
	}
	return gatewayImage, edgeImage
}

func podMatchesTargetImages(pod kube.K8sObject, target GatewaySleepTarget) bool {
	wantGW := strings.TrimSpace(target.GatewayImage)
	wantEdge := strings.TrimSpace(target.EdgeImage)
	if wantGW == "" && wantEdge == "" {
		return true
	}
	gotGW, gotEdge := podContainerImages(pod)
	if wantGW != "" && gotGW != wantGW {
		return false
	}
	if wantEdge != "" && gotEdge != wantEdge {
		return false
	}
	return true
}

func podPath(namespace, podName string) string {
	return podsCollectionPath(namespace) + "/" + url.PathEscape(podName)
}

func secretPath(namespace, secretName string) string {
	return "/api/v1/namespaces/" + url.PathEscape(defaultNamespace(namespace)) + "/secrets/" + url.PathEscape(secretName)
}

func serviceAccountPath(namespace, saName string) string {
	return "/api/v1/namespaces/" + url.PathEscape(defaultNamespace(namespace)) + "/serviceaccounts/" + url.PathEscape(saName)
}

func (d *WarmPoolGCSDriver) signedLifecyclePost(ctx context.Context, baseURL, routePath, gatewayID, opID string, body any) (int, []byte, error) {
	raw, err := json.Marshal(body)
	if err != nil {
		return 0, nil, err
	}
	nowMs := d.now().UnixMilli()
	jobID := heartbeat.GatewayScopedJobID(opID, gatewayID)

	type respRes struct {
		status int
		body   []byte
	}
	res, err := heartbeat.SendSignedFleetHTTPWithLegacyFallback(
		d.privateKey,
		heartbeat.FleetHTTPRequest{
			Method:  http.MethodPost,
			Path:    routePath,
			JobID:   jobID,
			RawBody: string(raw),
		},
		nowMs,
		func(sig string) (int, respRes, func(), error) {
			req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(baseURL, "/")+routePath, bytes.NewReader(raw))
			if reqErr != nil {
				return 0, respRes{}, nil, reqErr
			}
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set(heartbeat.SignatureHeader, sig)
			resp, doErr := d.httpClient.Do(req)
			if doErr != nil {
				return 0, respRes{}, nil, doErr
			}
			defer resp.Body.Close()
			b, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
			if readErr != nil {
				return resp.StatusCode, respRes{}, nil, readErr
			}
			return resp.StatusCode, respRes{status: resp.StatusCode, body: b}, nil, nil
		},
	)
	if err != nil {
		return 0, nil, err
	}
	return res.status, res.body, nil
}

func (d *WarmPoolGCSDriver) deleteSlotResources(ctx context.Context, ns, slotID string) error {
	if strings.TrimSpace(slotID) == "" {
		return nil
	}
	var errs []error
	if _, err := d.client.Delete(ctx, serviceAccountPath(ns, WarmSlotSAPrefix+slotID), nil); err != nil && !kube.IsNotFoundError(err) {
		errs = append(errs, fmt.Errorf("delete slot service account %s/%s: %w", ns, WarmSlotSAPrefix+slotID, err))
	}
	if _, err := d.client.Delete(ctx, secretPath(ns, WarmSlotTurnCapPrefix+slotID), nil); err != nil && !kube.IsNotFoundError(err) {
		errs = append(errs, fmt.Errorf("delete slot turn capability secret %s/%s: %w", ns, WarmSlotTurnCapPrefix+slotID, err))
	}
	return errors.Join(errs...)
}

func (d *WarmPoolGCSDriver) Freeze(ctx context.Context, target GatewaySleepTarget) (SnapshotRef, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return SnapshotRef{}, errors.New("warm-pool-gcs Freeze requires gatewayId")
	}
	if d.bucket == "" {
		return SnapshotRef{}, errors.New("warm-pool-gcs Freeze requires configured GCS bucket")
	}
	ns := defaultNamespace(target.Namespace)

	podInfo, err := resolveActiveGatewayPod(ctx, d.client, ns, target.GatewayID, target.PodName, target.PodUID)
	if err != nil {
		return SnapshotRef{}, fmt.Errorf("resolve active pod for freeze %s: %w", target.GatewayID, err)
	}
	if podInfo.PodIP == "" {
		return SnapshotRef{}, fmt.Errorf("active pod %s/%s has no podIP", ns, podInfo.Name)
	}
	var fullPod kube.K8sObject
	found, err := d.client.Get(ctx, podPath(ns, podInfo.Name), &fullPod)
	if err != nil {
		return SnapshotRef{}, fmt.Errorf("read active pod %s/%s: %w", ns, podInfo.Name, err)
	}
	slotID := ""
	if found {
		slotID = slotIDFromPod(fullPod)
	} else {
		slotID = strings.TrimPrefix(podInfo.Name, WarmSlotPodPrefix)
		if slotID == podInfo.Name {
			slotID = ""
		}
	}

	object := warmHomeArchiveObject(target.GatewayID, target.SleepEpoch)
	putURL, err := d.urlMinter.SignURL(ctx, http.MethodPut, d.bucket, object, d.signedURLTTL)
	if err != nil {
		return SnapshotRef{}, fmt.Errorf("mint archive-home PUT URL for %s: %w", target.GatewayID, err)
	}

	supBase := "http://" + net.JoinHostPort(podInfo.PodIP, strconv.Itoa(d.supervisorPort))
	opID := fmt.Sprintf("archive-home-%d", target.SleepEpoch)
	status, body, err := d.signedLifecyclePost(ctx, supBase, archiveHomeLifecyclePath, target.GatewayID, opID, map[string]any{
		"putUrl":    putURL,
		"gatewayId": target.GatewayID,
		"epoch":     target.SleepEpoch,
	})
	if err != nil {
		return SnapshotRef{}, fmt.Errorf("archive-home call to %s: %w", podInfo.Name, err)
	}
	if status < 200 || status >= 300 {
		return SnapshotRef{}, fmt.Errorf("archive-home returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
	}
	var archiveResp struct {
		OK        bool   `json:"ok"`
		SizeBytes int64  `json:"sizeBytes"`
		SHA256    string `json:"sha256"`
	}
	if err := json.Unmarshal(body, &archiveResp); err != nil {
		return SnapshotRef{}, fmt.Errorf("decode archive-home response: %w", err)
	}
	if !archiveResp.OK {
		return SnapshotRef{}, errors.New("archive-home reported ok=false")
	}

	if _, err := d.client.Delete(ctx, podPath(ns, podInfo.Name), nil); err != nil && !kube.IsNotFoundError(err) {
		return SnapshotRef{}, fmt.Errorf("delete claimed warm pod %s/%s: %w", ns, podInfo.Name, err)
	}

	_, postFreeze, _ := d.hooks()
	if postFreeze != nil {
		if err := postFreeze(ctx, target.GatewayID, slotID); err != nil {
			return SnapshotRef{}, fmt.Errorf("post-freeze unbind for %s: %w", target.GatewayID, err)
		}
	}
	if err := d.deleteSlotResources(ctx, ns, slotID); err != nil {
		return SnapshotRef{}, err
	}

	return SnapshotRef{
		Driver:      WarmPoolGCSDriverName,
		ID:          fmt.Sprintf("gs://%s/%s", d.bucket, object),
		PayloadHash: target.PayloadHash,
		Release:     target.Release,
		CreatedAt:   d.now().UnixMilli(),
		SizeBytes:   archiveResp.SizeBytes,
	}, nil
}

func readSecretKeys(ctx context.Context, client KubeRESTClient, ns, secretName string) (map[string]string, map[string]string, error) {
	var sec map[string]any
	found, err := client.Get(ctx, secretPath(ns, secretName), &sec)
	if err != nil {
		return nil, nil, fmt.Errorf("read secret %s/%s: %w", ns, secretName, err)
	}
	if !found {
		return nil, nil, fmt.Errorf("secret %s/%s not found", ns, secretName)
	}
	decoded := map[string]string{}
	if data, ok := sec["data"].(map[string]any); ok {
		for k, raw := range data {
			b64, _ := raw.(string)
			if b64 == "" {
				continue
			}
			b, decErr := base64.StdEncoding.DecodeString(b64)
			if decErr != nil {
				return nil, nil, fmt.Errorf("decode secret %s/%s key %q: %w", ns, secretName, k, decErr)
			}
			decoded[k] = string(b)
		}
	}
	anns := map[string]string{}
	if meta, ok := sec["metadata"].(map[string]any); ok {
		if rawAnns, ok := meta["annotations"].(map[string]any); ok {
			for k, v := range rawAnns {
				if s, ok := v.(string); ok {
					anns[k] = s
				}
			}
		}
	}
	return decoded, anns, nil
}

func extractTurnCapPublicKey(data, anns map[string]string) (pubPEM, kid string, err error) {
	pubPEM = data["public-key"]
	if strings.TrimSpace(pubPEM) == "" {
		pubPEM = anns["octogee.ai/public-key"]
	}
	kid = strings.TrimSpace(data["kid"])
	if kid == "" {
		kid = strings.TrimSpace(anns["octogee.ai/kid"])
	}
	if strings.TrimSpace(pubPEM) != "" && kid != "" {
		return pubPEM, kid, nil
	}
	privRaw := strings.TrimSpace(data["private-key"])
	if privRaw == "" {
		return "", "", errors.New("slot turn capability secret missing public-key and private-key")
	}
	priv, err := turncap.ParsePrivateKeyPEM(privRaw)
	if err != nil {
		return "", "", fmt.Errorf("parse slot turn capability private-key: %w", err)
	}
	pub, ok := priv.Public().(ed25519.PublicKey)
	if !ok {
		return "", "", errors.New("slot turn capability key is not Ed25519")
	}
	pubDER, err := x509.MarshalPKIXPublicKey(pub)
	if err != nil {
		return "", "", err
	}
	pubPEM = string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: pubDER}))
	kid = turncap.KeyIDFromPublicKey(pub)
	return pubPEM, kid, nil
}

func (d *WarmPoolGCSDriver) waitForNonStandbyHealth(ctx context.Context, healthURL string) error {
	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return fmt.Errorf("build health request %s: %w", healthURL, err)
		}
		resp, doErr := d.httpClient.Do(req)
		if doErr == nil {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 300 {
				var parsed struct {
					Status string `json:"status"`
				}
				if json.Unmarshal(body, &parsed) == nil && parsed.Status != "" && parsed.Status != "standby" {
					return nil
				}
				lastErr = fmt.Errorf("status=%q from %s", parsed.Status, healthURL)
			} else {
				lastErr = fmt.Errorf("HTTP %d from %s", resp.StatusCode, healthURL)
			}
		} else {
			lastErr = doErr
		}
		if err := sleepContext(ctx, d.pollInterval); err != nil {
			if lastErr != nil {
				return fmt.Errorf("warm pod readiness failed for %s (%v): %w", healthURL, lastErr, err)
			}
			return fmt.Errorf("warm pod readiness timed out for %s: %w", healthURL, err)
		}
	}
}

func (d *WarmPoolGCSDriver) Restore(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) (WakeResult, error) {
	if strings.TrimSpace(target.GatewayID) == "" {
		return WakeResult{}, errors.New("warm-pool-gcs Restore requires gatewayId")
	}
	started := d.now()
	ns := defaultNamespace(target.Namespace)

	var list kube.K8sList[kube.K8sObject]
	if err := d.client.List(ctx, podsCollectionPath(ns), map[string]string{
		"labelSelector": WarmPoolStandbySelector,
	}, &list); err != nil {
		return WakeResult{}, fmt.Errorf("list standby warm pods: %w", err)
	}

	candidates := make([]kube.K8sObject, 0, len(list.Items))
	for _, item := range list.Items {
		if _, ready := isPodReady(item); !ready {
			continue
		}
		if !podMatchesTargetImages(item, target) {
			continue
		}
		candidates = append(candidates, item)
	}
	sort.Slice(candidates, func(i, j int) bool {
		return candidates[i].Metadata.Name < candidates[j].Metadata.Name
	})

	revisionID := strings.TrimSpace(target.RevisionID)
	if revisionID == "" {
		revisionID = target.GatewayID
	}

	var claimedPod *kube.K8sObject
	var claimedInfo GatewayPodInfo
	for i := range candidates {
		cand := candidates[i]
		meta := map[string]any{
			"resourceVersion": cand.Metadata.ResourceVersion,
			"labels": map[string]any{
				"app":                 "octogee-gateway",
				"gateway-id":          target.GatewayID,
				"gateway-instance":    revisionID,
				"gateway-class":       "isolated",
				"tier":                "s",
				WarmPoolStateLabelKey: "claimed",
			},
		}
		if strings.TrimSpace(cand.Metadata.UID) != "" {
			meta["uid"] = cand.Metadata.UID
		}
		patch := map[string]any{"metadata": meta}
		var updated kube.K8sObject
		err := d.client.PatchJSONMerge(ctx, podPath(ns, cand.Metadata.Name), patch, &updated)
		if err != nil {
			if kube.IsConflictError(err) || kube.IsNotFoundError(err) {
				continue
			}
			return WakeResult{}, fmt.Errorf("claim standby pod %s/%s: %w", ns, cand.Metadata.Name, err)
		}
		if updated.Metadata.Name == "" {
			updated = cand
		}
		claimedPod = &updated
		claimedInfo = extractPodInfo(updated)
		if claimedInfo.PodIP == "" {
			claimedInfo = extractPodInfo(cand)
		}
		break
	}
	if claimedPod == nil {
		return WakeResult{}, fmt.Errorf("no ready standby warm pod available for gateway %s in namespace %s", target.GatewayID, ns)
	}

	slotID := slotIDFromPod(*claimedPod)
	rollbackClaim := func(unbind bool) {
		rbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, _ = d.client.Delete(rbCtx, podPath(ns, claimedInfo.Name), nil)
		if unbind {
			_, postFreeze, _ := d.hooks()
			if postFreeze != nil {
				_ = postFreeze(rbCtx, target.GatewayID, slotID)
			}
		}
		_ = d.deleteSlotResources(rbCtx, ns, slotID)
	}

	turnSecretName := WarmSlotTurnCapPrefix + slotID
	var turnPubPEM, turnKID string
	if slotID != "" {
		turnData, turnAnns, err := readSecretKeys(ctx, d.client, ns, turnSecretName)
		if err != nil {
			rollbackClaim(false)
			return WakeResult{}, fmt.Errorf("read slot turn capability secret %s: %w", turnSecretName, err)
		}
		turnPubPEM, turnKID, err = extractTurnCapPublicKey(turnData, turnAnns)
		if err != nil {
			rollbackClaim(false)
			return WakeResult{}, fmt.Errorf("parse slot turn capability secret %s: %w", turnSecretName, err)
		}
	}

	// Commit service_account_name, ephemeralWriter, and turn capability key in
	// Postgres BEFORE calling the pod so TokenReview-authenticated requests to
	// platform-api succeed immediately on claim.
	preBind, _, controlNS := d.hooks()
	if preBind != nil {
		saName := WarmSlotSAPrefix + slotID
		if slotID == "" {
			saName, _ = claimedPod.Spec["serviceAccountName"].(string)
		}
		if err := preBind(ctx, WarmPodBindInfo{
			GatewayID:                  target.GatewayID,
			SlotID:                     slotID,
			ServiceAccountName:         saName,
			PodName:                    claimedInfo.Name,
			PodUID:                     claimedInfo.UID,
			TurnCapabilityPublicKeyPEM: turnPubPEM,
			TurnCapabilityKeyID:        turnKID,
		}); err != nil {
			rollbackClaim(false)
			return WakeResult{}, fmt.Errorf("pre-bind gateway %s to slot %s: %w", target.GatewayID, slotID, err)
		}
	}

	authSecretName := kube.DefaultGatewayAuthSecretName(target.GatewayID)
	authData, _, err := readSecretKeys(ctx, d.client, ns, authSecretName)
	if err != nil {
		rollbackClaim(true)
		return WakeResult{}, fmt.Errorf("read gateway auth secret %s: %w", authSecretName, err)
	}
	gwToken := authData["token"]
	agentStoreDSN := authData["agent-store-dsn"]

	// Unlike CRIU snapshots, /home/node tar.zst archives are compatible across
	// cold_upgrade release bumps; preserve and extract ref.ID whenever present.
	snapshotDownloadURL := ""
	if bucket, object, ok := parseGCSURI(ref.ID, d.bucket); ok {
		signedGet, signErr := d.urlMinter.SignURL(ctx, http.MethodGet, bucket, object, d.signedURLTTL)
		if signErr != nil {
			rollbackClaim(true)
			return WakeResult{}, fmt.Errorf("mint archive download URL for %s: %w", target.GatewayID, signErr)
		}
		snapshotDownloadURL = signedGet
	}

	mmCallbackURL := strings.TrimSpace(target.MMInteractionsCallbackBaseURL)
	if mmCallbackURL == "" {
		cbNS := controlNS
		if cbNS == "" {
			cbNS = ns
		}
		mmCallbackURL = fmt.Sprintf("http://mattermost-callback-router.%s.svc.cluster.local:3001/internal/openclaw/mattermost/%s", cbNS, target.GatewayID)
	}

	edgeOrigin := edgeOriginForPodIP(claimedInfo.PodIP, d.edgePort)
	supOrigin := "http://" + net.JoinHostPort(claimedInfo.PodIP, strconv.Itoa(d.supervisorPort))

	var wg sync.WaitGroup
	var edgeErr, supErr error

	wg.Add(2)
	go func() {
		defer wg.Done()
		st, body, callErr := d.signedLifecyclePost(ctx, edgeOrigin, claimEdgePath, target.GatewayID, "claim-edge", map[string]any{
			"gatewayId":            target.GatewayID,
			"revisionId":           revisionID,
			"openclawGatewayToken": gwToken,
			"agentStoreDsn":        agentStoreDSN,
		})
		if callErr != nil {
			edgeErr = fmt.Errorf("claim-edge call failed: %w", callErr)
			return
		}
		if st < 200 || st >= 300 {
			edgeErr = fmt.Errorf("claim-edge returned HTTP %d: %s", st, strings.TrimSpace(string(body)))
			return
		}
		var out struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(body, &out); err != nil || !out.OK {
			edgeErr = fmt.Errorf("claim-edge did not return ok=true: %s", strings.TrimSpace(string(body)))
		}
	}()

	go func() {
		defer wg.Done()
		st, body, callErr := d.signedLifecyclePost(ctx, supOrigin, claimSupervisorPath, target.GatewayID, "claim", map[string]any{
			"gatewayId":                     target.GatewayID,
			"revisionId":                    revisionID,
			"ownerUid":                      target.OwnerUID,
			"builderSlug":                   target.BuilderSlug,
			"openclawGatewayToken":          gwToken,
			"agentStoreDsn":                 agentStoreDSN,
			"mmInteractionsCallbackBaseUrl": mmCallbackURL,
			"snapshotDownloadUrl":           snapshotDownloadURL,
		})
		if callErr != nil {
			supErr = fmt.Errorf("claim call failed: %w", callErr)
			return
		}
		if st < 200 || st >= 300 {
			supErr = fmt.Errorf("claim returned HTTP %d: %s", st, strings.TrimSpace(string(body)))
			return
		}
		var out struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(body, &out); err != nil || !out.OK {
			supErr = fmt.Errorf("claim did not return ok=true: %s", strings.TrimSpace(string(body)))
		}
	}()

	wg.Wait()
	if err := errors.Join(edgeErr, supErr); err != nil {
		rollbackClaim(true)
		return WakeResult{}, err
	}

	var edgeHealthErr, supHealthErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		edgeHealthErr = d.waitForNonStandbyHealth(ctx, edgeOrigin+DefaultEdgeHealthPath)
	}()
	go func() {
		defer wg.Done()
		supHealthErr = d.waitForNonStandbyHealth(ctx, supOrigin+defaultSupervisorHealthURL)
	}()
	wg.Wait()
	if err := errors.Join(edgeHealthErr, supHealthErr); err != nil {
		rollbackClaim(true)
		return WakeResult{}, err
	}

	return WakeResult{
		Origin:        edgeOrigin,
		PodName:       claimedInfo.Name,
		PodUID:        claimedInfo.UID,
		WakeLatencyMs: d.now().Sub(started).Milliseconds(),
		CacheTier:     "warm",
	}, nil
}

func (d *WarmPoolGCSDriver) DeleteSnapshot(ctx context.Context, target GatewaySleepTarget, ref SnapshotRef) error {
	gwID := strings.TrimSpace(target.GatewayID)
	if gwID == "" {
		return nil
	}
	bucket := d.bucket
	if parsedBucket, _, ok := parseGCSURI(ref.ID, d.bucket); ok {
		bucket = parsedBucket
	}
	if bucket == "" {
		return nil
	}
	prefix := "homes/" + gwID + "/"
	if d.customGCSDeleter != nil {
		return d.customGCSDeleter(ctx, bucket, prefix)
	}
	if d.defaultGCSDeleter == nil {
		return nil
	}
	return d.defaultGCSDeleter.deleteVerified(ctx, bucket, prefix, nil)
}
