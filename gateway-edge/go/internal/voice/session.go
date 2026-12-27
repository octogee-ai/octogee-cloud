package voice

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/jstext"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/openclawrpc"
	"github.com/octogee-ai/octogee-cloud/gateway-edge/go/internal/workspace"
)

const (
	TalkProtocolVersion    = 1
	TalkSpeedMin           = 0.5
	TalkSpeedMax           = 2.0
	TalkHandsFreeMaxMs     = 60000
	TalkTapListenIdle      = 20 * time.Second
	TalkPlaybackDoneGrace  = 2500 * time.Millisecond
	TalkTTSPrefetch        = 2
	TalkMaxTranscriptChars = 4000
)

type TalkSettings struct {
	Voice       string  `json:"voice"`
	Speed       float64 `json:"speed"`
	HandsFreeMs int64   `json:"handsFreeMs"`
	Endpointing string  `json:"endpointing"`
}

type TalkSettingsPatch struct {
	Voice       *string
	Speed       *float64
	HandsFreeMs *int64
	Endpointing *string
}

func DefaultTalkSettings() TalkSettings {
	return TalkSettings{
		Voice:       "",
		Speed:       1.0,
		HandsFreeMs: 12000,
		Endpointing: "normal",
	}
}

func ParseTalkSettings(val any) (*TalkSettingsPatch, bool) {
	m, ok := val.(map[string]any)
	if !ok || m == nil {
		return nil, false
	}
	out := &TalkSettingsPatch{}
	if v, has := m["voice"]; has {
		s, ok := v.(string)
		if !ok || len(s) > 128 {
			return nil, false
		}
		out.Voice = &s
	}
	if v, has := m["speed"]; has {
		f, ok := finiteNumber(v)
		if !ok {
			return nil, false
		}
		if f < TalkSpeedMin {
			f = TalkSpeedMin
		} else if f > TalkSpeedMax {
			f = TalkSpeedMax
		}
		out.Speed = &f
	}
	if v, has := m["handsFreeMs"]; has {
		f, ok := finiteNumber(v)
		if !ok {
			return nil, false
		}
		hf := int64(math.Round(f))
		if hf < 0 {
			hf = 0
		} else if hf > TalkHandsFreeMaxMs {
			hf = TalkHandsFreeMaxMs
		}
		out.HandsFreeMs = &hf
	}
	if v, has := m["endpointing"]; has {
		s, ok := v.(string)
		if !ok || (s != "normal" && s != "patient") {
			return nil, false
		}
		out.Endpointing = &s
	}
	return out, true
}

func ApplyTalkSettings(base TalkSettings, patch *TalkSettingsPatch) TalkSettings {
	out := base
	if patch == nil {
		return out
	}
	if patch.Voice != nil {
		out.Voice = *patch.Voice
	}
	if patch.Speed != nil {
		out.Speed = *patch.Speed
	}
	if patch.HandsFreeMs != nil {
		out.HandsFreeMs = *patch.HandsFreeMs
	}
	if patch.Endpointing != nil {
		out.Endpointing = *patch.Endpointing
	}
	return out
}

type TalkClientMessage struct {
	Type             string
	Mode             string
	ChannelID        string
	ThreadRootPostID string
	Settings         *TalkSettingsPatch
	RequestID        string
	TurnID           string
	Name             string
	Raw              map[string]any
}

func ParseTalkClientMessage(raw string) (*TalkClientMessage, bool) {
	var m map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, false
	}
	typ, _ := m["type"].(string)
	if typ == "" {
		return nil, false
	}
	msg := &TalkClientMessage{Type: typ, Raw: m}
	switch typ {
	case "session.start":
		proto, pok := finiteNumber(m["protocol"])
		mode, _ := m["mode"].(string)
		chID, _ := m["channelId"].(string)
		trp, _ := m["threadRootPostId"].(string)
		if _, hasTok := m["mmToken"]; hasTok {
			return nil, false
		}
		if !pok || proto != TalkProtocolVersion || (mode != "converse" && mode != "dictate") || !voiceMattermostIDRe.MatchString(chID) || !voiceMattermostIDRe.MatchString(trp) {
			return nil, false
		}
		if rawSet, has := m["settings"]; has && rawSet != nil {
			p, ok := ParseTalkSettings(rawSet)
			if !ok {
				return nil, false
			}
			msg.Settings = p
		}
		msg.Mode = mode
		msg.ChannelID = chID
		msg.ThreadRootPostID = trp
		return msg, true
	case "settings.update":
		p, ok := ParseTalkSettings(m["settings"])
		if !ok {
			return nil, false
		}
		msg.Settings = p
		return msg, true
	case "agent.interrupt":
		rid, ok := m["requestId"].(string)
		if !ok || rid == "" || len(rid) > 128 {
			return nil, false
		}
		msg.RequestID = rid
		return msg, true
	case "playback.mark":
		name, ok := m["name"].(string)
		if !ok || name == "" || len(name) > 256 {
			return nil, false
		}
		msg.Name = name
		return msg, true
	case "playback.done":
		tid, ok := m["turnId"].(string)
		if !ok || tid == "" {
			return nil, false
		}
		msg.TurnID = tid
		return msg, true
	case "listen.start", "listen.stop", "turn.commit", "speak.cancel", "replay", "session.end":
		return msg, true
	default:
		return nil, false
	}
}

type VoiceClientSession interface {
	SessionID() string
	CurrentState() string
	HandleText(raw string) error
	HandleAudio(pcm []byte)
	Close()
}

func newVoiceUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type TalkTurnMetrics struct {
	TurnID       string `json:"turnId"`
	STTMs        *int64 `json:"sttMs"`
	FirstReplyMs *int64 `json:"firstReplyMs"`
	FirstAudioMs *int64 `json:"firstAudioMs"`
	TotalMs      *int64 `json:"totalMs"`
}

type talkTurn struct {
	id               string
	transcript       string
	reply            string
	audioBytesSent   int
	endpointAt       *time.Time
	finalAt          *time.Time
	firstDeltaAt     *time.Time
	firstAudioAt     *time.Time
	abandoned        bool
	speechSuppressed bool
}

type sentenceJob struct {
	text    string
	chunks  [][]byte
	started bool
	done    bool
	err     error
	cancel  context.CancelFunc
}

type TalkSessionDeps struct {
	SessionID    string
	Send         func(event map[string]any)
	SendAudio    func(pcm []byte)
	Relay        VoiceRelayClient
	CreateBrain  func() *MattermostBrain
	VAD          SpeechProbabilityModel
	Engines      VoiceEngines
	Capabilities TalkCapabilities
	Now          func() time.Time
	Log          func(msg string, fields map[string]any)
}

type TalkSession struct {
	deps              TalkSessionDeps
	sessionID         string
	now               func() time.Time
	log               func(string, map[string]any)
	mu                sync.Mutex
	state             string
	mode              string
	channelID         string
	settings          TalkSettings
	brain             *MattermostBrain
	framer            VadFramer
	endpointer        *Endpointer
	samplesHeard      int64
	stt               SttStream
	listenIdleTimer   *time.Timer
	turn              *talkTurn
	brainTurn         BrainTurnHandle
	interruptibleTurn BrainTurnHandle
	interruptRequest  string
	replyDone         bool
	chunker           SentenceChunker
	speakQueue        []*sentenceJob
	speakerRunning    bool
	speakerGeneration int
	speakerNotify     chan struct{}
	audioStarted      bool
	awaitingPlayback  bool
	playbackTimer     *time.Timer
	lastReplyText     string
	vadCh             chan vadWorkItem
	closedCh          chan struct{}
}

