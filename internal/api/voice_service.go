// Package api: which voice the assistant speaks with, and what hears
// for it.
//
// The recorder's own voice (internal/tts, a Piper voice from the model
// library) and its own hearing (internal/listen) are the default and
// need no key. With an ElevenLabs API key the assistant speaks with a
// voice from that account instead, and a conversation at a camera is
// heard by ElevenLabs: the words the assistant says are sent there,
// and so is the sound of the camera's microphone while a conversation
// listens. The recorder's own voice and hearing stay as the fallback:
// a sentence ElevenLabs cannot say in time is said by the one, and a
// conversation ElevenLabs cannot hear is heard by the other.
//
// The key is kept encrypted with the credential vault, in one system
// setting that the settings endpoint never sends out.
package api //nolint:revive

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/listen"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/tts"
	"github.com/bluenviron/mediamtx/internal/voice"
)

const (
	// aiVoiceSettingKey is the system setting the voice service is kept in.
	aiVoiceSettingKey = "ai_voice_service"
	// aiVoiceCheckLimit bounds a call to ElevenLabs made for a person
	// waiting at the settings page.
	aiVoiceCheckLimit = 15 * time.Second
	// aiVoiceMaxKey and aiVoiceMaxID bound what a person may send.
	aiVoiceMaxKey = 256
	aiVoiceMaxID  = 64

	auditActionAIVoiceConnected = "ai.voice.connected"
	auditActionAIVoiceChanged   = "ai.voice.changed"
	auditActionAIVoiceRemoved   = "ai.voice.removed"
)

// aiElevenBaseURL is where ElevenLabs is reached; empty is the real
// one. Tests point it at a server of their own.
var aiElevenBaseURL string

// aiVoiceStored is the voice service as it is kept.
type aiVoiceStored struct {
	Service       string `json:"service"`
	KeyCiphertext []byte `json:"key_ciphertext"`
	KeyNonce      []byte `json:"key_nonce"`
	KeyLast4      string `json:"key_last4"`
	VoiceID       string `json:"voice_id"`
	VoiceName     string `json:"voice_name"`
}

func (a *API) registerV1AIVoice(r gin.IRouter) {
	read := rbac.RequirePerm(rbac.PermSystemSettingsRead, a.auditEmitter())
	write := rbac.RequirePerm(rbac.PermSystemSettingsWrite, a.auditEmitter())
	r.GET("/ai/voice", read, a.onV1AIVoiceGet)
	r.PUT("/ai/voice/elevenlabs", write, a.onV1AIVoiceElevenPut)
	r.DELETE("/ai/voice/elevenlabs", write, a.onV1AIVoiceElevenDelete)
	r.GET("/ai/voice/elevenlabs/voices", read, a.onV1AIVoiceElevenVoices)
}

// voiceServiceStored reads the stored voice service; nil when the
// recorder's own voice is the one in use.
func (a *API) voiceServiceStored(ctx context.Context) (*aiVoiceStored, error) {
	if a.Store == nil {
		return nil, nil
	}
	row, err := a.Store.SystemSettings.Get(ctx, aiVoiceSettingKey)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if row == nil || row.Value == "" {
		return nil, nil
	}
	var s aiVoiceStored
	if err := json.Unmarshal([]byte(row.Value), &s); err != nil {
		return nil, errors.New("the stored voice service could not be read")
	}
	if s.Service != defs.AIVoiceServiceElevenLabs || len(s.KeyCiphertext) == 0 {
		return nil, nil
	}
	return &s, nil
}

// eleven opens the stored ElevenLabs voice.
func (a *API) eleven(s *aiVoiceStored) (tts.Eleven, error) {
	if a.Vault == nil {
		return tts.Eleven{}, errors.New("the key vault is not open")
	}
	key, err := a.Vault.Decrypt(s.KeyCiphertext, s.KeyNonce)
	if err != nil {
		return tts.Eleven{}, errors.New("the stored ElevenLabs key could not be read; replace it in Assistant, Settings")
	}
	return tts.Eleven{Key: string(key), VoiceID: s.VoiceID, VoiceName: s.VoiceName, BaseURL: aiElevenBaseURL}, nil
}

func aiVoiceOut(s *aiVoiceStored) defs.AIVoiceService {
	if s == nil {
		return defs.AIVoiceService{Service: defs.AIVoiceServiceLocal}
	}
	return defs.AIVoiceService{
		Service: defs.AIVoiceServiceElevenLabs, KeyLast4: s.KeyLast4, VoiceID: s.VoiceID, VoiceName: s.VoiceName,
	}
}

func (a *API) onV1AIVoiceGet(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	s, err := a.voiceServiceStored(ctx.Request.Context())
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, aiVoiceOut(s))
}

