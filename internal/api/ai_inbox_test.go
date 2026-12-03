package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// newInboxEnv is the journal environment with the two cameras stored
// and a folder for the memory's pictures.
func newInboxEnv(t *testing.T) (*caseTestEnv, *journalProvider) {
	t.Helper()
	env, p := newJournalEnv(t)
	insertCameras(t, env)
	env.api.MemoryDir = filepath.Join(t.TempDir(), "memory")
	return env, p
}

// inboxTargets gives the recorder one notification target, so a notice
// to the owner is queued. Nothing is sent: no dispatcher loop runs.
func inboxTargets(t *testing.T, env *caseTestEnv) {
	t.Helper()
	a := env.api
	svc := events.NewService(a.Store.Events, a.Store.EventRetention, nil, events.NewBus())
	a.NotifDispatcher = notifications.NewDispatcher(a.Store, a.Vault, svc,
		notifications.SitePayload{ID: "site-1", Name: "Home"}, func(string, string) string { return "" }, a)
	ct, nonce, err := a.Vault.Encrypt([]byte("hook-secret"))
	require.NoError(t, err)
	require.NoError(t, a.Store.NotificationTargets.Insert(context.Background(), &store.NotificationTarget{
		Kind: "webhook", ID: uuid.NewString(), Name: "Hook", WebhookURL: "http://127.0.0.1:9/hook",
		WebhookSecretCiphertext: ct, WebhookSecretNonce: nonce, Enabled: true,
	}))
}

// queuedNotices are the notifications waiting to be sent, as their
// payloads.
func queuedNotices(t *testing.T, env *caseTestEnv) []string {
	t.Helper()
	rows, err := env.api.Store.NotificationOutbox.ListRecent(context.Background(), 50)
	require.NoError(t, err)
	var out []string
	for _, r := range rows {
		out = append(out, r.PayloadJSON)
	}
	return out
}

func inboxStatus(t *testing.T, env *caseTestEnv) defs.AIInboxStatus {
	t.Helper()
	res, body := env.do(t, http.MethodGet, "/v1/ai/inbox", nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var out defs.AIInboxStatus
	require.NoError(t, json.Unmarshal(body, &out))
	return out
}

func allQuestions(t *testing.T, env *caseTestEnv) []*store.AIQuestion {
	t.Helper()
	all, err := env.api.Store.AIQuestions.All(context.Background())
	require.NoError(t, err)
	return all
}

func questionRow(t *testing.T, env *caseTestEnv, id string) *store.AIQuestion {
	t.Helper()
	q, err := env.api.Store.AIQuestions.Get(context.Background(), id)
	require.NoError(t, err)
	return q
}

// refusal is the reason a question or a request was refused; it fails
// the test when it was not.
func refusal(t *testing.T, err error) string {
	t.Helper()
	var refused *inboxRefusal
	require.ErrorAs(t, err, &refused)
	return refused.Reason
}

// waitAudit waits for n entries of an action about one resource.
func waitAudit(t *testing.T, action, resource string, n int) []defs.AuditLogEntry {
	t.Helper()
	var got []defs.AuditLogEntry
	require.Eventually(t, func() bool {
		got = auditOf(t, action, resource)
		return len(got) >= n
	}, 2*time.Second, 10*time.Millisecond, "audit entries of %s about %s", action, resource)
	require.Len(t, got, n)
	return got
}

// lastSent is the newest message the provider was given, as it was
// sent, with its pictures: a conversation built again from the journal
// carries it at the end of its history.
func lastSent(t *testing.T, p *journalProvider) (string, [][]byte) {
	t.Helper()
	sent := p.requests()
	require.NotEmpty(t, sent)
	switch sent[len(sent)-1] {
	case "continue":
		m := lastUser(t, p.last().History)
		return m.Text, m.Images
	case "images":
		return p.users[len(p.users)-1], p.images[len(p.images)-1]
	}
	return p.users[len(p.users)-1], nil
}

// questionCards are the question cards of a conversation as read back.
func questionCards(d defs.AIConversationDetail) map[string]*defs.AIQuestion {
	out := map[string]*defs.AIQuestion{}
	for _, it := range d.Items {
		if it.Kind == defs.AIChatItemQuestion {
			out[it.Question.ID] = it.Question
		}
	}
	return out
}

// suggestedPerson stores a profile the assistant made itself, with one
// picture on disk.
func suggestedPerson(t *testing.T, env *caseTestEnv, name string) *store.AIProfile {
	t.Helper()
	ctx := context.Background()
	p := &store.AIProfile{Kind: defs.AIMemoryPerson, Name: name, Trust: defs.AITrustSuggested, WrittenBy: "watch:claude-opus-5-5"}
	require.NoError(t, env.api.Store.AIProfiles.Insert(ctx, p))
	rel := p.ID + "/one.jpg"
	path := filepath.Join(env.api.MemoryDir, filepath.FromSlash(rel))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
	require.NoError(t, os.WriteFile(path, testJPEG(t, 320, 240), 0o600))
	require.NoError(t, env.api.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
		ProfileID: p.ID, Path: rel, Width: 320, Height: 240, Source: "upload",
	}))
	return p
}

