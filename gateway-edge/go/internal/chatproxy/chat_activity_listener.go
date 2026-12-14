package chatproxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/ws"
)

type ChatActivitySocket interface {
	ReadMessage() (ws.Opcode, []byte, error)
	WriteText(text string) error
	Close() error
}

type ChatActivityListenerConfig struct {
	Dial       func(ctx context.Context) (ChatActivitySocket, error)
	OnActivity func(report ChatActivityReport)
	Log        func(level, message string)
	Backoff    []time.Duration
}

type ChatActivityListeners struct {
	cfg          ChatActivityListenerConfig
	ctx          context.Context
	cancel       context.CancelFunc
	mu           sync.Mutex
	agents       map[string]*chatActivityAgent
	innerDecodes atomic.Int64
}

type chatActivityAgent struct {
	mmUserID string
	token    string
	cancel   context.CancelFunc
	mu       sync.Mutex
	socket   ChatActivitySocket
	lost     bool
	done     chan struct{}
}

var defaultChatActivityBackoff = []time.Duration{time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second}

func MattermostChatActivityDialer(mmInternalURL string, idle time.Duration) func(ctx context.Context) (ChatActivitySocket, error) {
	wsURL := strings.Replace(strings.TrimRight(mmInternalURL, "/"), "http", "ws", 1) + "/api/v4/websocket"
	return func(ctx context.Context) (ChatActivitySocket, error) {
		dialer := net.Dialer{}
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return idleDeadlineConn{Conn: conn, idle: idle, explicit: new(atomic.Int64)}, nil
		}
		conn, _, err := ws.Dial(ctx, wsURL, ws.DialOptions{HandshakeTimeout: 10 * time.Second, DialContext: dial})
		if err != nil {
			return nil, err
		}
		return conn, nil
	}
}

type idleDeadlineConn struct {
	net.Conn
	idle     time.Duration
	explicit *atomic.Int64
}

func (c idleDeadlineConn) SetDeadline(t time.Time) error {
	var at int64
	if !t.IsZero() {
		at = t.UnixNano()
	}
	c.explicit.Store(at)
	return c.Conn.SetDeadline(t)
}

func (c idleDeadlineConn) Read(p []byte) (int, error) {
	deadline := time.Now().Add(c.idle)
	if explicit := c.explicit.Load(); explicit > 0 && explicit < deadline.UnixNano() {
		deadline = time.Unix(0, explicit)
	}
	if err := c.Conn.SetReadDeadline(deadline); err != nil {
		return 0, err
	}
	return c.Conn.Read(p)
}