type vadWorkItem struct {
	frame []float32
	atMs  int64
}

func NewTalkSession(deps TalkSessionDeps) *TalkSession {
	sid := deps.SessionID
	if sid == "" {
		sid = newVoiceUUID()
	}
	now := deps.Now
	if now == nil {
		now = time.Now
	}
	log := deps.Log
	if log == nil {
		log = func(string, map[string]any) {}
	}
	if deps.VAD == nil {
		deps.VAD = NewSpectralVad()
	}
	s := &TalkSession{
		deps:          deps,
		sessionID:     sid,
		now:           now,
		log:           log,
		state:         "init",
		mode:          "converse",
		settings:      DefaultTalkSettings(),
		endpointer:    NewEndpointer(EndpointerProfiles["normal"]),
		speakerNotify: make(chan struct{}, 16),
		vadCh:         make(chan vadWorkItem, 128),
		closedCh:      make(chan struct{}),
	}
	go s.vadWorker()
	return s
}

func (s *TalkSession) SessionID() string { return s.sessionID }

func (s *TalkSession) CurrentState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *TalkSession) vadWorker() {
	for {
		select {
		case <-s.closedCh:
			return
		case item := <-s.vadCh:
			prob := s.deps.VAD.Process(item.frame)
			s.onVadFrame(prob, item.atMs)
		}
	}
}

func (s *TalkSession) notifySpeaker() {
	select {
	case s.speakerNotify <- struct{}{}:
	default:
	}
}

func (s *TalkSession) setStateLocked(next string) {
	if s.state == "closed" {
		return
	}
	s.state = next
	ev := map[string]any{"type": "state", "state": next}
	if s.turn != nil {
		ev["turnId"] = s.turn.id
	}
	s.deps.Send(ev)
}

func (s *TalkSession) sendError(code, msg string, recoverable bool) {
	s.deps.Send(map[string]any{
		"type":        "error",
		"code":        code,
		"message":     msg,
		"recoverable": recoverable,
	})
}

func (s *TalkSession) HandleText(raw string) error {
	s.mu.Lock()
	if s.state == "closed" {
		s.mu.Unlock()
		return nil
	}
	state := s.state
	s.mu.Unlock()

	msg, ok := ParseTalkClientMessage(raw)
	if !ok {
		s.sendError("bad_message", "message not understood", true)
		return nil
	}
	if msg.Type == "session.start" {
		s.start(msg)
		return nil
	}
	if state == "init" {
		s.sendError("session_not_started", "send session.start first", true)
		return nil
	}
	s.dispatchControl(msg)
	return nil
}

func (s *TalkSession) start(msg *TalkClientMessage) {
	s.mu.Lock()
	if s.state != "init" {
		s.mu.Unlock()
		s.sendError("bad_message", "session already started", true)
		return
	}
	s.mode = msg.Mode
	s.channelID = msg.ChannelID
	s.settings = ApplyTalkSettings(DefaultTalkSettings(), msg.Settings)
	s.endpointer.SetProfile(EndpointerProfiles[s.settings.Endpointing])
	s.brain = s.deps.CreateBrain()
	s.deps.Send(map[string]any{
		"type":         "session.ready",
		"sessionId":    s.sessionID,
		"protocol":     TalkProtocolVersion,
		"input":        map[string]int{"sampleRate": VADSampleRate},
		"output":       map[string]int{"sampleRate": TalkOutputSampleRate},
		"engines":      s.deps.Engines,
		"capabilities": s.deps.Capabilities,
		"settings":     s.settings,
	})
	s.setStateLocked("idle")
	s.mu.Unlock()
}

func (s *TalkSession) dispatchControl(msg *TalkClientMessage) {
	switch msg.Type {
	case "listen.start":
		s.startListening("tap")
	case "listen.stop":
		s.mu.Lock()
		abortSTT := s.stopListeningLocked()
		s.setStateLocked("idle")
		s.mu.Unlock()
		if abortSTT != nil {
			abortSTT.Abort()
		}
	case "turn.commit":
		s.commitTurn()
	case "agent.interrupt":
		go s.interruptAgent(msg.RequestID)
	case "speak.cancel":
		s.cancelSpeaking()
	case "playback.done":
		s.mu.Lock()
		if s.awaitingPlayback && s.turn != nil && s.turn.id == msg.TurnID {
			s.finishSpeakingLocked()
		}
		s.mu.Unlock()
	case "replay":
		s.replay()
	case "settings.update":
		s.mu.Lock()
		s.settings = ApplyTalkSettings(s.settings, msg.Settings)
		s.endpointer.SetProfile(EndpointerProfiles[s.settings.Endpointing])
		settings := s.settings
		s.mu.Unlock()
		s.deps.Send(map[string]any{"type": "settings", "settings": settings})
	case "session.end":
		s.Close()
	}
}

func (s *TalkSession) HandleAudio(pcm []byte) {
	s.mu.Lock()
	if s.state != "listening" || s.stt == nil {
		s.mu.Unlock()
		return
	}
	stt := s.stt
	frames := s.framer.Push(pcm)
	items := make([]vadWorkItem, 0, len(frames))
	for _, fr := range frames {
		atMs := (s.samplesHeard * 1000) / VADSampleRate
		s.samplesHeard += int64(len(fr))
		items = append(items, vadWorkItem{frame: fr, atMs: atMs})
	}
	s.mu.Unlock()

	stt.SendAudio(pcm)
	for _, it := range items {
		select {
		case s.vadCh <- it:
		default:
		}
	}
}

func (s *TalkSession) startListening(origin string) {
	s.mu.Lock()
	if s.state == "closed" || s.state == "init" {
		s.mu.Unlock()
		return
	}
	if s.state == "speaking" {
		s.abortSpeakingLocked()
	}
	s.abandonBrainTurnLocked()
	prevSTT := s.stopListeningLocked()
	if prevSTT != nil {
		go prevSTT.Abort()
	}

	turn := &talkTurn{id: newVoiceUUID()}
	s.turn = turn
	s.framer.Reset()
	s.deps.VAD.Reset()
	s.endpointer.Reset()
	s.samplesHeard = 0

	live := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.turn == turn && !turn.abandoned && s.state != "closed"
	}

	s.stt = s.deps.Relay.OpenSTT(SttStreamEvents{
		OnPartial: func(text string) {
			if !live() {
				return
			}
			s.mu.Lock()
			turn.transcript = text
			s.mu.Unlock()
			s.deps.Send(map[string]any{"type": "transcript.delta", "turnId": turn.id, "text": text})
		},
		OnFinal: func(text string) {
			if !live() {
				return
			}
			s.onTranscriptFinal(turn, text)
		},
		OnError: func(err error) {
			if !live() {
				return
			}
			s.mu.Lock()
			abortSTT := s.stopListeningLocked()
			s.deps.VAD.Reset()
			s.sendError("stt_failed", err.Error(), true)
			s.setStateLocked("idle")
			s.mu.Unlock()
			if abortSTT != nil {
				abortSTT.Abort()
			}
		},
	})

	idleDur := TalkTapListenIdle
	if origin == "auto" && s.settings.HandsFreeMs > 0 {
		idleDur = time.Duration(s.settings.HandsFreeMs) * time.Millisecond
	}
	s.listenIdleTimer = time.AfterFunc(idleDur, func() {
		s.mu.Lock()
		if s.state != "listening" || s.endpointer.IsSpeaking() {
			s.mu.Unlock()
			return
		}
		abortSTT := s.stopListeningLocked()
		s.setStateLocked("idle")
		s.mu.Unlock()
		if abortSTT != nil {
			abortSTT.Abort()
		}
	})
	s.deps.Send(map[string]any{"type": "listen.window", "ms": int64(idleDur / time.Millisecond)})
	s.setStateLocked("listening")
	s.mu.Unlock()
}

