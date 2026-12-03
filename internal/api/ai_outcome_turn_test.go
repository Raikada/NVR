package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
)

// lastResultTexts are the texts of the tool results the provider was
// given last.
func lastResultTexts(t *testing.T, p *journalProvider) []string {
	t.Helper()
	p.mu.Lock()
	defer p.mu.Unlock()
	require.NotEmpty(t, p.results)
	var out []string
	for _, r := range p.results[len(p.results)-1] {
		out = append(out, r.Text)
	}
	return out
}

// The turn the recorder starts in the inbox to tell an outcome has no
// message from anybody: the assistant works on its own in it. It
// cannot confirm a profile, it is not given the owner's unread answers,
// and what it asks for falls under the rules for unattended work.
func TestOutcomeTurnInTheInboxIsTheAssistantOnItsOwn(t *testing.T) {
	env := newApprovalEnv(t)
	env.api.MemoryDir = filepath.Join(t.TempDir(), "memory")
	stub := stubApprovalRun(t, env)
	inboxTargets(t, env.caseTestEnv)
	ctx := context.Background()
	a := env.api

	person := suggestedPerson(t, env.caseTestEnv, "Man with a red cap")
	q, err := a.inboxAsk(ctx, inboxQuestion{Text: "Who is the man with the red cap?", AboutKind: defs.AIAboutProfile, AboutID: person.ID})
	require.NoError(t, err)
	// Answered while the assistant could not read it.
	ok, err := a.Store.AIQuestions.Answer(ctx, q.ID, "That is Sam, the gardener.", "user-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)

	ap, err := a.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDDetector, Reason: "It would help.", ActorID: "watch:claude-opus-5-5",
	})
	require.NoError(t, err)
	inbox := inboxStatus(t, env.caseTestEnv).ConversationID
	require.Equal(t, inbox, ap.ConversationID)
	require.Len(t, queuedNotices(t, env.caseTestEnv), 2, "the question and the request")

	stub.mu.Lock()
	stub.err = errors.New("the network is down")
	stub.mu.Unlock()
	env.calls("Noted.",
		toolCallOf("t1", "update_memory", map[string]any{"id": "person:" + person.ID, "confirm": true}),
		toolCallOf("t3", "install_model", map[string]any{"id": modellib.IDDetector, "reason": "Trying again."}),
	)
	status, _, body := env.decide(t, ap.ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	env.waitRuns()
	require.Equal(t, store.AIApprovalFailed, env.approval(t, ap.ID).State)
	require.True(t, env.approval(t, ap.ID).Told)

	// What the assistant was given: the outcome, and not the answer.
	// The newest message of the turn, as the provider was given it:
	// sent, or at the end of the history a conversation was built from.
	sentNow := func() string {
		env.p.mu.Lock()
		users := append([]string{}, env.p.users...)
		env.p.mu.Unlock()
		if len(users) > 0 {
			return users[len(users)-1]
		}
		return lastUser(t, env.p.last().History).Text
	}
	sent := sentNow()
	require.Contains(t, sent, "The owner approved your request to install Test detector, and it failed. The network is down.\n")
	require.Contains(t, sent, aiInboxNobodyWrote+"]\n\n")
	require.NotContains(t, sent, aiInboxActOnAnswer)
	require.NotContains(t, sent, "That is Sam")
	require.Zero(t, questionRow(t, env.caseTestEnv, q.ID).AnswerSeq, "the answer waits for a turn an administrator writes")

	// Nothing a person must do was done.
	results := lastResultTexts(t, env.p)
	require.Len(t, results, 2)
	require.Contains(t, results[0], aiMemoryOnlyAPerson)
	got, err := a.Store.AIProfiles.Get(ctx, person.ID)
	require.NoError(t, err)
	require.Equal(t, defs.AITrustSuggested, got.Trust)
	require.Empty(t, got.ConfirmedBy)
	// Asking for the same model again is unattended work: refused.
	require.Contains(t, results[1], `"requested":false`)
	require.Contains(t, results[1], "approved, and it failed. Do not ask again.")
	require.Len(t, env.approvals(t), 1)
	require.Len(t, queuedNotices(t, env.caseTestEnv), 2, "the question and the request")

	// A turn an administrator writes is theirs: it carries the answer,
	// and the assistant may act on it.
	env.calls("Sam it is.", toolCallOf("t4", "update_memory", map[string]any{"id": "person:" + person.ID, "name": "Sam"}))
	code, _, msg := env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "Anything new?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent = sentNow()
	require.Contains(t, sent, `The owner's answer: "That is Sam, the gardener.".`)
	require.Contains(t, sent, aiInboxActOnAnswer+"]\n\n")
	require.Positive(t, questionRow(t, env.caseTestEnv, q.ID).AnswerSeq)
	got, err = a.Store.AIProfiles.Get(ctx, person.ID)
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, got.Trust)
	require.Equal(t, "Sam", got.Name)
	require.Equal(t, "user-1", got.ConfirmedBy)
}

