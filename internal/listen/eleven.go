package listen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"

	"github.com/bluenviron/mediamtx/internal/listen/worker"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// ElevenLabs' real-time speech-to-text, over its WebSocket. Read from
// its API reference on 2026-12-03. The camera's sound is decoded here
// and sent as 16 kHz 16-bit samples; ElevenLabs decides when the person
// started and stopped speaking and sends back the words.
const (
	// ElevenBaseURL is where the real-time API lives.
	ElevenBaseURL = "wss://api.elevenlabs.io"
	// elevenName is what this hearing is called in audit entries.
	elevenName = "elevenlabs-scribe"
	// elevenModel is the real-time model.
	elevenModel = "scribe_v3_live"
	// elevenEndSilence is the silence that ends a turn, as the local
	// hearing has it.
	elevenEndSilence = "0.7"
	// elevenConnect bounds opening the connection: Listen waits for it,
	// so that a hearing that cannot be had is known before the
	// conversation begins.
	elevenConnect = 4 * time.Second
	// elevenChunk is how much sound one message carries: 100 ms.
	elevenChunk = worker.SampleRate / 10 * 2
	// elevenQueue is how many coded frames may wait to be sent.
	elevenQueue = 256
	// elevenWrite bounds one write to the connection.
	elevenWrite = 5 * time.Second
	// elevenMaxMessage bounds one message from the service.
	elevenMaxMessage = 1 << 20
)

// What a hosted hearing says when it fails.
const (
	sentenceElevenLost = "The connection to ElevenLabs was lost."
	sentenceElevenKey  = "ElevenLabs did not accept the API key for speech to text."
)

// Eleven is ElevenLabs' hearing. It is a voice.Listener. While it
// listens, the sound of the camera's microphone is sent to ElevenLabs.
type Eleven struct {
	// Key is the account's API key. It is sent in a header and never
	// put in an error or a log line.
	Key string
	// BaseURL is ElevenBaseURL when empty. Tests point it elsewhere.
	BaseURL string
	// Log may be nil.
	Log func(level logger.Level, format string, args ...any)
}

var _ voice.Listener = (*Eleven)(nil)

// Name implements voice.Listener.
func (e *Eleven) Name() string { return elevenName }

func (e *Eleven) logf(level logger.Level, format string, args ...any) {
	if e.Log != nil {
		e.Log(level, format, args...)
	}
}

// Listen implements voice.Listener. Unlike the local hearing it waits,
// for at most elevenConnect, until the connection is open: an error
// here lets the caller fall back to another hearing.
func (e *Eleven) Listen(ctx context.Context, f voice.AudioFormat) (voice.Hearing, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if e.Key == "" {
		return nil, errors.New("No ElevenLabs key is connected.") //nolint:revive,staticcheck
	}
	dec, err := worker.NewDecoder(f)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(e.BaseURL, "/")
	if base == "" {
		base = ElevenBaseURL
	}
	// An address given as http(s) is the same place over a WebSocket.
	if strings.HasPrefix(base, "http") {
		base = "ws" + strings.TrimPrefix(base, "http")
	}
	q := url.Values{
		"model_id":                   {elevenModel},
		"audio_format":               {"pcm_16000"},
		"language_code":              {"en"},
		"commit_strategy":            {"vad"},
		"vad_silence_threshold_secs": {elevenEndSilence},
	}
	dctx, cancel := context.WithTimeout(ctx, elevenConnect)
	conn, res, err := websocket.DefaultDialer.DialContext(dctx, base+"/v1/speech-to-text/realtime?"+q.Encode(),
		http.Header{"xi-api-key": {e.Key}})
	cancel()
	if res != nil && res.Body != nil {
		res.Body.Close() //nolint:errcheck
	}
	if err != nil {
		dec.Close()
		if res != nil && (res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden) {
			return nil, errors.New(sentenceElevenKey)
		}
		// The dialer's error may name the address; never the key.
		e.logf(logger.Warn, "ElevenLabs' speech to text could not be reached: %v", err)
		return nil, errors.New("ElevenLabs' speech to text could not be reached.") //nolint:revive,staticcheck
	}
	conn.SetReadLimit(elevenMaxMessage)
	h := &elevenHearing{
		e: e, conn: conn, dec: dec,
		heard:  make(chan voice.Heard, heardBuffer),
		frames: make(chan []byte, elevenQueue),
		stop:   make(chan struct{}),
		muted:  true,
	}
	h.wg.Add(2)
	go h.read()
	go h.write()
	go func() {
		// The hearing ends with the conversation's context.
		select {
		case <-ctx.Done():
			h.Close()
		case <-h.stop:
		}
	}()
	go func() {
		h.wg.Wait()
		h.dec.Close()
		close(h.heard)
	}()
	return h, nil
}

// elevenHearing is one connection and what goes in and out of it.
type elevenHearing struct {
	e    *Eleven
	conn *websocket.Conn
	// dec belongs to the writing goroutine.
	dec *worker.Decoder

	heard    chan voice.Heard
	frames   chan []byte
	stop     chan struct{} // closed by Close
	stopOnce sync.Once
	wg       sync.WaitGroup

	mu    sync.Mutex
	muted bool
	// speaking: a HeardSpeechStart was told and its final has not come.
	speaking bool
	started  time.Time
	failed   bool
}

// Write implements voice.Hearing. Sound is sent also while muted, as
// silence: the service ends a connection that goes quiet.
func (h *elevenHearing) Write(frame []byte, _ time.Time) error {
	select {
	case <-h.stop:
		return errOver
	default:
	}
	if len(frame) == 0 {
		return nil
	}
	select {
	case h.frames <- append([]byte(nil), frame...):
	default:
		// The connection cannot keep up: the sound is dropped.
	}
	return nil
}

