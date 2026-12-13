package voice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
)

const (
	BrainReplyStartTimeout = 25 * time.Second
	BrainReplyMaxDuration  = 180 * time.Second
	BrainPendingEventCap   = 512
)

type BrainEvent struct {
	Kind       string
	RunID      string
	Stream     string
	TS         float64
	SessionKey string
	MessageID  string
	Data       map[string]any
}

type AgentEventSource interface {
	Subscribe(listener func(BrainEvent)) func()
}

type BrainPostClient interface {
	CreatePost(ctx context.Context, channelID, text, turnID string) (string, error)
}

type BrainReplyResult struct {
	Text   string
	Status string
	RunID  string
}

type BrainReplyHandlers struct {
	OnRunStarted func(runID string)
	OnDelta      func(text string)
	OnDone       func(result BrainReplyResult)
}

type VoiceRunInterruption struct {
	Status string `json:"status"`
	RunID  string `json:"runId"`
}

type BrainTurnHandle interface {
	PostID() string
	Cancel()
	Interrupt(ctx context.Context) (VoiceRunInterruption, error)
}

type NativeVoiceRun struct {
	UID        string
	GatewayID  string
	AgentID    string
	SessionKey string
	RunID      string
}

func InterruptNativeVoiceRun(ctx context.Context, target NativeVoiceRun, getenv func(string) string, openSocket func(context.Context, openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error)) (VoiceRunInterruption, error) {
	if openSocket == nil {
		openSocket = openclawrpc.OpenNativeUserSocket
	}
	sock, err := openSocket(ctx, openclawrpc.NativeUserSocketOptions{
		UID:       target.UID,
		GatewayID: target.GatewayID,
		Getenv:    getenv,
	})
	if err != nil {
		return VoiceRunInterruption{}, err
	}
	defer sock.Close()
	raw, err := sock.RPC.Call(ctx, "sessions.abort", map[string]any{
		"key":         target.SessionKey,
		"agentId":     target.AgentID,
		"runId":       target.RunID,
		"clearQueued": true,
	}, 10*time.Second)
	if err != nil {
		return VoiceRunInterruption{}, fmt.Errorf("The agent could not be stopped: %w", err)
	}
	var res map[string]any
	if err := json.Unmarshal(raw, &res); err != nil {
		return VoiceRunInterruption{}, errors.New("The gateway did not confirm that this agent run stopped.")
	}
	okVal, _ := res["ok"].(bool)
	status, _ := res["status"].(string)
	abortedRunID, hasAborted := res["abortedRunId"].(string)
	stopped := okVal && ((status == "aborted" && abortedRunID == target.RunID) || (status == "no-active-run" && (!hasAborted || res["abortedRunId"] == nil)))
	if !stopped {
		return VoiceRunInterruption{}, errors.New("The gateway did not confirm that this agent run stopped.")
	}
	return VoiceRunInterruption{Status: status, RunID: target.RunID}, nil
}

type activeRun struct {
	runID string
	text  string
}

type sessionLedger struct {
	mu     sync.Mutex
	active map[string]*activeRun
}

func newSessionLedger() *sessionLedger {
	return &sessionLedger{active: make(map[string]*activeRun)}
}

func lifecyclePhase(ev BrainEvent) string {
	if ev.Stream == "lifecycle" && ev.Data != nil {
		p, _ := ev.Data["phase"].(string)
		return p
	}
	return ""
}

func lifecycleEndStatus(phase string) string {
	switch phase {
	case "end":
		return "complete"
	case "abort":
		return "aborted"
	case "error":
		return "error"
	default:
		return ""
	}
}

func assistantPiece(data map[string]any, seenText string) string {
	if data == nil {
		return ""
	}
	if delta, ok := data["delta"].(string); ok && delta != "" {
		return delta
	}
	cumulative, _ := data["text"].(string)
	if len(cumulative) > len(seenText) && len(cumulative) >= len(seenText) && cumulative[:len(seenText)] == seenText {
		return cumulative[len(seenText):]
	}
	return ""
}

