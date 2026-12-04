package listen

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/voice"
)

// elevenServer stands in for ElevenLabs' real-time speech to text.
type elevenServer struct {
	t   *testing.T
	srv *httptest.Server

	mu    sync.Mutex
	query map[string]string
	conn  *websocket.Conn
	// loud and quiet count the chunks that held sound and that held none.
	loud, quiet int
	bad         string
}

func newElevenServer(t *testing.T) *elevenServer {
	s := &elevenServer{t: t}
	up := websocket.Upgrader{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/speech-to-text/realtime" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("xi-api-key") != "good" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conn = conn
		s.query = map[string]string{}
		for k, v := range r.URL.Query() {
			s.query[k] = v[0]
		}
		s.mu.Unlock()
		s.send(`{"message_type":"session_started","session_id":"s1"}`)
		for {
			_, raw, err := conn.ReadMessage()
			if err != nil {
				return
			}
			var m struct {
				Type   string `json:"message_type"`
				Audio  string `json:"audio_base_64"`
				Rate   int    `json:"sample_rate"`
				Commit bool   `json:"commit"`
			}
			jerr := json.Unmarshal(raw, &m)
			s.mu.Lock()
			switch {
			case jerr != nil || m.Type != "input_audio_chunk" || m.Rate != 16000 || m.Commit:
				s.bad = string(raw)
			default:
				pcm, derr := base64.StdEncoding.DecodeString(m.Audio)
				if derr != nil || len(pcm) != elevenChunk {
					s.bad = "a chunk of the wrong size"
				}
				sound := false
				for _, b := range pcm {
					sound = sound || b != 0
				}
				if sound {
					s.loud++
				} else {
					s.quiet++
				}
			}
			s.mu.Unlock()
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *elevenServer) send(msg string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	require.NoError(s.t, s.conn.WriteMessage(websocket.TextMessage, []byte(msg)))
}

func (s *elevenServer) counts() (loud, quiet int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loud, s.quiet
}

func elevenNext(t *testing.T, h voice.Hearing) voice.Heard {
	t.Helper()
	select {
	case v, ok := <-h.Heard():
		require.True(t, ok, "the hearing ended")
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("nothing was heard")
		return voice.Heard{}
	}
}

// feed writes a second of loud sound, 20 ms a frame.
func elevenFeed(t *testing.T, h voice.Hearing) {
	t.Helper()
	frame := make([]byte, 160)
	for i := range frame {
		frame[i] = byte(0x80 + i%64) // A-law, far from silence
	}
	for i := 0; i < 50; i++ {
		require.NoError(t, h.Write(frame, time.Now()))
	}
}

func TestElevenHears(t *testing.T) {
	s := newElevenServer(t)
	e := &Eleven{Key: "good", BaseURL: s.srv.URL}
	format := voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1}
	h, err := e.Listen(context.Background(), format)
	require.NoError(t, err)
	defer h.Close()
	require.Equal(t, voice.HeardReady, elevenNext(t, h).Kind)
	s.mu.Lock()
	require.Equal(t, map[string]string{
		"model_id": elevenModel, "audio_format": "pcm_16000", "language_code": "en",
		"commit_strategy": "vad", "vad_silence_threshold_secs": "0.7",
	}, s.query)
	s.mu.Unlock()

	// Muted, as a hearing starts: the service is sent silence, and what
	// it says it heard is not passed on.
	elevenFeed(t, h)
	require.Eventually(t, func() bool { _, quiet := s.counts(); return quiet >= 5 }, 5*time.Second, 5*time.Millisecond)
	loud, _ := s.counts()
	require.Zero(t, loud, "sound left the recorder while the hearing was muted")
	s.send(`{"message_type":"partial_transcript","text":"hello"}`)
	s.send(`{"message_type":"committed_transcript","text":"Hello there."}`)
	// Long enough for both to have arrived before the hearing listens.
	time.Sleep(200 * time.Millisecond)

	// Listening: the sound is sent, and the words come back.
	h.Mute(false)
	elevenFeed(t, h)
	require.Eventually(t, func() bool { loud, _ := s.counts(); return loud >= 5 }, 5*time.Second, 5*time.Millisecond)
	s.send(`{"message_type":"partial_transcript","text":""}`)
	s.send(`{"message_type":"committed_transcript","text":""}`)
	s.send(`{"message_type":"partial_transcript","text":"Is this"}`)
	s.send(`{"message_type":"partial_transcript","text":"Is this number"}`)
	require.Equal(t, voice.HeardSpeechStart, elevenNext(t, h).Kind)
	s.send(`{"message_type":"committed_transcript","text":" Is this number twelve? "}`)
	final := elevenNext(t, h)
	require.Equal(t, voice.HeardFinal, final.Kind)
	require.Equal(t, "Is this number twelve?", final.Text)
	require.False(t, final.Ended.Before(final.Started))

	s.mu.Lock()
	require.Empty(t, s.bad)
	s.mu.Unlock()

	// The service gives up: that is told once, and the hearing is over.
	s.send(`{"message_type":"quota_exceeded","error":"no credits left"}`)
	failed := elevenNext(t, h)
	require.Equal(t, voice.HeardFailed, failed.Kind)
	require.Equal(t, "The ElevenLabs plan's limit is used up.", failed.Text)
	_, open := <-h.Heard()
	require.False(t, open)
	require.Error(t, h.Write([]byte{1}, time.Now()))
}

func TestElevenCannotStart(t *testing.T) {
	s := newElevenServer(t)
	format := voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1}

	_, err := (&Eleven{Key: "wrong", BaseURL: s.srv.URL}).Listen(context.Background(), format)
	require.EqualError(t, err, sentenceElevenKey)

	_, err = (&Eleven{Key: "good", BaseURL: "http://127.0.0.1:1"}).Listen(context.Background(), format)
	require.EqualError(t, err, "ElevenLabs' speech to text could not be reached.")

	_, err = (&Eleven{Key: "good", BaseURL: s.srv.URL}).Listen(context.Background(), voice.AudioFormat{Codec: "g726"})
	require.Error(t, err)
}

// Closing is not a failure: nothing is told, and the channel closes.
func TestElevenCloses(t *testing.T) {
	s := newElevenServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	h, err := (&Eleven{Key: "good", BaseURL: s.srv.URL}).Listen(ctx,
		voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1})
	require.NoError(t, err)
	require.Equal(t, voice.HeardReady, elevenNext(t, h).Kind)
	cancel()
	select {
	case v, open := <-h.Heard():
		require.False(t, open, "told %v after it was closed", v)
	case <-time.After(5 * time.Second):
		t.Fatal("the hearing did not end")
	}
	h.Close()
}
