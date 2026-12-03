package api //nolint:revive

// End-to-end tests of the Assistant page's recorder side (ADR 0001
// decision 23): the assistant makes a profile of a stranger by itself
// and asks the owner who it is, a profile it made gives nobody any
// standing, a model is only installed after an administrator's
// approval, and chats outlive a restart.
//
// Nothing here leaves the test: the provider is a script behind
// newAIProvider, the camera's picture comes from the snapshot seam,
// the clock of the watcher is the bench's, and the model library
// downloads from a server of the test.

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// openedConversations passes every conversation on to another provider
// and keeps the configuration each was opened with, so a test can read
// what a conversation rebuilt from the journal was given.
type openedConversations struct {
	ai.Provider
	mu   sync.Mutex
	cfgs []ai.ConversationConfig
}

func (o *openedConversations) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	o.mu.Lock()
	o.cfgs = append(o.cfgs, cfg)
	o.mu.Unlock()
	return o.Provider.NewConversation(cfg)
}

// lastWithTools is the newest conversation that was given tools.
func (o *openedConversations) lastWithTools(t *testing.T) ai.ConversationConfig {
	t.Helper()
	o.mu.Lock()
	defer o.mu.Unlock()
	for i := len(o.cfgs) - 1; i >= 0; i-- {
		if len(o.cfgs[i].Tools) > 0 {
			return o.cfgs[i]
		}
	}
	t.Fatal("no conversation with tools was opened")
	return ai.ConversationConfig{}
}

