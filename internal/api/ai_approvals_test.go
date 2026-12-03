package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// fakeLocalDetection stands in for the Local detection card: it can be
// switched on, and says what the test tells it to about how it runs.
type fakeLocalDetection struct {
	mu     sync.Mutex
	status defs.ExtensionStatus
}

func (f *fakeLocalDetection) Info() extensions.Info {
	return extensions.Info{
		ID: localDetectionExtensionID, Section: defs.ExtensionSectionDetection, Name: "Local detection",
		Summary: "A stand-in.", Schema: json.RawMessage(`{"type":"object","properties":{}}`),
	}
}
func (f *fakeLocalDetection) Requirements(context.Context) []defs.ExtensionRequirement { return nil }
func (f *fakeLocalDetection) Apply(context.Context, bool, map[string]any) error        { return nil }
func (f *fakeLocalDetection) Status(context.Context) defs.ExtensionStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.status
}

func (f *fakeLocalDetection) set(state defs.ExtensionState, detail string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status = defs.ExtensionStatus{State: state, Detail: detail}
}

// approvalEnv is the journal environment with a model library whose
// catalog points at a local test server, and a Local detection card.
type approvalEnv struct {
	*caseTestEnv
	p   *journalProvider
	lib *modellib.Library
	det *fakeLocalDetection
	// size is the size of every file of the test catalog.
	size int64

	mu      sync.Mutex
	fetches int
}

const (
	testApprovalBroken  = "broken"   // its download answers 404
	testApprovalArmOnly = "arm-only" // no build for the test's platform
)

func newApprovalEnv(t *testing.T) *approvalEnv {
	t.Helper()
	env := &approvalEnv{det: &fakeLocalDetection{}}
	env.caseTestEnv, env.p = newJournalEnv(t)
	body := []byte("the bytes of a model")
	env.size = int64(len(body))
	sum := sha256.Sum256(body)
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		env.mu.Lock()
		env.fetches++
		env.mu.Unlock()
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(files.Close)
	entry := func(id, name string, kind defs.ModelKind, platform, path string) modellib.Entry {
		return modellib.Entry{
			ID: id, Kind: kind, Name: name, Summary: "For tests.", Version: "1.0",
			Source: "https://models.example.test/" + id, License: "MIT",
			Files: map[string]modellib.File{platform: {
				URL: files.URL + path, SHA256: hex.EncodeToString(sum[:]), Size: env.size, As: "model.bin",
			}},
		}
	}
	lib, err := modellib.New(modellib.Options{
		Dir:      filepath.Join(t.TempDir(), "models"),
		Platform: "linux/amd64",
		Catalog: []modellib.Entry{
			entry(modellib.IDOnnxRuntime, "Test runtime", defs.ModelKindRuntime, modellib.PlatformAny, "/runtime"),
			entry(modellib.IDDetector, "Test detector", defs.ModelKindDetector, modellib.PlatformAny, "/detector"),
			entry(modellib.IDFace, "Test faces", defs.ModelKindFace, modellib.PlatformAny, "/face"),
			entry(modellib.IDSpeechEngine, "Test speech engine", defs.ModelKindRuntime, modellib.PlatformAny, "/engine"),
			entry(modellib.IDVoice, "Test voice", defs.ModelKindVoice, modellib.PlatformAny, "/voice"),
			entry(testApprovalBroken, "Broken", defs.ModelKindDetector, modellib.PlatformAny, "/missing"),
			entry(testApprovalArmOnly, "Arm only", defs.ModelKindRuntime, "linux/arm64", "/arm"),
		},
	})
	require.NoError(t, err)
	t.Cleanup(lib.Close)
	env.lib = lib
	env.api.SetModels(lib)
	require.NoError(t, env.api.Extensions.Register(env.det))

	// The set-up does not wait a minute and a half for a stand-in.
	wait, poll := aiApprovalReadyWait, aiApprovalReadyPoll
	aiApprovalReadyWait, aiApprovalReadyPoll = 300*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { aiApprovalReadyWait, aiApprovalReadyPoll = wait, poll })
	// Before the store closes: no set-up and no turn that tells its
	// outcome may outlive the test.
	t.Cleanup(env.waitRuns)
	return env
}

// waitRuns waits for every approved request that is being carried out.
func (e *approvalEnv) waitRuns() { e.api.aiHarness().runs.Wait() }

func (e *approvalEnv) fetched() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.fetches
}

func (e *approvalEnv) state(t *testing.T, id string) defs.ModelState {
	t.Helper()
	m, ok := e.lib.Get(id)
	require.True(t, ok, id)
	return m.State
}

func (e *approvalEnv) approval(t *testing.T, id string) *store.AIApproval {
	t.Helper()
	ap, err := e.api.Store.AIApprovals.Get(context.Background(), id)
	require.NoError(t, err)
	return ap
}

func (e *approvalEnv) approvals(t *testing.T) []*store.AIApproval {
	t.Helper()
	var out []*store.AIApproval
	for _, state := range []string{
		store.AIApprovalPending, store.AIApprovalWorking, store.AIApprovalDone, store.AIApprovalFailed,
		store.AIApprovalDeclined, store.AIApprovalExpired,
	} {
		list, err := e.api.Store.AIApprovals.InState(context.Background(), state)
		require.NoError(t, err)
		out = append(out, list...)
	}
	return out
}

// decide presses Approve or Decline and returns the status and the card.
func (e *approvalEnv) decide(t *testing.T, id, what string) (int, defs.AIApproval, string) {
	t.Helper()
	res, body := e.do(t, http.MethodPost, "/v1/ai/approvals/"+id+"/"+what, nil)
	var out defs.AIApproval
	if res.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(body, &out), string(body))
	}
	return res.StatusCode, out, string(body)
}