// An install the recorder's shutdown cut short is not an outcome: the
// request stays approved and is carried out when the recorder starts
// again.
func TestApprovedRequestWaitsWhenTheRecorderStops(t *testing.T) {
	env := newApprovalEnv(t)
	stub := stubApprovalRun(t, env)
	ctx := context.Background()
	ap, err := env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "To speak at the gate.", ActorID: "watch:claude-opus-5-5",
	})
	require.NoError(t, err)
	stub.mu.Lock()
	stub.err = fmt.Errorf("the install of Test voice was stopped: %w", modellib.ErrStopped)
	stub.mu.Unlock()
	requests := len(env.p.requests())
	status, _, body := env.decide(t, ap.ID, "approve")
	require.Equal(t, http.StatusOK, status, body)
	env.waitRuns()
	require.Equal(t, 1, stub.count())
	got := env.approval(t, ap.ID)
	require.Equal(t, store.AIApprovalWorking, got.State, "a shutdown does not fail the request")
	require.Empty(t, got.Detail)
	require.False(t, got.Told)
	require.Empty(t, auditOf(t, auditActionAIApprovalFinished, ap.ID))
	require.Len(t, env.p.requests(), requests, "the assistant is told nothing yet")

	// The recorder starts again: the request is carried out.
	stub.mu.Lock()
	stub.err, stub.detail = nil, "Test voice is installed."
	stub.mu.Unlock()
	restartRecorder(env.caseTestEnv)
	recoverAgain(t, env.caseTestEnv)
	env.waitRuns()
	require.Equal(t, 2, stub.count())
	got = env.approval(t, ap.ID)
	require.Equal(t, store.AIApprovalDone, got.State)
	require.Equal(t, "Test voice is installed.", got.Detail)
	waitAudit(t, auditActionAIApprovalFinished, ap.ID, 1)
}

// Running out of time ends the wait, not a download: while the library
// is still fetching, the request stays as it is and is waited for
// again. Only when nothing is being fetched does it fail for the time.
func TestApprovalOutOfTimeWaitsForADownloadThatGoesOn(t *testing.T) {
	env := newApprovalEnv(t)
	ctx := context.Background()
	body := []byte("the bytes of a slow model")
	gate := make(chan struct{})
	var once sync.Once
	open := func() { once.Do(func() { close(gate) }) }
	files := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		<-gate
		_, _ = w.Write(body)
	}))
	t.Cleanup(files.Close)
	t.Cleanup(open)
	sum := sha256.Sum256(body)
	entry := func(id, name string) modellib.Entry {
		return modellib.Entry{
			ID: id, Kind: defs.ModelKindVoice, Name: name, Summary: "For tests.", Version: "1.0",
			Source: "https://models.example.test/" + id,
			Files: map[string]modellib.File{modellib.PlatformAny: {
				URL: files.URL + "/" + id, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body)), As: "model.bin",
			}},
		}
	}
	lib, err := modellib.New(modellib.Options{
		Dir: filepath.Join(t.TempDir(), "slow"), Platform: "linux/amd64",
		Catalog: []modellib.Entry{entry(modellib.IDSpeechEngine, "Slow engine"), entry(modellib.IDVoice, "Slow voice")},
	})
	require.NoError(t, err)
	t.Cleanup(lib.Close)
	env.api.SetModels(lib)

	var mu sync.Mutex
	goes := 0
	old := aiApprovalRun
	aiApprovalRun = func(a *API, c context.Context, ap *store.AIApproval, by modellib.Actor) (string, error) {
		mu.Lock()
		goes++
		n := goes
		mu.Unlock()
		if n == 1 {
			// The download starts and outlasts the first go.
			if _, err := lib.Install(modellib.IDSpeechEngine, by); err != nil {
				return "", err
			}
			return "", context.DeadlineExceeded
		}
		open()
		return a.modelSetUp(c, ap, by)
	}
	t.Cleanup(func() {
		env.waitRuns()
		aiApprovalRun = old
	})

	ap, err := env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "To speak at the gate.", ActorID: "watch:claude-opus-5-5",
	})
	require.NoError(t, err)
	status, _, text := env.decide(t, ap.ID, "approve")
	require.Equal(t, http.StatusOK, status, text)
	env.waitRuns()
	mu.Lock()
	require.Equal(t, 2, goes, "the download was waited for again")
	mu.Unlock()
	got := env.approval(t, ap.ID)
	require.Equal(t, store.AIApprovalDone, got.State, got.Detail)
	require.Equal(t, "Slow voice is installed.", got.Detail)
	state, ok := lib.Get(modellib.IDVoice)
	require.True(t, ok)
	require.Equal(t, defs.ModelStateInstalled, state.State)
	require.Len(t, auditOf(t, auditActionAIApprovalFinished, ap.ID), 1)

	// Nothing is being fetched: out of time is a failure, said as one.
	aiApprovalRun = func(*API, context.Context, *store.AIApproval, modellib.Actor) (string, error) {
		mu.Lock()
		goes++
		mu.Unlock()
		return "", context.DeadlineExceeded
	}
	require.NoError(t, lib.Remove(modellib.IDVoice, modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1"}))
	second, err := env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "Once more.", ConversationID: someoneElsesChat(t, env.caseTestEnv),
	})
	require.NoError(t, err)
	ok, err = env.api.Store.AIApprovals.Decide(ctx, second.ID, store.AIApprovalWorking, "user-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	env.api.approvalRun(second, modellib.Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1"})
	mu.Lock()
	require.Equal(t, 3, goes)
	mu.Unlock()
	got = env.approval(t, second.ID)
	require.Equal(t, store.AIApprovalFailed, got.State)
	require.Equal(t, "It took too long and was stopped.", got.Detail)
}

