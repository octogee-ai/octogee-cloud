package voice

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/octogee-ai/octogee-cloud/platform-api/go/internal/ws"
)

const (
	STTInputSampleRate   = 16000
	STTMaxUtteranceBytes = 2 * STTInputSampleRate * 120
	sttConnectTimeout    = 10 * time.Second
	sttFinalTimeout      = 6 * time.Second
	sttMaxQueuedBytes    = 2 * 1024 * 1024
)

type STTEvents struct {
	OnReady   func()
	OnPartial func(text string)
	OnFinal   func(text string)
	OnError   func(err error)
}

type STTSession interface {
	SendAudio(pcm16le16k []byte)
	End()
	Abort()
}

type STTSessionDeps struct {
	HTTPClient *http.Client
	WSDial     func(ctx context.Context, rawURL string, headers http.Header) (*ws.Conn, error)
}

func MistralRealtimeURL(cfg VoiceSttConfig) string {
	u, err := url.Parse(cfg.URL)
	if err != nil {
		return cfg.URL
	}
	q := u.Query()
	q.Set("model", cfg.Model)
	q.Set("target_streaming_delay_ms", strconv.Itoa(cfg.StreamingDelayMs))
	u.RawQuery = q.Encode()
	return u.String()
}

func joinTranscript(segments []string, tail string) string {
	var parts []string
	for _, s := range segments {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			parts = append(parts, trimmed)
		}
	}
	if trimmed := strings.TrimSpace(tail); trimmed != "" {
		parts = append(parts, trimmed)
	}
	return strings.Join(parts, " ")
}

type mistralSTTSession struct {
	cfg        VoiceSttConfig
	events     STTEvents
	conn       *ws.Conn
	mu         sync.Mutex
	ready      bool
	finished   bool
	ending     bool
	segments   []string
	tail       string
	queued     [][]byte
	queuedByte int
	finalTimer *time.Timer
	connTimer  *time.Timer
}

func NewSTTSession(cfg VoiceSttConfig, events STTEvents, deps STTSessionDeps) STTSession {
	if cfg.Provider == "openai-compatible" {
		return newBatchSTTSession(cfg, events, deps)
	}
	return newMistralSTTSession(cfg, events, deps)
}

func newMistralSTTSession(cfg VoiceSttConfig, events STTEvents, deps STTSessionDeps) *mistralSTTSession {
	s := &mistralSTTSession{cfg: cfg, events: events}
	dialFn := deps.WSDial
	if dialFn == nil {
		dialFn = func(ctx context.Context, rawURL string, hdr http.Header) (*ws.Conn, error) {
			return ws.Dial(ctx, rawURL, ws.DialOptions{Headers: hdr})
		}
	}
	s.connTimer = time.AfterFunc(sttConnectTimeout, func() {
		s.fail(errors.New("realtime transcription connect timeout"))
	})

	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), sttConnectTimeout)
		defer cancel()
		hdr := http.Header{"Authorization": {"Bearer " + cfg.APIKey}}
		conn, err := dialFn(ctx, MistralRealtimeURL(cfg), hdr)
		if err != nil {
			s.fail(err)
			return
		}
		s.mu.Lock()
		if s.finished {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conn = conn
		s.mu.Unlock()

		for {
			_, raw, rerr := conn.ReadMessage()
			if rerr != nil {
				s.mu.Lock()
				isEnding := s.ending
				finalText := joinTranscript(s.segments, s.tail)
				s.mu.Unlock()
				if isEnding {
					s.finish(finalText)
				} else {
					s.fail(errors.New("realtime transcription socket closed"))
				}
				return
			}
			var ev struct {
				Type  string         `json:"type"`
				Text  string         `json:"text"`
				Error map[string]any `json:"error"`
			}
			if jerr := json.Unmarshal(raw, &ev); jerr != nil {
				continue
			}
			switch ev.Type {
			case "session.created":
				s.onSessionCreated()
			case "transcription.text.delta":
				s.mu.Lock()
				if ev.Text != "" && !s.finished {
					s.tail += ev.Text
					partial := joinTranscript(s.segments, s.tail)
					s.mu.Unlock()
					if s.events.OnPartial != nil {
						s.events.OnPartial(partial)
					}
				} else {
					s.mu.Unlock()
				}
			case "transcription.segment":
				s.mu.Lock()
				if strings.TrimSpace(ev.Text) != "" && !s.finished {
					s.segments = append(s.segments, ev.Text)
					s.tail = ""
					partial := joinTranscript(s.segments, s.tail)
					s.mu.Unlock()
					if s.events.OnPartial != nil {
						s.events.OnPartial(partial)
					}
				} else {
					s.mu.Unlock()
				}
			case "transcription.done":
				s.mu.Lock()
				rem := s.tail
				if len(s.segments) == 0 && strings.TrimSpace(ev.Text) != "" {
					rem = ev.Text
				}
				txt := joinTranscript(s.segments, rem)
				s.mu.Unlock()
				s.finish(txt)
				return
			case "error":
				msg := "realtime transcription error"
				if m, ok := ev.Error["message"].(string); ok && m != "" {
					msg = m
				}
				s.fail(errors.New(msg))
				return
			}
		}
	}()
	return s
}