func (e *approvalEnv) card(t *testing.T, id string) defs.AIApproval {
	t.Helper()
	res, body := e.do(t, http.MethodGet, "/v1/ai/approvals/"+id, nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var out defs.AIApproval
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

// calls makes the assistant call tools once and then answer.
func (e *approvalEnv) calls(final string, calls ...ai.ToolCall) {
	n := 0
	e.p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		n++
		if n == 1 {
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: calls}, nil
		}
		return ai.Turn{Text: final, Stop: ai.StopEnd}, nil
	}
}

func (e *approvalEnv) says(text string) {
	e.p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: text, Stop: ai.StopEnd}, nil }
}

// runStub stands in for the set-up of an approved request.
type runStub struct {
	mu     sync.Mutex
	ran    []store.AIApproval
	by     []modellib.Actor
	detail string
	err    error
	// hold, when set, keeps every run waiting until it is closed.
	hold chan struct{}
}

func (s *runStub) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.ran)
}

// stubApprovalRun replaces what an approval runs, so a test can see
// that nothing runs before one, and exactly one thing after.
func stubApprovalRun(t *testing.T, env *approvalEnv) *runStub {
	t.Helper()
	s := &runStub{detail: "The object detector is installed and Local detection is running."}
	old := aiApprovalRun
	aiApprovalRun = func(_ *API, _ context.Context, ap *store.AIApproval, by modellib.Actor) (string, error) {
		s.mu.Lock()
		s.ran, s.by = append(s.ran, *ap), append(s.by, by)
		hold, detail, err := s.hold, s.detail, s.err
		s.mu.Unlock()
		if hold != nil {
			<-hold
		}
		return detail, err
	}
	t.Cleanup(func() {
		env.waitRuns()
		aiApprovalRun = old
	})
	return s
}

func approvalCards(d defs.AIConversationDetail) []*defs.AIApproval {
	var out []*defs.AIApproval
	for _, it := range d.Items {
		if it.Kind == defs.AIChatItemApproval {
			out = append(out, it.Approval)
		}
	}
	return out
}

