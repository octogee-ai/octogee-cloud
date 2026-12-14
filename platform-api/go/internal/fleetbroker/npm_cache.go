package fleetbroker

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"os"
	"regexp"
	"sync"
	"time"
)

const (
	NpmCacheCapabilityAudience      = "octogee-npm-cache-proxy"
	NpmCacheCapabilityTTL           = 10 * time.Minute
	NpmCacheCapabilityMaxRequests   = 4096
	NpmCacheCapabilityIssueInterval = 5 * time.Second
	NpmCacheCapabilityMaxStored     = 4096
)

var (
	npmCapTokenRe     = regexp.MustCompile(`^[A-Za-z0-9_-]{43,128}$`)
	k8sNamespaceRe    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	ErrRateLimitedCap = errors.New("rate-limited")
	ErrCapacityCap    = errors.New("capacity-exhausted")
)

type NpmCacheCapabilitySubject struct {
	GatewayID string `json:"gatewayId"`
	UID       string `json:"uid"`
	PodUID    string `json:"podUid"`
}

type NpmCacheRegistryCredentials struct {
	RegistryURL string `json:"registryUrl"`
	Token       string `json:"token"`
	ExpiresAt   string `json:"expiresAt"`
}

type NpmCacheCapabilityAuthorization struct {
	GatewayID   string `json:"gatewayId"`
	UID         string `json:"uid"`
	PodUID      string `json:"podUid"`
	Audience    string `json:"audience"`
	ExpiresAt   string `json:"expiresAt"`
	MaxRequests int    `json:"maxRequests"`
}

type storedCapability struct {
	subject   NpmCacheCapabilitySubject
	audience  string
	expiresAt int64
	issuedAt  int64
}

type NpmCacheCapabilityStore interface {
	Issue(subject NpmCacheCapabilitySubject, registryURL string, nowMs int64) (NpmCacheRegistryCredentials, error)
	Authorize(token string, nowMs int64) (*NpmCacheCapabilityAuthorization, error)
}

type InMemoryNpmCacheCapabilityStore struct {
	mu              sync.Mutex
	capabilities    map[string]storedCapability
	activeBySubject map[string]string
	randomToken     func() string
	maxStored       int
}

func defaultRandomCapToken() string {
	var raw [32]byte
	_, _ = rand.Read(raw[:])
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func NewInMemoryNpmCacheCapabilityStore(maxStored int, randomToken func() string) *InMemoryNpmCacheCapabilityStore {
	if maxStored <= 0 {
		maxStored = NpmCacheCapabilityMaxStored
	}
	if randomToken == nil {
		randomToken = defaultRandomCapToken
	}
	return &InMemoryNpmCacheCapabilityStore{
		capabilities:    make(map[string]storedCapability),
		activeBySubject: make(map[string]string),
		randomToken:     randomToken,
		maxStored:       maxStored,
	}
}

func NpmCacheCapabilityDigest(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

func npmSubjectKey(s NpmCacheCapabilitySubject) string {
	return s.GatewayID + "\x00" + s.UID + "\x00" + s.PodUID
}

func (s *InMemoryNpmCacheCapabilityStore) deleteLocked(digest string, stored storedCapability) {
	delete(s.capabilities, digest)
	sk := npmSubjectKey(stored.subject)
	if s.activeBySubject[sk] == digest {
		delete(s.activeBySubject, sk)
	}
}

func (s *InMemoryNpmCacheCapabilityStore) pruneExpiredLocked(nowMs int64) {
	for digest, stored := range s.capabilities {
		if stored.expiresAt <= nowMs {
			s.deleteLocked(digest, stored)
		}
	}
}

func (s *InMemoryNpmCacheCapabilityStore) Issue(subject NpmCacheCapabilitySubject, registryURL string, nowMs int64) (NpmCacheRegistryCredentials, error) {
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	s.pruneExpiredLocked(nowMs)
	sk := npmSubjectKey(subject)
	if prevDigest, ok := s.activeBySubject[sk]; ok {
		if prev, exists := s.capabilities[prevDigest]; exists {
			if nowMs-prev.issuedAt < NpmCacheCapabilityIssueInterval.Milliseconds() {
				return NpmCacheRegistryCredentials{}, ErrRateLimitedCap
			}
		}
		delete(s.capabilities, prevDigest)
	}
	if len(s.capabilities) >= s.maxStored {
		return NpmCacheRegistryCredentials{}, ErrCapacityCap
	}
	tok := s.randomToken()
	if !npmCapTokenRe.MatchString(tok) {
		return NpmCacheRegistryCredentials{}, errors.New("invalid npm cache capability entropy")
	}
	digest := NpmCacheCapabilityDigest(tok)
	if _, exists := s.capabilities[digest]; exists {
		return NpmCacheRegistryCredentials{}, errors.New("npm cache capability collision")
	}
	expMs := nowMs + NpmCacheCapabilityTTL.Milliseconds()
	s.capabilities[digest] = storedCapability{
		subject:   subject,
		audience:  NpmCacheCapabilityAudience,
		issuedAt:  nowMs,
		expiresAt: expMs,
	}
	s.activeBySubject[sk] = digest
	return NpmCacheRegistryCredentials{
		RegistryURL: registryURL,
		Token:       tok,
		ExpiresAt:   time.UnixMilli(expMs).UTC().Format(time.RFC3339),
	}, nil
}

func (s *InMemoryNpmCacheCapabilityStore) Authorize(token string, nowMs int64) (*NpmCacheCapabilityAuthorization, error) {
	if !npmCapTokenRe.MatchString(token) {
		return nil, nil
	}
	if nowMs == 0 {
		nowMs = time.Now().UnixMilli()
	}
	digest := NpmCacheCapabilityDigest(token)
	s.mu.Lock()
	defer s.mu.Unlock()

	stored, ok := s.capabilities[digest]
	if !ok {
		return nil, nil
	}
	if stored.expiresAt <= nowMs {
		s.deleteLocked(digest, stored)
		return nil, nil
	}
	return &NpmCacheCapabilityAuthorization{
		GatewayID:   stored.subject.GatewayID,
		UID:         stored.subject.UID,
		PodUID:      stored.subject.PodUID,
		Audience:    stored.audience,
		ExpiresAt:   time.UnixMilli(stored.expiresAt).UTC().Format(time.RFC3339),
		MaxRequests: NpmCacheCapabilityMaxRequests,
	}, nil
}

func NpmCacheProxyRegistryURL(namespace string) (string, error) {
	if namespace == "" {
		namespace = os.Getenv("K8S_NAMESPACE")
	}
	if namespace == "" {
		namespace = "octogee"
	}
	if !k8sNamespaceRe.MatchString(namespace) {
		return "", errors.New("invalid Kubernetes namespace for npm cache proxy")
	}
	return "http://octogee-npm-cache-proxy." + namespace + ".svc.cluster.local:3005/", nil
}
