// Tests of the conversation endpoints, on the bench of voice_env_test.go.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
)

type voiceHTTP struct {
	*voiceEnv
	voiceSrv *httptest.Server
	// bodies are all the answers the endpoints gave.
	bodies []string
}

func newVoiceHTTP(t *testing.T) *voiceHTTP {
	t.Helper()
	env := &voiceHTTP{voiceEnv: newVoiceEnv(t)}
	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: env.role})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	env.api.registerV1Voice(r.Group("/v1"))
	env.voiceSrv = httptest.NewServer(r)
	t.Cleanup(env.voiceSrv.Close)
	return env
}

// ask calls a conversation endpoint of a camera. body is sent as it is
// when it is a string, as JSON otherwise; out, when given, is filled
// from a 2xx answer.
func (e *voiceHTTP) ask(t *testing.T, method, camera string, body, out any) (int, string) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		require.NoError(t, err)
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, e.voiceSrv.URL+"/v1/cameras/"+camera+"/conversation", rd)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	e.bodies = append(e.bodies, string(raw))
	if out != nil && res.StatusCode < 300 {
		require.NoError(t, json.Unmarshal(raw, out), string(raw))
	}
	return res.StatusCode, string(raw)
}

func apiErrorOf(t *testing.T, body string) string {
	t.Helper()
	var e defs.APIError
	require.NoError(t, json.Unmarshal([]byte(body), &e), body)
	return e.Error
}