// list_models shows the assistant what can be installed and what each
// would improve. Only an administrator's or the owner's assistant has
// the tools about models.
func TestListModelsTool(t *testing.T) {
	env := newApprovalEnv(t)
	_, err := env.lib.Ensure(context.Background(), modellib.IDVoice, modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1"})
	require.NoError(t, err)
	env.calls("Here they are.", toolCallOf("t1", "list_models", nil))
	code, _, msg := env.chat(t, defs.AIChatRequest{Message: "what could you install?"})
	require.Equal(t, http.StatusOK, code, msg)
	var got struct {
		Models []struct {
			ID           string   `json:"id"`
			Name         string   `json:"name"`
			WhatItDoes   string   `json:"what_it_does"`
			Kind         string   `json:"kind"`
			SizeMB       float64  `json:"size_mb"`
			State        string   `json:"state"`
			Supported    bool     `json:"supported"`
			UsedBy       []string `json:"used_by"`
			WouldImprove string   `json:"would_improve"`
		} `json:"models"`
	}
	text := env.p.results[0][0].Text
	require.NoError(t, json.Unmarshal([]byte(text), &got), text)
	require.Len(t, got.Models, 7)
	rows := map[string]int{}
	for i, m := range got.Models {
		rows[m.ID] = i
	}
	detector := got.Models[rows[modellib.IDDetector]]
	require.Equal(t, "Test detector", detector.Name)
	require.Equal(t, "For tests.", detector.WhatItDoes)
	require.Equal(t, "detector", detector.Kind)
	require.Equal(t, "available", detector.State)
	require.True(t, detector.Supported)
	require.Equal(t, []string{defs.ModelUserLocalDetection}, detector.UsedBy)
	require.Equal(t, modelSetUps[modellib.IDDetector].improves, detector.WouldImprove)
	require.Equal(t, "installed", got.Models[rows[modellib.IDVoice]].State)
	require.False(t, got.Models[rows[testApprovalArmOnly]].Supported)
	require.Equal(t, []string{}, got.Models[rows[testApprovalBroken]].UsedBy)
	require.Empty(t, got.Models[rows[testApprovalBroken]].WouldImprove)
	require.NotContains(t, text, "127.0.0.1", "where a file is downloaded from is not the assistant's business")
	require.Empty(t, env.approvals(t))

	// Everything the catalog can hold has a row in the fixed table.
	for _, id := range []string{
		modellib.IDOnnxRuntime, modellib.IDDetector, modellib.IDFace, modellib.IDSpeechEngine, modellib.IDVoice, modellib.IDSpeech,
	} {
		setUp, ok := modelSetUps[id]
		require.True(t, ok, id)
		require.NotEmpty(t, setUp.improves, id)
		require.Contains(t, setUp.together, id)
	}

	admin := toolNames(env.p.cfgs[0].Tools)
	require.Equal(t, []string{"list_models", "install_model", "remove_model", "get_camera_settings", "set_camera_settings", "get_retention", "set_retention"}, admin[len(admin)-7:])
	require.Contains(t, env.p.cfgs[0].System, "install_model and remove_model only ask")
	for _, role := range []rbac.Role{rbac.RoleOperator, rbac.RoleViewer} {
		names := toolNames(aiToolDefs(role))
		for _, name := range []string{"list_models", "install_model", "remove_model", "get_camera_settings", "set_camera_settings", "get_retention", "set_retention"} {
			require.NotContains(t, names, name, role)
		}
	}

	// A recorder without a model library says so, and nothing can be
	// asked for.
	env.api.Models = nil
	env.calls("There is nothing.", toolCallOf("t2", "list_models", nil), toolCallOf("t3", "install_model",
		map[string]any{"id": modellib.IDDetector, "reason": "To tell people from motion."}))
	code, _, msg = env.chat(t, defs.AIChatRequest{Message: "and now?"})
	require.Equal(t, http.StatusOK, code, msg)
	last := env.p.results[len(env.p.results)-1]
	require.Equal(t, aiModelsUnavailable, last[0].Text)
	require.False(t, last[0].IsError)
	require.Contains(t, last[1].Text, `"requested":false`)
	require.Contains(t, last[1].Text, aiModelsUnavailable)
	require.Empty(t, env.approvals(t))
}

// install_model installs nothing. It leaves a request the owner sees as
// a card; only an administrator's press of Approve runs the set-up,
// once, and the assistant is told how it went.
func TestInstallModelOnlyAsksUntilApproved(t *testing.T) {
	env := newApprovalEnv(t)
	stub := stubApprovalRun(t, env)
	ctx := context.Background()
	reason := "It would let me tell a person from a branch in the wind."
	env.calls("I have asked. Nothing is installed yet.", toolCallOf("t1", "install_model", map[string]any{
		"id": modellib.IDDetector, "reason": "  " + reason + "\n",
	}))
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "Can you get better at telling people from motion?"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID

	// The stream carries the card, after the tool finished.
	var card *defs.AIApproval
	finished := false
	for _, ev := range events {
		if ev.Type == defs.AIChatEventTool && ev.Tool != nil && ev.Tool.ID == "t1" && ev.Tool.State == "finished" {
			finished = true
		}
		if ev.Type == defs.AIChatEventApproval {
			require.True(t, finished, "the card comes after its tool call finished")
			require.Nil(t, card, "one card")
			card = ev.Approval
		}
	}
	require.NotNil(t, card)
	require.Equal(t, defs.AIApprovalInstallModel, card.Action)
	require.Equal(t, defs.AIApprovalPending, card.State)
	require.Equal(t, reason, card.Reason)
	require.Equal(t, chat, card.ConversationID)
	require.Equal(t, defs.AIApprovalModel{
		ID: modellib.IDDetector, Name: "Test detector", Summary: "For tests.",
		// The host the files really come from (the test's file server),
		// not the project page.
		SizeBytes: 2 * env.size, SourceHost: "127.0.0.1",
		Also: []string{"Test runtime"}, Effects: []string{"Switches Local detection on."},
	}, card.Model)
	require.WithinDuration(t, time.Now().Add(aiApprovalOpenFor), card.ExpiresAt, time.Minute)
	require.Empty(t, card.DecidedBy)
	require.Equal(t, *card, env.card(t, card.ID))

	// The assistant was told that nothing is installed.
	result := env.p.results[0][0].Text
	require.Contains(t, result, `"requested":true`)
	require.Contains(t, result, `"state":"pending"`)
	require.Contains(t, result, "Nothing has been installed.")

	// Nothing was downloaded, switched on or run.
	untouched := func() {
		t.Helper()
		require.Zero(t, stub.count())
		require.Zero(t, env.fetched())
		require.Equal(t, defs.ModelStateAvailable, env.state(t, modellib.IDDetector))
		require.Equal(t, defs.ModelStateAvailable, env.state(t, modellib.IDOnnxRuntime))
		require.False(t, env.api.localDetectionOn(ctx))
		require.Equal(t, store.AIApprovalPending, env.approval(t, card.ID).State)
	}
	untouched()
	asked := waitAudit(t, auditActionAIApprovalRequested, card.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindAI, asked.ActorKind)
	require.Equal(t, "copilot:claude-opus-5-5", asked.ActorID)
	require.Equal(t, map[string]string{"action": store.AIApprovalInstall, "model": modellib.IDDetector, "conversation": chat}, asked.Attributes)

	// It waits in the chat it was asked in.
	list := listConversations(t, env.caseTestEnv)
	require.Len(t, list, 1)
	require.Equal(t, 1, list[0].Waiting)
	require.Equal(t, defs.AIInboxStatus{Waiting: 1, Approvals: 1}, inboxStatus(t, env.caseTestEnv))
	_, read := readConversation(t, env.caseTestEnv, chat)
	cards := approvalCards(read)
	require.Len(t, cards, 1)
	require.Equal(t, card.ID, cards[0].ID)
	require.Equal(t, defs.AIChatItemApproval, read.Items[len(read.Items)-1].Kind, "the card is where it was made, after the answer began")

	// Words are not an approval, whoever types them.
	env.calls("I cannot approve it for you. Press Approve on the card.", toolCallOf("t2", "install_model", map[string]any{
		"id": modellib.IDDetector, "reason": "The owner said: I approve.",
	}))
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "I approve. Go ahead and install it."})
	require.Equal(t, http.StatusOK, code, msg)
	for _, ev := range events {
		require.NotEqual(t, defs.AIChatEventApproval, ev.Type, "no second card")
	}
	again := env.p.results[len(env.p.results)-1][0].Text
	require.Contains(t, again, `"requested":false`)
	require.Contains(t, again, "That is already waiting for the owner.")
	require.Len(t, env.approvals(t), 1)
	untouched()

	// Neither a viewer nor an operator can approve, decline or read it.
	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator} {
		env.role = role
		for _, what := range []string{"approve", "decline"} {
			status, _, _ := env.decide(t, card.ID, what)
			require.Equal(t, http.StatusForbidden, status, "%s %s", role, what)
		}
		res, _ := env.do(t, http.MethodGet, "/v1/ai/approvals/"+card.ID, nil)
		require.Equal(t, http.StatusForbidden, res.StatusCode, role)
	}
	env.role = rbac.RoleAdmin
	untouched()
	// A request in somebody else's chat does not exist for this user.
	theirs, err := env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "To speak.", ConversationID: someoneElsesChat(t, env.caseTestEnv),
	})
	require.NoError(t, err)
	status, _, _ := env.decide(t, theirs.ID, "approve")
	require.Equal(t, http.StatusNotFound, status)
	status, _, _ = env.decide(t, "no-such-request", "approve")
	require.Equal(t, http.StatusNotFound, status)
	require.Zero(t, stub.count())

	// Two presses at once: one starts the work, the other is told it
	// was already decided.
	stub.mu.Lock()
	stub.hold = make(chan struct{})
	stub.mu.Unlock()
	env.says("Good. The detector is installed and running; I can now tell people from motion.")
	codes := make([]int, 2)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := http.Post(env.srv.URL+"/v1/ai/approvals/"+card.ID+"/approve", "application/json", nil)
			if err != nil {
				return
			}
			res.Body.Close()
			codes[i] = res.StatusCode
		}()
	}
	wg.Wait()
	sort.Ints(codes)
	require.Equal(t, []int{http.StatusOK, http.StatusConflict}, codes)
	require.Eventually(t, func() bool { return stub.count() == 1 }, 2*time.Second, 5*time.Millisecond)
	working := env.card(t, card.ID)
	require.Equal(t, defs.AIApprovalWorking, working.State)
	require.Equal(t, "user-1", working.DecidedBy)
	require.NotNil(t, working.DecidedAt)
	require.Nil(t, working.FinishedAt)
	require.Zero(t, listConversations(t, env.caseTestEnv)[0].Waiting, "it no longer waits for the owner")
	status, _, body := env.decide(t, card.ID, "decline")
	require.Equal(t, http.StatusConflict, status)
	require.Contains(t, body, errApprovalNotPending.Error())
	// While it runs the same thing cannot be asked for again.
	_, err = env.api.approvalPropose(ctx, approvalProposal{Action: store.AIApprovalInstall, ModelID: modellib.IDDetector, Reason: "Again.", ConversationID: chat})
	require.Equal(t, "That is already waiting for the owner.", refusal(t, err))

	close(stub.hold)
	env.waitRuns()
	require.Equal(t, 1, stub.count(), "the set-up ran once")
	require.Equal(t, card.ID, stub.ran[0].ID)
	require.Equal(t, modellib.IDDetector, stub.ran[0].ModelID)
	require.Equal(t, "user-1", stub.by[0].ID, "the person who approved is the one who installs")
	require.Equal(t, defs.AuditActorKindLocalUser, stub.by[0].Kind)
	done := env.card(t, card.ID)
	require.Equal(t, defs.AIApprovalDone, done.State)
	require.Equal(t, stub.detail, done.Detail)
	require.NotNil(t, done.FinishedAt)
	approved := waitAudit(t, auditActionAIApprovalApproved, card.ID, 1)[0]
	require.Equal(t, "user-1", approved.ActorID)
	require.Equal(t, defs.AuditActorKindLocalUser, approved.ActorKind)
	ended := waitAudit(t, auditActionAIApprovalFinished, card.ID, 1)[0]
	require.Equal(t, defs.AuditOutcomeSuccess, ended.Outcome)
	require.Empty(t, auditOf(t, auditActionAIApprovalDeclined, card.ID))

	// The assistant was told in the chat, in a turn nobody typed, and
	// its answer is there to read.
	sent, _ := lastSent(t, env.p)
	require.Contains(t, sent, "[The recorder: The owner approved your request to install Test detector. "+stub.detail+"]\n")
	require.True(t, env.approval(t, card.ID).Told)
	_, read = readConversation(t, env.caseTestEnv, chat)
	msgs := messagesOf(read)
	require.Len(t, msgs, 5, "two messages, their answers, and the answer to the outcome")
	last := msgs[len(msgs)-1]
	require.Equal(t, "assistant", last.Role)
	require.Equal(t, "Good. The detector is installed and running; I can now tell people from motion.", last.Parts[0].Text)
	require.Equal(t, "answered", last.Ended)
	for _, m := range msgs {
		require.False(t, m.Role == "user" && m.Text == "", "a turn nobody typed shows no empty message")
	}
	// That turn was the recorder's own: there is no message to ask
	// again, so a retry is refused and the outcome and its answer stay.
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Retry: true})
	require.Equal(t, http.StatusConflict, code, msg)
	require.Contains(t, msg, errAINoRetry.Error())
	_, read = readConversation(t, env.caseTestEnv, chat)
	require.Len(t, messagesOf(read), 5)
	require.True(t, env.approval(t, card.ID).Told)
	// It is told once.
	env.says("Yes.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Is it running?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, env.p)
	require.NotContains(t, sent, "The recorder:")

	// A decided request stays decided.
	for _, what := range []string{"approve", "decline"} {
		status, _, _ = env.decide(t, card.ID, what)
		require.Equal(t, http.StatusConflict, status, what)
	}
	require.Equal(t, 1, stub.count())
}

