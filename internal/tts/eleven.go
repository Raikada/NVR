package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// ElevenLabs' text-to-speech API, called directly over HTTP. Read from
// its API reference on 2026-12-03.
const (
	// ElevenBaseURL is where the API lives.
	ElevenBaseURL = "https://api.elevenlabs.io"
	// ElevenModel is the model every sentence is made with: the one the
	// reference lists as made for real-time use.
	ElevenModel = "eleven_flash_v2_5"
	// ElevenDefaultVoice is the voice of the reference's own examples.
	// It is used only when the account's list of voices holds it.
	ElevenDefaultVoice = "JBFqnCBsd6RMkjVDRZzb"

	// elevenRate is the sample rate asked for: raw 16-bit mono.
	elevenRate = 24000
	// elevenMaxAudio bounds a reply: well over a sentence of speech.
	elevenMaxAudio = 4 << 20
	// elevenMaxJSON bounds a reply that is not sound.
	elevenMaxJSON = 4 << 20
	// elevenErrKept is how much of an error reply is read.
	elevenErrKept = 2048
	// elevenVoicesPage is how many voices one request lists (the most
	// the API gives), and elevenVoicesPages how many requests are made.
	elevenVoicesPage  = 100
	elevenVoicesPages = 5
)

// elevenHTTP is used when an Eleven has no client of its own. It has no
// timeout: every call is bounded by its context.
var elevenHTTP = &http.Client{}

// Eleven is a voice at ElevenLabs. Only the words to say are sent.
type Eleven struct {
	// Key is the account's API key. It is sent in a header and never
	// put in an error.
	Key string
	// VoiceID is the voice; VoiceName what it is called.
	VoiceID, VoiceName string
	// BaseURL is ElevenBaseURL when empty. Tests point it elsewhere.
	BaseURL string
	// HTTP is the client; nil uses a shared one.
	HTTP *http.Client
}

// ElevenVoice is one voice an account can speak with.
type ElevenVoice struct {
	ID, Name string
	// Category is "premade", "cloned", "generated" or "professional".
	Category string
	// About is a few words on how it sounds, from the voice's labels.
	About string
}

func (e Eleven) base() string {
	if e.BaseURL != "" {
		return strings.TrimRight(e.BaseURL, "/")
	}
	return ElevenBaseURL
}

func (e Eleven) do(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, e.base()+path, r)
	if err != nil {
		return nil, errors.New("the request to ElevenLabs could not be made")
	}
	req.Header.Set("xi-api-key", e.Key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := e.HTTP
	if client == nil {
		client = elevenHTTP
	}
	res, err := client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("ElevenLabs did not answer in time: %w", ctx.Err())
		}
		// The error of a failed request names the address, never the key.
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return nil, fmt.Errorf("ElevenLabs could not be reached: %w", err)
	}
	if res.StatusCode/100 != 2 {
		defer res.Body.Close() //nolint:errcheck
		raw, _ := io.ReadAll(io.LimitReader(res.Body, elevenErrKept))
		return nil, elevenError(res.StatusCode, raw)
	}
	return res, nil
}

// elevenError is one plain sentence for a refused request. What the
// service said is added when it can be read; its shape is not promised
// by the reference, so several are tried.
func elevenError(status int, raw []byte) error {
	said := ""
	var body struct {
		Detail json.RawMessage `json:"detail"`
	}
	if json.Unmarshal(raw, &body) == nil && len(body.Detail) > 0 {
		var text string
		var obj struct {
			Message string `json:"message"`
		}
		var list []struct {
			Msg string `json:"msg"`
		}
		switch {
		case json.Unmarshal(body.Detail, &text) == nil:
			said = text
		case json.Unmarshal(body.Detail, &obj) == nil && obj.Message != "":
			said = obj.Message
		case json.Unmarshal(body.Detail, &list) == nil && len(list) > 0:
			said = list[0].Msg
		}
	}
	said = strings.Join(strings.Fields(said), " ")
	if len(said) > 200 {
		said = said[:200]
	}
	what := fmt.Sprintf("ElevenLabs refused the request (HTTP %d)", status)
	switch status {
	case http.StatusUnauthorized:
		what = "ElevenLabs did not accept the API key"
	case http.StatusForbidden:
		what = "ElevenLabs refused: the API key may not do this"
	case http.StatusTooManyRequests:
		what = "ElevenLabs is refusing requests for now (too many, or the plan's limit is used up)"
	}
	if said != "" {
		return fmt.Errorf("%s: %s", what, said)
	}
	return errors.New(what)
}