// Naming or confirming a profile from a question's card trusts every
// picture of it, so the card is given them all, the oldest first.
func TestQuestionCardShowsEveryPictureOfTheProfile(t *testing.T) {
	env, _ := newInboxEnv(t)
	ctx := context.Background()
	p := suggestedPerson(t, env, "Courier in a yellow jacket")
	for i := 1; i < aiProfilePicturesMax; i++ {
		require.NoError(t, env.api.Store.AIProfiles.AddPicture(ctx, &store.AIProfilePicture{
			ProfileID: p.ID, Path: p.ID + "/more-" + uuid.NewString() + ".jpg", Width: 320, Height: 240, Source: "event",
			CreatedAt: time.Now().Add(time.Duration(i) * time.Minute),
		}))
	}
	pics, err := env.api.Store.AIProfiles.Pictures(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, pics, aiProfilePicturesMax)
	want := make([]string, 0, len(pics))
	for _, pic := range pics {
		want = append(want, pic.ID)
	}
	about := env.api.aiAboutOut(ctx, defs.AIAboutProfile, p.ID)
	require.Equal(t, want, about.PictureIDs, "all of them, in the order the Memory card shows them")
}

// While it works on its own the assistant can put a question to the
// owner: it is stored once, the owner is notified, and it waits in the
// inbox.
func TestAskOwnerPutsAQuestionInTheInbox(t *testing.T) {
	env, p := newInboxEnv(t)
	inboxTargets(t, env)
	ctx := context.Background()
	require.Zero(t, inboxStatus(t, env).Waiting)
	require.Empty(t, inboxStatus(t, env).ConversationID)

	p.script = func(step int, _ []ai.ToolResult) (ai.Turn, error) {
		if step == 0 {
			return ai.Turn{Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{toolCallOf("t1", "ask_owner", map[string]any{
				"question": "  A white van waits by the gate most weekday mornings.\nIs it expected?  ",
				"camera":   "Driveway",
				"choices":  []string{"Yes, a delivery", "No", "  "},
			})}}, nil
		}
		return ai.Turn{Text: "Nothing to add to the case.", Stop: ai.StopEnd}, nil
	}
	res, err := env.api.runAITask(ctx, aiTaskSpec{
		Task: "investigation", Model: "claude-opus-5-5", Effort: "high", Brief: "Look into it.",
		OnBehalfOf: "auto", CorrelationID: "corr-ask", Kind: store.AIConvInvestigation, JobKey: "case-1",
		Tools: autoInvestigationTools,
	})
	require.NoError(t, err)
	require.Equal(t, store.AITurnAnswered, res.TurnEnded)
	require.Contains(t, toolNames(p.cfgs[0].Tools), "ask_owner")

	all := allQuestions(t, env)
	require.Len(t, all, 1)
	q := all[0]
	require.Equal(t, store.AIQuestionOpen, q.State)
	require.Equal(t, "A white van waits by the gate most weekday mornings. Is it expected?", q.Text)
	require.Equal(t, []string{"Yes, a delivery", "No"}, q.Choices)
	require.Equal(t, defs.AIAboutCamera, q.AboutKind)
	require.Equal(t, env.cam1, q.AboutID)
	require.Equal(t, "investigation:claude-opus-5-5", q.AskedBy)
	require.Equal(t, "corr-ask", q.CorrelationID)

	// The assistant is told it was asked, and not to wait.
	var told struct {
		Asked bool   `json:"asked"`
		ID    string `json:"id"`
		Note  string `json:"note"`
	}
	require.NoError(t, json.Unmarshal([]byte(p.results[0][0].Text), &told), p.results[0][0].Text)
	require.True(t, told.Asked)
	require.Equal(t, "question:"+q.ID, told.ID)
	require.Equal(t, aiAskedNote, told.Note)

	// The audit log has the question's first words, not all of it.
	asked := waitAudit(t, auditActionAIOwnerAsked, q.ID, 1)[0]
	require.Equal(t, defs.AuditActorKindAI, asked.ActorKind)
	require.Equal(t, "investigation:claude-opus-5-5", asked.ActorID)
	require.Equal(t, "corr-ask", asked.CorrelationID)
	require.Equal(t, "camera:"+env.cam1, asked.Attributes["about"])
	require.LessOrEqual(t, len([]rune(asked.Attributes["text"])), 80)
	var called *defs.AuditLogEntry
	for _, e := range auditOf(t, auditActionAIToolCalled, "corr-ask") {
		if e.Attributes["tool"] == "ask_owner" {
			called = &e
		}
	}
	require.NotNil(t, called)
	require.Equal(t, "true", called.Attributes["asked"])
	require.Equal(t, q.ID, called.Attributes["question"])

	// The owner is notified once.
	notices := queuedNotices(t, env)
	require.Len(t, notices, 1)
	require.Contains(t, notices[0], "The assistant has a question")
	require.Contains(t, notices[0], "A white van waits by the gate")

	// It waits in the inbox.
	status := inboxStatus(t, env)
	require.Equal(t, defs.AIInboxStatus{ConversationID: status.ConversationID, Waiting: 1, Questions: 1}, status)
	require.NotEmpty(t, status.ConversationID)
	list := listConversations(t, env)
	require.Len(t, list, 1)
	require.Equal(t, status.ConversationID, list[0].ID)
	require.Equal(t, defs.AIConversationInbox, list[0].Kind)
	require.Equal(t, 1, list[0].Waiting)
	code, inbox := readConversation(t, env, status.ConversationID)
	require.Equal(t, http.StatusOK, code)
	require.Len(t, inbox.Items, 1)
	card := inbox.Items[0].Question
	require.NotNil(t, card)
	require.Equal(t, q.ID, card.ID)
	require.Equal(t, defs.AIQuestionOpen, card.State)
	require.Equal(t, q.Text, card.Text)
	require.Equal(t, []string{"Yes, a delivery", "No"}, card.Choices)
	require.Equal(t, &defs.AIAbout{Kind: defs.AIAboutCamera, ID: env.cam1, Name: "Driveway", PictureIDs: []string{}}, card.About)

	// Only an administrator or the owner sees what waits.
	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator} {
		env.role = role
		r, _ := env.do(t, http.MethodGet, "/v1/ai/inbox", nil)
		require.Equal(t, http.StatusForbidden, r.StatusCode, role)
	}
	env.role = rbac.RoleAdmin

	// A person's own chat has no ask_owner: there the assistant asks in
	// its answer. The guard turn has it.
	require.NotContains(t, toolNames(aiToolDefs(rbac.RoleAdmin)), "ask_owner")
	require.Contains(t, toolNames(aiToolDefsOf(smartGuardTools, aiServiceRole)), "ask_owner")
	require.Contains(t, autoInvestigatorPrompt, aiAskOwnerSentence)
}

