// An automatic investigation and a stop of the recorder: what is
// continued, what is only finished, what is started afresh, and what
// is closed because nobody took it up.
//
// A stop is made by writing the rows it leaves: an incident still
// "investigating", its case, and the investigation's conversation in
// the journal, in the middle of a turn or just after the model's last
// reply. The recorder is then "started": nothing is in memory and
// recovery has not run.
package api //nolint:revive

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

// leftInvestigation is an investigation as a stop of the recorder left
// it.
type leftInvestigation struct {
	env                         *autoEnv
	caseID, incidentID, eventID string
	convID                      string
	brief                       string
}

// leaveInvestigation stores a case auto investigations opened a minute
// ago for one incident that is still "investigating", and the
// investigation's conversation with its brief sent and nothing
// answered yet. model is the model the conversation is stored with;
// empty means the one an investigation uses now.
func (e *autoEnv) leaveInvestigation(t *testing.T, model string) *leftInvestigation {
	t.Helper()
	ctx := context.Background()
	a := e.api
	_, assistant, err := a.aiAssistantSettings(ctx)
	require.NoError(t, err)
	settings := aiSettingsFor(aiPurposeInvestigation, assistant)
	conn, err := a.aiConnectionFor(ctx, settings.ConnectionID)
	require.NoError(t, err)
	if model == "" {
		model = settings.Model
	}
	l := &leftInvestigation{
		env: e, incidentID: "inc-" + uuid.NewString(), eventID: "ev-" + uuid.NewString(), convID: uuid.NewString(),
		brief: "[Written by the recorder's auto investigations, not by a person.]\n\nAn incident passed triage and this investigation was opened for it.",
	}
	at := e.clock.Now().Add(-time.Minute).UTC()
	require.NoError(t, a.Store.Events.Insert(ctx, &store.Event{
		ID: l.eventID, CameraID: e.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
		PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
	ws, we := at.Add(-caseEventWindowBefore), at.Add(caseEventWindowAfter)
	d, err := a.createCase(ctx, defs.CaseCreate{Title: "Person at Driveway", WindowStart: &ws, WindowEnd: &we},
		autoCaseCaller(model, l.incidentID),
		caseCreateOpts{Origin: defs.CaseOriginAuto, Review: defs.CaseReviewNeeded, Score: 90, Category: "person"})
	require.NoError(t, err)
	l.caseID = d.ID
	ninety := 90
	require.NoError(t, a.Store.AIIncidents.Insert(ctx, &store.AIIncident{
		ID: l.incidentID, State: store.AIIncidentInvestigating, Score: &ninety, Category: "person",
		Reason: "Someone forcing the gate.", TriageModel: model, EventIDs: []string{l.eventID}, CameraIDs: []string{e.cam1},
		CaseID: l.caseID, StartedAt: at, EndedAt: at, CreatedAt: at,
	}))
	created := time.Now().Add(-time.Minute).UTC()
	require.NoError(t, a.Store.AIConversations.Insert(ctx, &store.AIConversation{
		ID: l.convID, Kind: store.AIConvInvestigation, State: store.AIConvIdle, Task: aiTaskInvestigation,
		UserID: autoOnBehalfOf, Role: string(aiServiceRole), ConnectionID: conn.ID, Model: model, Effort: settings.Effort,
		CaseID: l.caseID, JobKey: l.caseID, CorrelationID: l.incidentID, Subjects: l.incidentID, ActorName: autoActorName,
		CreatedAt: created, UpdatedAt: created,
	}))
	_, _, err = a.Store.AIConversations.AppendUser(ctx, l.convID, "[Current time: then.]\n\n", l.brief, 0)
	require.NoError(t, err)
	require.NoError(t, a.saveCaseQuestion(ctx, l.caseID, autoActorName, l.brief))
	// The recorder "starts": nothing in memory, recovery not run.
	restartRecorder(e.caseTestEnv)
	return l
}

// another stores a second unfinished incident of the same case, created
// before the first one, so it is the first to come back after the
// stop. briefed says whether the stored conversation's turn was about
// it too; otherwise it was waiting for that turn to end.
func (l *leftInvestigation) another(t *testing.T, briefed bool) string {
	t.Helper()
	ctx := context.Background()
	a := l.env.api
	id, eventID := "inc-"+uuid.NewString(), "ev-"+uuid.NewString()
	at := l.env.clock.Now().Add(-2 * time.Minute).UTC()
	require.NoError(t, a.Store.Events.Insert(ctx, &store.Event{
		ID: eventID, CameraID: l.env.cam1, TypeID: "person", Source: "onvif", OccurredAt: at, ReceivedAt: at,
		PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
	eighty := 80
	require.NoError(t, a.Store.AIIncidents.Insert(ctx, &store.AIIncident{
		ID: id, State: store.AIIncidentInvestigating, Score: &eighty, Category: "person",
		Reason: "Someone at the gate.", TriageModel: journalRow(t, l.env.caseTestEnv, l.convID).Model,
		EventIDs: []string{eventID}, CameraIDs: []string{l.env.cam1},
		CaseID: l.caseID, StartedAt: at, EndedAt: at, CreatedAt: at,
	}))
	if briefed {
		require.NoError(t, a.Store.WithTx(ctx, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `UPDATE ai_conversations SET subjects = subjects || ',' || ? WHERE id = ?`, id, l.convID)
			return err
		}))
	}
	return id
}

// leftCall is one tool call of a reply the model gave before the stop.
type leftCall struct {
	name  string
	input map[string]any
	acts  bool
	// how is how far the call got: "asked", "started", or "finished"
	// with the result and summary given.
	how, result, summary string
}

// reply stores a reply of the model with its tool calls, as far as
// each got, and returns the calls' places in the journal.
func (l *leftInvestigation) reply(t *testing.T, text string, calls ...leftCall) []aiCallRef {
	t.Helper()
	ctx := context.Background()
	repo := l.env.api.Store.AIConversations
	rows := make([]store.AIToolCall, 0, len(calls))
	for i, c := range calls {
		rows = append(rows, store.AIToolCall{
			CallID: "left-" + uuid.NewString()[:8] + "-" + string(rune('a'+i)), Name: c.name,
			InputJSON: string(toolInput(c.input)), Acts: c.acts,
		})
	}
	seq, err := repo.AppendReply(ctx, l.convID, text, "", rows, 100, 20, "")
	require.NoError(t, err)
	refs := make([]aiCallRef, 0, len(calls))
	for i, c := range calls {
		refs = append(refs, aiCallRef{ConvID: l.convID, Seq: seq, Position: i})
		if c.how == "asked" {
			continue
		}
		require.NoError(t, repo.StartCall(ctx, l.convID, seq, i, time.Now()))
		if c.how == "finished" {
			require.NoError(t, repo.FinishCall(ctx, l.convID, seq, i, store.AICallOK, c.result, c.summary, 0, time.Now()))
		}
	}
	return refs
}

// finished stores the model's last reply: the turn had ended when the
// recorder stopped, and nothing after it was done.
func (l *leftInvestigation) finished(t *testing.T, text string) {
	t.Helper()
	_, err := l.env.api.Store.AIConversations.AppendReply(context.Background(), l.convID, text, "", nil, 100, 20, store.AITurnAnswered)
	require.NoError(t, err)
	require.Equal(t, store.AIConvRunning, journalRow(t, l.env.caseTestEnv, l.convID).State)
}

// runTool runs a tool as the stopped turn did, for the call at ref.
func (l *leftInvestigation) runTool(t *testing.T, ref aiCallRef, name string, input map[string]any) {
	t.Helper()
	ctx := context.Background()
	row := journalRow(t, l.env.caseTestEnv, l.convID)
	_, _, err := aiToolNamed(name).run(context.WithValue(ctx, aiCallKey{}, ref), l.env.api.aiToolboxOf(row), toolInput(input))
	require.NoError(t, err)
}

func (l *leftInvestigation) incident(t *testing.T) *store.AIIncident {
	t.Helper()
	in, err := l.env.api.Store.AIIncidents.Get(context.Background(), l.incidentID)
	require.NoError(t, err)
	return in
}

// answers returns the assistant's saved turns of the case.
func (l *leftInvestigation) answers(t *testing.T) []defs.CaseMessage {
	t.Helper()
	var out []defs.CaseMessage
	for _, m := range l.env.messages(t, l.caseID) {
		if m.Role == caseMessageRoleAssistant {
			out = append(out, m)
		}
	}
	return out
}

// notes returns the notes in the case's folder.
func (l *leftInvestigation) notes(t *testing.T) []defs.CaseItem {
	t.Helper()
	var out []defs.CaseItem
	for _, it := range l.env.detail(t, l.caseID).Items {
		if it.Kind == defs.CaseItemNote {
			out = append(out, it)
		}
	}
	return out
}

// caseText is everything a person reads in the case: its saved
// conversation and its folder.
func (l *leftInvestigation) caseText(t *testing.T) string {
	t.Helper()
	var b strings.Builder
	for _, m := range l.env.messages(t, l.caseID) {
		b.WriteString(m.Error + "\n")
		for _, p := range m.Parts {
			b.WriteString(p.Text + "\n")
		}
	}
	for _, it := range l.env.detail(t, l.caseID).Items {
		b.WriteString(it.Text + "\n" + it.Caption + "\n")
	}
	return b.String()
}

// nothingStored waits until no conversation is left in the journal:
// an investigation's is removed last of all, after its incidents say
// how they ended.
func nothingStored(t *testing.T, env *autoEnv) {
	t.Helper()
	require.True(t, waitFor(func() bool { return len(storedIDs(t, env.caseTestEnv)) == 0 }),
		"a conversation is still stored after its investigation ended")
}

// investigationAudit is an incident's audit entries without the start
// of its triage, which is a conversation of its own.
func investigationAudit(t *testing.T, incidentID string) map[string][]defs.AuditLogEntry {
	t.Helper()
	audit := incidentAudit(t, incidentID)
	var started []defs.AuditLogEntry
	for _, e := range audit[auditActionAISessionStarted] {
		if e.Attributes["task"] == aiTaskInvestigation {
			started = append(started, e)
		}
	}
	audit[auditActionAISessionStarted] = started
	return audit
}

// noWaits makes every wait of a retry pass at once.
func noWaits(t *testing.T) {
	t.Helper()
	oldWaits, oldRetry := ai.RetryWaits, aiInvestigationRetryWait
	ai.RetryWaits, aiInvestigationRetryWait = []time.Duration{0, 0, 0}, 0
	t.Cleanup(func() { ai.RetryWaits, aiInvestigationRetryWait = oldWaits, oldRetry })
}

// The pipeline settles what the last run left before it looks at its
// own leftovers, whether or not anything else has asked for it.
func TestAutoStartRunsRecoveryFirst(t *testing.T) {
	env := newAutoEnv(t)
	restartRecorder(env.caseTestEnv)
	h := env.api.aiHarness()
	h.recoverMu.Lock()
	require.False(t, h.recovered)
	h.recoverMu.Unlock()
	env.enable(t, nil)
	env.run(t)
	h.recoverMu.Lock()
	defer h.recoverMu.Unlock()
	require.True(t, h.recovered, "the pipeline started without settling what the last run left")
}

// An investigation the recorder stopped in the middle of its turn goes
// on in the same conversation: the model is given what it had done and
// continues, nothing is added twice, and the case gets one answer with
// the steps from before and after.
func TestAutoInvestigationCutMidTurnContinues(t *testing.T) {
	env := newAutoEnv(t)
	left := env.leaveInvestigation(t, "")
	note := map[string]any{"text": "The gate was open at 14:02."}
	refs := left.reply(t, "Looking.",
		leftCall{name: "get_case", how: "finished", result: `{"title":"Person at Driveway"}`, summary: "Read the investigation: 0 items"},
		// Added, and the recorder stopped before the result was recorded.
		leftCall{name: "add_note", input: note, acts: true, how: "started"},
		leftCall{name: "list_cameras", how: "asked"},
	)
	left.runTool(t, refs[1], "add_note", note)
	require.Len(t, left.notes(t), 1)

	env.model.investigate = func(_, step int, _ []ai.ToolResult) ai.Turn {
		if step == 0 {
			return ai.Turn{Text: "Writing it up.", Stop: ai.StopToolUse, ToolCalls: []ai.ToolCall{
				{ID: "after-1", Name: "set_summary", Input: toolInput(map[string]any{"text": "Someone opened the gate."})},
			}}
		}
		return ai.Turn{Text: "The gate was opened; I noted it and wrote the summary.", Stop: ai.StopEnd}
	}
	env.enable(t, nil)
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
	require.Equal(t, "Took up its investigation again after a stop.", in.Outcome)
	require.Equal(t, left.caseID, in.CaseID)

	// The same conversation went on: it was built from the journal and
	// was sent no new message.
	env.model.mu.Lock()
	require.Equal(t, []int{0}, env.model.continued)
	require.Equal(t, []string{""}, env.model.briefs, "no fresh brief was sent")
	h := env.model.invConfigs[0].History
	env.model.mu.Unlock()
	require.Len(t, h, 3)
	require.Equal(t, ai.RoleUser, h[0].Role)
	require.True(t, strings.HasSuffix(h[0].Text, left.brief))
	require.Len(t, h[1].ToolCalls, 3)
	require.Len(t, h[2].Results, 3, "every call has its result")
	require.False(t, h[2].Results[0].IsError)
	noteID := left.notes(t)[0].ID
	require.Equal(t, "Done: added to the investigation as item "+noteID+".", h[2].Results[1].Text)
	require.False(t, h[2].Results[1].IsError)
	require.Equal(t, aiCutNotRun, h[2].Results[2].Text)

	audit := incidentAudit(t, left.incidentID)
	require.Empty(t, audit[auditActionAISessionStarted], "no second conversation was opened")
	resumed := audit[auditActionAISessionResumed]
	require.Len(t, resumed, 1)
	require.Equal(t, left.convID, resumed[0].ResourceID)
	require.Equal(t, "restart", resumed[0].Attributes["reason"])
	require.Equal(t, left.incidentID, resumed[0].Attributes["incident"])
	require.Len(t, audit[auditActionAISessionInterrupted], 1)
	ended := audit[auditActionAISessionEnded]
	require.Len(t, ended, 1)
	require.Equal(t, "done", ended[0].Attributes["reason"])
	journalGone(t, env.caseTestEnv, left.convID)

	// The case: the brief once, one answer, one note.
	msgs := env.messages(t, left.caseID)
	require.Len(t, msgs, 2, "the brief is not saved a second time")
	answer := msgs[1]
	require.Equal(t, aiTurnMessageID(left.convID, 1), answer.ID)
	require.Empty(t, answer.Error)
	var texts, chips []string
	for _, p := range answer.Parts {
		if p.Tool != nil {
			chips = append(chips, p.Tool.Name)
			require.Equal(t, "finished", p.Tool.State)
		} else {
			texts = append(texts, p.Text)
		}
	}
	require.Equal(t, []string{"get_case", "add_note", "list_cameras", "set_summary"}, chips, "the steps from before the stop and after it")
	require.Equal(t, []string{"Looking.", "Writing it up.", "The gate was opened; I noted it and wrote the summary."}, texts)
	require.Len(t, left.notes(t), 1, "the note was not added a second time")
	require.Equal(t, "Someone opened the gate.", env.detail(t, left.caseID).Summary)
	require.Len(t, env.outbox(t), 1)
	require.NotContains(t, left.caseText(t), "stopped early")

	// Nothing is left for the pass that closes what nobody took up.
	env.api.autoUpkeepPass(context.Background(), time.Now().Add(time.Hour), &autoUpkeep{lastExpiry: time.Now().Add(time.Hour), lastPrune: time.Now().Add(time.Hour)})
	require.Len(t, env.messages(t, left.caseID), 2)
}

// When the model had finished before the stop, no model is called:
// only what follows the turn is done, and the owner is not notified a
// second time.
func TestAutoInvestigationFinishedBeforeTheStopIsOnlyWrappedUp(t *testing.T) {
	for _, notified := range []bool{false, true} {
		name := "nobody was told yet"
		if notified {
			name = "the notification was already queued"
		}
		t.Run(name, func(t *testing.T) {
			env := newAutoEnv(t)
			ctx := context.Background()
			left := env.leaveInvestigation(t, "")
			left.reply(t, "Looking.", leftCall{
				name: "set_summary", input: map[string]any{"text": "A delivery."}, acts: true,
				how: "finished", result: "The summary of the investigation was replaced.", summary: "Wrote the summary",
			})
			left.finished(t, "It was a delivery.")
			if notified {
				queued, err := env.api.NotifDispatcher.NotifyCase(ctx, notifications.CaseNotice{
					CaseID: left.caseID, Title: "Person at Driveway", Score: 90, Severity: "high",
				})
				require.NoError(t, err)
				require.Equal(t, 1, queued)
			}

			env.enable(t, nil)
			in := env.settled(t, 1)[0]
			require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
			require.Equal(t, "Took up its investigation again after a stop.", in.Outcome)
			_, investigated, _, _ := env.model.counts()
			require.Zero(t, investigated, "a model was called for an investigation that had finished")
			env.model.mu.Lock()
			require.Zero(t, env.model.calls)
			env.model.mu.Unlock()

			answers := left.answers(t)
			require.Len(t, answers, 1)
			require.Equal(t, aiTurnMessageID(left.convID, 1), answers[0].ID)
			require.Equal(t, store.AITurnAnswered, answers[0].Ended)
			require.Empty(t, answers[0].Error)
			require.Equal(t, "It was a delivery.", answers[0].Parts[len(answers[0].Parts)-1].Text)
			require.Empty(t, left.notes(t), "an investigation that finished gets no note that it stopped early")
			require.Len(t, env.outbox(t), 1, "one notification for the case, however often its end is written")

			journalGone(t, env.caseTestEnv, left.convID)
			require.Equal(t, "done", endedReason(t, left.convID))
			audit := incidentAudit(t, left.incidentID)
			require.Empty(t, audit[auditActionAISessionStarted])
			require.Empty(t, audit[auditActionAISessionResumed])
		})
	}
}

// A conversation that can no longer be used (the model changed, or it
// is older than the window) is ended, and a fresh turn is told what
// the earlier one did, so it does not do it again.
func TestAutoInvestigationThatCannotBeContinuedStartsAfresh(t *testing.T) {
	for _, why := range []string{"another model", "too old"} {
		t.Run(why, func(t *testing.T) {
			env := newAutoEnv(t)
			ctx := context.Background()
			model := ""
			if why == "another model" {
				model = "an-earlier-model"
			}
			left := env.leaveInvestigation(t, model)
			left.reply(t, "Warning them off.",
				leftCall{name: "add_note", input: map[string]any{"text": "x"}, acts: true, how: "finished", result: "Added a note.", summary: "Added a note"},
				leftCall{name: "speak", input: map[string]any{"camera": env.cam1, "text": "You are on camera."}, acts: true, how: "started"},
				leftCall{name: "list_cameras", how: "finished", result: "[]", summary: "Listed 3 cameras"},
				leftCall{name: "sound_siren", input: map[string]any{"camera": env.cam1}, acts: true, how: "asked"},
			)
			if why == "too old" {
				// Settled by recovery, then left alone for too long.
				require.NoError(t, env.api.aiRecoverOnce(ctx))
				setQuiet(t, env.caseTestEnv, left.convID, aiResumeWindow+time.Minute)
			}

			env.enable(t, nil)
			in := env.settled(t, 1)[0]
			require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
			require.Equal(t, "Took up its investigation again after a stop.", in.Outcome)

			env.model.mu.Lock()
			require.Empty(t, env.model.continued)
			require.Len(t, env.model.briefs, 1)
			brief := env.model.briefs[0]
			require.Empty(t, env.model.invConfigs[0].History, "the fresh turn starts a new conversation")
			env.model.mu.Unlock()
			require.Contains(t, brief, "the investigation is taken up again")
			require.Contains(t, brief, "An earlier run of this investigation was cut off. Before that it did the following. "+
				"Do not repeat any of it because of the cut; look first.")
			require.Regexp(t, regexp.MustCompile(`\n- \d\d:\d\d:\d\d Added a note - done\n`), brief)
			require.Regexp(t, regexp.MustCompile(`\n- \d\d:\d\d:\d\d speak - may or may not have happened$`), brief)
			require.NotContains(t, brief, "list_cameras", "a call that only read is not listed")
			require.NotContains(t, brief, "sound_siren", "a call that never ran is not listed")
			require.NotContains(t, brief, "Listed 3 cameras")

			// The stale conversation is gone and a new one did the work.
			journalGone(t, env.caseTestEnv, left.convID)
			require.Equal(t, "superseded", endedReason(t, left.convID))
			audit := incidentAudit(t, left.incidentID)
			require.Len(t, audit[auditActionAISessionStarted], 1)
			require.NotEqual(t, left.convID, audit[auditActionAISessionStarted][0].ResourceID)
			require.Empty(t, audit[auditActionAISessionResumed])
			nothingStored(t, env)

			// The case: both briefs, one answer, and never the line of an
			// investigation nobody took up, also not later.
			require.Len(t, env.messages(t, left.caseID), 3)
			require.Len(t, left.answers(t), 1)
			far := time.Now().Add(2 * time.Hour)
			env.api.autoUpkeepPass(ctx, far, &autoUpkeep{lastExpiry: far, lastPrune: far})
			require.NotContains(t, left.caseText(t), "not taken up again")
			require.Len(t, left.answers(t), 1)
			require.Len(t, env.outbox(t), 1)
		})
	}
}

// A provider that fails for a moment: the investigation waits and goes
// on once in the same conversation. A second failure stops it early. A
// turn that ran out of time is never continued, and neither is one
// with too little of its time left.
func TestAutoInvestigationAndAProviderThatFails(t *testing.T) {
	overloaded := ai.Temporary(errors.New("the provider is overloaded"))
	start := func(t *testing.T, timeout time.Duration, fail func(ctx context.Context, n int64) error) (*autoEnv, *store.AIIncident) {
		t.Helper()
		noWaits(t)
		env := newAutoEnv(t)
		if timeout > 0 {
			env.p.investigationTimeout = timeout
		}
		var n atomic.Int64
		env.model.fail = func(ctx context.Context, _, _ int) error { return fail(ctx, n.Add(1)) }
		env.model.triage = func(int, string) ai.Turn { return triageReply(90, "person", "Someone forcing the gate.") }
		env.enable(t, nil)
		env.incidentWith(t, env.cam1, "person")
		return env, env.settled(t, 1)[0]
	}
	calls := func(env *autoEnv) int {
		env.model.mu.Lock()
		defer env.model.mu.Unlock()
		return env.model.calls
	}
	// One run asks the provider once and three times more.
	perRun := int64(1 + len([]time.Duration{0, 0, 0}))

	t.Run("it goes on once", func(t *testing.T) {
		env, in := start(t, 0, func(_ context.Context, n int64) error {
			if n <= perRun {
				return overloaded
			}
			return nil
		})
		require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
		require.Equal(t, "Opened an investigation.", in.Outcome)
		require.Equal(t, int(perRun)+1, calls(env))
		audit := investigationAudit(t, in.ID)
		started := audit[auditActionAISessionStarted]
		require.Len(t, started, 1)
		resumed := audit[auditActionAISessionResumed]
		require.Len(t, resumed, 1)
		require.Equal(t, started[0].ResourceID, resumed[0].ResourceID, "the same conversation")
		require.Equal(t, "retry", resumed[0].Attributes["reason"])
		env.model.mu.Lock()
		require.Len(t, env.model.continued, 1)
		h := env.model.invConfigs[env.model.continued[0]].History
		env.model.mu.Unlock()
		require.Len(t, h, 1, "the brief, and nothing answered yet")
		require.Contains(t, h[0].Text, "An incident passed triage")

		msgs := env.messages(t, in.CaseID)
		require.Len(t, msgs, 2)
		require.Equal(t, aiTurnMessageID(started[0].ResourceID, 1), msgs[1].ID)
		require.Empty(t, msgs[1].Error)
		require.Equal(t, "Looked; nothing to add.", msgs[1].Parts[len(msgs[1].Parts)-1].Text)
		for _, it := range env.detail(t, in.CaseID).Items {
			require.NotEqual(t, defs.CaseItemNote, it.Kind)
		}
		nothingStored(t, env)
		require.Equal(t, "done", endedReason(t, started[0].ResourceID))
		require.Len(t, env.outbox(t), 1)
	})

	t.Run("a second failure stops it early", func(t *testing.T) {
		env, in := start(t, 0, func(context.Context, int64) error { return overloaded })
		require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
		require.Equal(t, "Opened an investigation. The investigation stopped early. It failed: the provider is overloaded.", in.Outcome)
		require.Equal(t, 2*int(perRun), calls(env), "two runs and no third")
		audit := investigationAudit(t, in.ID)
		require.Len(t, audit[auditActionAISessionStarted], 1)
		require.Len(t, audit[auditActionAISessionResumed], 1)
		id := audit[auditActionAISessionStarted][0].ResourceID
		nothingStored(t, env)
		require.Equal(t, "error", endedReason(t, id))

		d := env.detail(t, in.CaseID)
		var notes []defs.CaseItem
		for _, it := range d.Items {
			if it.Kind == defs.CaseItemNote {
				notes = append(notes, it)
			}
		}
		require.Len(t, notes, 1)
		require.Equal(t, autoStoppedEarlyID(id), notes[0].ID)
		require.Contains(t, notes[0].Text, "The automatic investigation stopped early. It failed: the provider is overloaded.")
		msgs := env.messages(t, in.CaseID)
		require.Len(t, msgs, 2)
		require.NotEmpty(t, msgs[1].Error)
		require.Len(t, env.outbox(t), 1, "the owner still hears of the case")
	})

	t.Run("a timeout is not continued", func(t *testing.T) {
		env, in := start(t, 150*time.Millisecond, func(ctx context.Context, _ int64) error {
			<-ctx.Done()
			return ctx.Err()
		})
		require.Equal(t, "Opened an investigation. The investigation stopped early. "+aiStoppedTooLong, in.Outcome)
		require.Equal(t, 1, calls(env))
		audit := investigationAudit(t, in.ID)
		require.Len(t, audit[auditActionAISessionStarted], 1)
		require.Empty(t, audit[auditActionAISessionResumed])
		nothingStored(t, env)
	})

	t.Run("with under a minute left it is not continued", func(t *testing.T) {
		env, in := start(t, 30*time.Second, func(context.Context, int64) error { return overloaded })
		require.Equal(t, "Opened an investigation. The investigation stopped early. It failed: the provider is overloaded.", in.Outcome)
		require.Equal(t, int(perRun), calls(env), "one run")
		audit := investigationAudit(t, in.ID)
		require.Len(t, audit[auditActionAISessionStarted], 1)
		require.Empty(t, audit[auditActionAISessionResumed])
		nothingStored(t, env)
		require.Equal(t, "error", endedReason(t, audit[auditActionAISessionStarted][0].ResourceID))
	})
}

// An investigation the recorder stopped in the middle of that nobody
// takes up is closed without a model once the window has passed: the
// case gets the answer as far as it went, with a line saying so, and
// one note. While the worker runs and an incident of the case is still
// waiting, nothing is written.
func TestAutoInvestigationNobodyTakesUpIsClosed(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	// The worker runs, and does not know the incident: it is stored
	// after the worker looked for leftovers.
	env.enable(t, nil)
	env.run(t)
	left := env.leaveInvestigation(t, "")
	left.reply(t, "Looking.",
		leftCall{name: "get_case", how: "finished", result: "{}", summary: "Read the investigation: 0 items"},
		leftCall{name: "speak", input: map[string]any{"camera": env.cam1, "text": "You are on camera."}, acts: true, how: "started"},
	)
	require.NoError(t, env.api.aiRecoverOnce(ctx))
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env.caseTestEnv, left.convID).State)
	pass := func() {
		now := time.Now()
		env.api.autoUpkeepPass(ctx, now, &autoUpkeep{lastExpiry: now, lastPrune: now})
	}

	// Inside the window it is left for the worker.
	pass()
	require.Empty(t, left.answers(t))
	setQuiet(t, env.caseTestEnv, left.convID, aiResumeWindow+time.Minute)

	// Past the window, with the worker running and the incident waiting:
	// the worker will reach it, so nothing is written.
	pass()
	require.Empty(t, left.answers(t))
	require.Empty(t, left.notes(t))
	require.Equal(t, store.AIIncidentInvestigating, left.incident(t).State)
	require.Equal(t, store.AIConvInterrupted, journalRow(t, env.caseTestEnv, left.convID).State)

	// The worker is switched off; the incident is still marked as being
	// investigated, and nobody will take it up.
	env.p.stop()
	env.waitStopped(t)
	_, err := env.api.Store.DB.Exec(`UPDATE ai_incidents SET state = ?, outcome = '' WHERE id = ?`, store.AIIncidentInvestigating, left.incidentID)
	require.NoError(t, err)
	row := journalRow(t, env.caseTestEnv, left.convID)
	pass()

	answers := left.answers(t)
	require.Len(t, answers, 1)
	require.Equal(t, aiTurnMessageID(left.convID, 1), answers[0].ID)
	require.Equal(t, autoNotTakenUp, answers[0].Error)
	require.Equal(t, "The recorder stopped during this investigation and it was not taken up again.", autoNotTakenUp)
	var chips []string
	for _, p := range answers[0].Parts {
		if p.Tool != nil {
			chips = append(chips, p.Tool.Name)
		}
	}
	require.Equal(t, []string{"get_case", "speak"}, chips)
	notes := left.notes(t)
	require.Len(t, notes, 1)
	require.Equal(t, autoStoppedEarlyID(left.convID), notes[0].ID)
	require.Equal(t, autoStoppedEarlyNote(autoNotTakenUp), notes[0].Text)
	in := left.incident(t)
	require.Equal(t, store.AIIncidentCaseOpened, in.State)
	require.Equal(t, "Opened an investigation. The investigation stopped early.", in.Outcome)
	require.Empty(t, env.outbox(t), "nobody finished looking, so nobody is notified")
	journalGone(t, env.caseTestEnv, left.convID)
	require.Equal(t, "abandoned", endedReason(t, left.convID))
	_, investigated, _, _ := env.model.counts()
	require.Zero(t, investigated, "no model is called to close it")

	// Written once, however often the end is written.
	pass()
	require.NoError(t, env.api.autoCloseOrphan(ctx, row, false))
	require.Len(t, left.answers(t), 1)
	require.Len(t, left.notes(t), 1)
	require.Empty(t, env.outbox(t))
}

// An investigation whose model had run out of steps before the stop,
// closed by that pass: the note says why, the answer has no error line.
func TestAutoInvestigationThatHadEndedIsClosedWithoutALine(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	left := env.leaveInvestigation(t, "")
	refs := left.reply(t, "Still looking.", leftCall{name: "list_cameras", how: "asked"})
	require.NoError(t, env.api.Store.AIConversations.CloseRound(ctx, left.convID, []store.AICallSettled{
		{Seq: refs[0].Seq, Position: 0, Outcome: store.AICallNotRun, ResultText: ai.ToolLimitNotice, Summary: "list_cameras"},
	}, store.AIConvRunning, store.AITurnSteps))
	require.NoError(t, env.api.aiRecoverOnce(ctx))
	row := journalRow(t, env.caseTestEnv, left.convID)
	require.Equal(t, store.AIConvInterrupted, row.State)
	require.Equal(t, store.AITurnSteps, row.TurnEnded)
	setQuiet(t, env.caseTestEnv, left.convID, aiResumeWindow+time.Minute)

	now := time.Now()
	env.api.autoUpkeepPass(ctx, now, &autoUpkeep{lastExpiry: now, lastPrune: now})
	answers := left.answers(t)
	require.Len(t, answers, 1)
	require.Empty(t, answers[0].Error)
	require.Equal(t, store.AITurnSteps, answers[0].Ended)
	notes := left.notes(t)
	require.Len(t, notes, 1)
	require.Equal(t, autoStoppedEarlyNote(aiStoppedTooManySteps), notes[0].Text)
	require.Equal(t, store.AIIncidentCaseOpened, left.incident(t).State)
	journalGone(t, env.caseTestEnv, left.convID)
}

// A turn that was about two incidents is theirs together after the
// stop: whichever comes back first, both are finished by the stored
// conversation and neither is investigated a second time.
func TestAutoInvestigationOfTwoIncidentsIsTakenUpOnce(t *testing.T) {
	for _, finished := range []bool{true, false} {
		name := "cut in the middle of the turn"
		if finished {
			name = "the model had finished"
		}
		t.Run(name, func(t *testing.T) {
			env := newAutoEnv(t)
			left := env.leaveInvestigation(t, "")
			other := left.another(t, true)
			left.reply(t, "Looking.", leftCall{
				name: "set_summary", input: map[string]any{"text": "A delivery."}, acts: true,
				how: "finished", result: "The summary of the investigation was replaced.", summary: "Wrote the summary",
			})
			if finished {
				left.finished(t, "It was a delivery.")
			}
			env.model.investigate = func(_, _ int, _ []ai.ToolResult) ai.Turn {
				return ai.Turn{Text: "It was a delivery.", Stop: ai.StopEnd}
			}

			env.enable(t, nil)
			for _, in := range env.settled(t, 2) {
				require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
				require.Equal(t, "Took up its investigation again after a stop.", in.Outcome, in.ID)
				require.Equal(t, left.caseID, in.CaseID)
			}
			nothingStored(t, env)

			env.model.mu.Lock()
			if finished {
				require.Zero(t, env.model.calls, "a model was called for an investigation that had finished")
			} else {
				require.Equal(t, []int{0}, env.model.continued)
				require.Equal(t, []string{""}, env.model.briefs, "no fresh brief was sent")
			}
			env.model.mu.Unlock()
			require.Len(t, left.answers(t), 1, "one answer for the one turn")
			require.Len(t, env.messages(t, left.caseID), 2, "the brief is not saved a second time")
			require.Len(t, env.outbox(t), 1)
			for _, id := range []string{left.incidentID, other} {
				require.Empty(t, investigationAudit(t, id)[auditActionAISessionStarted], "no second conversation was opened")
			}
			journalGone(t, env.caseTestEnv, left.convID)
		})
	}
}

// An incident that was only waiting for the turn a stop cut does not
// get that turn's conversation, even when it comes back first: the
// conversation goes on for the incident it was briefed with, and the
// one that waited gets the turn it was waiting for. Each is
// investigated once.
func TestAutoInvestigationIsContinuedForItsOwnIncident(t *testing.T) {
	env := newAutoEnv(t)
	left := env.leaveInvestigation(t, "")
	waited := left.another(t, false)
	left.reply(t, "Looking.", leftCall{
		name: "get_case", how: "finished", result: `{"title":"Person at Driveway"}`, summary: "Read the investigation: 0 items",
	})
	env.model.investigate = func(_, _ int, _ []ai.ToolResult) ai.Turn {
		return ai.Turn{Text: "Nothing more to add.", Stop: ai.StopEnd}
	}

	env.enable(t, nil)
	for _, in := range env.settled(t, 2) {
		require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
		want := "Took up its investigation again after a stop."
		if in.ID == waited {
			want = "Added to an investigation that was already open."
		}
		require.Equal(t, want, in.Outcome, in.ID)
	}
	nothingStored(t, env)

	// Two turns: the stored one continued, and one fresh turn.
	env.model.mu.Lock()
	require.Equal(t, []int{0}, env.model.continued)
	require.Len(t, env.model.briefs, 2)
	require.Equal(t, "", env.model.briefs[0], "the stored conversation went on first, without a new brief")
	require.NotContains(t, env.model.briefs[1], "earlier run", "the fresh turn is not a second try of the stored one")
	env.model.mu.Unlock()

	audit := incidentAudit(t, left.incidentID)
	resumed := audit[auditActionAISessionResumed]
	require.Len(t, resumed, 1)
	require.Equal(t, left.convID, resumed[0].ResourceID)
	require.Equal(t, left.incidentID, resumed[0].Attributes["incident"])
	require.Empty(t, investigationAudit(t, left.incidentID)[auditActionAISessionStarted])
	started := investigationAudit(t, waited)[auditActionAISessionStarted]
	require.Len(t, started, 1)
	require.Equal(t, waited, started[0].Attributes["incident"])
	require.Len(t, left.answers(t), 2)
}