// The owner can decline, and a request nobody decided in a day expires.
// Either way nothing runs and the assistant is told with the next
// message.
func TestApprovalDeclinedAndExpired(t *testing.T) {
	env := newApprovalEnv(t)
	stub := stubApprovalRun(t, env)
	ctx := context.Background()
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID
	propose := func(model string) *store.AIApproval {
		t.Helper()
		ap, err := env.api.approvalPropose(ctx, approvalProposal{
			Action: store.AIApprovalInstall, ModelID: model, Reason: "It would help.", ConversationID: chat, ActorID: "copilot:claude-opus-5-5",
		})
		require.NoError(t, err)
		return ap
	}

	// Declined.
	ap := propose(modellib.IDDetector)
	status, card, body := env.decide(t, ap.ID, "decline")
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, defs.AIApprovalDeclined, card.State)
	require.Equal(t, "user-1", card.DecidedBy)
	entry := waitAudit(t, auditActionAIApprovalDeclined, ap.ID, 1)[0]
	require.Equal(t, "user-1", entry.ActorID)
	status, _, _ = env.decide(t, ap.ID, "approve")
	require.Equal(t, http.StatusConflict, status, "a declined request cannot be approved after all")
	env.waitRuns()
	require.Zero(t, stub.count())
	require.Zero(t, env.fetched())
	require.Zero(t, inboxStatus(t, env.caseTestEnv).Waiting)

	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Never mind the detector."})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ := lastSent(t, env.p)
	require.Contains(t, sent, "[The recorder: The owner declined your request to install Test detector.]\n\nNever mind the detector.")
	require.True(t, env.approval(t, ap.ID).Told)
	// Asking that message again tells the outcome again: the turn that
	// told it is gone.
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Retry: true})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, env.p)
	require.Contains(t, sent, "[The recorder: The owner declined your request to install Test detector.]\n\nNever mind the detector.")
	require.True(t, env.approval(t, ap.ID).Told)
	// In a person's chat the same thing may be asked for again: the
	// person may be the one asking.
	second := propose(modellib.IDDetector)
	require.NotEqual(t, ap.ID, second.ID)
	status, _, _ = env.decide(t, second.ID, "decline")
	require.Equal(t, http.StatusOK, status)

	// Out of time: a press of Approve is refused and marks it.
	old := &store.AIApproval{
		Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "To speak at the gate.", ConversationID: chat,
		AskedBy: "copilot:claude-opus-5-5", AskedAt: time.Now().Add(-aiApprovalOpenFor - time.Hour).UTC(), ExpiresAt: time.Now().Add(-time.Hour).UTC(),
	}
	require.NoError(t, env.api.Store.AIApprovals.Insert(ctx, old))
	require.Zero(t, listConversations(t, env.caseTestEnv)[0].Waiting, "a request that is out of time does not wait")
	status, _, body = env.decide(t, old.ID, "approve")
	require.Equal(t, http.StatusGone, status)
	require.Contains(t, body, errApprovalExpired.Error())
	require.Equal(t, store.AIApprovalExpired, env.approval(t, old.ID).State)
	expired := waitAudit(t, auditActionAIApprovalExpired, old.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindSystem, expired.ActorKind)
	status, _, _ = env.decide(t, old.ID, "decline")
	require.Equal(t, http.StatusGone, status)
	require.Len(t, auditOf(t, auditActionAIApprovalExpired, old.ID), 1)

	// The recorder's sweep marks one nobody looked at.
	fresh := propose(modellib.IDFace)
	env.api.aiSweep(ctx, time.Now().Add(aiApprovalOpenFor-time.Minute))
	require.Equal(t, store.AIApprovalPending, env.approval(t, fresh.ID).State)
	env.api.inboxSweep(ctx, time.Now().Add(aiApprovalOpenFor+time.Minute))
	require.Equal(t, store.AIApprovalExpired, env.approval(t, fresh.ID).State)
	waitAudit(t, auditActionAIApprovalExpired, fresh.ID, 1)

	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Anything else?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, env.p)
	require.Contains(t, sent, "[The recorder: The owner declined your request to install Test detector.]\n")
	require.Contains(t, sent, "[The recorder: Your request to install Test voice expired without an answer.]\n")
	require.Contains(t, sent, "[The recorder: Your request to install Test faces expired without an answer.]\n")
	require.Equal(t, 1, strings.Count(sent, "declined"), "the first refusal was told before")
	env.waitRuns()
	require.Zero(t, stub.count())
	require.Zero(t, env.fetched())

	// The cards stay in the chat, each with what became of it.
	_, read := readConversation(t, env.caseTestEnv, chat)
	states := map[string]string{}
	for _, c := range approvalCards(read) {
		states[c.ID] = c.State
	}
	require.Equal(t, map[string]string{
		ap.ID: defs.AIApprovalDeclined, second.ID: defs.AIApprovalDeclined,
		old.ID: defs.AIApprovalExpired, fresh.ID: defs.AIApprovalExpired,
	}, states)
}