func (s *mistralSTTSession) sendJSON(v any) {
	if s.conn == nil {
		return
	}
	b, _ := json.Marshal(v)
	_ = s.conn.WriteText(b)
}

func (s *mistralSTTSession) onSessionCreated() {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	if s.connTimer != nil {
		s.connTimer.Stop()
	}
	sessionCfg := map[string]any{
		"audio_format":              map[string]any{"encoding": "pcm_s16le", "sample_rate": STTInputSampleRate},
		"target_streaming_delay_ms": s.cfg.StreamingDelayMs,
	}
	if s.cfg.Language != "" {
		sessionCfg["language"] = s.cfg.Language
	}
	s.sendJSON(map[string]any{"type": "session.update", "session": sessionCfg})
	s.ready = true
	queued := s.queued
	s.queued = nil
	s.queuedByte = 0
	ending := s.ending
	s.mu.Unlock()

	for _, q := range queued {
		s.sendJSON(map[string]any{"type": "input_audio.append", "audio": base64.StdEncoding.EncodeToString(q)})
	}
	if s.events.OnReady != nil {
		s.events.OnReady()
	}
	if ending {
		s.sendEnd()
	}
}

func (s *mistralSTTSession) sendEnd() {
	s.sendJSON(map[string]any{"type": "input_audio.flush"})
	s.sendJSON(map[string]any{"type": "input_audio.end"})
	s.mu.Lock()
	if !s.finished && s.finalTimer == nil {
		s.finalTimer = time.AfterFunc(sttFinalTimeout, func() {
			s.mu.Lock()
			txt := joinTranscript(s.segments, s.tail)
			s.mu.Unlock()
			s.finish(txt)
		})
	}
	s.mu.Unlock()
}

func (s *mistralSTTSession) finish(text string) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	if s.connTimer != nil {
		s.connTimer.Stop()
	}
	if s.finalTimer != nil {
		s.finalTimer.Stop()
	}
	conn := s.conn
	s.mu.Unlock()

	if s.events.OnFinal != nil {
		s.events.OnFinal(text)
	}
	if conn != nil {
		_ = conn.Close()
	}
}

func (s *mistralSTTSession) fail(err error) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	if s.connTimer != nil {
		s.connTimer.Stop()
	}
	if s.finalTimer != nil {
		s.finalTimer.Stop()
	}
	conn := s.conn
	s.mu.Unlock()

	if s.events.OnError != nil {
		s.events.OnError(err)
	}
	if conn != nil {
		_ = conn.Close()
	}
}