// The card names every host the files really come from, not the
// project page of one entry.
func TestApprovalCardNamesEveryDownloadHost(t *testing.T) {
	env := newApprovalEnv(t)
	ctx := context.Background()
	entry := func(id, name string, kind defs.ModelKind, file modellib.File) modellib.Entry {
		return modellib.Entry{
			ID: id, Kind: kind, Name: name, Summary: "For tests.", Version: "1.0",
			Source: "https://project-page.example.test/" + id,
			Files:  map[string]modellib.File{modellib.PlatformAny: file},
		}
	}
	lib, err := modellib.New(modellib.Options{
		Dir: filepath.Join(t.TempDir(), "hosts"), Platform: "linux/amd64",
		Catalog: []modellib.Entry{
			entry(modellib.IDOnnxRuntime, "Runtime", defs.ModelKindRuntime, modellib.File{URL: "https://files.runtime.example.test/rt.whl", Size: 10}),
			entry(modellib.IDDetector, "Detector", defs.ModelKindDetector, modellib.File{URL: "https://models.example.test/det.onnx", Size: 20}),
			entry(modellib.IDFace, "Faces", defs.ModelKindFace, modellib.File{
				URL: "https://models.example.test/finder.onnx", Size: 30,
				With: []modellib.File{{URL: "https://mirror.example.test/embedder.onnx", Size: 40}},
			}),
		},
	})
	require.NoError(t, err)
	t.Cleanup(lib.Close)
	env.api.SetModels(lib)

	propose := func(model string) defs.AIApproval {
		ap, err := env.api.approvalPropose(ctx, approvalProposal{
			Action: store.AIApprovalInstall, ModelID: model, Reason: "It would help.", ActorID: "watch:claude-opus-5-5",
		})
		require.NoError(t, err)
		return env.card(t, ap.ID)
	}
	card := propose(modellib.IDFace)
	require.Equal(t, "files.runtime.example.test, models.example.test and mirror.example.test", card.Model.SourceHost)
	require.NotContains(t, card.Model.SourceHost, "project-page")
	require.Equal(t, []string{"Runtime", "Detector"}, card.Model.Also)
	require.Equal(t, int64(100), card.Model.SizeBytes)
	require.Equal(t, "files.runtime.example.test", propose(modellib.IDOnnxRuntime).Model.SourceHost)
	require.Equal(t, "files.runtime.example.test and models.example.test", propose(modellib.IDDetector).Model.SourceHost)
}