func (s *TalkSession) stopListeningLocked() SttStream {
	if s.listenIdleTimer != nil {
		s.listenIdleTimer.Stop()
		s.listenIdleTimer = nil
	}
	stt := s.stt
	s.stt = nil
	if s.endpointer.IsSpeaking() {
		s.deps.Send(map[string]any{"type": "vad", "speaking": false})
	}
	s.endpointer.Reset()
	return stt
}

func (s *TalkSession) onVadFrame(probability float64, atMs int64) {
	s.mu.Lock()
	if s.state != "listening" {
		s.mu.Unlock()
		return
	}
	ev := s.endpointer.Push(probability, atMs)
	if ev == nil {
		s.mu.Unlock()
		return
	}
	if ev.Type == "speech.start" {
		if s.listenIdleTimer != nil {
			s.listenIdleTimer.Stop()
			s.listenIdleTimer = nil
		}
		s.mu.Unlock()
		s.deps.Send(map[string]any{"type": "vad", "speaking": true})
		return
	}
	if ev.Type == "speech.discard" {
		if s.listenIdleTimer != nil {
			s.listenIdleTimer.Stop()
		}
		s.listenIdleTimer = time.AfterFunc(TalkTapListenIdle, func() {
			s.mu.Lock()
			if s.state != "listening" || s.endpointer.IsSpeaking() {
				s.mu.Unlock()
				return
			}
			abortSTT := s.stopListeningLocked()
			s.setStateLocked("idle")
			s.mu.Unlock()
			if abortSTT != nil {
				abortSTT.Abort()
			}
		})
		s.mu.Unlock()
		s.deps.Send(map[string]any{"type": "vad", "speaking": false})
		return
	}
	endSTT := s.endUtteranceLocked()
	s.mu.Unlock()
	s.deps.Send(map[string]any{"type": "vad", "speaking": false})
	if endSTT != nil {
		endSTT.End()
	}
}

func (s *TalkSession) commitTurn() {
	s.mu.Lock()
	if s.state != "listening" || s.stt == nil {
		s.mu.Unlock()
		return
	}
	atMs := (s.samplesHeard * 1000) / VADSampleRate
	if s.endpointer.ForceEnd(atMs) == nil {
		s.mu.Unlock()
		return
	}
	endSTT := s.endUtteranceLocked()
	s.mu.Unlock()
	s.deps.Send(map[string]any{"type": "vad", "speaking": false})
	if endSTT != nil {
		endSTT.End()
	}
}

func (s *TalkSession) endUtteranceLocked() SttStream {
	if s.turn == nil || s.stt == nil {
		return nil
	}
	now := s.now()
	s.turn.endpointAt = &now
	if s.listenIdleTimer != nil {
		s.listenIdleTimer.Stop()
		s.listenIdleTimer = nil
	}
	stt := s.stt
	s.setStateLocked("thinking")
	return stt
}

func (s *TalkSession) onTranscriptFinal(turn *talkTurn, rawText string) {
	s.mu.Lock()
	s.stt = nil
	text := jstext.Truncate(strings.TrimSpace(rawText), TalkMaxTranscriptChars)
	turn.transcript = text
	now := s.now()
	turn.finalAt = &now
	mode := s.mode
	s.mu.Unlock()

	s.deps.Send(map[string]any{"type": "transcript.final", "turnId": turn.id, "text": text, "reason": "endpoint"})
	if text == "" {
		s.mu.Lock()
		s.afterTurnLocked()
		s.mu.Unlock()
		return
	}
	if mode == "dictate" {
		s.mu.Lock()
		s.setStateLocked("idle")
		s.mu.Unlock()
		return
	}
	go s.runConverseTurn(turn, text)
}

func (s *TalkSession) runConverseTurn(turn *talkTurn, text string) {
	s.mu.Lock()
	brain := s.brain
	if brain == nil {
		s.mu.Unlock()
		s.sendError("session_not_started", "session has no agent binding", false)
		return
	}
	s.interruptibleTurn = nil
	s.replyDone = false
	s.chunker = SentenceChunker{}
	s.speakQueue = nil
	s.setStateLocked("thinking")
	chID := s.channelID
	s.mu.Unlock()

	live := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.turn == turn && !turn.abandoned && s.state != "closed"
	}

	handle, err := brain.Ask(context.Background(), chID, text, turn.id, BrainReplyHandlers{
		OnDelta: func(piece string) {
			if !live() {
				return
			}
			s.mu.Lock()
			if turn.firstDeltaAt == nil {
				now := s.now()
				turn.firstDeltaAt = &now
			}
			turn.reply += piece
			suppressed := turn.speechSuppressed
			var sentences []string
			if !suppressed {
				sentences = s.chunker.Push(piece)
			}
			s.mu.Unlock()

			s.deps.Send(map[string]any{"type": "reply.delta", "turnId": turn.id, "text": piece})
			for _, sent := range sentences {
				s.enqueueSentence(turn, sent)
			}
		},
		OnDone: func(res BrainReplyResult) {
			if !live() {
				return
			}
			s.mu.Lock()
			s.brainTurn = nil
			var flushed []string
			if !turn.speechSuppressed {
				flushed = s.chunker.Flush()
			}
			s.mu.Unlock()
			for _, sent := range flushed {
				s.enqueueSentence(turn, sent)
			}

			s.mu.Lock()
			s.replyDone = true
			if strings.TrimSpace(res.Text) != "" {
				s.lastReplyText = res.Text
			}
			interrupted := res.Status == "aborted" && s.interruptRequest != ""
			s.notifySpeaker()
			s.mu.Unlock()

			s.deps.Send(map[string]any{"type": "reply.final", "turnId": turn.id, "text": res.Text})
			if !interrupted {
				s.mu.Lock()
				if res.Status != "complete" && strings.TrimSpace(turn.reply) == "" {
					code := "brain_failed"
					msg := "Octo's reply failed"
					if res.Status == "timeout" {
						code = "reply_timeout"
						msg = "Octo did not answer in time"
					} else if res.Status == "aborted" {
						msg = "Octo stopped before answering"
					}
					s.sendError(code, msg, true)
					s.afterTurnLocked()
				} else if !s.speakerRunning && len(s.speakQueue) == 0 && !s.audioStarted {
					s.afterTurnLocked()
				}
				s.mu.Unlock()
			}
		},
	})
	if err != nil {
		if !live() {
			return
		}
		s.sendError("brain_failed", "could not send your message to Octo", true)
		s.mu.Lock()
		s.setStateLocked("idle")
		s.mu.Unlock()
		return
	}
	if !live() {
		handle.Cancel()
		return
	}
	s.mu.Lock()
	s.brainTurn = handle
	s.interruptibleTurn = handle
	s.mu.Unlock()
}