func (s *mistralSTTSession) SendAudio(pcm []byte) {
	s.mu.Lock()
	if s.finished || s.ending {
		s.mu.Unlock()
		return
	}
	if !s.ready {
		s.queuedByte += len(pcm)
		if s.queuedByte > sttMaxQueuedBytes {
			s.mu.Unlock()
			s.fail(errors.New("realtime transcription queue overflow before ready"))
			return
		}
		cp := make([]byte, len(pcm))
		copy(cp, pcm)
		s.queued = append(s.queued, cp)
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	s.sendJSON(map[string]any{"type": "input_audio.append", "audio": base64.StdEncoding.EncodeToString(pcm)})
}

func (s *mistralSTTSession) End() {
	s.mu.Lock()
	if s.finished || s.ending {
		s.mu.Unlock()
		return
	}
	s.ending = true
	ready := s.ready
	s.mu.Unlock()
	if ready {
		s.sendEnd()
	}
}

func (s *mistralSTTSession) Abort() {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	s.finished = true
	if s.connTimer != nil {
		s.connTimer.Stop()
	}
	if s.finalTimer != nil {
		s.finalTimer.Stop()
	}
	conn := s.conn
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

type batchSTTSession struct {
	cfg      VoiceSttConfig
	events   STTEvents
	client   *http.Client
	mu       sync.Mutex
	buf      bytes.Buffer
	finished bool
	aborted  bool
}

func newBatchSTTSession(cfg VoiceSttConfig, events STTEvents, deps STTSessionDeps) *batchSTTSession {
	c := deps.HTTPClient
	if c == nil {
		c = &http.Client{Timeout: sttConnectTimeout + sttFinalTimeout}
	}
	s := &batchSTTSession{cfg: cfg, events: events, client: c}
	go func() {
		s.mu.Lock()
		aborted := s.aborted
		s.mu.Unlock()
		if !aborted && s.events.OnReady != nil {
			s.events.OnReady()
		}
	}()
	return s
}

func (s *batchSTTSession) SendAudio(pcm []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished || s.aborted {
		return
	}
	if s.buf.Len()+len(pcm) > STTMaxUtteranceBytes {
		s.finished = true
		if s.events.OnError != nil {
			go s.events.OnError(errors.New("utterance too long"))
		}
		return
	}
	s.buf.Write(pcm)
}

func (s *batchSTTSession) End() {
	s.mu.Lock()
	if s.finished || s.aborted {
		s.mu.Unlock()
		return
	}
	s.finished = true
	raw := append([]byte{}, s.buf.Bytes()...)
	s.mu.Unlock()

	if len(raw) == 0 {
		if s.events.OnFinal != nil {
			s.events.OnFinal("")
		}
		return
	}

	go func() {
		wav := EncodeWAV(BytesToInt16(raw), STTInputSampleRate, 1)
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		_ = mw.WriteField("model", s.cfg.Model)
		if s.cfg.Language != "" {
			_ = mw.WriteField("language", s.cfg.Language)
		}
		fw, _ := mw.CreateFormFile("file", "utterance.wav")
		_, _ = fw.Write(wav)
		_ = mw.Close()

		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, s.cfg.URL, &body)
		if err != nil {
			if s.events.OnError != nil {
				s.events.OnError(err)
			}
			return
		}
		req.Header.Set("Authorization", "Bearer "+s.cfg.APIKey)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := s.client.Do(req)
		if err != nil {
			if s.events.OnError != nil {
				s.events.OnError(err)
			}
			return
		}
		defer resp.Body.Close()
		respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			if s.events.OnError != nil {
				s.events.OnError(fmt.Errorf("batch transcription HTTP %d", resp.StatusCode))
			}
			return
		}
		var out struct {
			Text string `json:"text"`
		}
		if err := json.Unmarshal(respBytes, &out); err != nil {
			if s.events.OnError != nil {
				s.events.OnError(err)
			}
			return
		}
		if s.events.OnFinal != nil {
			s.events.OnFinal(strings.TrimSpace(out.Text))
		}
	}()
}

func (s *batchSTTSession) Abort() {
	s.mu.Lock()
	s.aborted = true
	s.finished = true
	s.mu.Unlock()
}
