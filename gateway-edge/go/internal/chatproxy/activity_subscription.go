package chatproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/logging"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

const (
	activityRPCPrefix  = "octogee-activity-"
	activityRPCTimeout = 10 * time.Second
)

var activityRPCPrefixBytes = []byte(activityRPCPrefix)

type activityRPC struct {
	upstream *ws.Conn
	mu       sync.Mutex
	next     int
	pending  map[string]chan error
}

func newActivityRPC(upstream *ws.Conn) *activityRPC {
	return &activityRPC{upstream: upstream, pending: map[string]chan error{}}
}

func (r *activityRPC) call(ctx context.Context, method string, params map[string]any) error {
	r.mu.Lock()
	r.next++
	id := activityRPCPrefix + strconv.Itoa(r.next)
	done := make(chan error, 1)
	r.pending[id] = done
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.pending, id)
		r.mu.Unlock()
	}()
	frame, err := json.Marshal(map[string]any{"type": "req", "id": id, "method": method, "params": params})
	if err != nil {
		return err
	}
	if err := r.upstream.WriteText(string(frame)); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, activityRPCTimeout)
	defer cancel()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (r *activityRPC) deliver(data []byte) bool {
	if !bytes.Contains(data, activityRPCPrefixBytes) {
		return false
	}
	var res struct {
		Type  string `json:"type"`
		ID    string `json:"id"`
		OK    bool   `json:"ok"`
		Error *struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(data, &res) != nil || res.Type != "res" || !strings.HasPrefix(res.ID, activityRPCPrefix) {
		return false
	}
	r.mu.Lock()
	done := r.pending[res.ID]
	r.mu.Unlock()
	if done == nil {
		return true
	}
	var result error
	if !res.OK {
		result = errors.New("refused")
		if res.Error != nil && res.Error.Code != "" {
			result = fmt.Errorf("refused: %s", res.Error.Code)
		}
	}
	select {
	case done <- result:
	default:
	}
	return true
}

func (p *ChatProxy) watchActivityConversation(ctx context.Context, cancel context.CancelFunc, browser *ws.Conn, rpc *activityRPC, uid string, scope ActivityConversation) {
	closeBrowser := func(code uint16, reason string) {
		if ctx.Err() == nil {
			_ = browser.WriteClose(code, reason)
			cancel()
		}
	}
	matches := func() (bool, error) {
		current, err := p.cfg.RuntimeBroker.GetActivityConversation(ctx, uid, scope.ChannelID, scope.ThreadRootPostID)
		if err != nil {
			return false, err
		}
		return current != nil && *current == scope, nil
	}
	subscribe := func() (bool, error) {
		ok, err := matches()
		if err != nil || !ok {
			return ok, err
		}
		if err := rpc.call(ctx, "sessions.messages.subscribe", map[string]any{"key": scope.SessionKey, "agentId": scope.ExpectedAgentID}); err != nil {
			return true, err
		}
		return true, rpc.call(ctx, "sessions.subscribe", map[string]any{})
	}
	if ok, err := subscribe(); err != nil {
		if ctx.Err() == nil {
			p.cfg.Logger.Warn("[activity] native subscription failed", logging.Fields{"gatewayId": scope.GatewayID, "channelId": scope.ChannelID, "error": err.Error()})
		}
		closeBrowser(1013, "activity-subscription-unavailable")
		return
	} else if !ok {
		closeBrowser(1008, "activity-access-changed")
		return
	}
	ready, _ := json.Marshal(map[string]any{"type": "event", "event": "activity.ready", "payload": map[string]any{"sessionKey": scope.SessionKey}})
	if ctx.Err() != nil || browser.WriteText(string(ready)) != nil {
		return
	}
	ticker := time.NewTicker(p.cfg.ActivityRecheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			ok, err := matches()
			if err != nil {
				if ctx.Err() == nil {
					p.cfg.Logger.Warn("[activity] access check failed", logging.Fields{"gatewayId": scope.GatewayID, "error": err.Error()})
				}
				closeBrowser(1013, "activity-access-unavailable")
				return
			}
			if !ok {
				closeBrowser(1008, "activity-access-changed")
				return
			}
		}
	}
}