func (s *TalkSession) enqueueSentence(turn *talkTurn, sentence string) {
	spoken := PrepareSpeechText(sentence)
	if spoken == "" {
		return
	}
	job := &sentenceJob{text: spoken}
	s.mu.Lock()
	s.speakQueue = append(s.speakQueue, job)
	s.prefetchLocked(turn)
	startSpeaker := !s.speakerRunning
	if startSpeaker {
		s.speakerRunning = true
	}
	s.mu.Unlock()
	if startSpeaker {
		go s.runSpeaker(turn)
	}
}

func (s *TalkSession) prefetchLocked(turn *talkTurn) {
	inFlight := 0
	for _, job := range s.speakQueue {
		if job.done {
			continue
		}
		if inFlight >= TalkTTSPrefetch {
			break
		}
		inFlight++
		if job.started {
			continue
		}
		job.started = true
		ctx, cancel := context.WithCancel(context.Background())
		job.cancel = cancel
		voice := s.settings.Voice
		speed := s.settings.Speed
		hasSpeed := s.deps.Capabilities.Speed
		go s.synthesize(ctx, turn, job, voice, speed, hasSpeed)
	}
}

func (s *TalkSession) synthesize(ctx context.Context, turn *talkTurn, job *sentenceJob, voice string, speed float64, hasSpeed bool) {
	req := TTSRequest{Text: job.text, Voice: voice, HasSpeed: hasSpeed}
	if hasSpeed {
		sp := speed
		req.Speed = &sp
	}
	err := s.deps.Relay.TTS(ctx, req, func(chunk []byte) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		cp := append([]byte(nil), chunk...)
		s.mu.Lock()
		job.chunks = append(job.chunks, cp)
		s.mu.Unlock()
		s.notifySpeaker()
		return nil
	})
	s.mu.Lock()
	if err != nil && ctx.Err() == nil {
		job.err = err
	}
	job.done = true
	if s.turn == turn {
		s.prefetchLocked(turn)
	}
	s.mu.Unlock()
	s.notifySpeaker()
}

func (s *TalkSession) runSpeaker(turn *talkTurn) {
	s.mu.Lock()
	gen := s.speakerGeneration
	s.mu.Unlock()

	live := func() bool {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.turn == turn && s.state != "closed" && s.speakerGeneration == gen
	}

	for live() {
		s.mu.Lock()
		if len(s.speakQueue) == 0 {
			done := s.replyDone
			s.mu.Unlock()
			if done {
				break
			}
			<-s.speakerNotify
			continue
		}
		job := s.speakQueue[0]
		s.mu.Unlock()

		sent := 0
		for live() {
			s.mu.Lock()
			var batch [][]byte
			for sent < len(job.chunks) {
				batch = append(batch, job.chunks[sent])
				sent++
			}
			jobDone := job.done
			jobErr := job.err
			s.mu.Unlock()

			for _, ch := range batch {
				s.emitAudio(turn, ch)
			}
			if jobDone {
				if jobErr != nil {
					s.sendError("tts_failed", "voice playback failed for part of the reply", true)
				}
				break
			}
			<-s.speakerNotify
		}
		if !live() {
			break
		}
		s.mu.Lock()
		if len(s.speakQueue) > 0 && s.speakQueue[0] == job {
			s.speakQueue = s.speakQueue[1:]
		}
		s.mu.Unlock()
	}

	s.mu.Lock()
	s.speakerRunning = false
	if s.turn == turn && s.state != "closed" && s.speakerGeneration == gen {
		if s.audioStarted {
			s.deps.Send(map[string]any{"type": "audio.end", "turnId": turn.id, "cancelled": false})
			s.awaitingPlayback = true
			dur := time.Duration(float64(turn.audioBytesSent)/2.0/float64(TalkOutputSampleRate)*1000.0)*time.Millisecond + TalkPlaybackDoneGrace
			s.playbackTimer = time.AfterFunc(dur, func() {
				s.mu.Lock()
				s.finishSpeakingLocked()
				s.mu.Unlock()
			})
		} else if s.replyDone {
			s.afterTurnLocked()
		}
	}
	s.mu.Unlock()
}

func (s *TalkSession) emitAudio(turn *talkTurn, chunk []byte) {
	s.mu.Lock()
	if !s.audioStarted {
		s.audioStarted = true
		now := s.now()
		turn.firstAudioAt = &now
		s.setStateLocked("speaking")
		s.deps.Send(map[string]any{"type": "audio.start", "turnId": turn.id, "sampleRate": TalkOutputSampleRate})
	}
	turn.audioBytesSent += len(chunk)
	s.mu.Unlock()
	s.deps.SendAudio(chunk)
}

func (s *TalkSession) finishSpeakingLocked() {
	if !s.awaitingPlayback {
		return
	}
	s.awaitingPlayback = false
	if s.playbackTimer != nil {
		s.playbackTimer.Stop()
		s.playbackTimer = nil
	}
	s.afterTurnLocked()
}

func (s *TalkSession) interruptAgent(requestID string) {
	s.mu.Lock()
	if s.interruptRequest != "" {
		s.mu.Unlock()
		s.deps.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": "An interruption is already awaiting confirmation."})
		return
	}
	handle := s.interruptibleTurn
	canInterrupt := s.deps.Capabilities.Interrupt != nil && *s.deps.Capabilities.Interrupt
	if !canInterrupt || handle == nil {
		msg := "The agent run is not identified yet. Try interrupting again."
		if !canInterrupt {
			msg = "Agent interruption is not available on this gateway."
		}
		s.mu.Unlock()
		s.deps.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": msg})
		return
	}
	s.interruptRequest = requestID
	turn := s.turn
	if turn != nil {
		turn.speechSuppressed = true
	}
	hadAudio := s.audioStarted
	s.abortSpeakingLocked()
	s.mu.Unlock()

	s.deps.Send(map[string]any{"type": "agent.interrupting", "requestId": requestID})
	if hadAudio && turn != nil {
		s.deps.Send(map[string]any{"type": "audio.end", "turnId": turn.id, "cancelled": true})
	}
	res, err := handle.Interrupt(context.Background())
	s.mu.Lock()
	s.interruptRequest = ""
	if s.state == "closed" {
		s.mu.Unlock()
		return
	}
	if err != nil {
		s.mu.Unlock()
		s.deps.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": err.Error()})
		return
	}
	if s.turn == turn {
		s.abandonBrainTurnLocked()
		abortSTT := s.stopListeningLocked()
		if abortSTT != nil {
			go abortSTT.Abort()
		}
		s.setStateLocked("idle")
	}
	if s.interruptibleTurn == handle {
		s.interruptibleTurn = nil
	}
	s.mu.Unlock()
	ev := map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": res.Status}
	if res.RunID != "" {
		ev["runId"] = res.RunID
	}
	s.deps.Send(ev)
}