// A turn the provider declined is hidden from the model. What only
// that turn told it (an answer of the owner) is told again by the next
// one, once.
func TestAnswerInADeclinedInboxTurnIsGivenAgain(t *testing.T) {
	env, p := newInboxEnv(t)
	ctx := context.Background()
	a := env.api
	q, err := a.inboxAsk(ctx, inboxQuestion{Text: "Is the side gate meant to be open at night?"})
	require.NoError(t, err)
	inbox := inboxStatus(t, env).ConversationID
	refuse := func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Stop: ai.StopRefusal}, nil }
	answer := func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: "Noted.", Stop: ai.StopEnd}, nil }

	p.script = refuse
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "No, shut it."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "refused", events[len(events)-1].Ended)
	got := questionRow(t, env, q.ID)
	require.Equal(t, store.AIQuestionAnswered, got.State)
	require.Zero(t, got.AnswerSeq, "the assistant was not left with the answer")

	p.script = answer
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "Anything new?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ := lastSent(t, p)
	require.Contains(t, sent, `The owner's answer: "No, shut it.".`)
	require.Positive(t, questionRow(t, env, q.ID).AnswerSeq)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "Good."})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, p)
	require.NotContains(t, sent, "No, shut it.", "it is given once")

	// Declined twice in a row, the answer is not given a third time:
	// it may be what the provider declines.
	second, err := a.inboxAsk(ctx, inboxQuestion{Text: "Should the porch light stay on?"})
	require.NoError(t, err)
	p.script = refuse
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: second.ID, Message: "Yes, all night."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Zero(t, questionRow(t, env, second.ID).AnswerSeq)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "Hello?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, p)
	require.Contains(t, sent, "Yes, all night.")
	require.Positive(t, questionRow(t, env, second.ID).AnswerSeq, "it stays read after the second decline")
	p.script = answer
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "And now?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, p)
	require.NotContains(t, sent, "Yes, all night.")
}

// The outcome of a request told in a declined turn of a chat is told
// again by the next message.
func TestOutcomeInADeclinedChatTurnIsToldAgain(t *testing.T) {
	env := newApprovalEnv(t)
	ctx := context.Background()
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID
	ap, err := env.api.approvalPropose(ctx, approvalProposal{
		Action: store.AIApprovalInstall, ModelID: modellib.IDVoice, Reason: "To speak at the gate.", ConversationID: chat,
	})
	require.NoError(t, err)
	// With the assistant's turn held back, the outcome waits for the
	// next message.
	ok, err := env.api.Store.AIApprovals.Decide(ctx, ap.ID, store.AIApprovalDeclined, "user-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)

	env.p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Stop: ai.StopRefusal}, nil }
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Never mind."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "refused", events[len(events)-1].Ended)
	require.False(t, env.approval(t, ap.ID).Told)

	env.says("Understood.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "Are you there?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ := lastSent(t, env.p)
	require.Contains(t, sent, "[The recorder: The owner declined your request to install Test voice.]")
	require.True(t, env.approval(t, ap.ID).Told)
}

// After a declined turn the model is shown nothing of the chat, so
// what the assistant remembers is put in front of the next message
// again, once.
func TestMemoryIsToldAgainAfterADeclinedTurn(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	require.NoError(t, env.api.Store.AINotes.Insert(ctx, &store.AINote{Text: "The gardener comes on Tuesdays.", Source: defs.AINoteByPerson}))
	say := func(text string) {
		p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: text, Stop: ai.StopEnd}, nil }
	}
	say("Hello.")
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "one"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	sent, _ := lastSent(t, p)
	require.Contains(t, sent, "The gardener comes on Tuesdays.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "two"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, p)
	require.NotContains(t, sent, "The gardener comes on Tuesdays.", "it goes in once")

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Stop: ai.StopRefusal}, nil }
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "three"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "refused", events[len(events)-1].Ended)

	say("Here.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "four"})
	require.Equal(t, http.StatusOK, code, msg)
	h := p.last().History
	require.Len(t, h, 1)
	require.Contains(t, h[0].Text, aiDeclinedBlock)
	require.Contains(t, h[0].Text, "The gardener comes on Tuesdays.", "the model has the memory again")
	require.True(t, strings.HasSuffix(h[0].Text, "four"))
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "five"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, p)
	require.NotContains(t, sent, "The gardener comes on Tuesdays.")

	// Also when the session was loaded anew in between.
	p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Stop: ai.StopRefusal}, nil }
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "six"})
	require.Equal(t, http.StatusOK, code, msg)
	restartRecorder(env)
	say("Back.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "seven"})
	require.Equal(t, http.StatusOK, code, msg)
	h = p.last().History
	require.Contains(t, h[len(h)-1].Text, "The gardener comes on Tuesdays.")
}