// Mute implements voice.Hearing.
func (h *elevenHearing) Mute(on bool) {
	h.mu.Lock()
	h.muted = on
	// Anything half heard is thrown away.
	h.speaking = false
	h.mu.Unlock()
}

// Heard implements voice.Hearing.
func (h *elevenHearing) Heard() <-chan voice.Heard { return h.heard }

// Close implements voice.Hearing.
func (h *elevenHearing) Close() {
	h.stopOnce.Do(func() {
		close(h.stop)
		h.conn.Close() //nolint:errcheck
	})
}

func (h *elevenHearing) tell(v voice.Heard) {
	select {
	case h.heard <- v:
	case <-h.stop:
	}
}

// fail tells, once, that the hearing cannot hear any more, and ends it.
func (h *elevenHearing) fail(sentence string) {
	h.mu.Lock()
	again := h.failed
	h.failed = true
	h.mu.Unlock()
	select {
	case <-h.stop:
		// Closed on purpose: that is no failure.
		return
	default:
	}
	if !again {
		h.tell(voice.Heard{Kind: voice.HeardFailed, Text: sentence})
	}
	h.Close()
}

// write decodes the camera's sound and sends it, 100 ms at a time.
func (h *elevenHearing) write() {
	defer h.wg.Done()
	var pcm []byte
	for {
		var frame []byte
		select {
		case <-h.stop:
			return
		case frame = <-h.frames:
		}
		samples, err := h.dec.Decode(frame)
		if err != nil {
			// One frame that cannot be decoded is skipped.
			continue
		}
		h.mu.Lock()
		muted := h.muted
		h.mu.Unlock()
		for _, s := range samples {
			v := int16(0)
			if !muted {
				switch {
				case s >= 1:
					v = 32767
				case s <= -1:
					v = -32768
				default:
					v = int16(s * 32767)
				}
			}
			pcm = append(pcm, byte(v), byte(uint16(v)>>8))
		}
		for len(pcm) >= elevenChunk {
			msg, _ := json.Marshal(map[string]any{
				"message_type":  "input_audio_chunk",
				"audio_base_64": base64.StdEncoding.EncodeToString(pcm[:elevenChunk]),
				"commit":        false,
				"sample_rate":   worker.SampleRate,
			})
			pcm = pcm[elevenChunk:]
			h.conn.SetWriteDeadline(time.Now().Add(elevenWrite)) //nolint:errcheck
			if err := h.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				h.fail(sentenceElevenLost)
				return
			}
		}
	}
}

// elevenErrors are the service's messages that end the hearing, each
// with the sentence it is told as.
var elevenErrors = map[string]string{
	"auth_error":                  sentenceElevenKey,
	"quota_exceeded":              "The ElevenLabs plan's limit is used up.",
	"unaccepted_terms":            "ElevenLabs' terms for speech to text have not been accepted on its website.",
	"rate_limited":                "ElevenLabs is refusing requests for now.",
	"resource_exhausted":          "ElevenLabs is busy and could not listen.",
	"queue_overflow":              "ElevenLabs is busy and could not listen.",
	"session_time_limit_exceeded": "ElevenLabs ended the listening: it had gone on too long.",
	"insufficient_audio_activity": "ElevenLabs ended the listening: it was sent too little sound.",
	"invalid_request":             "ElevenLabs refused the way the recorder asked it to listen.",
	"input_error":                 "ElevenLabs could not read the sound it was sent.",
	"chunk_size_exceeded":         "ElevenLabs could not read the sound it was sent.",
	"transcriber_error":           "ElevenLabs could not turn the sound into words.",
	"error":                       "ElevenLabs reported an error while listening.",
}

// read takes what the service says.
func (h *elevenHearing) read() {
	defer h.wg.Done()
	for {
		_, raw, err := h.conn.ReadMessage()
		if err != nil {
			h.fail(sentenceElevenLost)
			return
		}
		var m struct {
			Type  string `json:"message_type"`
			Text  string `json:"text"`
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &m) != nil {
			continue
		}
		switch m.Type {
		case "session_started":
			h.tell(voice.Heard{Kind: voice.HeardReady})
		case "partial_transcript":
			// The first words of a turn say that someone is speaking.
			// A partial with no words is the service keeping in touch.
			if strings.TrimSpace(m.Text) == "" {
				continue
			}
			h.mu.Lock()
			begin := !h.muted && !h.speaking
			if begin {
				h.speaking, h.started = true, time.Now()
			}
			h.mu.Unlock()
			if begin {
				h.tell(voice.Heard{Kind: voice.HeardSpeechStart})
			}
		case "committed_transcript":
			text := strings.TrimSpace(m.Text)
			now := time.Now()
			h.mu.Lock()
			muted, speaking, started := h.muted, h.speaking, h.started
			h.speaking = false
			h.mu.Unlock()
			// What was said while muted is not heard; a commit with no
			// words and no speech before it is silence.
			if muted || (text == "" && !speaking) {
				continue
			}
			if !speaking {
				started = now
			}
			h.tell(voice.Heard{Kind: voice.HeardFinal, Text: text, Started: started, Ended: now})
		default:
			if sentence, ok := elevenErrors[m.Type]; ok {
				// What the service said is for the log; it holds no key.
				h.e.logf(logger.Warn, "ElevenLabs' speech to text ended with %s: %s", m.Type, strings.Join(strings.Fields(m.Error), " "))
				h.fail(sentence)
				return
			}
		}
	}
}