func (s *TalkSession) cancelSpeaking() {
	s.mu.Lock()
	if s.state != "speaking" && s.state != "thinking" {
		s.mu.Unlock()
		return
	}
	wasSpeaking := s.audioStarted
	turn := s.turn
	s.abandonBrainTurnLocked()
	abortSTT := s.stopListeningLocked()
	s.abortSpeakingLocked()
	if wasSpeaking && turn != nil {
		s.deps.Send(map[string]any{"type": "audio.end", "turnId": turn.id, "cancelled": true})
	}
	s.afterTurnLocked()
	s.mu.Unlock()
	if abortSTT != nil {
		abortSTT.Abort()
	}
}

func (s *TalkSession) abortSpeakingLocked() {
	s.speakerGeneration++
	for _, job := range s.speakQueue {
		if job.cancel != nil {
			job.cancel()
		}
	}
	s.speakQueue = nil
	s.replyDone = true
	s.awaitingPlayback = false
	if s.playbackTimer != nil {
		s.playbackTimer.Stop()
		s.playbackTimer = nil
	}
	s.audioStarted = false
	s.notifySpeaker()
}

func (s *TalkSession) abandonBrainTurnLocked() {
	if s.turn != nil {
		s.turn.abandoned = true
	}
	h := s.brainTurn
	s.brainTurn = nil
	if h != nil {
		go h.Cancel()
	}
}

func (s *TalkSession) afterTurnLocked() {
	if s.state == "closed" {
		return
	}
	if s.turn != nil {
		s.deps.Send(map[string]any{"type": "metrics", "metrics": s.metricsFor(s.turn)})
	}
	s.audioStarted = false
	s.awaitingPlayback = false
	if s.mode == "converse" && s.settings.HandsFreeMs > 0 {
		go s.startListening("auto")
		return
	}
	s.setStateLocked("idle")
}

func (s *TalkSession) replay() {
	s.mu.Lock()
	if s.lastReplyText == "" || (s.state != "idle" && s.state != "listening") {
		s.mu.Unlock()
		return
	}
	abortSTT := s.stopListeningLocked()
	turn := &talkTurn{id: newVoiceUUID()}
	now := s.now()
	turn.finalAt = &now
	s.turn = turn
	s.replyDone = false
	s.speakQueue = nil
	s.setStateLocked("thinking")
	text := s.lastReplyText
	s.mu.Unlock()
	if abortSTT != nil {
		abortSTT.Abort()
	}

	var chunker SentenceChunker
	sentences := append(chunker.Push(text), chunker.Flush()...)
	for _, sent := range sentences {
		s.enqueueSentence(turn, sent)
	}
	s.mu.Lock()
	s.replyDone = true
	s.notifySpeaker()
	if len(s.speakQueue) == 0 && !s.speakerRunning {
		s.afterTurnLocked()
	}
	s.mu.Unlock()
}

func (s *TalkSession) metricsFor(t *talkTurn) TalkTurnMetrics {
	since := func(a, b *time.Time) *int64 {
		if a == nil || b == nil {
			return nil
		}
		d := b.Sub(*a).Milliseconds()
		if d < 0 {
			d = 0
		}
		return &d
	}
	now := s.now()
	return TalkTurnMetrics{
		TurnID:       t.id,
		STTMs:        since(t.endpointAt, t.finalAt),
		FirstReplyMs: since(t.finalAt, t.firstDeltaAt),
		FirstAudioMs: since(t.finalAt, t.firstAudioAt),
		TotalMs:      since(t.finalAt, &now),
	}
}

func (s *TalkSession) Close() {
	s.mu.Lock()
	if s.state == "closed" {
		s.mu.Unlock()
		return
	}
	abortSTT := s.stopListeningLocked()
	s.abortSpeakingLocked()
	s.abandonBrainTurnLocked()
	brain := s.brain
	s.brain = nil
	s.interruptibleTurn = nil
	s.state = "closed"
	close(s.closedCh)
	s.mu.Unlock()
	if abortSTT != nil {
		abortSTT.Abort()
	}
	if brain != nil {
		brain.Dispose()
	}
}

type NativeTalkOptions struct {
	Provider      string
	OnUnavailable func(sessionID, reason string)
	VoiceGrant    string
	Conversation  VoiceConversation
	Send          func(event map[string]any)
	SendAudio     func(pcm []byte)
	Reauthorize   func(ctx context.Context) error
	BindSession   func(ctx context.Context, sessionID string) (*VoiceGrantBinding, error)
	OnClose       func()
	Log           func(msg string, fields map[string]any)
	OpenSocket    func(ctx context.Context, opts openclawrpc.NativeUserSocketOptions) (*openclawrpc.NativeUserSocket, error)
	Getenv        func(string) string
}

type NativeTalkSession struct {
	opts                NativeTalkOptions
	sessionID           string
	mu                  sync.Mutex
	state               string
	started             bool
	ready               bool
	draining            bool
	nativeID            string
	settings            TalkSettings
	listening           bool
	outputTurn          string
	reply               string
	audioStarted        bool
	replayChunks        [][]byte
	replayBytes         int
	marks               map[string]bool
	earlyEvents         []map[string]any
	archiveEntries      []VoiceArchiveEntry
	archivedTranscripts map[string]bool
	archiveChars        int
	archiveTruncated    bool
	sock                *openclawrpc.NativeUserSocket
	unsubEvents         func()
	finalOnce           sync.Once
}

func NewNativeTalkSession(opts NativeTalkOptions) *NativeTalkSession {
	if opts.Provider == "" {
		opts.Provider = "octogee"
	}
	if opts.Log == nil {
		opts.Log = func(string, map[string]any) {}
	}
	if opts.OpenSocket == nil {
		opts.OpenSocket = openclawrpc.OpenNativeUserSocket
	}
	return &NativeTalkSession{
		opts:                opts,
		sessionID:           newVoiceUUID(),
		state:               "idle",
		settings:            DefaultTalkSettings(),
		marks:               make(map[string]bool),
		archivedTranscripts: make(map[string]bool),
	}
}

func (n *NativeTalkSession) SessionID() string { return n.sessionID }

func (n *NativeTalkSession) BoundNativeSessionID() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.nativeID
}

func (n *NativeTalkSession) Archive() ([]VoiceArchiveEntry, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	cp := append([]VoiceArchiveEntry(nil), n.archiveEntries...)
	return cp, n.archiveTruncated
}

func (n *NativeTalkSession) CurrentState() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.state
}

func (n *NativeTalkSession) safeError(err error) string {
	if err == nil {
		return ""
	}
	return strings.ReplaceAll(err.Error(), n.opts.VoiceGrant, "[redacted]")
}

func (n *NativeTalkSession) HandleAudio(pcm []byte) {
	n.mu.Lock()
	nid := n.nativeID
	st := n.state
	sock := n.sock
	n.mu.Unlock()
	if st == "closed" || nid == "" || sock == nil {
		return
	}
	b64 := base64.StdEncoding.EncodeToString(pcm)
	go func() {
		_, _ = sock.RPC.Call(context.Background(), "talk.audio.append", map[string]any{
			"sessionId":   nid,
			"audioBase64": b64,
		}, 10*time.Second)
	}()
}