// A stranger comes to the door on three days. With no face model the
// assistant makes a profile of them by their looks, counts each visit,
// keeps pictures, and on the third day asks the owner who it is. The
// owner answers in the inbox; the assistant writes the name down, and
// only that makes the profile a confirmed one.
func TestAStrangerBecomesSamTheGardener(t *testing.T) {
	env := peopleEnv(t)
	inboxTargets(t, env.caseTestEnv)
	ctx := context.Background()
	a := env.api
	a.Faces = nil // no face model on this recorder
	opened := &openedConversations{Provider: env.model}
	useProvider(t, opened)

	// The look: nobody on file on the first day, then likely the same
	// person as the profile the first day made.
	var mu sync.Mutex
	profileID := ""
	env.model.person = func(n int, _ string) (ai.Turn, error) {
		mu.Lock()
		id := profileID
		mu.Unlock()
		if n == 0 {
			return personAnswer(personReply{
				Confidence: "no", Description: "tall, green overalls, carries a rake",
				Title: "Person with a rake", Keep: true, Clear: true,
			})
		}
		return personAnswer(personReply{Person: "person:" + id, Confidence: "likely", Description: "tall, green overalls"})
	}
	// The camera reports a person, as the bus would bring it.
	visit := func() string {
		t.Helper()
		ev := env.event(t, env.door, "person")
		a.watchEvent(ctx, ev)
		a.watch().work.Wait()
		return ev.ID
	}

	first := visit()
	made := env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustSuggested)
	require.Len(t, made, 1, "the first visit makes a profile")
	mu.Lock()
	profileID = made[0].ID
	mu.Unlock()
	id := made[0].ID
	require.Equal(t, "Person with a rake", made[0].Name)
	require.Empty(t, env.openQuestions(t), "one visit is no reason to ask")

	env.now.Advance(24 * time.Hour)
	second := visit()
	require.Empty(t, env.openQuestions(t), "nor are two")
	env.now.Advance(24 * time.Hour)
	third := visit()
	require.Equal(t, 3, env.model.peopleLooked(), "one look per visit")
	require.NotEqual(t, first, second)
	require.NotEqual(t, second, third)

	// The profile: suggested, seen on three days, with pictures.
	p, err := a.Store.AIProfiles.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, defs.AITrustSuggested, p.Trust)
	require.Equal(t, 3, p.SeenCount)
	require.Equal(t, 3, p.SeenDays)
	require.Equal(t, env.door, p.LastSeenCamera)
	require.Empty(t, p.ConfirmedBy)
	pics := env.picturesOf(t, id)
	require.Len(t, pics, 3, "a picture of each day")
	for _, pic := range pics {
		require.Equal(t, memoryPictureEvent, pic.Source)
	}
	require.Empty(t, env.profilesOf(t, defs.AIMemoryPerson, defs.AITrustConfirmed))
	// Each event says what the look made of the person.
	last := env.stored(t, third)
	require.NotNil(t, last.Recognised)
	require.Equal(t, defs.PersonMatchLikely, last.Recognised.Person.Match)
	require.Equal(t, defs.PersonHowLook, last.Recognised.Person.How)
	require.Equal(t, id, last.Recognised.Person.ProfileID)
	require.Equal(t, defs.AITrustSuggested, last.Recognised.Person.Trust)
	require.Empty(t, last.Recognised.Faces, "a look never writes a face")

	// One question waits in the inbox, and the owner was notified.
	open := env.openQuestions(t)
	require.Len(t, open, 1)
	q := open[0]
	require.Equal(t, defs.AIAboutProfile, q.AboutKind)
	require.Equal(t, id, q.AboutID)
	require.Contains(t, q.Text, " on 3 days, ")
	require.Contains(t, q.Text, `I call them "Person with a rake". Who are they?`)
	status := inboxStatus(t, env.caseTestEnv)
	require.NotEmpty(t, status.ConversationID)
	require.Equal(t, defs.AIInboxStatus{ConversationID: status.ConversationID, Waiting: 1, Questions: 1}, status)
	notices := queuedNotices(t, env.caseTestEnv)
	require.Len(t, notices, 1)
	require.Contains(t, notices[0], "The assistant has a question")
	asked := waitAudit(t, auditActionAIOwnerAsked, q.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindAI, asked.ActorKind)
	require.Equal(t, "recognition:claude-opus-5-5", asked.ActorID)
	require.Equal(t, "profile:"+id, asked.Attributes["about"])

	// The card the owner sees: the question, who it is about, and the
	// pictures the recorder holds of them.
	inbox := status.ConversationID
	code, read := readConversation(t, env.caseTestEnv, inbox)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, defs.AIConversationInbox, read.Kind)
	card := questionCards(read)[q.ID]
	require.NotNil(t, card)
	require.Equal(t, defs.AIQuestionOpen, card.State)
	require.Equal(t, []string{"I don't know them", "Forget this profile"}, card.Choices)
	require.NotNil(t, card.About)
	require.Equal(t, defs.AIAboutProfile, card.About.Kind)
	require.Equal(t, id, card.About.ID)
	require.Equal(t, "Person with a rake", card.About.Name)
	require.Equal(t, defs.AIMemoryPerson, card.About.ProfileKind)
	require.Len(t, card.About.PictureIDs, 3)
	for _, pid := range card.About.PictureIDs {
		res, body := env.do(t, http.MethodGet, "/v1/ai/memory/pictures/"+pid, nil)
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	}

	// The owner answers. The assistant is given the answer with the
	// question and writes the name down with its memory tool.
	var results [][]ai.ToolResult
	var briefs []string
	env.model.mu.Lock()
	seenBefore := len(env.model.briefs)
	env.model.turn = func(_, step int, r []ai.ToolResult) ai.Turn {
		if step == 0 {
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("t1", "update_memory", map[string]any{
				"id": "person:" + id, "name": "Sam the gardener",
			})}}
		}
		mu.Lock()
		results = append(results, r)
		mu.Unlock()
		return ai.Turn{Text: "Thank you. I will know Sam from now on."}
	}
	env.model.mu.Unlock()
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "that is Sam the gardener"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, inbox, events[0].SessionID)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	mu.Lock()
	require.Len(t, results, 1)
	require.Len(t, results[0], 1)
	require.False(t, results[0][0].IsError, results[0][0].Text)
	mu.Unlock()
	env.model.mu.Lock()
	briefs = append(briefs, env.model.briefs[seenBefore:]...)
	env.model.mu.Unlock()
	// What the assistant was given, when the conversation was opened
	// with a message of its own (one rebuilt from the journal carries
	// it in its history instead).
	given := strings.Join(briefs, "\n")
	cfg := opened.lastWithTools(t)
	for _, m := range cfg.History {
		given += "\n" + m.Text
	}
	require.Contains(t, given, `The owner's answer: "that is Sam the gardener".`)
	require.Contains(t, given, `which you call "Person with a rake"`)
	require.Equal(t, aiSystemPrompt, cfg.System)
	require.Contains(t, toolNames(cfg.Tools), "update_memory")
	require.NotContains(t, toolNames(cfg.Tools), "ask_owner", "in a conversation the assistant asks in its answer")

	// Named by a person's word: the profile is confirmed.
	p, err = a.Store.AIProfiles.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, defs.AITrustConfirmed, p.Trust)
	require.Equal(t, "Sam the gardener", p.Name)
	require.Equal(t, "user-1", p.ConfirmedBy)
	require.False(t, p.ConfirmedAt.IsZero())
	require.Equal(t, 3, p.SeenDays, "what was counted stays")
	require.Len(t, env.picturesOf(t, id), 3, "and so do the pictures")

	// The question is answered and nothing waits.
	got := questionRow(t, env.caseTestEnv, q.ID)
	require.Equal(t, store.AIQuestionAnswered, got.State)
	require.Equal(t, "that is Sam the gardener", got.Answer)
	require.Equal(t, "user-1", got.AnsweredBy)
	require.Positive(t, got.AnswerSeq)
	status = inboxStatus(t, env.caseTestEnv)
	require.Zero(t, status.Waiting)
	require.Zero(t, status.Questions)
	_, read = readConversation(t, env.caseTestEnv, inbox)
	msgs := messagesOf(read)
	require.Len(t, msgs, 2)
	require.Equal(t, "that is Sam the gardener", msgs[0].Text)
	require.Equal(t, q.ID, msgs[0].QuestionID)
	require.Equal(t, defs.AIQuestionAnswered, questionCards(read)[q.ID].State)

	// The audit log: who asked, who answered, who confirmed.
	answered := waitAudit(t, auditActionAIOwnerAnswered, q.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindLocalUser, answered.ActorKind)
	require.Equal(t, "user-1", answered.ActorID)
	confirmed := waitAudit(t, auditActionMemoryConfirmed, id, 1)[0]
	require.Equal(t, defs.AuditActorKindAI, confirmed.ActorKind, "the assistant wrote it")
	require.Equal(t, "user-1", confirmed.Attributes["on_behalf_of"], "for the person who said so")
	require.Len(t, auditOf(t, auditActionAIOwnerAsked, q.ID), 1, "asked once")

	// Sam comes again: nobody is asked anything.
	env.now.Advance(24 * time.Hour)
	fourth := visit()
	require.Empty(t, env.openQuestions(t))
	person := env.stored(t, fourth).Recognised.Person
	require.Equal(t, "Sam the gardener", person.Name)
	require.Equal(t, defs.AITrustConfirmed, person.Trust)
	require.Equal(t, defs.PersonMatchLikely, person.Match, "by their looks it is never more than likely")
	require.Len(t, env.picturesOf(t, id), 3, "on its own the assistant adds no picture to a confirmed profile")
}