// aiVoicePick chooses the voice: the one asked for, else the one in use,
// else the default, else the first premade one, else the first. ok is
// false when the one asked for is not in the list.
func aiVoicePick(voices []tts.ElevenVoice, asked, current string) (tts.ElevenVoice, bool) {
	byID := func(id string) (tts.ElevenVoice, bool) {
		for _, v := range voices {
			if id != "" && v.ID == id {
				return v, true
			}
		}
		return tts.ElevenVoice{}, false
	}
	if asked != "" {
		return byID(asked)
	}
	for _, id := range []string{current, tts.ElevenDefaultVoice} {
		if v, ok := byID(id); ok {
			return v, true
		}
	}
	for _, v := range voices {
		if v.Category == "premade" {
			return v, true
		}
	}
	return voices[0], true
}

func (a *API) onV1AIVoiceElevenPut(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	body, err := readLimitedBody(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	var req defs.AIVoiceServiceUpdate
	if err = json.Unmarshal(body, &req); err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	key, asked := "", ""
	if req.APIKey != nil {
		key = strings.TrimSpace(*req.APIKey)
	}
	if req.VoiceID != nil {
		asked = strings.TrimSpace(*req.VoiceID)
	}
	if len(key) > aiVoiceMaxKey || len(asked) > aiVoiceMaxID {
		a.writeError(ctx, http.StatusBadRequest, errors.New("the key or the voice is too long"))
		return
	}
	rctx := ctx.Request.Context()
	stored, err := a.voiceServiceStored(rctx)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if key == "" && (stored == nil || asked == "") {
		a.writeError(ctx, http.StatusBadRequest, errors.New("give an ElevenLabs API key"))
		return
	}

	next := aiVoiceStored{Service: defs.AIVoiceServiceElevenLabs}
	e := tts.Eleven{Key: key, BaseURL: aiElevenBaseURL}
	current := ""
	if stored != nil {
		current = stored.VoiceID
	}
	if key == "" {
		// Only the voice changes: the stored key lists the voices.
		if e, err = a.eleven(stored); err != nil {
			a.writeError(ctx, http.StatusInternalServerError, err)
			return
		}
		next.KeyCiphertext, next.KeyNonce, next.KeyLast4 = stored.KeyCiphertext, stored.KeyNonce, stored.KeyLast4
	}
	// Listing the voices is the check that the key works.
	cctx, cancel := context.WithTimeout(rctx, aiVoiceCheckLimit)
	voices, err := e.Voices(cctx)
	cancel()
	if err != nil {
		if key != "" {
			err = fmt.Errorf("the key was not saved: %w", err)
		}
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	if len(voices) == 0 {
		a.writeError(ctx, http.StatusBadRequest, errors.New("nothing was saved: this ElevenLabs account has no voices"))
		return
	}
	voice, ok := aiVoicePick(voices, asked, current)
	if !ok {
		a.writeError(ctx, http.StatusBadRequest, errors.New("this ElevenLabs account does not have that voice"))
		return
	}
	next.VoiceID, next.VoiceName = voice.ID, voice.Name
	if key != "" {
		ct, nonce, eerr := a.Vault.Encrypt([]byte(key))
		if eerr != nil {
			a.writeError(ctx, http.StatusInternalServerError, eerr)
			return
		}
		next.KeyCiphertext, next.KeyNonce, next.KeyLast4 = ct, nonce, last4(key)
	}
	raw, err := json.Marshal(next)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	// Who changed it is in the audit log; the setting's own column takes
	// only local users.
	if err = a.Store.SystemSettings.Upsert(rctx, aiVoiceSettingKey, string(raw), ""); err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	action := auditActionAIVoiceChanged
	if key != "" {
		action = auditActionAIVoiceConnected
	}
	a.auditAIVoice(ctx, action, &next)
	ctx.JSON(http.StatusOK, aiVoiceOut(&next))
}

func (a *API) onV1AIVoiceElevenDelete(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	rctx := ctx.Request.Context()
	stored, err := a.voiceServiceStored(rctx)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if stored != nil {
		// An empty value is "none": the key leaves the database with it.
		if err = a.Store.SystemSettings.Upsert(rctx, aiVoiceSettingKey, "", ""); err != nil {
			a.writeError(ctx, http.StatusInternalServerError, err)
			return
		}
		a.auditAIVoice(ctx, auditActionAIVoiceRemoved, stored)
	}
	ctx.JSON(http.StatusOK, aiVoiceOut(nil))
}

func (a *API) onV1AIVoiceElevenVoices(ctx *gin.Context) {
	if !a.aiReady(ctx) {
		return
	}
	rctx := ctx.Request.Context()
	stored, err := a.voiceServiceStored(rctx)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if stored == nil {
		a.writeError(ctx, http.StatusNotFound, errors.New("no ElevenLabs key is connected"))
		return
	}
	e, err := a.eleven(stored)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	cctx, cancel := context.WithTimeout(rctx, aiVoiceCheckLimit)
	defer cancel()
	voices, err := e.Voices(cctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadGateway, err)
		return
	}
	out := defs.AIVoiceChoiceList{Items: make([]defs.AIVoiceChoice, 0, len(voices))}
	for _, v := range voices {
		out.Items = append(out.Items, defs.AIVoiceChoice{ID: v.ID, Name: v.Name, Category: v.Category, About: v.About})
	}
	ctx.JSON(http.StatusOK, out)
}

func (a *API) auditAIVoice(ctx *gin.Context, action string, s *aiVoiceStored) {
	p := principalFromContext(ctx)
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:    p.PrincipalKind,
		ActorID:      p.Sub,
		Action:       action,
		Outcome:      defs.AuditOutcomeSuccess,
		ResourceKind: "ai_voice_service",
		ResourceID:   s.Service,
		SourceIP:     clientIP(ctx),
		// Never the key: its last four characters identify it.
		Attributes: map[string]string{"service": s.Service, "key_last4": s.KeyLast4, "voice": s.VoiceName},
	})
}