func (n *NativeTalkSession) HandleText(raw string) error {
	msg, ok := ParseTalkClientMessage(raw)
	if !ok {
		n.opts.Send(map[string]any{"type": "error", "code": "bad_message", "message": "message not understood", "recoverable": true})
		return nil
	}
	if msg.Type == "session.start" {
		return n.startSession(msg)
	}
	n.mu.Lock()
	if n.state == "closed" {
		n.mu.Unlock()
		return nil
	}
	nid := n.nativeID
	n.mu.Unlock()
	if nid == "" {
		n.opts.Send(map[string]any{"type": "error", "code": "session_not_started", "message": "Voice is still connecting.", "recoverable": true})
		return nil
	}

	switch msg.Type {
	case "listen.start":
		n.mu.Lock()
		n.listening = true
		n.state = "listening"
		turn := n.outputTurn
		n.mu.Unlock()
		n.emitState("listening", turn)
	case "listen.stop", "turn.commit":
		n.mu.Lock()
		n.listening = false
		n.state = "idle"
		turn := n.outputTurn
		n.mu.Unlock()
		n.emitState("idle", turn)
	case "speak.cancel":
		if n.opts.Provider == "octogee-openai" {
			n.opts.Send(map[string]any{"type": "error", "code": "internal", "message": "This voice uses continuous audio. Mute agent audio or speak naturally to continue.", "recoverable": true})
			return nil
		}
		if err := n.opts.Reauthorize(context.Background()); err != nil {
			n.fail(err)
			return nil
		}
		_, err := n.sock.RPC.Call(context.Background(), "talk.session.cancelOutput", map[string]any{
			"sessionId": nid,
			"reason":    "output-cancelled",
		}, 10*time.Second)
		if err != nil {
			n.fail(err)
		}
	case "agent.interrupt":
		n.interruptAgent(msg.RequestID)
	case "replay":
		n.mu.Lock()
		chunks := append([][]byte(nil), n.replayChunks...)
		turn := n.outputTurn
		if len(chunks) > 0 {
			n.state = "speaking"
		}
		n.mu.Unlock()
		if len(chunks) > 0 {
			n.emitState("speaking", turn)
			n.opts.Send(map[string]any{"type": "audio.start", "turnId": turn, "sampleRate": TalkOutputSampleRate})
			for _, ch := range chunks {
				n.opts.SendAudio(ch)
			}
			n.opts.Send(map[string]any{"type": "audio.end", "turnId": turn, "cancelled": false})
		} else {
			n.opts.Send(map[string]any{"type": "error", "code": "internal", "message": "There is no complete recent audio to replay.", "recoverable": true})
		}
	case "settings.update":
		n.mu.Lock()
		next := ApplyTalkSettings(n.settings, msg.Settings)
		changedImmutable := next.Voice != n.settings.Voice || next.Endpointing != n.settings.Endpointing
		next.Voice = n.settings.Voice
		next.Endpointing = n.settings.Endpointing
		n.settings = next
		n.mu.Unlock()
		if changedImmutable {
			n.opts.Send(map[string]any{"type": "error", "code": "internal", "message": "End voice and reconnect to apply the new voice or listening pace.", "recoverable": true})
		}
		n.opts.Send(map[string]any{"type": "settings", "settings": next})
	case "session.end":
		_ = n.Finalize(context.Background())
	}
	return nil
}

func (n *NativeTalkSession) emitState(st, turn string) {
	ev := map[string]any{"type": "state", "state": st}
	if turn != "" {
		ev["turnId"] = turn
	}
	n.opts.Send(ev)
}

func (n *NativeTalkSession) startSession(msg *TalkClientMessage) error {
	n.mu.Lock()
	if n.started {
		n.mu.Unlock()
		return errors.New("Voice session already started")
	}
	n.started = true
	if msg.Mode != "converse" {
		n.mu.Unlock()
		return errors.New("Native Talk requires conversation mode")
	}
	settings := ApplyTalkSettings(DefaultTalkSettings(), msg.Settings)
	settings.Endpointing = "normal"
	if n.opts.Provider == "octogee-openai" && settings.Voice != "marin" && settings.Voice != "cedar" {
		settings.Voice = "marin"
	}
	n.settings = settings
	n.mu.Unlock()

	if err := n.opts.Reauthorize(context.Background()); err != nil {
		return err
	}
	var caps []string
	if isCoachAgentID(n.opts.Conversation.AgentID) {
		caps = []string{"ui-commands"}
	}
	sock, err := n.opts.OpenSocket(context.Background(), openclawrpc.NativeUserSocketOptions{
		UID:       n.opts.Conversation.UID,
		GatewayID: n.opts.Conversation.GatewayID,
		Getenv:    n.opts.Getenv,
		Caps:      caps,
	})
	if err != nil {
		return err
	}
	n.mu.Lock()
	if n.state == "closed" {
		n.mu.Unlock()
		sock.Close()
		return nil
	}
	n.sock = sock
	n.unsubEvents = sock.RPC.SubscribeEvents(func(evName string, rawPayload json.RawMessage) {
		n.onNativeEvent(evName, rawPayload)
	})
	n.mu.Unlock()

	rawCreated, err := sock.RPC.Call(context.Background(), "talk.session.create", map[string]any{
		"sessionKey":        n.opts.Conversation.SessionKey,
		"mode":              "realtime",
		"transport":         "gateway-relay",
		"brain":             "agent-consult",
		"provider":          n.opts.Provider,
		"voice":             settings.Voice,
		"silenceDurationMs": 700,
	}, 15*time.Second)
	if err != nil {
		var we *openclawrpc.WireError
		serverCode := ""
		if errors.As(err, &we) && we.Code == openclawrpc.ErrCodeRPCError {
			serverCode, _ = we.Details["serverCode"].(string)
		}
		if serverCode == "UNAVAILABLE" && n.opts.Provider == "octogee-openai" && n.opts.OnUnavailable != nil {
			n.handleUnavailable(n.safeError(err), false)
			return nil
		}
		return err
	}
	var created struct {
		SessionID      string `json:"sessionId"`
		RelaySessionID string `json:"relaySessionId"`
	}
	if err := json.Unmarshal(rawCreated, &created); err != nil || created.SessionID == "" || created.SessionID != created.RelaySessionID {
		return errors.New("Native voice returned an invalid session")
	}
	if _, err := n.opts.BindSession(context.Background(), created.SessionID); err != nil {
		n.fail(errors.New("Native voice grant binding failed"))
		return err
	}

	n.mu.Lock()
	n.nativeID = created.SessionID
	early := n.earlyEvents
	n.earlyEvents = nil
	n.mu.Unlock()
	for _, ev := range early {
		n.handleTalkEvent(ev)
	}
	return nil
}

func isCoachAgentID(agentID string) bool {
	body, ok := strings.CutPrefix(agentID, "octogee-")
	if !ok {
		return false
	}
	body, ok = strings.CutSuffix(body, "-coach")
	return ok && !strings.Contains(body, "-proj-") && workspace.IsValidUsername(body)
}