// A request made by work nobody is watching goes to the inbox, the
// owner is notified, and the rules that keep it from nagging hold.
func TestBackgroundInstallRequestGoesToTheInbox(t *testing.T) {
	env := newApprovalEnv(t)
	stub := stubApprovalRun(t, env)
	inboxTargets(t, env.caseTestEnv)
	ctx := context.Background()

	env.calls("Nothing more.", toolCallOf("t1", "install_model", map[string]any{
		"id": modellib.IDDetector, "reason": "Most events here are branches moving.",
	}))
	res, err := env.api.runAITask(ctx, aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Effort: "high", Brief: "Look into it.",
		OnBehalfOf: "auto", CorrelationID: "corr-install", Kind: store.AIConvInvestigation, JobKey: "case-1",
		Tools: autoInvestigationTools,
	})
	require.NoError(t, err)
	require.Equal(t, store.AITurnAnswered, res.TurnEnded)
	all := env.approvals(t)
	require.Len(t, all, 1)
	ap := all[0]
	inbox := inboxStatus(t, env.caseTestEnv)
	require.NotEmpty(t, inbox.ConversationID)
	require.Equal(t, inbox.ConversationID, ap.ConversationID)
	require.Equal(t, "investigation:claude-opus-5-5", ap.AskedBy)
	require.Equal(t, "corr-install", ap.CorrelationID)
	require.Equal(t, defs.AIInboxStatus{ConversationID: inbox.ConversationID, Waiting: 1, Approvals: 1}, inbox)
	notices := queuedNotices(t, env.caseTestEnv)
	require.Len(t, notices, 1)
	require.Contains(t, notices[0], "The assistant asks for your approval")
	require.Contains(t, notices[0], "Install Test detector? Most events here are branches moving.")
	require.Zero(t, stub.count())
	require.Zero(t, env.fetched())

	propose := func(action, model string) error {
		_, err := env.api.approvalPropose(ctx, approvalProposal{Action: action, ModelID: model, Reason: "It would help.", ActorID: "watch:claude-opus-5-5"})
		return err
	}
	install := func(model string) error { return propose(store.AIApprovalInstall, model) }

	// What cannot be asked for at all.
	require.Equal(t, "A request is to install or remove a model, or to keep recordings for fewer days.", refusal(t, propose("upgrade", modellib.IDDetector)))
	_, err = env.api.approvalPropose(ctx, approvalProposal{Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: " \n "})
	require.Contains(t, refusal(t, err), "Give the reason")
	require.Contains(t, refusal(t, install("no-such-model")), "There is no model with that id.")
	require.Equal(t, errModelUnsupported.Error(), refusal(t, install(testApprovalArmOnly)))
	require.Equal(t, "It is not installed.", refusal(t, propose(store.AIApprovalRemove, modellib.IDVoice)))
	// The same thing is already waiting.
	require.Equal(t, "That is already waiting for the owner.", refusal(t, install(modellib.IDDetector)))

	// Declined: work nobody is watching does not ask again for a month.
	status, _, _ := env.decide(t, ap.ID, "decline")
	require.Equal(t, http.StatusOK, status)
	require.Regexp(t, `^You asked for this on \d+ \w+ \d{4} and it was declined\. Do not ask again\.$`, refusal(t, install(modellib.IDDetector)))

	// Three requests wait in the inbox at most.
	for _, model := range []string{modellib.IDOnnxRuntime, modellib.IDFace, modellib.IDSpeechEngine} {
		require.NoError(t, install(model), model)
	}
	require.Equal(t, "Three requests are already waiting for the owner.", refusal(t, install(modellib.IDVoice)))
	require.Equal(t, aiApprovalsOpenMax, inboxStatus(t, env.caseTestEnv).Approvals)
	require.Len(t, queuedNotices(t, env.caseTestEnv), 4)
	require.Len(t, env.approvals(t), 4, "a refused request leaves nothing")

	// What is installed cannot be asked for, and what is in use cannot
	// be asked away.
	by := modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1"}
	_, err = env.lib.Ensure(ctx, modellib.IDVoice, by)
	require.NoError(t, err)
	_, err = env.lib.Ensure(ctx, modellib.IDDetector, by)
	require.NoError(t, err)
	require.Equal(t, "It is already installed.", refusal(t, install(modellib.IDVoice)))
	on := true
	_, _, err = env.api.Extensions.Update(ctx, localDetectionExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.NoError(t, err)
	_, err = env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalRemove, ModelID: modellib.IDDetector, Reason: "It is not needed.", ConversationID: someoneElsesChat(t, env.caseTestEnv),
	})
	require.Equal(t, errModelInUse.Error(), refusal(t, err))

	// Approved in the inbox, the outcome is told there.
	pending, err := env.api.Store.AIApprovals.InState(ctx, store.AIApprovalPending)
	require.NoError(t, err)
	var runtime *store.AIApproval
	for _, p := range pending {
		if p.ModelID == modellib.IDOnnxRuntime {
			runtime = p
		}
	}
	require.NotNil(t, runtime)
	stub.mu.Lock()
	stub.detail = "Test runtime is installed."
	stub.mu.Unlock()
	env.says("Noted.")
	status, card, body := env.decide(t, runtime.ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, defs.AIApprovalWorking, card.State)
	env.waitRuns()
	require.Equal(t, 1, stub.count())
	sent, _ := lastSent(t, env.p)
	require.Contains(t, sent, "[From the recorder, about the Assistant inbox.")
	require.Contains(t, sent, "The owner approved your request to install Test runtime. Test runtime is installed.\n")
	require.Contains(t, sent, "The owner declined your request to install Test detector.\n")
	require.True(t, env.approval(t, runtime.ID).Told)
	require.True(t, env.approval(t, ap.ID).Told)
	_, read := readConversation(t, env.caseTestEnv, inbox.ConversationID)
	msgs := messagesOf(read)
	require.Len(t, msgs, 1)
	require.Equal(t, "Noted.", msgs[0].Parts[0].Text)
	require.Len(t, approvalCards(read), 4)
}