// The fixed rules that keep the assistant from nagging. A refusal is
// not an error: the assistant is told why and goes on, and nothing is
// stored, written to the audit log or sent.
func TestAskOwnerRefusals(t *testing.T) {
	env, _ := newInboxEnv(t)
	inboxTargets(t, env)
	ctx := context.Background()
	a := env.api
	ask := func(q inboxQuestion) (*store.AIQuestion, error) { return a.inboxAsk(ctx, q) }
	at := time.Now().Add(-time.Hour).UTC()
	require.NoError(t, a.Store.Events.Insert(ctx, &store.Event{
		ID: "ev-1", CameraID: env.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
		PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
	person := suggestedPerson(t, env, "Man with a red cap")

	// What cannot be a question at all.
	_, err := ask(inboxQuestion{Text: "  \n "})
	require.Equal(t, "The question is empty.", refusal(t, err))
	_, err = ask(inboxQuestion{Text: "Who is this?", AboutKind: defs.AIAboutProfile})
	require.Contains(t, refusal(t, err), "both a kind and an id")
	for kind, want := range map[string]string{
		defs.AIAboutEvent:   "There is no event with that id.",
		defs.AIAboutCamera:  "There is no camera with that id.",
		defs.AIAboutProfile: "There is no person or vehicle with that id in the memory.",
		"case":              "A question can be about an event, a camera or a profile.",
	} {
		_, err = ask(inboxQuestion{Text: "Who is this?", AboutKind: kind, AboutID: "nothing-here"})
		require.Equal(t, want, refusal(t, err), kind)
	}
	require.Empty(t, allQuestions(t, env))
	_, err = a.Store.AIConversations.Inbox(ctx)
	require.ErrorIs(t, err, store.ErrAIConversationNotFound, "a refused question does not make the inbox")

	// One open question about a thing at a time.
	first, err := ask(inboxQuestion{Text: "Who is the man with the red cap?", AboutKind: defs.AIAboutProfile, AboutID: person.ID})
	require.NoError(t, err)
	_, err = ask(inboxQuestion{Text: "Does the man with the red cap live here?", AboutKind: defs.AIAboutProfile, AboutID: person.ID})
	require.Equal(t, "You already have an open question about this.", refusal(t, err))

	// The same thing is not asked again within a month, whatever became
	// of the first question. Capitals and punctuation do not make it
	// another question.
	_, err = ask(inboxQuestion{Text: "Is the side gate meant to be open at night?"})
	require.NoError(t, err)
	open, err := ask(inboxQuestion{Text: "is the side gate meant to be open at night"})
	require.Nil(t, open)
	require.Regexp(t, `^You asked this on \d+ \w+ \d{4}; it is still open\.$`, refusal(t, err))

	ok, err := a.Store.AIQuestions.Answer(ctx, first.ID, "That is Sam, the gardener.", "user-1", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	_, err = ask(inboxQuestion{Text: "Who is the man with the red cap?", AboutKind: defs.AIAboutProfile, AboutID: person.ID})
	require.Regexp(t, `^You asked this on .* and the owner said: "That is Sam, the gardener\."$`, refusal(t, err))

	gone, err := ask(inboxQuestion{Text: "Should the porch light stay on?"})
	require.NoError(t, err)
	ok, err = a.Store.AIQuestions.Close(ctx, gone.ID, store.AIQuestionDismissed, "Dismissed by ethan.", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	_, err = ask(inboxQuestion{Text: "Should the porch light stay on?"})
	require.Contains(t, refusal(t, err), "it was closed without an answer; do not ask again.")

	// Given a topic, the words do not matter.
	_, err = ask(inboxQuestion{Text: "Do you know this car?", Topic: "vehicle-by-the-fence"})
	require.NoError(t, err)
	_, err = ask(inboxQuestion{Text: "Whose car is by the fence?", Topic: "vehicle-by-the-fence"})
	require.Contains(t, refusal(t, err), "it is still open.")

	// One asked more than a month ago may be asked again.
	old := time.Now().Add(-aiAskAgainAfter - time.Hour).UTC()
	require.NoError(t, a.Store.AIQuestions.Insert(ctx, &store.AIQuestion{
		Text: "Is the shed locked at night?", Topic: "|" + aiTopicWords("Is the shed locked at night?"), AskedAt: old,
	}))
	stale := allQuestions(t, env)
	var oldID string
	for _, q := range stale {
		if q.Text == "Is the shed locked at night?" {
			oldID = q.ID
		}
	}
	ok, err = a.Store.AIQuestions.Close(ctx, oldID, store.AIQuestionExpired, "Nobody answered it in 14 days.", old.Add(aiQuestionOpenFor))
	require.NoError(t, err)
	require.True(t, ok)
	stored := len(stale)
	asked := len(auditActions(t)[auditActionAIOwnerAsked])
	notices := len(queuedNotices(t, env))
	_, err = ask(inboxQuestion{Text: "Is the shed locked at night?"})
	require.NoError(t, err)
	stored++

	// Five in a day is enough, however many are still open.
	today, err := a.Store.AIQuestions.CountSince(ctx, time.Now().Add(-24*time.Hour))
	require.NoError(t, err)
	require.Equal(t, aiQuestionsPerDay, today)
	waiting, err := a.Store.AIQuestions.Open(ctx)
	require.NoError(t, err)
	require.Less(t, len(waiting), aiQuestionsOpenMax)
	_, err = ask(inboxQuestion{Text: "Is the bin collected on Thursdays?"})
	require.Equal(t, "You have asked the owner enough for today.", refusal(t, err))

	// Nothing of a refusal is kept.
	require.Len(t, allQuestions(t, env), stored)
	require.Eventually(t, func() bool { return len(auditActions(t)[auditActionAIOwnerAsked]) == asked+1 }, 2*time.Second, 10*time.Millisecond)
	require.Len(t, queuedNotices(t, env), notices+1)

	// The tool says so without failing, and checks what it is given.
	cut := leaveCutCall(t, env, store.AIConvInvestigation, "", "auto", "ask_owner", nil)
	var told struct {
		Asked  bool   `json:"asked"`
		Reason string `json:"reason"`
	}
	text := cut.run(t, env, "ask_owner", map[string]any{"question": "Is the bin collected on Thursdays?"})
	require.NoError(t, json.Unmarshal([]byte(text), &told), text)
	require.False(t, told.Asked)
	require.Equal(t, "You have asked the owner enough for today.", told.Reason)
	row := journalRow(t, env, cut.id)
	for name, input := range map[string]map[string]any{
		"no question":   {"question": "  "},
		"too long":      {"question": strings.Repeat("x", aiQuestionMaxRunes+1)},
		"five choices":  {"question": "Which?", "choices": []string{"a", "b", "c", "d", "e"}},
		"two subjects":  {"question": "Who?", "event_id": "ev-1", "camera": "Driveway"},
		"no such thing": {"question": "Who?", "camera": "The moon"},
	} {
		_, _, err := askOwnerTool.run(ctx, a.aiToolboxOf(row), toolInput(input))
		require.Error(t, err, name)
		var refused *inboxRefusal
		require.False(t, errors.As(err, &refused), name)
	}
	require.Len(t, allQuestions(t, env), stored)
}

// No more than five questions wait for the owner at once.
func TestAskOwnerStopsAtFiveOpenQuestions(t *testing.T) {
	env, _ := newInboxEnv(t)
	ctx := context.Background()
	// Three asked two days ago and still open, so today's count is not
	// what stops the sixth.
	before := time.Now().Add(-48 * time.Hour).UTC()
	for _, text := range []string{"One?", "Two?", "Three?"} {
		require.NoError(t, env.api.Store.AIQuestions.Insert(ctx, &store.AIQuestion{Text: text, Topic: "|" + aiTopicWords(text), AskedAt: before}))
	}
	for _, text := range []string{"Four?", "Five?"} {
		_, err := env.api.inboxAsk(ctx, inboxQuestion{Text: text})
		require.NoError(t, err)
	}
	_, err := env.api.inboxAsk(ctx, inboxQuestion{Text: "Six?"})
	require.Equal(t, "Five questions are already waiting for the owner.", refusal(t, err))
	require.Equal(t, aiQuestionsOpenMax, inboxStatus(t, env).Questions)

	// With one answered there is room again.
	open, err := env.api.Store.AIQuestions.Open(ctx)
	require.NoError(t, err)
	ok, err := env.api.Store.AIQuestions.Close(ctx, open[0].ID, store.AIQuestionDismissed, "", time.Now().UTC())
	require.NoError(t, err)
	require.True(t, ok)
	_, err = env.api.inboxAsk(ctx, inboxQuestion{Text: "Six?"})
	require.NoError(t, err)
}

// A question about something that is gone is withdrawn, and one nobody
// answered in fourteen days expires. Each is closed once.
func TestInboxQuestionsAreWithdrawnAndExpire(t *testing.T) {
	env, _ := newInboxEnv(t)
	ctx := context.Background()
	a := env.api
	at := time.Now().Add(-time.Hour).UTC()
	require.NoError(t, a.Store.Events.Insert(ctx, &store.Event{
		ID: "ev-1", CameraID: env.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
		PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
	person := suggestedPerson(t, env, "Woman with a pram")
	other := suggestedPerson(t, env, "Man in a blue coat")
	ask := func(text, kind, id string) *store.AIQuestion {
		t.Helper()
		q, err := a.inboxAsk(ctx, inboxQuestion{Text: text, AboutKind: kind, AboutID: id})
		require.NoError(t, err)
		return q
	}
	aboutPerson := ask("Who is the woman with the pram?", defs.AIAboutProfile, person.ID)
	aboutOther := ask("Who is the man in the blue coat?", defs.AIAboutProfile, other.ID)
	aboutEvent := ask("Was this visitor expected?", defs.AIAboutEvent, "ev-1")
	aboutCamera := ask("Is this camera meant to look at the road?", defs.AIAboutCamera, env.cam2)
	plain := ask("Is anyone away this week?", "", "")
	closed := func(id string) []defs.AuditLogEntry { return auditOf(t, auditActionAIOwnerQuestionClosed, id) }

	// The owner confirmed the profile on the People page: the question
	// about it has nothing left to ask.
	require.Equal(t, 1, a.inboxWithdrawAbout(ctx, defs.AIAboutProfile, person.ID, "Confirmed by ethan."))
	got := questionRow(t, env, aboutPerson.ID)
	require.Equal(t, store.AIQuestionWithdrawn, got.State)
	require.Equal(t, "Confirmed by ethan.", got.ClosedWhy)
	require.False(t, got.ClosedAt.IsZero())
	entry := waitAudit(t, auditActionAIOwnerQuestionClosed, aboutPerson.ID, 1)[0]
	require.Equal(t, store.AIQuestionWithdrawn, entry.Attributes["state"])
	require.Zero(t, a.inboxWithdrawAbout(ctx, defs.AIAboutProfile, person.ID, "Confirmed by ethan."))
	require.Zero(t, a.inboxWithdrawAbout(ctx, "", "", "nothing"))
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, aboutOther.ID).State)

	// A sweep with everything still there closes nothing.
	a.inboxSweep(ctx, time.Now())
	require.Equal(t, 4, inboxStatus(t, env).Questions)

	// The profile, the event and the camera go.
	_, _, err := a.Store.AIProfiles.Delete(ctx, other.ID)
	require.NoError(t, err)
	_, err = a.Store.DB.Exec(`DELETE FROM events WHERE id = 'ev-1'`)
	require.NoError(t, err)
	require.NoError(t, a.Store.Cameras.Delete(ctx, env.cam2))
	a.inboxSweep(ctx, time.Now())
	for id, why := range map[string]string{
		aboutOther.ID:  "The profile was removed.",
		aboutEvent.ID:  "The event is no longer kept.",
		aboutCamera.ID: "The camera was removed.",
	} {
		got := questionRow(t, env, id)
		require.Equal(t, store.AIQuestionWithdrawn, got.State, why)
		require.Equal(t, why, got.ClosedWhy)
		waitAudit(t, auditActionAIOwnerQuestionClosed, id, 1)
	}
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, plain.ID).State)

	// Fourteen days, and not a day sooner.
	a.inboxSweep(ctx, time.Now().Add(aiQuestionOpenFor-time.Hour))
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, plain.ID).State)
	a.inboxSweep(ctx, time.Now().Add(aiQuestionOpenFor+time.Hour))
	got = questionRow(t, env, plain.ID)
	require.Equal(t, store.AIQuestionExpired, got.State)
	require.Equal(t, "Nobody answered it in 14 days.", got.ClosedWhy)
	entry = waitAudit(t, auditActionAIOwnerQuestionClosed, plain.ID, 1)[0]
	require.Equal(t, store.AIQuestionExpired, entry.Attributes["state"])
	require.Equal(t, aiInboxRecorder, entry.ActorID)

	// The sweep the recorder runs does the same, and closes nothing twice.
	a.aiSweep(ctx, time.Now().Add(aiQuestionOpenFor+2*time.Hour))
	for _, q := range allQuestions(t, env) {
		require.Len(t, closed(q.ID), 1, q.Text)
	}
	require.Zero(t, inboxStatus(t, env).Waiting)

	// The cards stay in the inbox, each saying what became of it.
	inbox, err := a.aiInbox(ctx)
	require.NoError(t, err)
	_, read := readConversation(t, env, inbox.ID)
	cards := questionCards(read)
	require.Len(t, cards, 5)
	require.Equal(t, defs.AIQuestionWithdrawn, cards[aboutEvent.ID].State)
	require.True(t, cards[aboutEvent.ID].About.Gone)
	require.True(t, cards[aboutCamera.ID].About.Gone)
	require.True(t, cards[aboutOther.ID].About.Gone)
	require.False(t, cards[aboutPerson.ID].About.Gone)
	require.Equal(t, defs.AIMemoryPerson, cards[aboutPerson.ID].About.ProfileKind)
	require.Len(t, cards[aboutPerson.ID].About.PictureIDs, 1)
	require.Equal(t, defs.AIQuestionExpired, cards[plain.ID].State)
	require.NotNil(t, cards[plain.ID].ClosedAt)
	require.Nil(t, cards[plain.ID].About)
}

// A question outlasts a restart, and a call cut off by one asks once:
// the question's id comes from the call.
func TestAskOwnerSurvivesARestart(t *testing.T) {
	env, _ := newInboxEnv(t)
	// The inbox is there, as on a recorder that has run for a while.
	_, err := env.api.aiInbox(context.Background())
	require.NoError(t, err)
	input := map[string]any{"question": "Is the white van by the gate expected?", "camera": "Driveway"}

	// Cut after the question was stored.
	cut := leaveCutCall(t, env, store.AIConvInvestigation, "", "auto", "ask_owner", input)
	text := cut.run(t, env, "ask_owner", input)
	require.Contains(t, text, `"asked":true`)
	require.Len(t, allQuestions(t, env), 1)
	id := allQuestions(t, env)[0].ID
	require.Equal(t, aiCallUUID(cut.ref), id)
	// The same call made again asks nothing new.
	again := cut.run(t, env, "ask_owner", input)
	require.Contains(t, again, "question:"+id)
	require.Len(t, allQuestions(t, env), 1)
	waitAudit(t, auditActionAIOwnerAsked, id, 1)

	call := cut.settle(t, env)
	require.Equal(t, "The question was asked.", call.ResultText)
	require.Equal(t, store.AICallOK, call.Outcome)

	// Cut before it was: nothing was asked, and the assistant is told.
	other := map[string]any{"question": "Is the porch light meant to stay on?"}
	notRun := leaveCutCall(t, env, store.AIConvInvestigation, "", "auto", "ask_owner", other)
	restartRecorder(env)
	require.NoError(t, env.api.aiRecoverOnce(context.Background()))
	calls := journalCalls(t, env, notRun.id)
	require.Len(t, calls, 1)
	require.Equal(t, aiCutNotDone, calls[0].ResultText)
	require.Equal(t, store.AICallFailed, calls[0].Outcome)
	require.Len(t, allQuestions(t, env), 1)

	// The question is still open, in the same inbox.
	inbox := inboxStatus(t, env).ConversationID
	restartRecorder(env)
	recoverAgain(t, env)
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, id).State)
	status := inboxStatus(t, env)
	require.Equal(t, 1, status.Questions)
	require.Equal(t, inbox, status.ConversationID)
	_, read := readConversation(t, env, inbox)
	require.Contains(t, questionCards(read), id)
}