func (n *NativeTalkSession) forwardUICommand(rawPayload json.RawMessage) {
	var payload map[string]any
	if err := json.Unmarshal(rawPayload, &payload); err != nil || payload == nil {
		n.fail(errMalformedNativeFrame)
		return
	}
	if !isCoachAgentID(n.opts.Conversation.AgentID) {
		n.opts.Log("project voice cannot control workspace surfaces", nil)
		return
	}
	n.mu.Lock()
	bound := n.nativeID != "" && n.state != "closed"
	n.mu.Unlock()
	if !bound {
		n.opts.Log("native voice UI command rejected before grant binding", nil)
		return
	}
	command, ok := payload["command"].(map[string]any)
	if !ok {
		n.fail(errMalformedNativeFrame)
		return
	}
	target := n.opts.Conversation
	sessionKey, hasSessionKey := payload["sessionKey"]
	commandSessionKey, hasCommandSessionKey := command["sessionKey"]
	agentID, hasAgentID := payload["agentId"]
	explicitScope := sessionKey == target.SessionKey || commandSessionKey == target.SessionKey
	boundScope := (!hasAgentID || agentID == target.AgentID) &&
		(!hasSessionKey || sessionKey == target.SessionKey) &&
		(!hasCommandSessionKey || commandSessionKey == target.SessionKey)
	if !explicitScope || !boundScope {
		n.opts.Log("native voice UI command rejected outside bound conversation", nil)
		return
	}
	n.opts.Send(map[string]any{"type": "ui.command", "payload": payload})
}

const maxNativeStartupEvents = 100

var (
	errMalformedNativeFrame = errors.New("Native voice sent a malformed frame")
	errMalformedTalkFrame   = errors.New("Native voice sent a malformed Talk frame")
)

func validNativeTalkEvent(ev map[string]any) bool {
	relaySessionID, _ := ev["relaySessionId"].(string)
	typ, _ := ev["type"].(string)
	if relaySessionID == "" || typ == "" {
		return false
	}
	switch typ {
	case "transcript":
		_, textOK := ev["text"].(string)
		_, finalOK := ev["final"].(bool)
		role := ev["role"]
		mode, hasMode := ev["textMode"]
		if !textOK || !finalOK || (role != "user" && role != "assistant") || (hasMode && mode != "snapshot") {
			return false
		}
	case "audio":
		if _, ok := ev["audioBase64"].(string); !ok {
			return false
		}
	case "mark":
		if name, _ := ev["markName"].(string); name == "" {
			return false
		}
	}
	if raw, has := ev["talkEvent"]; has {
		talk, ok := raw.(map[string]any)
		if !ok {
			return false
		}
		if turnID, has := talk["turnId"]; has {
			if id, ok := turnID.(string); !ok || id == "" {
				return false
			}
		}
	}
	return true
}

func (n *NativeTalkSession) onNativeEvent(evName string, rawPayload json.RawMessage) {
	if evName == "ui.command" {
		n.forwardUICommand(rawPayload)
		return
	}
	if evName == "" {
		n.fail(errMalformedNativeFrame)
		return
	}
	if evName != "talk.event" {
		return
	}
	var ev map[string]any
	if err := json.Unmarshal(rawPayload, &ev); err != nil || ev == nil {
		n.fail(errMalformedNativeFrame)
		return
	}
	if !validNativeTalkEvent(ev) {
		n.fail(errMalformedTalkFrame)
		return
	}
	n.mu.Lock()
	if n.nativeID == "" {
		if len(n.earlyEvents) >= maxNativeStartupEvents {
			n.mu.Unlock()
			n.opts.Log("native voice startup event limit exceeded", map[string]any{"limit": maxNativeStartupEvents})
			n.fail(errors.New("Native voice startup event limit exceeded"))
			return
		}
		n.earlyEvents = append(n.earlyEvents, ev)
		n.mu.Unlock()
		return
	}
	n.mu.Unlock()
	n.handleTalkEvent(ev)
}

func (n *NativeTalkSession) handleTalkEvent(ev map[string]any) {
	n.mu.Lock()
	if ev["relaySessionId"] != n.nativeID {
		n.mu.Unlock()
		return
	}
	if n.state == "closed" {
		if n.draining && ev["type"] == "transcript" && ev["final"] == true {
			n.recordFinalSpeechLocked(ev)
		}
		n.mu.Unlock()
		return
	}
	if talk, ok := ev["talkEvent"].(map[string]any); ok {
		if tid, ok := talk["turnId"].(string); ok && tid != "" && tid != n.outputTurn {
			n.outputTurn = tid
			n.audioStarted = false
			n.reply = ""
			n.replayChunks = nil
			n.replayBytes = 0
		}
	}
	if n.outputTurn == "" {
		n.outputTurn = n.nativeID
	}
	turn := n.outputTurn
	typ, _ := ev["type"].(string)
	continuous := n.opts.Provider == "octogee-openai"
	n.mu.Unlock()

	switch typ {
	case "ready":
		n.mu.Lock()
		n.ready = true
		settings := n.settings
		n.mu.Unlock()
		engines := VoiceEngines{STT: "native", TTS: "native"}
		if continuous {
			engines = VoiceEngines{STT: "openai:gpt-live-1", TTS: "openai:gpt-live-1"}
		}
		t := true
		caps := TalkCapabilities{Speed: false, Interrupt: &t, BargeIn: &t}
		if continuous {
			caps.ContinuousOutput = &t
		}
		n.opts.Send(map[string]any{
			"type":         "session.ready",
			"sessionId":    n.sessionID,
			"protocol":     TalkProtocolVersion,
			"input":        map[string]int{"sampleRate": TalkOutputSampleRate},
			"output":       map[string]int{"sampleRate": TalkOutputSampleRate},
			"engines":      engines,
			"capabilities": caps,
			"settings":     settings,
		})
	case "responseStarted":
		if !continuous {
			n.mu.Lock()
			n.state = "thinking"
			n.mu.Unlock()
			n.emitState("thinking", turn)
		}
	case "transcript":
		text, ok := ev["text"].(string)
		if !ok {
			return
		}
		final, _ := ev["final"].(bool)
		role, _ := ev["role"].(string)
		if final {
			n.mu.Lock()
			n.recordFinalSpeechLocked(ev)
			n.mu.Unlock()
		}
		if role == "user" {
			evType := "transcript.delta"
			out := map[string]any{"type": evType, "turnId": turn, "text": text}
			if final {
				out["type"] = "transcript.final"
				out["reason"] = "endpoint"
			}
			n.opts.Send(out)
			if final && !continuous {
				n.mu.Lock()
				n.state = "thinking"
				n.mu.Unlock()
				n.emitState("thinking", turn)
			}
		} else if role == "assistant" {
			n.mu.Lock()
			if ev["textMode"] == "snapshot" {
				n.reply = text
			} else {
				n.reply += text
			}
			reply := n.reply
			n.mu.Unlock()
			n.opts.Send(map[string]any{"type": "reply.final", "turnId": turn, "text": reply})
		}
	case "audio":
		b64, ok := ev["audioBase64"].(string)
		if !ok {
			return
		}
		audio, err := base64.StdEncoding.DecodeString(b64)
		if err != nil {
			return
		}
		n.mu.Lock()
		emitStart := !n.audioStarted
		if emitStart {
			n.audioStarted = true
			if !continuous {
				n.state = "speaking"
			}
		}
		if n.replayBytes+len(audio) <= 16*1024*1024 {
			n.replayChunks = append(n.replayChunks, audio)
			n.replayBytes += len(audio)
		} else {
			n.replayChunks = nil
			n.replayBytes = 16*1024*1024 + 1
		}
		n.mu.Unlock()
		if emitStart {
			if !continuous {
				n.emitState("speaking", turn)
			}
			n.opts.Send(map[string]any{"type": "audio.start", "turnId": turn, "sampleRate": TalkOutputSampleRate})
		}
		n.opts.SendAudio(audio)
	case "audioDone":
		n.opts.Send(map[string]any{"type": "audio.end", "turnId": turn, "cancelled": false})
	case "clear":
		n.mu.Lock()
		n.marks = make(map[string]bool)
		n.audioStarted = false
		nextSt := "idle"
		if n.listening {
			nextSt = "listening"
		}
		n.state = nextSt
		n.mu.Unlock()
		n.opts.Send(map[string]any{"type": "audio.end", "turnId": turn, "cancelled": true})
		n.emitState(nextSt, turn)
	case "mark":
		if mn, ok := ev["markName"].(string); ok {
			n.mu.Lock()
			n.marks[mn] = true
			n.mu.Unlock()
			n.opts.Send(map[string]any{"type": "audio.mark", "name": mn})
		}
	case "error", "close":
		msg, _ := ev["message"].(string)
		if msg == "" {
			msg = "Native voice session ended"
		}
		n.handleUnavailable(n.safeError(errors.New(msg)), typ == "error")
	}
}

