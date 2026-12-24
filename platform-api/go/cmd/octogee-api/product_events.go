package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/octogee-ai/octogee-cloud/core/go/platformstate"
	"github.com/octogee-ai/octogee-cloud/core/go/servicelogger"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/middleware"
	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/server"
)

const (
	productServiceName        = "octogee-product-api"
	provisionedPath           = "/internal/events/user.provisioned"
	notificationPath          = "/internal/events/notification"
	chatPostPath              = "/internal/events/chat.post.created"
	connectorDisconnectedPath = "/internal/events/connector.disconnected"
)

type productEvents struct {
	origin  string
	client  *http.Client
	key     string
	logger  *servicelogger.Logger
	sending chan struct{}
}

type productEventPins struct {
	testNamespace, testIP, prodIP string
}

func newProductEvents(namespace string, pins productEventPins, configured, key string, logger *servicelogger.Logger) *productEvents {
	var clusterIP string
	base := strings.TrimSuffix(productServiceName, "-product-api")
	switch {
	case namespace == base && pins.testNamespace == "" && pins.testIP == "":
		clusterIP = pins.prodIP
	case namespace == base+"-test" && namespace == pins.testNamespace && pins.prodIP == "":
		clusterIP = pins.testIP
	default:
		return nil
	}
	ip, err := netip.ParseAddr(clusterIP)
	if err != nil || !netip.MustParsePrefix("34.118.224.0/20").Contains(ip) {
		return nil
	}
	host := productServiceName + "." + namespace + ".svc.cluster.local"
	service := net.JoinHostPort(host, "3002")
	origin := "http://" + service
	if strings.TrimRight(strings.TrimSpace(configured), "/") != origin || strings.TrimSpace(key) == "" {
		return nil
	}
	return &productEvents{
		origin: origin, key: key, logger: logger, sending: make(chan struct{}, 64),
		client: &http.Client{
			Timeout:       5 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{IdleConnTimeout: 30 * time.Second, DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				if address != service || network != "tcp" {
					return nil, errors.New("unexpected product service")
				}
				ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", host+".")
				if err != nil || len(ips) != 1 || ips[0] != ip {
					return nil, errors.New("product service ClusterIP changed")
				}
				return (&net.Dialer{}).DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), "3002"))
			}},
		},
	}
}

func (e *productEvents) provisioned(_ context.Context, user *platformstate.PlatformUserRecord, first bool) error {
	e.emit(provisionedPath, map[string]any{"uid": user.UID, "slug": user.Slug, "mattermostUserId": user.MattermostUserID, "first": first})
	return nil
}
func (e *productEvents) emitEvent(_ context.Context, event string, payload map[string]any) error {
	switch event {
	case "connector.disconnected":
		e.emit(connectorDisconnectedPath, map[string]any{"uid": payload["uid"], "connectorId": payload["connectorId"]})
	}
	return nil
}
func (e *productEvents) finalReply(_ context.Context, _ string, uid string, signal map[string]any) error {
	e.emit(notificationPath, map[string]any{"kind": "final-reply", "uid": uid, "signal": map[string]any{
		"defaultAgentMmUserId": signal["defaultAgentMmUserId"], "channelId": signal["channelId"], "postId": signal["postId"], "message": signal["message"],
	}})
	return nil
}
func (e *productEvents) postObserver(optIn string) func(int, []byte) {
	if e == nil || !strings.EqualFold(strings.TrimSpace(optIn), "true") {
		return nil
	}
	return e.chatPost
}
func (e *productEvents) chatPost(status int, body []byte) {
	var p struct {
		ID      string  `json:"id"`
		Channel string  `json:"channel_id"`
		User    string  `json:"user_id"`
		Message *string `json:"message"`
		Type    *string `json:"type"`
		Root    *string `json:"root_id"`
	}
	if status != 201 || json.Unmarshal(body, &p) != nil || p.ID == "" || p.Channel == "" || p.User == "" {
		return
	}
	out := map[string]any{"postId": p.ID, "channelId": p.Channel, "userId": p.User}
	if p.Message != nil {
		out["message"] = *p.Message
	}
	if p.Type != nil {
		out["type"] = *p.Type
	}
	if p.Root != nil {
		out["rootId"] = *p.Root
	}
	e.emit(chatPostPath, out)
}
func (e *productEvents) emit(path string, payload map[string]any) {
	if e == nil || path != provisionedPath && path != notificationPath && path != chatPostPath && path != connectorDisconnectedPath {
		return
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return
	}
	select {
	case e.sending <- struct{}{}:
	default:
		if e.logger != nil {
			e.logger.Warn("Product event concurrency limit reached")
		}
		return
	}
	go func() {
		defer func() { <-e.sending }()
		if !e.send(path, data) && e.logger != nil {
			e.logger.Warn("Product event delivery failed", servicelogger.Fields{"path": path})
		}
	}()
}
func (e *productEvents) send(path string, data []byte) bool {
	req, err := http.NewRequest(http.MethodPost, e.origin+path, bytes.NewReader(data))
	if err != nil {
		return false
	}
	h, sig, err := middleware.SignVerifiedTenantHeaders(middleware.BoundTenant{Kind: "platform", Actor: "octogee-api"}, req.Method, path, time.Now().Unix(), e.key)
	if err != nil {
		return false
	}
	req.Header.Set(middleware.VerifiedTenantHeader, h)
	req.Header.Set(middleware.VerifiedTenantSigHeader, sig)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Octogee-Event-Id", server.NewTicketID())
	resp, err := e.client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode >= 200 && resp.StatusCode < 300
}