// Synthesize asks ElevenLabs to say text and returns 16-bit mono samples
// and their rate. It ends with ctx.
func (e Eleven) Synthesize(ctx context.Context, text string) (pcm []int16, rate int, err error) {
	if strings.TrimSpace(text) == "" {
		return nil, 0, errors.New("there is nothing to say")
	}
	if e.Key == "" || e.VoiceID == "" {
		return nil, 0, errors.New("the ElevenLabs voice is not set up")
	}
	body, _ := json.Marshal(map[string]any{"text": text, "model_id": ElevenModel})
	path := "/v1/text-to-speech/" + url.PathEscape(e.VoiceID) + fmt.Sprintf("?output_format=pcm_%d", elevenRate)
	res, err := e.do(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, 0, err
	}
	defer res.Body.Close() //nolint:errcheck
	raw, err := io.ReadAll(io.LimitReader(res.Body, elevenMaxAudio))
	if err != nil {
		if ctx.Err() != nil {
			return nil, 0, fmt.Errorf("ElevenLabs did not answer in time: %w", ctx.Err())
		}
		return nil, 0, errors.New("the sound from ElevenLabs broke off")
	}
	// Raw samples were asked for. Should a WAV file come instead, it is
	// read as one.
	if len(raw) >= 12 && bytes.Equal(raw[0:4], []byte("RIFF")) {
		return readWAV(raw)
	}
	pcm = make([]int16, len(raw)/2)
	for i := range pcm {
		pcm[i] = int16(uint16(raw[2*i]) | uint16(raw[2*i+1])<<8)
	}
	if len(pcm) == 0 {
		return nil, 0, errors.New("ElevenLabs sent no sound")
	}
	return pcm, elevenRate, nil
}

// Voices lists the voices the account can speak with, premade ones
// last, each group by name. It is also the check that a key works.
func (e Eleven) Voices(ctx context.Context) ([]ElevenVoice, error) {
	var out []ElevenVoice
	token := ""
	for page := 0; page < elevenVoicesPages; page++ {
		q := url.Values{"page_size": {fmt.Sprint(elevenVoicesPage)}}
		if token != "" {
			q.Set("next_page_token", token)
		}
		res, err := e.do(ctx, http.MethodGet, "/v2/voices?"+q.Encode(), nil)
		if err != nil {
			return nil, err
		}
		var body struct {
			Voices []struct {
				VoiceID  string            `json:"voice_id"`
				Name     string            `json:"name"`
				Category string            `json:"category"`
				Labels   map[string]string `json:"labels"`
			} `json:"voices"`
			HasMore       bool   `json:"has_more"`
			NextPageToken string `json:"next_page_token"`
		}
		err = json.NewDecoder(io.LimitReader(res.Body, elevenMaxJSON)).Decode(&body)
		res.Body.Close() //nolint:errcheck
		if err != nil {
			return nil, errors.New("ElevenLabs sent a list of voices the recorder could not read")
		}
		for _, v := range body.Voices {
			if v.VoiceID == "" {
				continue
			}
			var about []string
			for _, k := range []string{"gender", "age", "accent", "descriptive", "description"} {
				if s := strings.TrimSpace(v.Labels[k]); s != "" {
					about = append(about, strings.ReplaceAll(s, "_", " "))
				}
			}
			name := strings.TrimSpace(v.Name)
			if name == "" {
				name = v.VoiceID
			}
			out = append(out, ElevenVoice{ID: v.VoiceID, Name: name, Category: v.Category, About: strings.Join(about, ", ")})
		}
		if !body.HasMore || body.NextPageToken == "" {
			break
		}
		token = body.NextPageToken
	}
	sort.SliceStable(out, func(i, j int) bool {
		pi, pj := out[i].Category == "premade", out[j].Category == "premade"
		if pi != pj {
			return !pi
		}
		return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
	})
	return out, nil
}

// ElevenSentenceTimeout is how long one sentence may take at ElevenLabs
// before the recorder's own voice says it instead.
const ElevenSentenceTimeout = 6 * time.Second
