package tts

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestElevenSynthesize(t *testing.T) {
	const key = "secret-key-0123456789"
	var got struct {
		path, query, key string
		body             map[string]any
	}
	reply := []byte{1, 0, 2, 0, 0xff, 0xff}
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.query, got.key = r.URL.Path, r.URL.RawQuery, r.Header.Get("xi-api-key")
		raw, _ := io.ReadAll(r.Body)
		got.body = nil
		_ = json.Unmarshal(raw, &got.body)
		w.WriteHeader(status)
		_, _ = w.Write(reply)
	}))
	defer srv.Close()
	e := Eleven{Key: key, VoiceID: "voice 1", BaseURL: srv.URL + "/"}

	pcm, rate, err := e.Synthesize(context.Background(), "Hi there!")
	require.NoError(t, err)
	require.Equal(t, []int16{1, 2, -1}, pcm)
	require.Equal(t, 24000, rate)
	require.Equal(t, "/v1/text-to-speech/voice 1", got.path)
	require.Equal(t, "output_format=pcm_24000", got.query)
	require.Equal(t, key, got.key)
	require.Equal(t, map[string]any{"text": "Hi there!", "model_id": ElevenModel}, got.body)

	// A WAV file, should one come, is read as one.
	reply = append([]byte("RIFF\x00\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x04\x00\x00\x00"), 5, 0, 6, 0)
	pcm, rate, err = e.Synthesize(context.Background(), "Hi")
	require.NoError(t, err)
	require.Equal(t, []int16{5, 6}, pcm)
	require.Equal(t, 16000, rate)

	// A refusal is a sentence, with what the service said and never the key.
	for _, c := range []struct {
		status int
		body   string
		want   string
	}{
		{401, `{"detail":{"status":"invalid_api_key","message":"Invalid API key"}}`, "ElevenLabs did not accept the API key: Invalid API key"},
		{429, `{"detail":"quota exceeded"}`, "ElevenLabs is refusing requests for now (too many, or the plan's limit is used up): quota exceeded"},
		{422, `{"detail":[{"loc":["body"],"msg":"field required","type":"x"}]}`, "ElevenLabs refused the request (HTTP 422): field required"},
		{500, `oops`, "ElevenLabs refused the request (HTTP 500)"},
	} {
		status, reply = c.status, []byte(c.body)
		_, _, err = e.Synthesize(context.Background(), "Hi")
		require.EqualError(t, err, c.want)
		require.NotContains(t, err.Error(), key)
	}

	// Nothing answering: the error names no key either.
	srv.Close()
	_, _, err = e.Synthesize(context.Background(), "Hi")
	require.ErrorContains(t, err, "ElevenLabs could not be reached")
	require.NotContains(t, err.Error(), key)

	_, _, err = Eleven{Key: key}.Synthesize(context.Background(), "Hi")
	require.EqualError(t, err, "the ElevenLabs voice is not set up")
	_, _, err = e.Synthesize(context.Background(), "  ")
	require.EqualError(t, err, "there is nothing to say")
}

func TestElevenVoices(t *testing.T) {
	var queries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/v2/voices", r.URL.Path)
		queries = append(queries, r.URL.RawQuery)
		if r.URL.Query().Get("next_page_token") == "" {
			_, _ = w.Write([]byte(`{"voices":[
				{"voice_id":"p2","name":"Zed","category":"premade","labels":{"gender":"male","accent":"british"}},
				{"voice_id":"","name":"no id"},
				{"voice_id":"c1","name":"my clone","category":"cloned"}],
				"has_more":true,"next_page_token":"t2"}`))
			return
		}
		_, _ = w.Write([]byte(`{"voices":[{"voice_id":"p1","name":"Amy","category":"premade","labels":{"age":"middle_aged"}}],"has_more":false}`))
	}))
	defer srv.Close()

	voices, err := Eleven{Key: "k", BaseURL: srv.URL}.Voices(context.Background())
	require.NoError(t, err)
	require.Equal(t, []ElevenVoice{
		{ID: "c1", Name: "my clone", Category: "cloned"},
		{ID: "p1", Name: "Amy", Category: "premade", About: "middle aged"},
		{ID: "p2", Name: "Zed", Category: "premade", About: "male, british"},
	}, voices)
	require.Equal(t, []string{"page_size=100", "next_page_token=t2&page_size=100"}, queries)
}