func TestConversationEndpoints(t *testing.T) {
	env := newVoiceHTTP(t)
	a := env.api
	env.talk.script = func(voiceAsk) voiceAnswer { return voiceText("Okay.") }

	// A camera nobody knows.
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		code, body := env.ask(t, method, "cam-nowhere", nil, nil)
		require.Equal(t, http.StatusNotFound, code, "%s: %s", method, body)
	}

	// Whether one can be held.
	var got defs.CameraConversation
	code, body := env.ask(t, http.MethodGet, env.door, nil, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CameraConversation{Available: true}, got)
	require.JSONEq(t, `{"available":true,"active":false,"conversation":null}`, body)
	require.True(t, env.mic(env.door).isClosed(), "asking leaves no microphone open")

	got = defs.CameraConversation{}
	code, body = env.ask(t, http.MethodGet, env.drive, nil, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CameraConversation{Reason: "This camera has no loudspeaker the recorder can reach."}, got)

	// Nothing is going on yet.
	code, body = env.ask(t, http.MethodDelete, env.door, nil, nil)
	require.Equal(t, http.StatusNotFound, code, body)
	require.Equal(t, "no conversation is going on at this camera", apiErrorOf(t, body))

	// What cannot be started.
	code, body = env.ask(t, http.MethodPost, env.door, defs.CameraConversationStart{Opening: strings.Repeat("a", 301)}, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Equal(t, "the opening can be at most 300 characters", apiErrorOf(t, body))
	code, body = env.ask(t, http.MethodPost, env.door, "{not json", nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	code, body = env.ask(t, http.MethodPost, env.drive, defs.CameraConversationStart{Opening: "Hello."}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Equal(t, "This camera has no loudspeaker the recorder can reach.", apiErrorOf(t, body))
	require.False(t, a.voiceLive(env.door))
	require.Empty(t, env.talkEvents(t))
	require.Empty(t, env.voice.heard())

	// A person starts one, with words of their own.
	var started defs.CameraConversation
	code, body = env.ask(t, http.MethodPost, env.door, defs.CameraConversationStart{Opening: " Hello,\nwho is it? "}, &started)
	require.Equal(t, http.StatusCreated, code, body)
	require.True(t, started.Available)
	require.True(t, started.Active)
	require.NotEmpty(t, started.EventID)
	require.NotNil(t, started.Conversation)
	require.Equal(t, defs.ConversationActive, started.Conversation.State)
	require.Equal(t, defs.ConversationByOperator, started.Conversation.StartedBy)
	require.NotNil(t, started.Conversation.Lines, "lines are never null")
	require.Contains(t, body, `"lines":[`)

	env.says(t, env.door, "it is the postman")
	env.listening(t, env.door)
	require.Equal(t, []string{"Hello, who is it?", "Okay."}, env.voice.heard())

	// The live one is read from memory, current to the last line.
	var live defs.CameraConversation
	code, body = env.ask(t, http.MethodGet, env.door, nil, &live)
	require.Equal(t, http.StatusOK, code, body)
	require.True(t, live.Available)
	require.True(t, live.Active)
	require.Equal(t, started.EventID, live.EventID)
	require.Equal(t, []string{"assistant: Hello, who is it?", "visitor: it is the postman", "assistant: Okay."}, voiceLines(live.Conversation))
	require.Equal(t, defs.ConversationActive, live.Conversation.State)

	// One at a time.
	code, body = env.ask(t, http.MethodPost, env.door, nil, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Equal(t, "A conversation is already going on at this camera.", apiErrorOf(t, body))

	// A person ends it.
	code, body = env.ask(t, http.MethodDelete, env.door, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	require.Empty(t, body)
	conv := env.over(t, env.door, started.EventID)
	require.Equal(t, defs.ConversationEndedStopped, conv.Ended)
	require.Len(t, conv.Lines, 3)
	code, body = env.ask(t, http.MethodDelete, env.door, nil, nil)
	require.Equal(t, http.StatusNotFound, code, body)
	got = defs.CameraConversation{}
	code, body = env.ask(t, http.MethodGet, env.door, nil, &got)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.CameraConversation{Available: true}, got)

	// One talk event carries it, and the person is on record.
	talks := env.talkEvents(t)
	require.Len(t, talks, 1)
	require.Equal(t, started.EventID, talks[0].ID)
	begun := oneAudit(t, started.EventID, auditActionAIConversationStarted)
	require.Equal(t, defs.AuditActorKindLocalUser, begun.ActorKind)
	require.Equal(t, "user-1", begun.ActorID)
	require.Equal(t, defs.ConversationByOperator, begun.Attributes["started_by"])
	stops := auditActions(t)["camera.conversation.ended"]
	require.Len(t, stops, 1)
	require.Equal(t, "user-1", stops[0].ActorID)

	// With no words of their own, and with no body at all.
	for _, body := range []any{nil, "", defs.CameraConversationStart{}} {
		before := len(env.voice.heard())
		var again defs.CameraConversation
		code, raw := env.ask(t, http.MethodPost, env.door, body, &again)
		require.Equal(t, http.StatusCreated, code, raw)
		env.listening(t, env.door)
		require.Equal(t, []string{voiceDefaultOpening}, env.voice.heard()[before:])
		code, raw = env.ask(t, http.MethodDelete, env.door, nil, nil)
		require.Equal(t, http.StatusNoContent, code, raw)
		env.over(t, env.door, again.EventID)
	}
	require.Len(t, env.talkEvents(t), 4)

	// No answer says anything about the provider or its key.
	for _, body := range env.bodies {
		low := strings.ToLower(body)
		for _, word := range []string{"provider", "api_key", "connection", "anthropic", env.provider.goodKey} {
			require.NotContains(t, low, strings.ToLower(word), body)
		}
	}
}

// Someone who may not talk through a camera may not see, start or end
// a conversation there.
func TestConversationEndpointsNeedThePermissionToTalk(t *testing.T) {
	env := newVoiceHTTP(t)
	a := env.api
	ev := env.ring(t)
	env.listening(t, env.door)

	env.role = rbac.RoleViewer
	for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
		code, body := env.ask(t, method, env.door, nil, nil)
		require.Equal(t, http.StatusForbidden, code, "%s: %s", method, body)
		require.NotContains(t, body, "Hello", "nothing of the conversation is shown")
	}
	require.True(t, a.voiceLive(env.door), "it was ended by someone who may not")
	require.Empty(t, env.talkEvents(t))

	env.role = rbac.RoleOperator
	code, body := env.ask(t, http.MethodDelete, env.door, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	require.Equal(t, defs.ConversationEndedStopped, env.over(t, env.door, ev.ID).Ended)
}

// The provider of the connection is the recorder's own knowledge: no
// answer about the assistant's settings carries it.
func TestAssistantSettingsNeverCarryTheProvider(t *testing.T) {
	env := newVoiceEnv(t)
	_, settings, err := env.api.aiAssistantSettings(context.Background())
	require.NoError(t, err)
	require.Equal(t, "anthropic", settings.Provider, "the recorder knows it")

	for _, path := range []string{"/v1/extensions/" + aiExtensionID, "/v1/extensions"} {
		res, body := env.do(t, http.MethodGet, path, nil)
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
		require.NotContains(t, string(body), `"Provider"`)
		require.NotContains(t, string(body), `"provider":`)
	}
	var ext defs.Extension
	res, body := env.do(t, http.MethodGet, "/v1/extensions/"+aiExtensionID, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NoError(t, json.Unmarshal(body, &ext))
	for key := range ext.Settings {
		require.NotEqual(t, "provider", strings.ToLower(key))
	}
	// Changing the settings does not store it either.
	_, _, err = env.api.Extensions.Update(context.Background(), aiExtensionID, defs.ExtensionUpdate{Settings: map[string]any{"effort": "high"}})
	require.NoError(t, err)
	stored, err := env.api.Extensions.Get(context.Background(), aiExtensionID)
	require.NoError(t, err)
	for key := range stored.Settings {
		require.NotEqual(t, "provider", strings.ToLower(key))
	}
}
