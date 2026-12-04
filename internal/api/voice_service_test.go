package api //nolint:revive

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/tts"
	"github.com/bluenviron/mediamtx/internal/voice"
)

const elevenGoodKey = "eleven-good-key-0123456789"

// fakeEleven stands in for ElevenLabs.
type fakeEleven struct {
	mu sync.Mutex
	// voices is the JSON list of voices; fail makes speech fail.
	voices string
	fail   bool
	said   []string
	// hears makes speech to text work; say is what it hears next, once
	// sound that is not silence arrives; loud counts the chunks of sound
	// it was sent.
	hears bool
	say   string
	loud  int
}

// listen is ElevenLabs' real-time speech to text.
func (f *fakeEleven) listen(w http.ResponseWriter, r *http.Request) {
	conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close() //nolint:errcheck
	_ = conn.WriteMessage(websocket.TextMessage, []byte(`{"message_type":"session_started"}`))
	for {
		_, raw, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var m struct {
			Audio string `json:"audio_base_64"`
		}
		_ = json.Unmarshal(raw, &m)
		pcm, _ := base64.StdEncoding.DecodeString(m.Audio)
		sound := false
		for _, b := range pcm {
			sound = sound || b != 0
		}
		f.mu.Lock()
		say := ""
		if sound {
			f.loud++
			say, f.say = f.say, ""
		}
		f.mu.Unlock()
		if say != "" {
			out, _ := json.Marshal(map[string]string{"message_type": "committed_transcript", "text": say})
			_ = conn.WriteMessage(websocket.TextMessage, out)
		}
	}
}

func (f *fakeEleven) heard() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.said...)
}

