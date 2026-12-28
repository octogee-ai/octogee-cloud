package sleepwake

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
)

const (
	Audience              = "octogee-fleet-sleep"
	DefaultTokenFile      = "/var/run/secrets/octogee-fleet-sleep/token"
	EnvControllerURL      = "SLEEP_WAKE_CONTROLLER_URL"
	EnvTokenFile          = "SLEEP_WAKE_SA_TOKEN_FILE"
	defaultRequestTimeout = 5 * time.Second
	defaultMaxConcurrent  = 64
	maxResponseDrainBytes = 4096

	ReasonHTTP               = "http"
	ReasonWS                 = "ws"
	ReasonMattermostPost     = "mattermost_post"
	ReasonMattermostCallback = "mattermost_callback"
	ReasonSchedule           = "schedule"
	ReasonMigration          = "migration"
	ReasonAdmin              = "admin"
)

var (
	validGatewayIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)
	validReasons     = map[string]struct{}{
		ReasonHTTP:               {},
		ReasonWS:                 {},
		ReasonMattermostPost:     {},
		ReasonMattermostCallback: {},
		ReasonSchedule:           {},
		ReasonMigration:          {},
		ReasonAdmin:              {},
	}
)

// Waker triggers non-blocking asynchronous wakes for sleeping gateways.
type Waker interface {
	WakeAsync(gatewayID, reason string)
	WakeAsyncForEvent(gatewayID, reason string, occurredAtMs int64)
}

type ClientOptions struct {
	ControllerURL  string
	TokenFile      string
	HTTPClient     *http.Client
	Logger         *servicelogger.Logger
	RequestTimeout time.Duration
	MaxConcurrent  int
}

type Client struct {
	controllerURL  string
	tokenFile      string
	httpClient     *http.Client
	logger         *servicelogger.Logger
	requestTimeout time.Duration
	sem            chan struct{}
}

func NewClient(opts ClientOptions) *Client {
	baseURL := strings.TrimRight(strings.TrimSpace(opts.ControllerURL), "/")
	tokenFile := strings.TrimSpace(opts.TokenFile)
	if tokenFile == "" {
		tokenFile = DefaultTokenFile
	}
	timeout := opts.RequestTimeout
	if timeout <= 0 {
		timeout = defaultRequestTimeout
	}
	maxConc := opts.MaxConcurrent
	if maxConc <= 0 {
		maxConc = defaultMaxConcurrent
	}
	cli := opts.HTTPClient
	if cli == nil {
		cli = &http.Client{
			Timeout: timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	} else {
		cp := *cli
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		cli = &cp
	}
	return &Client{
		controllerURL:  baseURL,
		tokenFile:      tokenFile,
		httpClient:     cli,
		logger:         opts.Logger,
		requestTimeout: timeout,
		sem:            make(chan struct{}, maxConc),
	}
}

func NewClientFromEnv(getenv func(string) string, logger *servicelogger.Logger) *Client {
	if getenv == nil {
		getenv = os.Getenv
	}
	return NewClient(ClientOptions{
		ControllerURL: getenv(EnvControllerURL),
		TokenFile:     getenv(EnvTokenFile),
		Logger:        logger,
	})
}

func (c *Client) Enabled() bool {
	return c != nil && c.controllerURL != ""
}

func isValidGatewayID(gatewayID string) bool {
	return validGatewayIDRe.MatchString(gatewayID) && !strings.Contains(gatewayID, "..")
}

func isValidReason(reason string) bool {
	_, ok := validReasons[reason]
	return ok
}

type wakeRequestBody struct {
	OccurredAtMs int64  `json:"occurredAtMs,omitempty"`
	Reason       string `json:"reason"`
	Async        bool   `json:"async"`
}

// Wake sends a single non-blocking async wake request to fleet-controller.
// When SLEEP_WAKE_CONTROLLER_URL is unset, Wake is a no-op.
func (c *Client) Wake(ctx context.Context, gatewayID, reason string) error {
	return c.wake(ctx, gatewayID, reason, 0)
}

func (c *Client) wake(ctx context.Context, gatewayID, reason string, occurredAtMs int64) error {
	if !c.Enabled() {
		return nil
	}
	gatewayID = strings.TrimSpace(gatewayID)
	if !isValidGatewayID(gatewayID) {
		return fmt.Errorf("sleepwake: invalid gatewayId %q", gatewayID)
	}
	if !isValidReason(reason) {
		return fmt.Errorf("sleepwake: invalid wake reason %q", reason)
	}
	rawToken, err := os.ReadFile(c.tokenFile)
	if err != nil {
		return fmt.Errorf("sleepwake: read projected SA token: %w", err)
	}
	token := strings.TrimSpace(string(rawToken))
	if token == "" {
		return errors.New("sleepwake: empty projected SA token")
	}

	payload, err := json.Marshal(wakeRequestBody{
		OccurredAtMs: occurredAtMs,
		Reason:       reason,
		Async:        true,
	})
	if err != nil {
		return err
	}

	endpoint := c.controllerURL + "/internal/sleep/" + url.PathEscape(gatewayID) + "/wake"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseDrainBytes))

	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("sleepwake: unexpected status %d for gateway %s", resp.StatusCode, gatewayID)
	}
	return nil
}

// WakeAsync dispatches a speculative async wake without blocking the caller.
func (c *Client) WakeAsync(gatewayID, reason string) {
	c.WakeAsyncForEvent(gatewayID, reason, 0)
}

// WakeAsyncForEvent binds speculative dispatch to the original durable event.
func (c *Client) WakeAsyncForEvent(gatewayID, reason string, occurredAtMs int64) {
	if !c.Enabled() {
		return
	}
	gatewayID = strings.TrimSpace(gatewayID)
	if !isValidGatewayID(gatewayID) || !isValidReason(reason) {
		return
	}
	select {
	case c.sem <- struct{}{}:
	default:
		if c.logger != nil {
			c.logger.Warn("[sleepwake] async wake concurrency limit reached", servicelogger.Fields{
				"gatewayId": gatewayID,
				"reason":    reason,
			})
		}
		return
	}
	go func() {
		defer func() { <-c.sem }()
		ctx, cancel := context.WithTimeout(context.Background(), c.requestTimeout)
		defer cancel()
		if err := c.wake(ctx, gatewayID, reason, occurredAtMs); err != nil && c.logger != nil {
			c.logger.Warn("[sleepwake] async wake failed", servicelogger.Fields{
				"gatewayId": gatewayID,
				"reason":    reason,
				"error":     err.Error(),
			})
		}
	}()
}