// ---- the voice a call speaks with ------------------------------------

// elevenVoice is a voice at ElevenLabs as a speechVoice.
type elevenVoice struct{ e tts.Eleven }

func (v elevenVoice) Synthesize(ctx context.Context, text string) ([]int16, int, error) {
	return v.e.Synthesize(ctx, text)
}

func (v elevenVoice) Name() string { return "elevenlabs:" + v.e.VoiceName }

// voiceWithFallback says a sentence with first; when first cannot, or
// takes too long, second (which may be nil) says it.
type voiceWithFallback struct {
	a             *API
	first, second speechVoice
}

func (v voiceWithFallback) Synthesize(ctx context.Context, text string) ([]int16, int, error) {
	fctx, cancel := context.WithTimeout(ctx, tts.ElevenSentenceTimeout)
	pcm, rate, err := v.first.Synthesize(fctx, text)
	cancel()
	if err == nil && len(pcm) > 0 && rate > 0 {
		return pcm, rate, nil
	}
	if err == nil {
		err = errors.New("it sent no sound")
	}
	if ctx.Err() != nil || v.second == nil {
		return nil, 0, err
	}
	v.a.Log(logger.Warn, "voice: %s could not say a sentence, so the recorder's own voice says it: %v", v.first.Name(), err)
	return v.second.Synthesize(ctx, text)
}

func (v voiceWithFallback) Name() string { return v.first.Name() }

// speechVoiceNow gives the voice a call speaks with: the ElevenLabs
// voice when a key is connected, with the recorder's own behind it, and
// the recorder's own otherwise. An error is a sentence for the model,
// or *speechSettingUp.
func (a *API) speechVoiceNow(ctx context.Context, by modellib.Actor) (speechVoice, error) {
	local, err := newSpeechVoice(ctx, a, by)
	stored, serr := a.voiceServiceStored(ctx)
	if serr != nil {
		a.Log(logger.Warn, "voice: the voice service could not be read, so the recorder's own voice is used: %v", serr)
	}
	if stored != nil {
		e, eerr := a.eleven(stored)
		if eerr == nil {
			v := voiceWithFallback{a: a, first: elevenVoice{e: e}}
			if err == nil {
				v.second = local
			}
			return v, nil
		}
		a.Log(logger.Warn, "voice: %v, so the recorder's own voice is used", eerr)
	}
	if err != nil {
		return nil, err
	}
	return local, nil
}

// listenerWithFallback hears with the first hearing and, when that one
// cannot start, with the second.
type listenerWithFallback struct {
	a             *API
	first, second voice.Listener
}

func (l listenerWithFallback) Name() string { return l.first.Name() }

func (l listenerWithFallback) Listen(ctx context.Context, f voice.AudioFormat) (voice.Hearing, error) {
	h, err := l.first.Listen(ctx, f)
	if err == nil || l.second == nil || ctx.Err() != nil {
		return h, err
	}
	l.a.Log(logger.Warn, "voice: %v The recorder's own hearing is used.", err)
	return l.second.Listen(ctx, f)
}

// voiceListenerNow gives the hearing a conversation uses: ElevenLabs'
// when a key is connected, with the recorder's own behind it, and the
// recorder's own otherwise. With ElevenLabs the sound of the camera's
// microphone is sent there for as long as the conversation listens.
func (a *API) voiceListenerNow(ctx context.Context) (voice.Listener, error) {
	local, err := newVoiceListener(a)
	stored, serr := a.voiceServiceStored(ctx)
	if serr != nil {
		a.Log(logger.Warn, "voice: the voice service could not be read, so the recorder's own hearing is used: %v", serr)
	}
	if stored != nil {
		e, eerr := a.eleven(stored)
		if eerr == nil {
			l := listenerWithFallback{a: a, first: &listen.Eleven{Key: e.Key, BaseURL: aiElevenBaseURL, Log: a.Log}}
			if err == nil {
				l.second = local
			}
			return l, nil
		}
		a.Log(logger.Warn, "voice: %v, so the recorder's own hearing is used", eerr)
	}
	if err != nil {
		return nil, err
	}
	return local, nil
}