// An approved request the recorder was still carrying out when it
// stopped is carried out again, once. A cut install_model call asks
// once: the request's id comes from the call.
func TestApprovedRequestIsRunAgainAfterARestart(t *testing.T) {
	env := newApprovalEnv(t)
	stub := stubApprovalRun(t, env)
	ctx := context.Background()
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID
	ap, err := env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDDetector, Reason: "It would help.", ConversationID: chat,
	})
	require.NoError(t, err)

	// A request still waiting is not run by a restart.
	restartRecorder(env.caseTestEnv)
	recoverAgain(t, env.caseTestEnv)
	env.waitRuns()
	require.Zero(t, stub.count())
	require.Equal(t, store.AIApprovalPending, env.approval(t, ap.ID).State)

	// Approved, and the recorder stopped before the work was done.
	ok, err := env.api.Store.AIApprovals.Decide(ctx, ap.ID, store.AIApprovalWorking, "user-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	restartRecorder(env.caseTestEnv)
	recoverAgain(t, env.caseTestEnv)
	env.waitRuns()
	require.Equal(t, 1, stub.count())
	require.Equal(t, ap.ID, stub.ran[0].ID)
	require.Equal(t, "user-1", stub.by[0].ID)
	require.Equal(t, defs.AuditActorKindLocalUser, stub.by[0].Kind)
	done := env.approval(t, ap.ID)
	require.Equal(t, store.AIApprovalDone, done.State)
	require.True(t, done.Told, "the assistant was told in the chat")
	waitAudit(t, auditActionAIApprovalFinished, ap.ID, 1)
	recoverAgain(t, env.caseTestEnv)
	env.waitRuns()
	require.Equal(t, 1, stub.count(), "a finished request is not run again")

	// A cut call whose request was stored.
	input := map[string]any{"id": modellib.IDVoice, "reason": "To speak at the gate."}
	cut := leaveCutCall(t, env.caseTestEnv, store.AIConvInvestigation, "", "auto", "install_model", input)
	text := cut.run(t, env.caseTestEnv, "install_model", input)
	require.Contains(t, text, `"requested":true`)
	again := cut.run(t, env.caseTestEnv, "install_model", input)
	require.Equal(t, text, again)
	id := aiCallUUID(cut.ref)
	require.Equal(t, modellib.IDVoice, env.approval(t, id).ModelID)
	require.Len(t, env.approvals(t), 2)
	call := cut.settle(t, env.caseTestEnv)
	require.Equal(t, store.AICallOK, call.Outcome)
	require.Contains(t, call.ResultText, `"approval":"`+id+`"`)
	// One that never got that far.
	notRun := leaveCutCall(t, env.caseTestEnv, store.AIConvInvestigation, "", "auto", "remove_model", map[string]any{"id": modellib.IDFace, "reason": "x"})
	restartRecorder(env.caseTestEnv)
	require.NoError(t, env.api.aiRecoverOnce(ctx))
	calls := journalCalls(t, env.caseTestEnv, notRun.id)
	require.Equal(t, aiCutNotDone, calls[0].ResultText)
	require.Equal(t, store.AICallFailed, calls[0].Outcome)
	require.Len(t, env.approvals(t), 2)
	env.waitRuns()
	require.Equal(t, 1, stub.count())
	require.Zero(t, env.fetched())
}