// A retry takes the last message out of the journal before it is asked
// again. When the turn cannot begin after all, or the person leaves
// first, the message and its pictures are still there.
func TestRetryNeverLosesTheMessage(t *testing.T) {
	env, p := newJournalEnv(t)
	ctx := context.Background()
	a := env.api
	say := func(text string) {
		p.script = func(int, []ai.ToolResult) (ai.Turn, error) { return ai.Turn{Text: text, Stop: ai.StopEnd}, nil }
	}
	say("First.")
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "one"})
	require.Equal(t, http.StatusOK, code, msg)
	id := events[0].SessionID
	say("Second.")
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Message: "two", Images: [][]byte{testJPEG(t, 64, 64)}})
	require.Equal(t, http.StatusOK, code, msg)
	_, settings, err := a.aiAssistantSettings(ctx)
	require.NoError(t, err)
	retry := func() *aiChatCall {
		return &aiChatCall{
			userID: "user-1", role: env.role, settings: settings,
			req: defs.AIChatRequest{SessionID: id, Retry: true},
		}
	}
	lastUserOf := func() *defs.AIChatMessage {
		_, got := readConversation(t, env, id)
		msgs := messagesOf(got)
		var last *defs.AIChatMessage
		for _, m := range msgs {
			if m.Role == "user" {
				last = m
			}
		}
		require.NotNil(t, last)
		return last
	}

	// The turn cannot begin after the message was taken out: it is put
	// back, as a turn that was cut off.
	call := retry()
	cont, no := a.aiContinue(ctx, call, "")
	require.Nil(t, no)
	require.Equal(t, "two", cont.text)
	require.Len(t, cont.pictures, 1)
	require.NotNil(t, cont.restore)
	stored, err := a.Store.AIConversations.Messages(ctx, id, 0)
	require.NoError(t, err)
	require.Len(t, stored, 2, "the turn is out of the journal")
	// What a turn that could not begin does (notStarted).
	cont.restore()
	cont.sess.closed = true
	a.aiSessions().remove(cont.sess)
	cont.sess.mu.Unlock()
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env, id).State)
	require.Equal(t, 2, journalRow(t, env, id).Turn)
	last := lastUserOf()
	require.Equal(t, "two", last.Text)
	require.Len(t, last.Pictures, 1)

	// The person leaves right after pressing Retry: the message is in
	// the journal all the same.
	restartRecorder(env)
	require.NoError(t, a.aiRecoverOnce(ctx))
	call = retry()
	cont, no = a.aiContinue(ctx, call, "")
	require.Nil(t, no, "%v", no)
	gone, cancel := context.WithCancel(ctx)
	cancel()
	turn := aiTurn{sess: cont.sess, sessions: a.aiSessions(), call: call, question: cont.text, images: cont.pictures, unstarted: cont.restore}
	out := a.runAITurnCore(gone, turn, nil)
	cont.sess.mu.Unlock()
	require.Error(t, out.err)
	last = lastUserOf()
	require.Equal(t, "two", last.Text)

	// And it can be asked again.
	say("Second, at last.")
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: id, Retry: true})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	h := p.last().History
	require.Equal(t, "two", afterTimeLine(t, h[len(h)-1].Text))
	_, got := readConversation(t, env, id)
	msgs := messagesOf(got)
	require.Equal(t, "Second, at last.", msgs[len(msgs)-1].Parts[0].Text)
}

// A picture with no words answers a question in the inbox, as it is a
// message anywhere else.
func TestPictureOnlyAnswerInTheInbox(t *testing.T) {
	env, p := newInboxEnv(t)
	ctx := context.Background()
	q, err := env.api.inboxAsk(ctx, inboxQuestion{Text: "What does the new gardener look like?"})
	require.NoError(t, err)
	inbox := inboxStatus(t, env).ConversationID
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Images: [][]byte{testJPEG(t, 64, 64)}})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	got := questionRow(t, env, q.ID)
	require.Equal(t, store.AIQuestionAnswered, got.State)
	require.Equal(t, aiPictureOnlyText, got.Answer)
	sent, pictures := lastSent(t, p)
	require.Len(t, pictures, 1)
	require.True(t, strings.HasSuffix(sent, aiPictureOnlyText), sent)
	// No picture and no words is still no message.
	second, err := env.api.inboxAsk(ctx, inboxQuestion{Text: "And the other one?"})
	require.NoError(t, err)
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: second.ID})
	require.Equal(t, http.StatusBadRequest, code)
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, second.ID).State)
}