func (l *sessionLedger) observe(ev BrainEvent) {
	if ev.SessionKey == "" {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	phase := lifecyclePhase(ev)
	if phase == "start" {
		l.active[ev.SessionKey] = &activeRun{runID: ev.RunID}
		return
	}
	cur := l.active[ev.SessionKey]
	if cur == nil || cur.runID != ev.RunID {
		return
	}
	if lifecycleEndStatus(phase) != "" {
		delete(l.active, ev.SessionKey)
		return
	}
	if ev.Stream == "assistant" {
		cur.text += assistantPiece(ev.Data, cur.text)
	}
}

func (l *sessionLedger) snapshot(sessionKey string) *activeRun {
	l.mu.Lock()
	defer l.mu.Unlock()
	cur := l.active[sessionKey]
	if cur == nil {
		return nil
	}
	return &activeRun{runID: cur.runID, text: cur.text}
}

type MattermostBrainOptions struct {
	Posts              BrainPostClient
	Events             AgentEventSource
	ExpectedSessionKey string
	InterruptRun       func(ctx context.Context, runID, sessionKey string) (VoiceRunInterruption, error)
	ReplyStartTimeout  time.Duration
	ReplyMaxDuration   time.Duration
	Log                func(msg string, fields map[string]any)
}

type MattermostBrain struct {
	opts              MattermostBrainOptions
	ledger            *sessionLedger
	unsubLedger       func()
	mu                sync.Mutex
	inFlight          map[*brainTurn]bool
	replyStartTimeout time.Duration
	replyMaxDuration  time.Duration
}

func NewMattermostBrain(opts MattermostBrainOptions) *MattermostBrain {
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	startTO := opts.ReplyStartTimeout
	if startTO <= 0 {
		startTO = BrainReplyStartTimeout
	}
	maxDur := opts.ReplyMaxDuration
	if maxDur <= 0 {
		maxDur = BrainReplyMaxDuration
	}
	b := &MattermostBrain{
		opts:              opts,
		ledger:            newSessionLedger(),
		inFlight:          make(map[*brainTurn]bool),
		replyStartTimeout: startTO,
		replyMaxDuration:  maxDur,
	}
	b.unsubLedger = opts.Events.Subscribe(func(ev BrainEvent) {
		if ev.Kind == "agent" {
			b.ledger.observe(ev)
		}
	})
	return b
}

func (b *MattermostBrain) Dispose() {
	if b.unsubLedger != nil {
		b.unsubLedger()
	}
	b.mu.Lock()
	turns := make([]*brainTurn, 0, len(b.inFlight))
	for t := range b.inFlight {
		turns = append(turns, t)
	}
	b.mu.Unlock()
	for _, t := range turns {
		t.finish("aborted")
	}
}

type brainTurn struct {
	brain      *MattermostBrain
	handlers   BrainReplyHandlers
	mu         sync.Mutex
	phase      string
	runID      string
	sessionKey string
	steered    bool
	postID     string
	runText    string
	replyText  string
	done       bool
	unsub      func()
	startTimer *time.Timer
	maxTimer   *time.Timer
	pending    []observation
}

type observation struct {
	ev              BrainEvent
	activeAtInbound *activeRun
}

func (t *brainTurn) PostID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.postID
}

func (t *brainTurn) Cancel() {
	t.finish("aborted")
}

func (t *brainTurn) Interrupt(ctx context.Context) (VoiceRunInterruption, error) {
	if t.brain.opts.InterruptRun == nil {
		return VoiceRunInterruption{}, errors.New("Agent interruption is not available on this gateway.")
	}
	t.mu.Lock()
	phase := t.phase
	runID := t.runID
	sk := t.sessionKey
	t.mu.Unlock()
	if phase != "adopted" {
		return VoiceRunInterruption{}, errors.New("The agent run is not identified yet. Try interrupting again.")
	}
	res, err := t.brain.opts.InterruptRun(ctx, runID, sk)
	if err != nil {
		return VoiceRunInterruption{}, err
	}
	t.finish("aborted")
	return res, nil
}

func (t *brainTurn) finish(status string) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	t.done = true
	if t.startTimer != nil {
		t.startTimer.Stop()
	}
	if t.maxTimer != nil {
		t.maxTimer.Stop()
	}
	unsub := t.unsub
	replyText := t.replyText
	runID := ""
	if t.phase == "adopted" {
		runID = t.runID
	}
	t.mu.Unlock()

	t.brain.mu.Lock()
	delete(t.brain.inFlight, t)
	t.brain.mu.Unlock()
	if unsub != nil {
		unsub()
	}
	t.handlers.OnDone(BrainReplyResult{Text: replyText, Status: status, RunID: runID})
}