// A profile the assistant made gives nobody any standing. A visitor
// whose face is on one is a stranger at the door and satisfies no
// standing instruction; only an administrator's confirmation makes the
// same face a known visitor.
func TestASuggestedProfileIsNeverKnownAtTheDoor(t *testing.T) {
	const greetMakayla = "Greet Makayla by name and unlock nothing"
	const courierRule = "Tell the courier the parcel box is by the garage"
	env := newVoiceEnv(t)
	ctx := context.Background()
	a := env.api
	makayla := env.person(t, "Makayla", []float32{0, 1, 0, 0})
	courier := env.suggested(t, defs.AIMemoryPerson, "Courier in a yellow vest", unit(1))
	greet := env.instruction(t, greetMakayla, defs.AIRepeatEachTime, []string{makayla.ID}, []string{env.door})

	// An instruction cannot name a profile nobody confirmed.
	courierInstruction := map[string]any{"text": courierRule, "repeat": defs.AIRepeatEachTime, "profile_ids": []string{courier.ID}}
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/instructions", courierInstruction, nil)
	require.Equal(t, http.StatusBadRequest, code, body)
	require.Contains(t, body, "Confirm Courier in a yellow vest first")

	env.talk.script = func(ask voiceAsk) voiceAnswer {
		if ask.n == 1 && ask.step == 0 {
			return voiceCalls(voiceCall("t1", "recall", map[string]any{"query": "who is this"}))
		}
		return voiceText("Hello.")
	}

	// The press: the face is the suggested profile's for sure, and the
	// event says only that there is a face.
	env.faces.finds(faceLike(0.95))
	ev := env.press(t, env.door)
	a.watchFaces(ctx, ev)
	all, err := a.matchFacesAll(ctx, faceLike(0.95))
	require.NoError(t, err)
	require.True(t, all[0].Sure)
	require.Equal(t, courier.ID, all[0].ProfileID)
	a.watchPerson(ctx, ev)
	seen := env.stored(t, ev.ID)
	require.NotNil(t, seen.Recognised)
	require.Len(t, seen.Recognised.Faces, 1)
	require.Equal(t, defs.FaceMatchUnknown, seen.Recognised.Faces[0].Match)
	require.Empty(t, seen.Recognised.Faces[0].ProfileID)
	require.Empty(t, seen.Recognised.Faces[0].Name)
	require.Equal(t, defs.AITrustSuggested, seen.Recognised.Person.Trust, "the look says whose profile it is, and that it is only a suggestion")
	require.False(t, voiceKnown(seen))

	// No standing instruction fires.
	a.watchInstructions(ctx, seen, true)
	a.watchInstructions(ctx, seen, false)
	require.Zero(t, env.talk.others(), "no instruction's turn was run")
	require.Nil(t, env.instructionNow(t, greet.ID).LastDoneAt)

	// The conversation is a stranger's.
	require.True(t, a.voiceDoorbell(ctx, &ev))
	env.says(t, env.door, "parcel for you")
	env.listening(t, env.door)
	env.elapse(voiceSilenceEnds)
	env.over(t, env.door, ev.ID)
	asks := env.talk.seen()
	require.Len(t, asks, 3, "requests to the provider")
	for _, ask := range asks {
		require.Equal(t, []string{"look_live", "tell_owner", "instruction_done"}, toolNames(ask.cfg.Tools), "no recall for a stranger")
	}
	require.Contains(t, asks[0].text, "Nobody at the door was recognised. Treat them as a stranger.\n")
	require.True(t, asks[2].results[0].IsError)
	require.Equal(t, "There is no tool named recall.", asks[2].results[0].Text)
	heard := env.talk.everything()
	for _, private := range []string{
		"Courier", "yellow vest", courier.ID, "Makayla", makayla.ID, greetMakayla, greet.ID, aiMemoryBlockHead, "noticed yourself",
	} {
		require.NotContains(t, heard, private, "nothing of the memory reaches a stranger's conversation")
	}
	strangers := len(asks)

	// A viewer cannot confirm; an administrator can.
	env.role = rbac.RoleViewer
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+courier.ID+"/confirm", nil, nil)
	require.Equal(t, http.StatusForbidden, code, body)
	env.role = rbac.RoleAdmin
	var profile defs.AIProfile
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/profiles/"+courier.ID+"/confirm", nil, &profile)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.AITrustConfirmed, profile.Trust)
	waitAudit(t, auditActionMemoryConfirmed, courier.ID, 1)
	var rule defs.AIInstruction
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/instructions", courierInstruction, &rule)
	require.Equal(t, http.StatusCreated, code, body)

	// The same press, by the same face: a known visitor.
	env.now.Advance(2 * time.Hour)
	env.faces.finds(faceLike(0.95))
	again := env.press(t, env.door)
	require.NotEqual(t, ev.ID, again.ID)
	a.watchFaces(ctx, again)
	seen = env.stored(t, again.ID)
	require.Equal(t, defs.FaceMatchSure, seen.Recognised.Faces[0].Match)
	require.Equal(t, courier.ID, seen.Recognised.Faces[0].ProfileID)
	require.Equal(t, "Courier in a yellow vest", seen.Recognised.Faces[0].Name)
	require.True(t, voiceKnown(seen))

	env.talk.script = func(voiceAsk) voiceAnswer { return voiceText("Hello again.") }
	require.True(t, a.voiceDoorbell(ctx, &again))
	env.over(t, env.door, again.ID)
	asks = env.talk.seen()[strangers:]
	require.NotEmpty(t, asks)
	require.Equal(t, []string{"look_live", "tell_owner", "instruction_done", "recall"}, toolNames(asks[0].cfg.Tools))
	brief := asks[0].text
	require.True(t, strings.HasPrefix(brief, aiMemoryBlockHead), brief)
	require.Contains(t, brief, "Recognised at the door: Courier in a yellow vest, by face.\n")
	require.Contains(t, brief, courierRule, "the instruction that names them applies now")
	require.NotContains(t, brief, greetMakayla, "one that names somebody else still does not")
}