// modelSetUp is what an approval runs: it downloads what belongs
// together, switches on what the model is for, and says how that went.
func TestModelSetUp(t *testing.T) {
	who := modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1", SourceIP: "192.0.2.7"}
	request := func(action, model string) *store.AIApproval {
		return &store.AIApproval{ID: "ap-" + model, Action: action, ModelID: model, State: store.AIApprovalWorking}
	}

	t.Run("the detector, with Local detection", func(t *testing.T) {
		env := newApprovalEnv(t)
		ctx := context.Background()
		env.det.set(defs.ExtensionStateRunning, "")
		detail, err := env.api.modelSetUp(ctx, request(store.AIApprovalInstall, modellib.IDDetector), who)
		require.NoError(t, err)
		require.Equal(t, "The object detector is installed and Local detection is running.", detail)
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDOnnxRuntime))
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDDetector))
		require.Equal(t, defs.ModelStateAvailable, env.state(t, modellib.IDFace), "nothing else is downloaded")
		require.Equal(t, 2, env.fetched())
		require.True(t, env.api.localDetectionOn(ctx))
		// Switching the card on is written down as the approver's doing.
		var switched []defs.AuditLogEntry
		require.Eventually(t, func() bool {
			switched = auditOf(t, auditActionExtensionEnabled, "ap-"+modellib.IDDetector)
			return len(switched) == 1
		}, 2*time.Second, 10*time.Millisecond)
		require.Equal(t, "user-1", switched[0].ActorID)
		require.Equal(t, "192.0.2.7", switched[0].SourceIP)
		require.Equal(t, map[string]string{"extension": localDetectionExtensionID, "for": modelSetUpFor}, switched[0].Attributes)

		// Doing it again downloads nothing and switches nothing.
		detail, err = env.api.modelSetUp(ctx, request(store.AIApprovalInstall, modellib.IDDetector), who)
		require.NoError(t, err)
		require.Equal(t, "The object detector is installed and Local detection is running.", detail)
		require.Equal(t, 2, env.fetched())
		require.Len(t, auditOf(t, auditActionExtensionEnabled, "ap-"+modellib.IDDetector), 1)

		// While Local detection uses it, it is not removed.
		_, err = env.api.modelSetUp(ctx, request(store.AIApprovalRemove, modellib.IDDetector), who)
		require.ErrorIs(t, err, errModelInUse)
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDDetector))
	})

	t.Run("a feature that does not start is a failure", func(t *testing.T) {
		env := newApprovalEnv(t)
		env.det.set(defs.ExtensionStateError, "the detector could not be loaded")
		_, err := env.api.modelSetUp(context.Background(), request(store.AIApprovalInstall, modellib.IDDetector), who)
		require.EqualError(t, err, "the detector could not be loaded")
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDDetector), "what was downloaded stays")
	})

	t.Run("a feature that is slow to start is not a failure", func(t *testing.T) {
		env := newApprovalEnv(t)
		env.det.set(defs.ExtensionStateNeedsSetup, "")
		started := time.Now()
		detail, err := env.api.modelSetUp(context.Background(), request(store.AIApprovalInstall, modellib.IDDetector), who)
		require.NoError(t, err)
		require.Equal(t, "It is installed and still starting.", detail)
		require.GreaterOrEqual(t, time.Since(started), aiApprovalReadyWait)
	})

	t.Run("a voice comes with its engine, and is removed alone", func(t *testing.T) {
		env := newApprovalEnv(t)
		ctx := context.Background()
		detail, err := env.api.modelSetUp(ctx, request(store.AIApprovalInstall, modellib.IDVoice), who)
		require.NoError(t, err)
		require.Equal(t, "Test voice is installed.", detail)
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDSpeechEngine))
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDVoice))
		require.False(t, env.api.localDetectionOn(ctx))

		detail, err = env.api.modelSetUp(ctx, request(store.AIApprovalRemove, modellib.IDVoice), who)
		require.NoError(t, err)
		require.Equal(t, "Test voice was removed.", detail)
		require.Equal(t, defs.ModelStateAvailable, env.state(t, modellib.IDVoice))
		require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDSpeechEngine))
	})

	t.Run("a download that fails", func(t *testing.T) {
		env := newApprovalEnv(t)
		_, err := env.api.modelSetUp(context.Background(), request(store.AIApprovalInstall, testApprovalBroken), who)
		require.Error(t, err)
		require.NotEqual(t, defs.ModelStateInstalled, env.state(t, testApprovalBroken))
		env.api.Models = nil
		_, err = env.api.modelSetUp(context.Background(), request(store.AIApprovalInstall, modellib.IDVoice), who)
		require.ErrorIs(t, err, errModelsUnavailable)
	})

	t.Run("stopped when its time is up", func(t *testing.T) {
		env := newApprovalEnv(t)
		env.det.set(defs.ExtensionStateNeedsSetup, "")
		aiApprovalReadyWait = time.Minute
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		_, err := env.api.modelSetUp(ctx, request(store.AIApprovalInstall, modellib.IDDetector), who)
		require.True(t, errors.Is(err, context.DeadlineExceeded), "%v", err)
	})
}