func NewChatActivityListeners(cfg ChatActivityListenerConfig) *ChatActivityListeners {
	if len(cfg.Backoff) == 0 {
		cfg.Backoff = defaultChatActivityBackoff
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ChatActivityListeners{cfg: cfg, ctx: ctx, cancel: cancel, agents: make(map[string]*chatActivityAgent)}
}

func (l *ChatActivityListeners) Add(agentMMUserID, token string) {
	if agentMMUserID == "" || token == "" || l.ctx.Err() != nil {
		return
	}
	l.mu.Lock()
	existing := l.agents[agentMMUserID]
	if existing != nil && existing.token == token {
		l.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(l.ctx)
	agent := &chatActivityAgent{mmUserID: agentMMUserID, token: token, cancel: cancel, done: make(chan struct{})}
	l.agents[agentMMUserID] = agent
	l.mu.Unlock()
	if existing != nil {
		existing.stop()
	}
	go l.run(ctx, agent)
}

func (l *ChatActivityListeners) Remove(agentMMUserID string) {
	l.mu.Lock()
	agent := l.agents[agentMMUserID]
	delete(l.agents, agentMMUserID)
	l.mu.Unlock()
	if agent != nil {
		agent.stop()
	}
}

func (l *ChatActivityListeners) Stop() {
	l.cancel()
	l.mu.Lock()
	agents := l.agents
	l.agents = make(map[string]*chatActivityAgent)
	l.mu.Unlock()
	for _, agent := range agents {
		agent.stop()
	}
}

func (l *ChatActivityListeners) NeedsIdentity(agentMMUserID string) bool {
	l.mu.Lock()
	agent := l.agents[agentMMUserID]
	l.mu.Unlock()
	if agent == nil {
		return true
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	return agent.lost
}

func (a *chatActivityAgent) stop() {
	a.cancel()
	a.mu.Lock()
	socket := a.socket
	a.mu.Unlock()
	if socket != nil {
		_ = socket.Close()
	}
	<-a.done
}

func (a *chatActivityAgent) setSocket(socket ChatActivitySocket, lost bool) {
	a.mu.Lock()
	a.socket = socket
	a.lost = lost
	a.mu.Unlock()
}

func (l *ChatActivityListeners) run(ctx context.Context, agent *chatActivityAgent) {
	defer close(agent.done)
	attempt := 0
	for ctx.Err() == nil {
		loggedIn := l.connect(ctx, agent)
		if loggedIn {
			attempt = 0
		}
		agent.setSocket(nil, true)
		delay := l.cfg.Backoff[min(attempt, len(l.cfg.Backoff)-1)]
		attempt++
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
	}
}

func (l *ChatActivityListeners) connect(ctx context.Context, agent *chatActivityAgent) bool {
	socket, err := l.cfg.Dial(ctx)
	if err != nil {
		if ctx.Err() == nil {
			l.cfg.Log("warn", fmt.Sprintf("[mm-event-listener] connect failed for agent %s: %v", agent.mmUserID, err))
		}
		return false
	}
	agent.mu.Lock()
	agent.socket = socket
	agent.mu.Unlock()
	defer socket.Close()
	if ctx.Err() != nil {
		return false
	}
	challenge, _ := json.Marshal(map[string]any{"seq": 1, "action": "authentication_challenge", "data": map[string]string{"token": agent.token}})
	if err := socket.WriteText(string(challenge)); err != nil {
		l.cfg.Log("warn", fmt.Sprintf("[mm-event-listener] auth send failed for agent %s: %v", agent.mmUserID, err))
		return false
	}
	loggedIn := false
	for {
		_, raw, err := socket.ReadMessage()
		if err != nil {
			return loggedIn
		}
		var envelope struct {
			Event     string          `json:"event"`
			Status    string          `json:"status"`
			SeqReply  int             `json:"seq_reply"`
			Data      json.RawMessage `json:"data"`
			Broadcast struct {
				ChannelID any `json:"channel_id"`
			} `json:"broadcast"`
		}
		if json.Unmarshal(raw, &envelope) != nil {
			continue
		}
		if envelope.SeqReply == 1 && envelope.Status != "" {
			if envelope.Status != "OK" {
				l.cfg.Log("warn", fmt.Sprintf("[mm-event-listener] login rejected for agent %s", agent.mmUserID))
				return false
			}
			loggedIn = true
			agent.setSocket(socket, false)
			continue
		}
		var report *ChatActivityReport
		switch envelope.Event {
		case "posted":
			report = l.postedActivity(envelope.Data, agent.mmUserID)
		case "reaction_added":
			channelID, _ := envelope.Broadcast.ChannelID.(string)
			report = l.reactionActivity(envelope.Data, channelID, agent.mmUserID)
		}
		if report != nil {
			l.cfg.OnActivity(*report)
		}
	}
}

func (l *ChatActivityListeners) innerRecord(data json.RawMessage, key string) map[string]any {
	var envelope map[string]json.RawMessage
	if json.Unmarshal(data, &envelope) != nil {
		return nil
	}
	var encoded string
	if json.Unmarshal(envelope[key], &encoded) != nil {
		return nil
	}
	l.innerDecodes.Add(1)
	decoder := json.NewDecoder(strings.NewReader(encoded))
	decoder.UseNumber()
	var record map[string]any
	if decoder.Decode(&record) != nil {
		return nil
	}
	return record
}

func (l *ChatActivityListeners) postedActivity(data json.RawMessage, agentMMUserID string) *ChatActivityReport {
	post := l.innerRecord(data, "post")
	if post == nil {
		return nil
	}
	if postType, present := post["type"]; present && postType != "" {
		return nil
	}
	if props, ok := post["props"].(map[string]any); ok && props["from_bot"] == "true" {
		return nil
	}
	mmUserID, channelID, postID := field(post, "user_id"), field(post, "channel_id"), field(post, "id")
	if mmUserID == "" || channelID == "" || postID == "" || mmUserID == agentMMUserID {
		return nil
	}
	return &ChatActivityReport{Kind: "post", ChannelID: channelID, PostID: postID, MMUserID: mmUserID}
}

func (l *ChatActivityListeners) reactionActivity(data json.RawMessage, channelID, agentMMUserID string) *ChatActivityReport {
	reaction := l.innerRecord(data, "reaction")
	if reaction == nil || channelID == "" {
		return nil
	}
	mmUserID, postID, emojiName := field(reaction, "user_id"), field(reaction, "post_id"), field(reaction, "emoji_name")
	if mmUserID == "" || postID == "" || emojiName == "" || mmUserID == agentMMUserID {
		return nil
	}
	createdAt, ok := reaction["create_at"].(json.Number)
	if !ok {
		return nil
	}
	return &ChatActivityReport{Kind: "reaction", ChannelID: channelID, PostID: postID, MMUserID: mmUserID, EmojiName: emojiName, CreatedAt: createdAt}
}