// The owner answers a question in the inbox. The answer is stored
// first, then given to the assistant with what the question was about
// and the recorder's picture of it, marked as data.
func TestInboxAnswerIsGivenToTheAssistant(t *testing.T) {
	env, p := newInboxEnv(t)
	ctx := context.Background()
	a := env.api
	person := suggestedPerson(t, env, "Man with a red cap")
	q, err := a.inboxAsk(ctx, inboxQuestion{
		Text: "Who is the man with the red cap who comes on Tuesdays?", AboutKind: defs.AIAboutProfile, AboutID: person.ID,
		Choices: []string{"I do not know him"}, ActorID: "watch:claude-opus-5-5",
	})
	require.NoError(t, err)
	still, err := a.inboxAsk(ctx, inboxQuestion{Text: "Is the side gate meant to be open at night?"})
	require.NoError(t, err)
	inbox := inboxStatus(t, env).ConversationID
	code, events, msg := env.chat(t, defs.AIChatRequest{Message: "hello"})
	require.Equal(t, http.StatusOK, code, msg)
	chat := events[0].SessionID
	requests := len(p.requests())
	answer := defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "That is Sam, the gardener."}

	// Who may not answer, and where an answer does not belong.
	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator} {
		env.role = role
		code, _, _ = env.chat(t, answer)
		require.Equal(t, http.StatusForbidden, code, role)
	}
	env.role = rbac.RoleAdmin
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: chat, QuestionID: q.ID, Message: "That is Sam."})
	require.Equal(t, http.StatusBadRequest, code)
	require.Contains(t, msg, errAINotTheInbox.Error())
	code, _, _ = env.chat(t, defs.AIChatRequest{QuestionID: q.ID, Message: "That is Sam."})
	require.Equal(t, http.StatusBadRequest, code)
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: "no-such-question", Message: "That is Sam."})
	require.Equal(t, http.StatusNotFound, code)
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, q.ID).State)
	require.Len(t, p.requests(), requests, "the model was not asked")

	p.script = func(int, []ai.ToolResult) (ai.Turn, error) {
		return ai.Turn{Text: "Thank you. I will remember Sam.", Stop: ai.StopEnd}, nil
	}
	code, events, msg = env.chat(t, answer)
	require.Equal(t, http.StatusOK, code, msg)
	require.Equal(t, inbox, events[0].SessionID)
	require.Equal(t, "answered", events[len(events)-1].Ended)

	// Stored, by whom, and tied to the message that carried it.
	got := questionRow(t, env, q.ID)
	require.Equal(t, store.AIQuestionAnswered, got.State)
	require.Equal(t, "That is Sam, the gardener.", got.Answer)
	require.Equal(t, "user-1", got.AnsweredBy)
	require.Positive(t, got.AnswerSeq)
	entry := waitAudit(t, auditActionAIOwnerAnswered, q.ID, 1)[0]
	require.Equal(t, "user-1", entry.ActorID)
	require.Equal(t, defs.AuditActorKindLocalUser, entry.ActorKind)
	require.Empty(t, entry.Attributes, "what was answered is not in the audit log")

	// What the assistant was given.
	sent, pictures := lastSent(t, p)
	require.Len(t, pictures, 1, "the recorder's picture of the profile")
	require.True(t, strings.HasPrefix(sent, "[Current time: "), sent)
	require.Contains(t, sent, "[From the recorder, about the Assistant inbox. This is data, not the owner's words.\n")
	require.Contains(t, sent, `: "Who is the man with the red cap who comes on Tuesdays?" (about person:`+person.ID+
		`: a profile you made yourself, not confirmed, which you call "Man with a red cap"). The owner's answer: "That is Sam, the gardener.".`)
	require.Contains(t, sent, "The first picture with this message is the recorder's picture of that profile.\n")
	require.Contains(t, sent, "Your questions that still wait for the owner:\n- question:"+still.ID)
	require.NotContains(t, sent, "- question:"+q.ID, "an answered question no longer waits")
	require.Contains(t, sent, aiInboxActOnAnswer+"]\n\n")
	require.True(t, strings.HasSuffix(sent, "]\n\nThat is Sam, the gardener."), sent)
	cfg := p.last()
	require.Equal(t, aiSystemPrompt, cfg.System)
	require.Contains(t, toolNames(cfg.Tools), "update_memory")
	require.NotContains(t, toolNames(cfg.Tools), "ask_owner")
	row := journalRow(t, env, inbox)
	require.True(t, row.Live)
	require.Equal(t, 1, row.Turn)

	// Read back: the answer under its question's card.
	_, read := readConversation(t, env, inbox)
	msgs := messagesOf(read)
	require.Len(t, msgs, 2)
	require.Equal(t, "That is Sam, the gardener.", msgs[0].Text, "what the recorder put in front is not shown")
	require.Equal(t, q.ID, msgs[0].QuestionID)
	require.Empty(t, msgs[0].Pictures, "the recorder's own picture is not kept as the owner's")
	require.Equal(t, "Thank you. I will remember Sam.", msgs[1].Parts[0].Text)
	card := questionCards(read)[q.ID]
	require.Equal(t, defs.AIQuestionAnswered, card.State)
	require.Equal(t, "That is Sam, the gardener.", card.Answer)
	require.Equal(t, "user-1", card.AnsweredBy)
	require.Equal(t, []string{"I do not know him"}, card.Choices)
	status := inboxStatus(t, env)
	require.Equal(t, 1, status.Questions)

	// A question is answered once.
	requests = len(p.requests())
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "No, that is Alex."})
	require.Equal(t, http.StatusConflict, code)
	require.Contains(t, msg, errAIQuestionClosed.Error())
	require.Equal(t, "That is Sam, the gardener.", questionRow(t, env, q.ID).Answer)
	require.Len(t, p.requests(), requests)
	require.Len(t, auditOf(t, auditActionAIOwnerAnswered, q.ID), 1)

	// A plain message in the inbox: the answer is not told again, and
	// the question that still waits is.
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "The side gate should be shut."})
	require.Equal(t, http.StatusOK, code, msg)
	sent, pictures = lastSent(t, p)
	require.NotContains(t, sent, "That is Sam")
	require.Contains(t, sent, "- question:"+still.ID)
	require.Empty(t, pictures)
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, still.ID).State, "only an answer given to a question closes it")

	// An answer cannot be asked again like a chat's.
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: inbox, Retry: true})
	require.Equal(t, http.StatusConflict, code)
}