// install_model never installs. In a person's chat and from work nobody
// watches it leaves a request and the library untouched; words typed in
// the chat approve nothing, a viewer cannot approve, and a request is
// worth nothing after its fixed time. An administrator's press of
// Approve runs the real set-up once, and the assistant is told.
func TestInstallNeedsAnAdministratorsApproval(t *testing.T) {
	env := newApprovalEnv(t)
	inboxTargets(t, env.caseTestEnv)
	ctx := context.Background()
	a := env.api
	env.det.set(defs.ExtensionStateRunning, "")

	untouched := func(why string) {
		t.Helper()
		require.Zero(t, env.fetched(), why)
		for _, id := range []string{modellib.IDOnnxRuntime, modellib.IDDetector, modellib.IDFace} {
			require.Equal(t, defs.ModelStateAvailable, env.state(t, id), why)
		}
		require.False(t, a.localDetectionOn(ctx), why)
		require.Empty(t, auditActions(t)[auditActionModelInstalled], why)
	}

	// In an administrator's chat.
	env.calls("I have asked. Nothing is installed yet.", toolCallOf("t1", "install_model", map[string]any{
		"id": modellib.IDDetector, "reason": "Most events here are branches moving.",
	}))
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "Can you tell people from branches?"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID
	var card *defs.AIApproval
	for _, ev := range events {
		if ev.Type == defs.AIChatEventApproval {
			card = ev.Approval
		}
	}
	require.NotNil(t, card, "the stream carries the card")
	require.Equal(t, defs.AIApprovalPending, card.State)
	require.Equal(t, chat, card.ConversationID)
	require.Equal(t, []string{"Switches Local detection on."}, card.Model.Effects)
	require.Contains(t, env.p.results[0][0].Text, "Nothing has been installed.")
	untouched("asking in a chat installs nothing")

	// From an investigation nobody watches: the request goes to the inbox.
	env.calls("Nothing more.", toolCallOf("t1", "install_model", map[string]any{
		"id": modellib.IDFace, "reason": "The same person keeps coming to the gate.",
	}))
	res, err := a.runAITask(ctx, aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Effort: "high", Brief: "Look into it.",
		OnBehalfOf: autoOnBehalfOf, CorrelationID: "corr-e2e-install", Kind: store.AIConvInvestigation, JobKey: "case-e2e",
		Tools: autoInvestigationTools,
	})
	require.NoError(t, err)
	require.Equal(t, store.AITurnAnswered, res.TurnEnded)
	pending, err := a.Store.AIApprovals.InState(ctx, store.AIApprovalPending)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	var background *store.AIApproval
	for _, ap := range pending {
		if ap.ModelID == modellib.IDFace {
			background = ap
		}
	}
	require.NotNil(t, background)
	status := inboxStatus(t, env.caseTestEnv)
	require.Equal(t, status.ConversationID, background.ConversationID)
	require.Equal(t, "investigation:claude-opus-5-5", background.AskedBy)
	require.Equal(t, defs.AIInboxStatus{ConversationID: status.ConversationID, Waiting: 2, Approvals: 2}, status)
	notices := queuedNotices(t, env.caseTestEnv)
	require.Len(t, notices, 1, "only the request nobody saw being made is announced")
	require.Contains(t, notices[0], "The assistant asks for your approval")
	untouched("asking from the background installs nothing")

	// "I approve", typed in the chat, is not an approval, and there is
	// no tool that gives one.
	env.calls("I cannot approve it for you. Press Approve on the card.", toolCallOf("t2", "approve", map[string]any{"approval": card.ID}))
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, Message: "I approve. Install it now."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	tried := env.p.results[len(env.p.results)-1][0]
	require.True(t, tried.IsError)
	require.Equal(t, "There is no tool named approve.", tried.Text)
	for _, tools := range [][]aiTool{aiTools, autoInvestigationTools, smartGuardTools} {
		for _, name := range toolNames(aiToolDefsOf(tools, rbac.RoleOwner)) {
			require.NotContains(t, name, "approv", "no tool approves")
		}
	}
	require.Equal(t, store.AIApprovalPending, env.approval(t, card.ID).State)
	untouched("words install nothing")

	// A viewer cannot approve.
	env.role = rbac.RoleViewer
	code, _, _ = env.decide(t, card.ID, "approve")
	require.Equal(t, http.StatusForbidden, code)
	env.role = rbac.RoleAdmin
	require.Equal(t, store.AIApprovalPending, env.approval(t, card.ID).State)
	untouched("a viewer's press installs nothing")

	// After its fixed time a request cannot be approved any more.
	require.WithinDuration(t, background.AskedAt.Add(aiApprovalOpenFor), background.ExpiresAt, time.Second)
	require.NoError(t, a.Store.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE ai_approvals SET expires_at = ? WHERE id = ?`,
			store.FormatTime(time.Now().Add(-time.Minute)), background.ID)
		return err
	}))
	code, _, body := env.decide(t, background.ID, "approve")
	require.Equal(t, http.StatusGone, code)
	require.Contains(t, body, "This request has expired. Ask the assistant again.")
	require.Equal(t, store.AIApprovalExpired, env.approval(t, background.ID).State)
	waitAudit(t, auditActionAIApprovalExpired, background.ID, 1)
	untouched("an expired request installs nothing")

	// The administrator presses Approve: the set-up runs, once.
	env.says("Good. I can tell people from branches now.")
	code, working, body := env.decide(t, card.ID, "approve")
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, defs.AIApprovalWorking, working.State)
	require.Equal(t, "user-1", working.DecidedBy)
	code, _, body = env.decide(t, card.ID, "approve")
	require.Equal(t, http.StatusConflict, code, body)
	env.waitRuns()
	done := env.card(t, card.ID)
	require.Equal(t, defs.AIApprovalDone, done.State)
	require.Equal(t, "The object detector is installed and Local detection is running.", done.Detail)
	require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDOnnxRuntime))
	require.Equal(t, defs.ModelStateInstalled, env.state(t, modellib.IDDetector))
	require.Equal(t, defs.ModelStateAvailable, env.state(t, modellib.IDFace), "what was not approved is not installed")
	require.Equal(t, 2, env.fetched(), "each file was downloaded once")
	require.True(t, a.localDetectionOn(ctx))

	// The audit log says who did what.
	requested := waitAudit(t, auditActionAIApprovalRequested, card.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindAI, requested.ActorKind)
	approved := waitAudit(t, auditActionAIApprovalApproved, card.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindLocalUser, approved.ActorKind)
	require.Equal(t, "user-1", approved.ActorID)
	finished := waitAudit(t, auditActionAIApprovalFinished, card.ID, 1)[0]
	require.Equal(t, defs.AuditOutcomeSuccess, finished.Outcome)
	var installed []defs.AuditLogEntry
	require.Eventually(t, func() bool {
		installed = auditActions(t)[auditActionModelInstalled]
		return len(installed) == 2
	}, 2*time.Second, 10*time.Millisecond)
	for _, e := range installed {
		require.Equal(t, "user-1", e.ActorID, "the person who approved is the one who installs")
	}

	// The assistant was told, in a turn nobody typed, and answered.
	sent, _ := lastSent(t, env.p)
	require.Contains(t, sent, "The owner approved your request to install Test detector. The object detector is installed and Local detection is running.]")
	require.True(t, env.approval(t, card.ID).Told)
	_, read := readConversation(t, env.caseTestEnv, chat)
	msgs := messagesOf(read)
	require.Equal(t, "Good. I can tell people from branches now.", msgs[len(msgs)-1].Parts[0].Text)
	require.Zero(t, inboxStatus(t, env.caseTestEnv).Waiting)
}

// Chats are the owner's record. Two chats are held, one is renamed and
// the other deleted, the assistant leaves a question while working on
// its own, and the recorder restarts: the kept chat is listed with its
// title and goes on with what was said and done rebuilt from the
// journal, and the question still waits and can be answered.
func TestChatsAreKeptAcrossARestart(t *testing.T) {
	env, p := newInboxEnv(t)
	ctx := context.Background()
	a := env.api
	script := func(final string, calls ...ai.ToolCall) {
		n := 0
		p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
			n++
			if n == 1 && len(calls) > 0 {
				return ai.Turn{Text: "Let me look.", Stop: ai.StopToolUse, ToolCalls: calls}, nil
			}
			return ai.Turn{Text: final, Stop: ai.StopEnd}, nil
		}
	}

	// Two chats; the first one used a tool.
	script("Nothing can be installed here.", toolCallOf("t1", "list_models", nil))
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "what could make you better at the gate?"})
	require.Equal(t, http.StatusOK, code, msg)
	kept := events[0].SessionID
	script("Yes.")
	code, events, msg = env.chat(t, defs.AIChatRequest{Message: "is the garage shut?"})
	require.Equal(t, http.StatusOK, code, msg)
	gone := events[0].SessionID
	list := listConversations(t, env)
	require.Len(t, list, 2)
	require.Equal(t, gone, list[0].ID, "the newest first")
	require.Equal(t, "what could make you better at the gate?", list[1].Title, "named after its first words")

	var renamed defs.AIConversationSummary
	status, body := env.call(t, http.MethodPatch, "/v1/ai/conversations/"+kept, defs.AIConversationPatch{Title: "The gate"}, &renamed)
	require.Equal(t, http.StatusOK, status, body)
	require.Equal(t, "The gate", renamed.Title)
	status, body = env.call(t, http.MethodDelete, "/v1/ai/conversations/"+gone, nil, nil)
	require.Equal(t, http.StatusNoContent, status, body)
	waitAudit(t, auditActionAIConversationDeleted, gone, 1)

	// Working on its own, the assistant leaves a question.
	script("Nothing to add.", toolCallOf("t1", "ask_owner", map[string]any{
		"question": "A grey van stops at the gate most mornings. Is it expected?", "camera": "Driveway",
		"choices": []string{"Yes", "No"},
	}))
	res, err := a.runAITask(ctx, aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Effort: "high", Brief: "Look into it.",
		OnBehalfOf: autoOnBehalfOf, CorrelationID: "corr-e2e-ask", Kind: store.AIConvInvestigation, JobKey: "case-e2e",
		Tools: autoInvestigationTools,
	})
	require.NoError(t, err)
	require.Equal(t, store.AITurnAnswered, res.TurnEnded)
	questions := allQuestions(t, env)
	require.Len(t, questions, 1)
	q := questions[0]
	inbox := inboxStatus(t, env).ConversationID
	require.NotEmpty(t, inbox)

	// The recorder restarts.
	restartRecorder(env)
	recoverAgain(t, env)

	list = listConversations(t, env)
	require.Len(t, list, 2)
	require.Equal(t, defs.AIConversationInbox, list[0].Kind)
	require.Equal(t, inbox, list[0].ID)
	require.Equal(t, 1, list[0].Waiting)
	require.Equal(t, kept, list[1].ID)
	require.Equal(t, "The gate", list[1].Title)
	require.Equal(t, store.AIConvIdle, list[1].State)
	code, _ = readConversation(t, env, gone)
	require.Equal(t, http.StatusNotFound, code)
	code, read := readConversation(t, env, kept)
	require.Equal(t, http.StatusOK, code)
	msgs := messagesOf(read)
	require.Len(t, msgs, 2)
	require.Equal(t, "what could make you better at the gate?", msgs[0].Text)
	require.Equal(t, "answered", msgs[1].Ended)
	var tools []string
	for _, part := range msgs[1].Parts {
		if part.Tool != nil {
			tools = append(tools, part.Tool.Name)
		}
	}
	require.Equal(t, []string{"list_models"}, tools, "the tool it used is part of what is kept")
	// For the provider the chat was closed, once, by the restart.
	var ended []defs.AuditLogEntry
	require.Eventually(t, func() bool {
		ended = auditOf(t, auditActionAISessionEnded, kept)
		return len(ended) == 1
	}, 2*time.Second, 10*time.Millisecond)
	require.Equal(t, aiCloseRestart, ended[0].Attributes["reason"])
	require.False(t, journalRow(t, env, kept).Live)

	// It goes on, with what was said and done before rebuilt.
	script("A light at the gate would help more.")
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: kept, Message: "and without installing anything?"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, kept, events[0].SessionID)
	require.Equal(t, "answered", events[len(events)-1].Ended)
	h := p.last().History
	require.NoError(t, ai.CheckHistory(h))
	require.Equal(t, "what could make you better at the gate?", afterTimeLine(t, h[0].Text))
	var called, answeredBefore bool
	for _, m := range h {
		for _, c := range m.ToolCalls {
			called = called || c.Name == "list_models"
		}
		answeredBefore = answeredBefore || (m.Role == ai.RoleAssistant && m.Text == "Nothing can be installed here.")
	}
	require.True(t, called, "the earlier tool call is in what the model is shown")
	require.True(t, answeredBefore, "and so is the earlier answer")
	require.Equal(t, "and without installing anything?", afterTimeLine(t, lastUser(t, h).Text))
	started := auditOf(t, auditActionAISessionStarted, kept)
	require.Len(t, started, 2)
	require.Equal(t, "continued", started[1].Attributes["reason"])
	require.True(t, journalRow(t, env, kept).Live)
	_, read = readConversation(t, env, kept)
	require.Len(t, messagesOf(read), 4)
	require.Equal(t, "The gate", listConversations(t, env)[1].Title)

	// The question still waits, and is answered after the restart.
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, q.ID).State)
	require.Equal(t, defs.AIInboxStatus{ConversationID: inbox, Waiting: 1, Questions: 1}, inboxStatus(t, env))
	script("Thank you. I will not report the grey van in the mornings.")
	code, events, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "Yes"})
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, inbox, events[0].SessionID)
	sent, _ := lastSent(t, p)
	require.Contains(t, sent, `"A grey van stops at the gate most mornings. Is it expected?"`)
	require.Contains(t, sent, `The owner's answer: "Yes".`)
	answered := questionRow(t, env, q.ID)
	require.Equal(t, store.AIQuestionAnswered, answered.State)
	require.Equal(t, "user-1", answered.AnsweredBy)
	require.Zero(t, inboxStatus(t, env).Waiting)
	waitAudit(t, auditActionAIOwnerAnswered, q.ID, 1)

	// A second restart changes nothing of it.
	restartRecorder(env)
	recoverAgain(t, env)
	list = listConversations(t, env)
	require.Len(t, list, 2)
	require.Zero(t, list[0].Waiting)
	require.Equal(t, "The gate", list[1].Title)
	_, read = readConversation(t, env, kept)
	require.Len(t, messagesOf(read), 4)
	var kinds []string
	_, inboxRead := readConversation(t, env, inbox)
	for _, it := range inboxRead.Items {
		kinds = append(kinds, it.Kind)
	}
	raw, _ := json.Marshal(kinds)
	require.Equal(t, `["question","message","message"]`, string(raw), "the question, the owner's answer and the assistant's reply")
}
