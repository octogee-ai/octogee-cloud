package controller

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	pool "github.com/octogee-ai/octogee-cloud/core/go/openshellpool"
	"github.com/octogee-ai/octogee-cloud/fleet-controller/go/internal/migration"
)

// There is intentionally no operator-supplied URL, proxy, role or gateway
// credential path. Only the fleet controller can mount this dedicated pin.
const fleetPoolURL = "https://openshell-pool.octogee-openshell-test.svc:9443/v1/command"
const fleetTLSDir = "/var/run/openshell-fleet/"
const fleetConfigEnv = "OCTOGEE_TEST_OPENSHELL_FLEET_JSON"

type fleetOwner struct {
	UID      string   `json:"uid"`
	Slug     string   `json:"slug"`
	TenantID string   `json:"tenantId"`
	Projects []string `json:"projects"`
}
type fleetConfig struct {
	Region    string         `json:"region"`
	Owners    []fleetOwner   `json:"owners"`
	Resources pool.Resources `json:"resources"`
	Drain     bool           `json:"drain"`
}
type fleetPool struct {
	fleetConfig
	command func(context.Context, pool.Command) (pool.Result, error)
}

var errFleetConfig = errors.New("invalid TEST OpenShell fleet configuration")
var errFleetWait = dependencyWait("waiting for OpenShell fleet verification")

// Go merges duplicate fields (even across repeated owner arrays) and
// ignores null for a bool. Reject ambiguous input before decoding the
// typed opt-in. The deepest legal value is an owner's project name.
func validFleetValue(dec *json.Decoder, depth int) bool {
	token, err := dec.Token()
	if err != nil || token == nil || depth > 4 {
		return false
	}
	opening, container := token.(json.Delim)
	if !container {
		return true
	}
	if opening != '{' && opening != '[' {
		return false
	}
	var keys []string
	for dec.More() {
		if opening == '{' {
			raw, err := dec.Token()
			key, ok := raw.(string)
			// Resources has the widest set of keys in this schema.
			if err != nil || !ok || len(keys) >= 6 {
				return false
			}
			for _, prev := range keys {
				if strings.EqualFold(prev, key) {
					return false
				}
			}
			keys = append(keys, key)
		}
		if !validFleetValue(dec, depth+1) {
			return false
		}
	}
	_, err = dec.Token()
	return err == nil
}

func parseFleetConfig(raw string) (fleetConfig, error) {
	var cfg fleetConfig
	if !validFleetValue(json.NewDecoder(strings.NewReader(raw)), 0) {
		return cfg, errFleetConfig
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&cfg) != nil || dec.Decode(new(any)) != io.EOF {
		return cfg, errFleetConfig
	}
	r := cfg.Resources
	if r.Slots != 1 || r.MemoryMiB <= 0 || r.Tasks <= 0 || r.DiskMiB <= 0 || r.Inodes <= 0 || r.MilliCPU <= 0 || !pool.ValidWorkerID(cfg.Region) || len(cfg.Owners) == 0 {
		return cfg, errFleetConfig
	}
	owners, agents := map[string]bool{}, map[string]bool{}
	for _, o := range cfg.Owners {
		if !pool.ValidWorkerID(o.UID) || !pool.ValidWorkerID(o.TenantID) || !registryPart.MatchString(o.Slug) || owners[o.UID] {
			return cfg, errFleetConfig
		}
		owners[o.UID] = true
		for _, project := range o.Projects {
			if !registryPart.MatchString(project) {
				return cfg, errFleetConfig
			}
		}
		ids := migration.DeriveUserOpenShellAgentIDs(o.Slug, o.Projects)
		if len(ids) != len(o.Projects)+1 {
			return cfg, errFleetConfig
		}
		for _, id := range ids {
			if agents[id] || !pool.ValidWorkerID(id) {
				return cfg, errFleetConfig
			}
			agents[id] = true
		}
	}
	// Limit both total work and worst-case time between lease observations.
	if len(agents) > 4 {
		return cfg, errFleetConfig
	}
	return cfg, nil
}

func newFleetPool(target deploymentTarget, raw string) (*fleetPool, error) {
	if raw == "" {
		return nil, nil
	}
	if target.Environment != "test" || !strings.HasSuffix(target.ClusterProjectID, "-test") {
		return nil, errFleetConfig
	}
	cfg, err := parseFleetConfig(raw)
	if err != nil {
		return nil, err
	}
	pair, err := tls.LoadX509KeyPair(fleetTLSDir+"tls.crt", fleetTLSDir+"tls.key")
	if err != nil {
		return nil, errFleetConfig
	}
	roots := x509.NewCertPool()
	ca, err := os.ReadFile(fleetTLSDir + "ca.crt")
	if err != nil || !roots.AppendCertsFromPEM(ca) {
		return nil, errFleetConfig
	}
	client := &http.Client{
		Transport:     &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, Certificates: []tls.Certificate{pair}}, DisableKeepAlives: true, DisableCompression: true, MaxConnsPerHost: 4, MaxResponseHeaderBytes: 8192},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }, Timeout: 5 * time.Second,
	}
	return &fleetPool{fleetConfig: cfg, command: fleetCommandClient(client)}, nil
}

func fleetCommandClient(client *http.Client) func(context.Context, pool.Command) (pool.Result, error) {
	return func(ctx context.Context, c pool.Command) (pool.Result, error) {
		var empty pool.Result
		data, err := json.Marshal(c)
		if err != nil {
			return empty, errFleetWait
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, fleetPoolURL, bytes.NewReader(data))
		if err != nil {
			return empty, errFleetWait
		}
		req.Header.Set("Content-Type", "application/json")
		res, err := client.Do(req)
		if err != nil {
			return empty, errFleetWait
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK {
			return empty, errFleetWait
		}
		body, err := io.ReadAll(io.LimitReader(res.Body, 16385))
		var result pool.Result
		if err != nil || len(body) > 16384 || json.Unmarshal(body, &result) != nil {
			return empty, errFleetWait
		}
		return result, nil
	}
}