func useFakeEleven(t *testing.T) *fakeEleven {
	t.Helper()
	f := &fakeEleven{voices: `[
		{"voice_id":"clone-1","name":"Mine","category":"cloned"},
		{"voice_id":"` + tts.ElevenDefaultVoice + `","name":"George","category":"premade","labels":{"accent":"british"}},
		{"voice_id":"pre-2","name":"Alice","category":"premade"}]`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("xi-api-key") != elevenGoodKey {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":{"message":"Invalid API key"}}`))
			return
		}
		f.mu.Lock()
		hears := f.hears
		f.mu.Unlock()
		if hears && r.URL.Path == "/v1/speech-to-text/realtime" {
			f.listen(w, r)
			return
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/v2/voices":
			_, _ = w.Write([]byte(`{"voices":` + f.voices + `,"has_more":false}`))
		case strings.HasPrefix(r.URL.Path, "/v1/text-to-speech/"):
			if f.fail {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			var body struct{ Text string }
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &body)
			f.said = append(f.said, strings.TrimPrefix(r.URL.Path, "/v1/text-to-speech/")+": "+body.Text)
			_, _ = w.Write(make([]byte, 4800))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	old := aiElevenBaseURL
	aiElevenBaseURL = srv.URL
	t.Cleanup(func() { aiElevenBaseURL = old; srv.Close() })
	return f
}

func TestAIVoiceService(t *testing.T) {
	env := newAITestEnv(t)
	eleven := useFakeEleven(t)
	get := func() defs.AIVoiceService {
		res, body := env.do(t, http.MethodGet, "/v1/ai/voice", nil)
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
		var out defs.AIVoiceService
		require.NoError(t, json.Unmarshal(body, &out))
		return out
	}
	put := func(key, voice string) (int, defs.AIVoiceService, string) {
		req := defs.AIVoiceServiceUpdate{}
		if key != "" {
			req.APIKey = &key
		}
		if voice != "" {
			req.VoiceID = &voice
		}
		res, body := env.do(t, http.MethodPut, "/v1/ai/voice/elevenlabs", req)
		var out defs.AIVoiceService
		_ = json.Unmarshal(body, &out)
		return res.StatusCode, out, string(body)
	}

	// The recorder's own voice until a key is added.
	require.Equal(t, defs.AIVoiceService{Service: "local"}, get())
	res, _ := env.do(t, http.MethodGet, "/v1/ai/voice/elevenlabs/voices", nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	status, _, body := put("", "")
	require.Equal(t, http.StatusBadRequest, status, body)
	status, _, body = put("", "pre-2")
	require.Equal(t, http.StatusBadRequest, status, "a voice without a key: "+body)

	// A key that does not work is not saved.
	status, _, body = put("a-wrong-key-0123456789", "")
	require.Equal(t, http.StatusBadRequest, status)
	require.Contains(t, body, "the key was not saved: ElevenLabs did not accept the API key")
	require.NotContains(t, body, "a-wrong-key")
	require.Equal(t, "local", get().Service)

	// A key that works: the default voice is chosen from the account's list.
	status, out, body := put(" "+elevenGoodKey+" ", "")
	require.Equal(t, http.StatusOK, status, body)
	want := defs.AIVoiceService{Service: "elevenlabs", KeyLast4: "6789", VoiceID: tts.ElevenDefaultVoice, VoiceName: "George"}
	require.Equal(t, want, out)
	require.Equal(t, want, get())
	require.NotContains(t, body, elevenGoodKey)
	row, err := env.api.Store.SystemSettings.Get(context.Background(), aiVoiceSettingKey)
	require.NoError(t, err)
	require.NotContains(t, row.Value, elevenGoodKey, "the key is stored encrypted")

	// The voices to choose from: the account's own first.
	res, raw := env.do(t, http.MethodGet, "/v1/ai/voice/elevenlabs/voices", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(raw))
	var list defs.AIVoiceChoiceList
	require.NoError(t, json.Unmarshal(raw, &list))
	require.Equal(t, []defs.AIVoiceChoice{
		{ID: "clone-1", Name: "Mine", Category: "cloned"},
		{ID: "pre-2", Name: "Alice", Category: "premade"},
		{ID: tts.ElevenDefaultVoice, Name: "George", Category: "premade", About: "british"},
	}, list.Items)

	// Another voice, without the key again; one the account lacks is refused.
	status, out, body = put("", "pre-2")
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, defs.AIVoiceService{Service: "elevenlabs", KeyLast4: "6789", VoiceID: "pre-2", VoiceName: "Alice"}, out)
	status, _, body = put("", "nobody")
	require.Equal(t, http.StatusBadRequest, status, body)
	require.Equal(t, "pre-2", get().VoiceID)
	// A replaced key keeps the chosen voice.
	status, out, _ = put(elevenGoodKey, "")
	require.Equal(t, http.StatusOK, status)
	require.Equal(t, "pre-2", out.VoiceID)

	// It speaks with that voice.
	v, err := env.api.speechVoiceNow(context.Background(), modellib.Actor{})
	require.NoError(t, err)
	require.Equal(t, "elevenlabs:Alice", v.Name())
	eleven.mu.Lock()
	eleven.said = nil
	eleven.mu.Unlock()

	// Removed: the recorder's own voice again, and the key is gone.
	res, raw = env.do(t, http.MethodDelete, "/v1/ai/voice/elevenlabs", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(raw))
	require.Equal(t, defs.AIVoiceService{Service: "local"}, get())
	row, err = env.api.Store.SystemSettings.Get(context.Background(), aiVoiceSettingKey)
	require.NoError(t, err)
	require.Empty(t, row.Value)
}

// connectEleven stores a working ElevenLabs key as the settings page does.
func connectEleven(t *testing.T, a *API, voiceID, voiceName string) {
	t.Helper()
	ct, nonce, err := a.Vault.Encrypt([]byte(elevenGoodKey))
	require.NoError(t, err)
	raw, err := json.Marshal(aiVoiceStored{
		Service: defs.AIVoiceServiceElevenLabs, KeyCiphertext: ct, KeyNonce: nonce, KeyLast4: "6789",
		VoiceID: voiceID, VoiceName: voiceName,
	})
	require.NoError(t, err)
	require.NoError(t, a.Store.SystemSettings.Upsert(context.Background(), aiVoiceSettingKey, string(raw), ""))
}

// With a key, a conversation speaks with the ElevenLabs voice; a
// sentence it cannot say is said by the recorder's own.
func TestVoiceSpeaksWithElevenLabs(t *testing.T) {
	env := newVoiceEnv(t)
	eleven := useFakeEleven(t)
	connectEleven(t, env.api, "pre-2", "Alice")

	ev := env.ring(t)
	env.listening(t, env.door)
	require.Equal(t, []string{"pre-2: Hello.", "pre-2: How can I help?"}, eleven.heard())
	require.Empty(t, env.voice.heard(), "the recorder's own voice was not needed")

	eleven.mu.Lock()
	eleven.fail = true
	eleven.mu.Unlock()
	env.says(t, env.door, "Is this number twelve?")
	env.listening(t, env.door)
	require.Equal(t, []string{"Okay."}, env.voice.heard(), "the recorder's own voice said what ElevenLabs could not")

	env.elapse(voiceSilenceEnds)
	conv := env.over(t, env.door, ev.ID)
	require.Equal(t, defs.ConversationEndedSilence, conv.Ended)
	require.Equal(t, []string{
		"assistant: Hello. How can I help?",
		"visitor: Is this number twelve?",
		"assistant: Okay.",
	}, voiceLines(conv))
	require.NotNil(t, env.listener.last(), "the recorder's own hearing heard what ElevenLabs could not")
}

// With a key, a conversation is heard by ElevenLabs: the microphone's
// sound goes there and the words come back. The recorder's own hearing
// is not started.
func TestVoiceHearsWithElevenLabs(t *testing.T) {
	env := newVoiceEnv(t)
	eleven := useFakeEleven(t)
	eleven.hears = true
	connectEleven(t, env.api, "pre-2", "Alice")

	ev := env.ring(t)
	eleven.mu.Lock()
	eleven.say = "Is this number twelve?"
	eleven.mu.Unlock()
	require.True(t, waitFor(func() bool {
		said := eleven.heard()
		return len(said) > 0 && said[len(said)-1] == "pre-2: Okay."
	}), "what ElevenLabs heard was not answered: %v", eleven.heard())
	require.Nil(t, env.listener.last(), "the recorder's own hearing was started")
	// It listens again: sound is sent once more.
	loud := func() int {
		eleven.mu.Lock()
		defer eleven.mu.Unlock()
		return eleven.loud
	}
	before := loud()
	require.True(t, waitFor(func() bool {
		c := env.api.voiceAt(env.door)
		return c != nil && loud() >= before+3 && c.frames.Load() > 0
	}), "the conversation did not come to listen again")

	env.elapse(voiceSilenceEnds)
	conv := env.over(t, env.door, ev.ID)
	require.Equal(t, defs.ConversationEndedSilence, conv.Ended)
	require.Equal(t, []string{
		"assistant: Hello. How can I help?",
		"visitor: Is this number twelve?",
		"assistant: Okay.",
	}, voiceLines(conv))
}

// Someone spoke and no words were made out: the assistant is told, so
// the visitor is not left in silence. A short noise is ignored, and it
// is not asked more than twice in a row.
func TestVoiceToldWhenTheVisitorWasNotUnderstood(t *testing.T) {
	env := newVoiceEnv(t)
	env.talk.script = func(ask voiceAsk) voiceAnswer {
		switch {
		case ask.n == 0:
			return voiceText("Hello.")
		case strings.Contains(ask.text, voiceUnheardMessage):
			return voiceText("Sorry, could you say that again?")
		}
		return voiceText("Okay.")
	}
	ev := env.ring(t)
	env.listening(t, env.door)
	hearing := env.listener.last()

	// taken sends speech with no words and waits until the assistant was
	// asked about it.
	taken := func() {
		t.Helper()
		env.listening(t, env.door)
		_, before, _ := hearing.state()
		hearing.mumble(time.Second)
		require.True(t, waitFor(func() bool {
			_, now, _ := hearing.state()
			return now > before
		}), "the assistant was not told")
	}

	// A click is not speech.
	hearing.mumble(100 * time.Millisecond)
	// Speech with no words, three times: asked about twice.
	taken()
	taken()
	env.listening(t, env.door)
	hearing.mumble(time.Second)
	env.says(t, env.door, "I have a parcel")
	// Understood once, so it counts afresh.
	taken()
	env.listening(t, env.door)

	env.elapse(voiceSilenceEnds)
	conv := env.over(t, env.door, ev.ID)
	require.Equal(t, []string{
		"assistant: Hello.",
		"assistant: Sorry, could you say that again?",
		"assistant: Sorry, could you say that again?",
		"visitor: I have a parcel",
		"assistant: Okay.",
		"assistant: Sorry, could you say that again?",
	}, voiceLines(conv))
}

// The microphone stays open while the assistant thinks. A visitor who
// speaks on is not talked over: the answer in the making is dropped
// before a word of it is said, and the assistant is asked again with
// what they added.
func TestVoiceHearsWhileTheAssistantThinks(t *testing.T) {
	env := newVoiceEnv(t)
	// The assistant is asked three times: for the greeting, for an
	// answer it is still thinking about when the visitor speaks on, and
	// again (its memory rebuilt from the journal) with what they added.
	var asks atomic.Int32
	env.talk.script = func(voiceAsk) voiceAnswer {
		switch asks.Add(1) {
		case 1:
			return voiceText("Hello.")
		case 2:
			return voiceAnswer{stuck: true}
		}
		return voiceText("Yes, the blue door.")
	}
	ev := env.ring(t)
	env.listening(t, env.door)
	hearing := env.listener.last()
	_, mutes, _ := hearing.state()

	hearing.send(voice.HeardFinal, "Is this number twelve?")
	require.True(t, waitFor(func() bool { return asks.Load() == 2 }))
	muted, now, _ := hearing.state()
	require.False(t, muted, "the microphone was closed while the assistant was thinking")
	require.Equal(t, mutes, now)

	hearing.send(voice.HeardSpeechStart, "")
	hearing.send(voice.HeardFinal, "The one with the blue door.")
	require.True(t, waitFor(func() bool {
		said := env.voice.heard()
		return len(said) > 0 && said[len(said)-1] == "Yes, the blue door."
	}), "what the visitor added was not answered: %v", env.voice.heard())
	// The assistant was told why it is asked again.
	rows := env.voiceRows(t)
	require.Len(t, rows, 1)
	msgs, err := env.api.Store.AIConversations.Messages(context.Background(), rows[0].ID, 0)
	require.NoError(t, err)
	told := ""
	for _, m := range msgs {
		if strings.Contains(m.Text, "The one with the blue door") {
			told = m.Lead
		}
	}
	require.Contains(t, told, "went on speaking")
	require.Equal(t, []string{"Hello.", "Yes, the blue door."}, env.voice.heard())

	env.listening(t, env.door)
	env.elapse(voiceSilenceEnds)
	conv := env.over(t, env.door, ev.ID)
	require.Equal(t, defs.ConversationEndedSilence, conv.Ended)
	require.Equal(t, []string{
		"assistant: Hello.",
		"visitor: Is this number twelve?",
		"visitor: The one with the blue door.",
		"assistant: Yes, the blue door.",
	}, voiceLines(conv))
}
