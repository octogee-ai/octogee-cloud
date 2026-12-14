package chatproxy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	ChatDemandPath        = "/internal/openclaw/activity/chat-demand"
	ChatDemandUnavailable = "chat-demand-unavailable"
	chatDemandWindow      = 5 * time.Minute
	chatDemandPruneAt     = 1000
)

type ChatActivityReport struct {
	Kind      string      `json:"kind"`
	ChannelID string      `json:"channelId"`
	PostID    string      `json:"postId"`
	MMUserID  string      `json:"mmUserId"`
	EmojiName string      `json:"emojiName,omitempty"`
	CreatedAt json.Number `json:"createdAt,omitempty"`
}

type ChatDemandResult struct {
	Recorded bool   `json:"recorded"`
	Reason   string `json:"reason,omitempty"`
}

type ChatDemandBroker interface {
	RequestChatActivityDemand(ctx context.Context, report ChatActivityReport) (ChatDemandResult, error)
}

func (b *HTTPRuntimeBroker) RequestChatActivityDemand(ctx context.Context, report ChatActivityReport) (ChatDemandResult, error) {
	body := fields{"kind": report.Kind, "channelId": report.ChannelID, "postId": report.PostID, "mmUserId": report.MMUserID}
	if report.Kind == "reaction" {
		body["emojiName"] = report.EmojiName
		body["createdAt"] = report.CreatedAt
	}
	status, raw, err := b.post(ctx, ChatDemandPath, body, map[int]bool{200: true, 202: true, 404: true})
	if err != nil {
		return ChatDemandResult{}, err
	}
	if status == 404 {
		var notFound struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &notFound) == nil && notFound.Error == "not_found" {
			return ChatDemandResult{Reason: "channel-not-found"}, nil
		}
		return ChatDemandResult{Reason: ChatDemandUnavailable}, nil
	}
	var out ChatDemandResult
	if err := json.Unmarshal(raw, &out); err != nil {
		return ChatDemandResult{}, &BrokerError{Status: 502, Message: "malformed chat demand response"}
	}
	return out, nil
}

type ChatDemandReporter struct {
	broker  ChatDemandBroker
	log     func(level, message string)
	window  time.Duration
	now     func() time.Time
	timeout time.Duration

	mu                sync.Mutex
	quietUntil        map[string]time.Time
	unavailableLogged bool
}

func NewChatDemandReporter(broker ChatDemandBroker, log func(level, message string)) *ChatDemandReporter {
	return &ChatDemandReporter{
		broker:     broker,
		log:        log,
		window:     chatDemandWindow,
		now:        time.Now,
		timeout:    10 * time.Second,
		quietUntil: make(map[string]time.Time),
	}
}

func (r *ChatDemandReporter) Report(ctx context.Context, report ChatActivityReport) {
	at := r.now()
	r.mu.Lock()
	if until, ok := r.quietUntil[report.ChannelID]; ok && until.After(at) {
		r.mu.Unlock()
		return
	}
	if len(r.quietUntil) >= chatDemandPruneAt {
		for channelID, until := range r.quietUntil {
			if !until.After(at) {
				delete(r.quietUntil, channelID)
			}
		}
	}
	r.quietUntil[report.ChannelID] = at.Add(r.window)
	r.mu.Unlock()

	callCtx, cancel := context.WithTimeout(ctx, r.timeout)
	defer cancel()
	result, err := r.broker.RequestChatActivityDemand(callCtx, report)
	if err != nil {
		var refused *BrokerError
		if !errors.As(err, &refused) || refused.Status != 403 && refused.Status != 409 {
			r.reopen(report.ChannelID)
		}
		r.log("warn", fmt.Sprintf("[chat-activity-demand] %s %s in %s not recorded: %v", report.Kind, report.PostID, report.ChannelID, err))
		return
	}
	if result.Reason == "actor-not-human" {
		r.reopen(report.ChannelID)
	}
	if result.Reason == ChatDemandUnavailable {
		r.mu.Lock()
		first := !r.unavailableLogged
		r.unavailableLogged = true
		r.mu.Unlock()
		if first {
			r.log("info", "[chat-activity-demand] the API's chat demand route is absent; chat does not wake isolated gateways")
		}
	}
}

func (r *ChatDemandReporter) reopen(channelID string) {
	r.mu.Lock()
	delete(r.quietUntil, channelID)
	r.mu.Unlock()
}