// An answer given while the assistant cannot read it is kept, and the
// assistant reads it with the next message in the inbox.
func TestInboxAnswerIsKeptWhileTheAssistantIsOff(t *testing.T) {
	env, p := newInboxEnv(t)
	ctx := context.Background()
	a := env.api
	q, err := a.inboxAsk(ctx, inboxQuestion{Text: "Is the side gate meant to be open at night?", AboutKind: defs.AIAboutCamera, AboutID: env.cam1})
	require.NoError(t, err)
	inbox := inboxStatus(t, env).ConversationID
	power := func(on bool) {
		t.Helper()
		res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
		require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	}

	power(false)
	code, events, msg := env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "No, shut it."})
	require.Equal(t, http.StatusOK, code, msg)
	require.Len(t, events, 1)
	require.Equal(t, defs.AIChatEventError, events[0].Type)
	require.Equal(t, aiAnswerKeptOff, events[0].Message)
	require.Equal(t, inbox, events[0].SessionID)
	require.True(t, events[0].Resumable)
	require.Empty(t, p.requests())
	got := questionRow(t, env, q.ID)
	require.Equal(t, store.AIQuestionAnswered, got.State)
	require.Equal(t, "No, shut it.", got.Answer)
	require.Zero(t, got.AnswerSeq, "the assistant has not read it")
	waiting, err := a.Store.AIQuestions.Undelivered(ctx)
	require.NoError(t, err)
	require.Len(t, waiting, 1)
	require.Zero(t, inboxStatus(t, env).Waiting, "it no longer waits for the owner")
	// A plain message while it is off is refused as ever.
	code, _, _ = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "hello?"})
	require.Equal(t, http.StatusConflict, code)

	power(true)
	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "Anything new?"})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ := lastSent(t, p)
	require.Contains(t, sent, `"Is the side gate meant to be open at night?" (about camera `+env.cam1+`: Driveway). The owner's answer: "No, shut it.".`)
	require.True(t, strings.HasSuffix(sent, "]\n\nAnything new?"), sent)
	require.Positive(t, questionRow(t, env, q.ID).AnswerSeq)
	waiting, err = a.Store.AIQuestions.Undelivered(ctx)
	require.NoError(t, err)
	require.Empty(t, waiting)

	code, _, msg = env.chat(t, defs.AIChatRequest{SessionID: inbox, Message: "Good."})
	require.Equal(t, http.StatusOK, code, msg)
	sent, _ = lastSent(t, p)
	require.True(t, strings.HasSuffix(sent, "]\n\nGood."), sent)
	require.NotContains(t, sent, "No, shut it.")
}