func (n *NativeTalkSession) handleUnavailable(reason string, drain bool) {
	n.mu.Lock()
	fallback := n.state != "closed" && n.opts.Provider == "octogee-openai" && !n.ready && n.opts.OnUnavailable != nil
	drain = drain && n.state != "closed" && n.ready && n.nativeID != ""
	if drain {
		n.archiveTruncated = true
		n.draining = true
		n.state = "closed"
	}
	sessionID := n.nativeID
	if sessionID == "" {
		sessionID = n.sessionID
	}
	n.mu.Unlock()
	if drain {
		n.opts.Send(map[string]any{"type": "error", "code": "internal", "message": reason, "recoverable": false})
		go func() { _ = n.Finalize(context.Background()) }()
		return
	}
	if !fallback {
		n.fail(errors.New(reason))
		return
	}
	n.close(false)
	n.opts.OnUnavailable(sessionID, reason)
}

func (n *NativeTalkSession) recordFinalSpeechLocked(ev map[string]any) {
	text, ok := ev["text"].(string)
	if !ok || strings.TrimSpace(text) == "" {
		return
	}
	role, _ := ev["role"].(string)
	if role != "user" && role != "assistant" {
		return
	}
	tid, _ := ev["transcriptId"].(string)
	if len(tid) == 0 || len(tid) > voiceArchiveTranscriptMax || !voiceTranscriptIDRe.MatchString(tid) {
		n.archiveTruncated = true
		return
	}
	if n.archivedTranscripts[tid] {
		return
	}
	avail := voiceArchiveTextMax - n.archiveChars
	if avail > voiceArchiveEntryTextMax {
		avail = voiceArchiveEntryTextMax
	}
	if len(n.archiveEntries) >= voiceArchiveEntriesMax || avail <= 0 {
		n.archiveTruncated = true
		return
	}
	compact := jstext.Truncate(text, avail)
	if compact != text {
		n.archiveTruncated = true
	}
	if strings.TrimSpace(compact) == "" {
		return
	}
	n.archivedTranscripts[tid] = true
	n.archiveEntries = append(n.archiveEntries, VoiceArchiveEntry{
		TranscriptID: tid,
		Role:         role,
		Text:         compact,
	})
	n.archiveChars += jstext.Length(compact)
}

func (n *NativeTalkSession) interruptAgent(requestID string) {
	n.mu.Lock()
	wasThinking := n.state == "thinking"
	nid := n.nativeID
	n.mu.Unlock()
	n.opts.Send(map[string]any{"type": "agent.interrupting", "requestId": requestID})
	if err := n.opts.Reauthorize(context.Background()); err != nil {
		n.opts.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": n.safeError(err)})
		return
	}
	raw, err := n.sock.RPC.Call(context.Background(), "talk.session.steer", map[string]any{
		"sessionId":  nid,
		"sessionKey": n.opts.Conversation.SessionKey,
		"text":       "Stop",
		"mode":       "cancel",
	}, 10*time.Second)
	if err != nil {
		n.opts.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": n.safeError(err)})
		return
	}
	var res map[string]any
	_ = json.Unmarshal(raw, &res)
	aborted, _ := res["aborted"].(bool)
	reason, _ := res["reason"].(string)
	if reason == "no_active_run" && wasThinking {
		n.opts.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": "The native agent has not confirmed an active run yet. Try interrupting again."})
		return
	}
	if res["sessionKey"] != n.opts.Conversation.SessionKey || (!aborted && reason != "no_active_run") {
		n.opts.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": "failed", "message": "Native agent did not confirm interruption"})
		return
	}
	st := "no-active-run"
	if aborted {
		st = "aborted"
	}
	n.opts.Send(map[string]any{"type": "agent.interrupted", "requestId": requestID, "status": st})
}

func (n *NativeTalkSession) fail(err error) {
	n.mu.Lock()
	if n.state == "closed" {
		n.mu.Unlock()
		return
	}
	n.archiveTruncated = true
	n.mu.Unlock()
	n.opts.Send(map[string]any{"type": "error", "code": "internal", "message": n.safeError(err), "recoverable": false})
	n.Close()
}

func (n *NativeTalkSession) Finalize(ctx context.Context) error {
	n.finalOnce.Do(func() {
		n.mu.Lock()
		n.draining = true
		n.state = "closed"
		nid := n.nativeID
		sock := n.sock
		n.mu.Unlock()
		if nid != "" && sock != nil {
			if _, err := sock.RPC.Call(ctx, "talk.session.end", map[string]any{"sessionId": nid}, 5*time.Second); err != nil {
				n.mu.Lock()
				n.archiveTruncated = true
				n.mu.Unlock()
				n.opts.Log("native voice finalization incomplete", map[string]any{"error": n.safeError(err)})
			}
		}
	})
	// OnClose tears down the route and may call Finalize again. Let Once
	// finish draining before invoking that callback through idempotent Close.
	n.Close()
	return nil
}

func (n *NativeTalkSession) Close() {
	n.close(true)
}

func (n *NativeTalkSession) close(notify bool) {
	n.mu.Lock()
	if n.state == "closed" && n.sock == nil {
		n.mu.Unlock()
		return
	}
	n.state = "closed"
	sock := n.sock
	n.sock = nil
	unsub := n.unsubEvents
	n.unsubEvents = nil
	n.mu.Unlock()
	if unsub != nil {
		unsub()
	}
	if sock != nil {
		sock.Close()
	}
	if notify && n.opts.OnClose != nil {
		n.opts.OnClose()
	}
}
