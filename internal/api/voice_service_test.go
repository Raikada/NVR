package api //nolint:revive

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/tts"
)

const elevenGoodKey = "eleven-good-key-0123456789"

// fakeEleven stands in for ElevenLabs.
type fakeEleven struct {
	mu sync.Mutex
	// voices is the JSON list of voices; fail makes speech fail.
	voices string
	fail   bool
	said   []string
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
}
