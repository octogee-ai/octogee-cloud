package surge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"regexp"
	"time"
)

var (
	stateStoreIDRe     = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	stateStoreSchemaRe = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
)

type PodStateStore struct {
	StoreID string `json:"storeId"`
	Schema  string `json:"schema"`
}

func (s PodStateStore) Valid() bool {
	return stateStoreIDRe.MatchString(s.StoreID) && stateStoreSchemaRe.MatchString(s.Schema)
}

func (c *SurgeRuntimeClient) ReadPodStateStore(ctx context.Context, pod SurgePod) (PodStateStore, error) {
	if net.ParseIP(pod.PodIP) == nil || pod.UID == "" || !pod.Ready || pod.Terminating || pod.CrashLooping || !pod.GatewayContainerRunning {
		return PodStateStore{}, errors.New("pod is not a ready gateway")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.podBaseURL(pod)+"/health", nil)
	if err != nil {
		return PodStateStore{}, err
	}
	resp, err := (&http.Client{Transport: c.Transport, Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return PodStateStore{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return PodStateStore{}, fmt.Errorf("/health returned HTTP %d", resp.StatusCode)
	}
	var health struct {
		PodUID     string         `json:"podUid"`
		Status     string         `json:"status"`
		StateStore *PodStateStore `json:"stateStore"`
	}
	const limit = 64 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return PodStateStore{}, err
	}
	if len(body) > limit {
		return PodStateStore{}, errors.New("oversized pod health response")
	}
	if err := json.Unmarshal(body, &health); err != nil {
		return PodStateStore{}, err
	}
	if health.PodUID != pod.UID || health.Status != "ready" || health.StateStore == nil ||
		!health.StateStore.Valid() {
		return PodStateStore{}, errors.New("pod does not report its state store")
	}
	return *health.StateStore, nil
}