func (t *brainTurn) handleObservation(obs observation) {
	t.mu.Lock()
	if t.done {
		t.mu.Unlock()
		return
	}
	ev := obs.ev
	if ev.Kind == "inbound" {
		if t.phase != "await-inbound" || ev.MessageID != t.postID {
			t.mu.Unlock()
			return
		}
		if t.brain.opts.ExpectedSessionKey != "" && ev.SessionKey != t.brain.opts.ExpectedSessionKey {
			t.mu.Unlock()
			t.brain.opts.Log("voice inbound session mismatch", map[string]any{
				"expectedSessionKey": t.brain.opts.ExpectedSessionKey,
				"sessionKey":         ev.SessionKey,
			})
			t.finish("error")
			return
		}
		if obs.activeAtInbound != nil {
			t.adoptLocked(*obs.activeAtInbound, ev.SessionKey, true)
		} else {
			t.phase = "await-start"
			t.sessionKey = ev.SessionKey
			t.mu.Unlock()
		}
		return
	}

	if t.phase == "await-start" {
		if ev.SessionKey == t.sessionKey && lifecyclePhase(ev) == "start" {
			t.adoptLocked(activeRun{runID: ev.RunID}, ev.SessionKey, false)
			return
		}
		t.mu.Unlock()
		return
	}
	if t.phase == "adopted" && ev.RunID == t.runID {
		if ev.Stream == "assistant" {
			piece := assistantPiece(ev.Data, t.runText)
			if piece == "" {
				t.mu.Unlock()
				return
			}
			t.runText += piece
			t.replyText += piece
			if t.startTimer != nil {
				t.startTimer.Stop()
				t.startTimer = nil
			}
			t.mu.Unlock()
			if t.handlers.OnDelta != nil {
				t.handlers.OnDelta(piece)
			}
			return
		}
		status := lifecycleEndStatus(lifecyclePhase(ev))
		if status == "" {
			t.mu.Unlock()
			return
		}
		if t.steered && status == "complete" && t.replyText == "" {
			t.phase = "await-start"
			t.mu.Unlock()
			return
		}
		t.mu.Unlock()
		t.finish(status)
		return
	}
	t.mu.Unlock()
}

func (t *brainTurn) adoptLocked(run activeRun, sessionKey string, steered bool) {
	t.phase = "adopted"
	t.runID = run.runID
	t.sessionKey = sessionKey
	t.steered = steered
	t.runText = run.text
	t.replyText = ""
	if !steered && t.startTimer != nil {
		t.startTimer.Stop()
		t.startTimer = nil
	}
	if t.maxTimer == nil {
		t.maxTimer = time.AfterFunc(t.brain.replyMaxDuration, func() {
			t.finish("timeout")
		})
	}
	cb := t.handlers.OnRunStarted
	t.mu.Unlock()
	if cb != nil {
		cb(run.runID)
	}
}

func (b *MattermostBrain) Ask(ctx context.Context, channelID, text, turnID string, handlers BrainReplyHandlers) (BrainTurnHandle, error) {
	t := &brainTurn{
		brain:    b,
		handlers: handlers,
		phase:    "await-inbound",
	}
	b.mu.Lock()
	b.inFlight[t] = true
	b.mu.Unlock()

	t.unsub = b.opts.Events.Subscribe(func(ev BrainEvent) {
		var snap *activeRun
		if ev.Kind == "inbound" {
			snap = b.ledger.snapshot(ev.SessionKey)
		}
		obs := observation{ev: ev, activeAtInbound: snap}
		t.mu.Lock()
		if t.done {
			t.mu.Unlock()
			return
		}
		if t.postID == "" {
			if len(t.pending) < BrainPendingEventCap {
				t.pending = append(t.pending, obs)
			}
			t.mu.Unlock()
			return
		}
		t.mu.Unlock()
		t.handleObservation(obs)
	})

	postID, err := b.opts.Posts.CreatePost(ctx, channelID, text, turnID)
	if err != nil {
		t.mu.Lock()
		t.done = true
		unsub := t.unsub
		t.mu.Unlock()
		b.mu.Lock()
		delete(b.inFlight, t)
		b.mu.Unlock()
		if unsub != nil {
			unsub()
		}
		return nil, err
	}

	t.mu.Lock()
	t.postID = postID
	queued := t.pending
	t.pending = nil
	t.startTimer = time.AfterFunc(b.replyStartTimeout, func() {
		t.finish("timeout")
	})
	t.mu.Unlock()

	for _, obs := range queued {
		t.handleObservation(obs)
	}
	return t, nil
}