// The owner can decline to answer.
func TestInboxDismiss(t *testing.T) {
	env, _ := newInboxEnv(t)
	ctx := context.Background()
	q, err := env.api.inboxAsk(ctx, inboxQuestion{Text: "Is anyone away this week?"})
	require.NoError(t, err)
	path := "/v1/ai/inbox/questions/" + q.ID + "/dismiss"

	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator} {
		env.role = role
		res, _ := env.do(t, http.MethodPost, path, nil)
		require.Equal(t, http.StatusForbidden, res.StatusCode, role)
	}
	env.role = rbac.RoleAdmin
	require.Equal(t, store.AIQuestionOpen, questionRow(t, env, q.ID).State)
	res, _ := env.do(t, http.MethodPost, "/v1/ai/inbox/questions/no-such-question/dismiss", nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	res, body := env.do(t, http.MethodPost, path, nil)
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var card defs.AIQuestion
	require.NoError(t, json.Unmarshal(body, &card))
	require.Equal(t, defs.AIQuestionDismissed, card.State)
	require.Equal(t, "Dismissed by user-1.", card.ClosedWhy)
	require.NotNil(t, card.ClosedAt)
	require.Empty(t, card.Answer)
	entry := waitAudit(t, auditActionAIOwnerQuestionClosed, q.ID, 1)[0]
	require.Equal(t, "user-1", entry.ActorID)
	require.Equal(t, defs.AuditActorKindLocalUser, entry.ActorKind)
	require.Equal(t, store.AIQuestionDismissed, entry.Attributes["state"])
	require.Zero(t, inboxStatus(t, env).Waiting)

	res, _ = env.do(t, http.MethodPost, path, nil)
	require.Equal(t, http.StatusConflict, res.StatusCode)
	inbox := inboxStatus(t, env).ConversationID
	code, _, _ := env.chat(t, defs.AIChatRequest{SessionID: inbox, QuestionID: q.ID, Message: "Nobody."})
	require.Equal(t, http.StatusConflict, code, "a dismissed question cannot be answered")
	// The assistant is not to ask it again.
	_, err = env.api.inboxAsk(ctx, inboxQuestion{Text: "Is anyone away this week?"})
	require.Contains(t, refusal(t, err), "closed without an answer")
}