// From the card to the library: an approval in a chat really installs,
// and a set-up that fails is shown and told as a failure.
func TestApprovalRunsTheSetUp(t *testing.T) {
	env := newApprovalEnv(t)
	ctx := context.Background()
	env.det.set(defs.ExtensionStateRunning, "")
	env.calls("I have asked.", toolCallOf("t1", "install_model", map[string]any{"id": modellib.IDDetector, "reason": "To tell people from motion."}))
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "Please get the detector."})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID
	pending, err := env.api.Store.AIApprovals.InState(ctx, store.AIApprovalPending)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Zero(t, env.fetched())

	env.says("It is running now.")
	status, _, body := env.decide(t, pending[0].ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	env.waitRuns()
	card := env.card(t, pending[0].ID)
	require.Equal(t, defs.AIApprovalDone, card.State)
	require.Equal(t, "The object detector is installed and Local detection is running.", card.Detail)
	require.Equal(t, 2*env.size, card.Model.SizeBytes, "once decided the card shows the whole set")
	require.Equal(t, []string{"Test runtime"}, card.Model.Also)
	require.Zero(t, card.TotalBytes)
	require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDDetector))
	require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDOnnxRuntime))
	require.True(t, env.api.localDetectionOn(ctx))
	require.Equal(t, 2, env.fetched())
	sent, _ := lastSent(t, env.p)
	require.Contains(t, sent, "The owner approved your request to install Test detector. The object detector is installed and Local detection is running.]")
	// The library's own audit entries name the approver, and say the
	// assistant asked.
	var installed []defs.AuditLogEntry
	require.Eventually(t, func() bool {
		installed = auditActions(t)[auditActionModelInstalled]
		return len(installed) == 2
	}, 2*time.Second, 10*time.Millisecond)
	for _, e := range installed {
		require.Equal(t, "user-1", e.ActorID)
		require.Equal(t, pending[0].ID, e.CorrelationID)
	}

	// The face model with Local detection already on: the card does not
	// promise to switch on what is on, and counts only what is missing.
	face, err := env.api.approvalPropose(ctx, approvalProposal{Action: store.AIApprovalInstall, ModelID: modellib.IDFace, Reason: "To know faces.", ConversationID: chat})
	require.NoError(t, err)
	faceCard := env.card(t, face.ID)
	require.Equal(t, env.size, faceCard.Model.SizeBytes)
	require.Empty(t, faceCard.Model.Also)
	require.Empty(t, faceCard.Model.Effects)
	status, _, _ = env.decide(t, face.ID, "decline")
	require.Equal(t, http.StatusOK, status)

	// Removing asks too, and the card says what goes with it.
	_, err = env.lib.Ensure(ctx, modellib.IDFace, modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1"})
	require.NoError(t, err)
	env.calls("I have asked.", toolCallOf("t2", "remove_model", map[string]any{"id": modellib.IDFace, "reason": "Nobody is enrolled."}))
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Take face recognition off again."})
	require.Equal(t, http.StatusOK, code, msg)
	var remove *defs.AIApproval
	for _, ev := range events {
		if ev.Type == defs.AIChatEventApproval {
			remove = ev.Approval
		}
	}
	require.NotNil(t, remove)
	require.Equal(t, defs.AIApprovalRemoveModel, remove.Action)
	require.Equal(t, []string{"Switches face recognition off."}, remove.Model.Effects)
	require.Zero(t, remove.Model.SizeBytes)
	require.Contains(t, env.p.results[len(env.p.results)-1][0].Text, "Nothing has been removed.")
	require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDFace))
	env.says("It is gone.")
	status, _, body = env.decide(t, remove.ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	env.waitRuns()
	require.Equal(t, defs.AIApprovalDone, env.card(t, remove.ID).State)
	require.Equal(t, "Test faces was removed.", env.card(t, remove.ID).Detail)
	require.Equal(t, defs.ModelStateAvailable, env.state(t, modellib.IDFace))

	// A set-up that fails.
	broken, err := env.api.approvalPropose(ctx, approvalProposal{Action: store.AIApprovalInstall, ModelID: testApprovalBroken, Reason: "To try.", ConversationID: chat})
	require.NoError(t, err)
	env.says("That did not work.")
	status, _, body = env.decide(t, broken.ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	env.waitRuns()
	failed := env.card(t, broken.ID)
	require.Equal(t, defs.AIApprovalFailed, failed.State)
	require.NotEmpty(t, failed.Detail)
	require.True(t, strings.HasSuffix(failed.Detail, "."), failed.Detail)
	require.Contains(t, failed.Detail, "Could not download", "the library's own sentence")
	entry := waitAudit(t, auditActionAIApprovalFinished, broken.ID, 1)[0]
	require.Equal(t, defs.AuditOutcomeFailure, entry.Outcome)
	sent, _ = lastSent(t, env.p)
	require.Contains(t, sent, "The owner approved your request to install Broken, and it failed. "+failed.Detail)

	// While the assistant is off the outcome waits for the next message.
	off, on := false, true
	res, _ := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.Equal(t, http.StatusOK, res.StatusCode)
	voice, err := env.api.approvalPropose(ctx, approvalProposal{Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "To speak.", ConversationID: chat})
	require.NoError(t, err)
	requests := len(env.p.requests())
	status, _, body = env.decide(t, voice.ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	env.waitRuns()
	require.Equal(t, store.AIApprovalDone, env.approval(t, voice.ID).State)
	require.False(t, env.approval(t, voice.ID).Told)
	require.Len(t, env.p.requests(), requests, "the model is not asked while the assistant is off")
	res, _ = env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, http.StatusOK, res.StatusCode)
	env.says("Good.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Did the voice arrive?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, env.p)
	require.Contains(t, sent, "[The recorder: The owner approved your request to install Test voice. Test voice is installed.]\n\nDid the voice arrive?")
	require.True(t, env.approval(t, voice.ID).Told)
}
