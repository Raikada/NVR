package api //nolint:revive

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

// An incident at or above the threshold gets a case: opened by the
// recorder, holding the incident's events, built by the assistant's
// model with its tools, saved with its conversation, and notified once. A
// second incident about the same thing is added to it.
func TestAutoOpensACaseAndAddsTheNextIncidentToIt(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	env.enable(t, nil)
	scores := []int{82, 78, 91, 85}
	env.model.triage = func(n int, _ string) ai.Turn {
		return triageReply(scores[n], "person", "Someone trying the side gate after dark.")
	}
	clipFrom, clipTo := env.at(0).Format(time.RFC3339), env.at(4).Format(time.RFC3339)
	env.model.investigate = func(inv, step int, _ []ai.ToolResult) ai.Turn {
		u := ai.Usage{InputTokens: 1000, OutputTokens: 100}
		if step > 0 {
			return ai.Turn{Text: "Done: one clip added and the summary written.", Stop: ai.StopEnd, Usage: u}
		}
		if inv > 0 {
			return ai.Turn{Text: "Reading the folder.", Stop: ai.StopToolUse, Usage: u, ToolCalls: []ai.ToolCall{
				{ID: "t1", Name: "get_case", Input: toolInput(nil)},
				{ID: "t2", Name: "set_summary", Input: toolInput(map[string]any{"text": "A person tried the gate twice."})},
			}}
		}
		return ai.Turn{Text: "Looking at the driveway.", Stop: ai.StopToolUse, Usage: u, ToolCalls: []ai.ToolCall{
			{ID: "t1", Name: "list_cameras", Input: toolInput(nil)},
			{ID: "t2", Name: "add_clip", Input: toolInput(map[string]any{
				"camera": env.cam1, "from": clipFrom, "to": clipTo, "caption": "A person tries the gate handle.",
			})},
			{ID: "t3", Name: "set_summary", Input: toolInput(map[string]any{"text": "A person tried the gate at 23:14 and left."})},
		}}
	}

	eventID := env.event(t, env.cam1, "person")
	env.snapshot(t, eventID)
	env.closeWindow(t)
	in := env.settled(t, 1)[0]

	// The incident.
	require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
	require.Equal(t, "Opened an investigation.", in.Outcome)
	require.Equal(t, 82, *in.Score)
	require.Equal(t, []string{eventID}, in.EventIDs)
	require.NotEmpty(t, in.CaseID)

	// The case.
	cases := env.autoCases(t)
	require.Len(t, cases, 1)
	require.Equal(t, in.CaseID, cases[0].ID)
	d := env.detail(t, in.CaseID)
	require.Equal(t, defs.CaseOriginAuto, d.Origin)
	require.Equal(t, defs.CaseReviewNeeded, d.Review)
	require.Equal(t, defs.CaseStateOpen, d.State)
	require.Equal(t, 82, d.Score)
	require.Equal(t, "person", d.Category)
	require.Equal(t, "Person at Driveway, "+in.StartedAt.In(time.Local).Format("2 Jan 2006 15:04"), d.Title)
	require.Equal(t, defs.CaseActorAI, d.OpenedBy.Kind)
	require.Equal(t, "investigation:claude-opus-5-5", d.OpenedBy.ID)
	require.Equal(t, "Auto investigations", d.OpenedBy.Name)
	require.Equal(t, "auto", d.OpenedBy.OnBehalfOf)
	require.Equal(t, "A person tried the gate at 23:14 and left.", d.Summary)
	// The event went in by code, before the model ran; the clip is the
	// model's.
	require.Len(t, d.Items, 2)
	require.Equal(t, defs.CaseItemEvent, d.Items[0].Kind)
	require.Equal(t, eventID, d.Items[0].Event.ID)
	require.Equal(t, defs.CaseItemClip, d.Items[1].Kind)
	require.Equal(t, "A person tries the gate handle.", d.Items[1].Caption)
	for _, it := range d.Items {
		require.Equal(t, "investigation:claude-opus-5-5", it.AddedBy.ID)
		require.Equal(t, "Auto investigations", it.AddedBy.Name)
	}
	require.True(t, IsRecordingSegmentHeld(env.segs[0]), "the clip's footage is not held")

	// What the model was given: the fixed prompt, the case tools, the
	// brief, and every camera.
	env.model.mu.Lock()
	cfg, brief, results := env.model.invConfigs[0], env.model.briefs[0], env.model.invResults[0][0]
	triageText, triageImages := env.model.triageTexts[0], env.model.triageImages[0]
	env.model.mu.Unlock()
	require.Equal(t, autoInvestigatorPrompt, cfg.System)
	require.Equal(t, "claude-opus-5-5", cfg.Model)
	require.Equal(t, toolNames(aiToolDefsOf(autoInvestigationTools, aiServiceRole)), toolNames(cfg.Tools))
	require.Equal(t, "ask_owner", cfg.Tools[len(cfg.Tools)-1].Name)
	require.Contains(t, brief, "[Current time:")
	require.Contains(t, brief, "[Written by the recorder's auto investigations, not by a person.]")
	require.Contains(t, brief, "this investigation was opened for it")
	require.Contains(t, brief, eventID)
	require.Contains(t, brief, `scored it 82 of 100, category "person"`)
	require.Contains(t, brief, `"Someone trying the side gate after dark."`)
	require.Contains(t, brief, `"camera_name":"Driveway"`)
	for _, cam := range []string{env.cam1, env.cam2, env.cam3} {
		require.Contains(t, results[0].Text, cam)
	}
	require.False(t, results[1].IsError, results[1].Text)
	// Triage saw the one event and its snapshot.
	require.Len(t, triageImages, 1)
	require.Contains(t, triageText, "1 event(s) on 1 camera(s)")

	// The turn is saved with the case: the brief as the question,
	// marked as the recorder's, and the answer with its tool calls.
	msgs := env.messages(t, in.CaseID)
	require.Len(t, msgs, 2)
	require.Equal(t, caseMessageRoleUser, msgs[0].Role)
	require.Equal(t, "Auto investigations", msgs[0].Author)
	require.True(t, strings.HasPrefix(msgs[0].Parts[0].Text, "[Written by the recorder's auto investigations, not by a person.]"))
	require.Equal(t, caseMessageRoleAssistant, msgs[1].Role)
	require.Equal(t, "investigation:claude-opus-5-5", msgs[1].Author)
	require.Equal(t, "answered", msgs[1].Ended)
	require.Empty(t, msgs[1].Error)
	require.Equal(t, "Looking at the driveway.", msgs[1].Parts[0].Text)
	require.Equal(t, "add_clip", msgs[1].Parts[2].Tool.Name)

	// The audit log: one ai.case.opened, and everything the job did
	// under the incident's id, acting for nobody.
	acts := incidentAudit(t, in.ID)
	require.Len(t, acts[auditActionAICaseOpened], 1)
	opened := acts[auditActionAICaseOpened][0]
	require.Equal(t, defs.AuditActorKindAI, opened.ActorKind)
	require.Equal(t, "investigation:claude-opus-5-5", opened.ActorID)
	require.Equal(t, in.CaseID, opened.ResourceID)
	require.Equal(t, "auto", opened.Attributes["on_behalf_of"])
	require.Equal(t, "auto", opened.Attributes["origin"])
	require.Equal(t, "82", opened.Attributes["score"])
	require.Len(t, acts[auditActionAITriageScored], 1)
	require.Len(t, acts[auditActionAISessionStarted], 2)
	tasks := []string{}
	for _, e := range acts[auditActionAISessionStarted] {
		tasks = append(tasks, e.Attributes["task"])
		require.Equal(t, "auto", e.Attributes["on_behalf_of"])
		require.Equal(t, in.ID, e.Attributes["incident"])
	}
	require.ElementsMatch(t, []string{"triage", "investigation"}, tasks)
	require.Len(t, acts[auditActionAISessionEnded], 2)
	require.Len(t, acts[auditActionAIToolCalled], 3)
	for _, e := range acts[auditActionAIToolCalled] {
		require.Equal(t, "auto", e.Attributes["on_behalf_of"])
	}
	require.GreaterOrEqual(t, len(acts[auditActionAICaseUpdated]), 3, "the event, the clip and the summary")
	require.Empty(t, caseAudit(t, in.CaseID)[auditActionCaseCreated], "an automatic case is not logged as a person's")

	// One notification, to the enabled target, with the summary.
	out := env.outbox(t)
	require.Len(t, out, 1)
	require.Equal(t, notifications.CaseEventNeedsReview, out[0].Type)
	require.Equal(t, in.CaseID, out[0].Case.ID)
	require.Equal(t, d.Title, out[0].Case.Title)
	require.Equal(t, "A person tried the gate at 23:14 and left.", out[0].Case.Summary)
	require.Equal(t, 82, out[0].Case.Score)
	require.Equal(t, "person", out[0].Case.Category)
	require.Equal(t, "medium", out[0].Case.Severity)
	require.Equal(t, "auto", out[0].Case.Origin)
	require.Equal(t, "needs_review", out[0].Case.Review)
	require.Equal(t, "#/investigations/"+in.CaseID, out[0].Case.Path)

	// A second incident two minutes later, on the same camera: the
	// same case, a new event in it, a revised summary, no second
	// notification (78 is no more urgent than 82). It is a doorbell
	// press: another person event this soon would be a repeat of the
	// first and start no incident.
	env.clock.Advance(30 * time.Second)
	second := env.incidentWith(t, env.cam1, "doorbell")
	in2 := env.settled(t, 2)[1]
	require.Equal(t, store.AIIncidentCaseOpened, in2.State, in2.Outcome)
	require.Equal(t, "Added to an investigation that was already open.", in2.Outcome)
	require.Equal(t, in.CaseID, in2.CaseID)
	require.Len(t, env.autoCases(t), 1)
	d = env.detail(t, in.CaseID)
	require.Equal(t, 82, d.Score, "the case keeps its highest score")
	require.Equal(t, "A person tried the gate twice.", d.Summary)
	require.Len(t, d.Items, 3)
	require.Equal(t, second, d.Items[2].Event.ID)
	require.Len(t, env.messages(t, in.CaseID), 4)
	env.model.mu.Lock()
	brief = env.model.briefs[1]
	env.model.mu.Unlock()
	require.Contains(t, brief, "belongs with this investigation, which was already open")
	require.Contains(t, brief, "revise the summary")
	acts = incidentAudit(t, in2.ID)
	require.Empty(t, acts[auditActionAICaseOpened])
	require.NotEmpty(t, acts[auditActionAICaseUpdated])
	require.Len(t, env.outbox(t), 1)

	// A third that scores 91 makes the case more urgent: its score
	// rises and the targets hear of it again, marked high.
	env.clock.Advance(30 * time.Second)
	env.incidentWith(t, env.cam1, "doorbell")
	in3 := env.settled(t, 3)[2]
	require.Equal(t, in.CaseID, in3.CaseID)
	require.Equal(t, 91, env.detail(t, in.CaseID).Score)
	out = env.outbox(t)
	require.Len(t, out, 2)
	require.Equal(t, "high", out[1].Case.Severity)
	require.Equal(t, 91, out[1].Case.Score)

	// The card.
	status := env.ext.Status(ctx)
	require.Equal(t, "3", statusMetric(status, "Incidents today"))
	require.Equal(t, "1", statusMetric(status, "Cases opened today"))

	// Once the owner has reviewed the case, the next incident opens a
	// new one.
	code, body := env.review(t, in.CaseID, "confirm", nil)
	require.Equal(t, http.StatusOK, code, body)
	env.clock.Advance(30 * time.Second)
	env.incidentWith(t, env.cam1, "doorbell")
	in4 := env.settled(t, 4)[3]
	require.NotEqual(t, in.CaseID, in4.CaseID)
	require.Len(t, env.autoCases(t), 2)
}

// An investigation that keeps asking for tools is stopped after a
// fixed number of steps; the case stays, with a note saying why.
func TestAutoInvestigationStoppedEarlyLeavesTheCaseWithANote(t *testing.T) {
	env := newAutoEnv(t)
	env.enable(t, nil)
	env.model.triage = func(int, string) ai.Turn { return triageReply(80, "vehicle", "A van waiting at the gate.") }
	env.model.investigate = func(_, step int, _ []ai.ToolResult) ai.Turn {
		return ai.Turn{
			Text: "Looking.", Stop: ai.StopToolUse,
			ToolCalls: []ai.ToolCall{{ID: fmt.Sprintf("t%d", step), Name: "list_cameras", Input: toolInput(nil)}},
		}
	}
	env.incidentWith(t, env.cam1, "vehicle")
	in := env.settled(t, 1)[0]
	require.Equal(t, store.AIIncidentCaseOpened, in.State)
	require.Equal(t, "Opened an investigation. The investigation stopped early. "+aiStoppedTooManySteps, in.Outcome)
	require.Equal(t, "The assistant stopped because it took too many steps.", aiStoppedTooManySteps)
	d := env.detail(t, in.CaseID)
	require.True(t, strings.HasPrefix(d.Title, "Vehicle at Driveway, "))
	require.Len(t, d.Items, 2)
	require.Equal(t, defs.CaseItemEvent, d.Items[0].Kind)
	require.Equal(t, defs.CaseItemNote, d.Items[1].Kind)
	require.Contains(t, d.Items[1].Text, "The automatic investigation stopped early. "+aiStoppedTooManySteps)
	require.Equal(t, "investigation:claude-opus-5-5", d.Items[1].AddedBy.ID)
	// The owner still hears of the case; with no summary the triage
	// reason stands in.
	out := env.outbox(t)
	require.Len(t, out, 1)
	require.Equal(t, "A van waiting at the gate.", out[0].Case.Summary)
}

// Two investigations run at once and no more; the third incident
// waits its turn, scored and pending.
func TestAutoRunsAtMostTwoInvestigationsAtOnce(t *testing.T) {
	env := newAutoEnv(t)
	env.model.hold = make(chan struct{})
	env.model.triage = func(int, string) ai.Turn { return triageReply(80, "person", "Someone in the yard.") }
	env.enable(t, nil)

	for _, cam := range []string{env.cam1, env.cam2, env.cam3} {
		env.incidentWith(t, cam, "person")
	}
	require.True(t, waitFor(func() bool {
		list := env.incidents(t)
		return len(list) == 3 && list[0].State == store.AIIncidentInvestigating &&
			list[1].State == store.AIIncidentInvestigating && list[2].Score != nil
	}))
	// Give a third investigation every chance to start.
	time.Sleep(50 * time.Millisecond)
	list := env.incidents(t)
	require.Equal(t, store.AIIncidentPending, list[2].State)
	require.Empty(t, list[2].CaseID)
	_, started, running, _ := env.model.counts()
	require.Equal(t, 2, started)
	require.Equal(t, 2, running)
	require.Len(t, env.autoCases(t), 2)

	close(env.model.hold)
	list = env.settled(t, 3)
	for _, in := range list {
		require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
	}
	_, started, running, most := env.model.counts()
	require.Equal(t, 3, started)
	require.Zero(t, running)
	require.Equal(t, 2, most)
	require.Len(t, env.autoCases(t), 3)
}

// An incident that belongs with a case under investigation does not
// keep the second investigator waiting: it is left with the case, the
// second investigator takes another case, and the first one covers
// everything left for its case in one more turn.
func TestAutoBusyCaseDoesNotHoldTheOtherInvestigator(t *testing.T) {
	env := newAutoEnv(t)
	env.model.hold = make(chan struct{})
	env.model.triage = func(int, string) ai.Turn { return triageReply(80, "person", "Someone waiting by the gate.") }
	env.enable(t, nil)

	first := env.incidentWith(t, env.cam1, "person")
	require.True(t, waitFor(func() bool { _, _, running, _ := env.model.counts(); return running == 1 }))
	// Two more on the same camera while the first is investigated.
	// Doorbell presses: a press always starts an incident, where more
	// person events this soon would be repeats of the first.
	second := env.incidentWith(t, env.cam1, "doorbell")
	third := env.incidentWith(t, env.cam1, "doorbell")
	var caseID string
	require.True(t, waitFor(func() bool {
		list := env.incidents(t)
		if len(list) != 3 {
			return false
		}
		caseID = list[0].CaseID
		return caseID != "" && list[1].State == store.AIIncidentInvestigating && list[1].CaseID == caseID &&
			list[2].State == store.AIIncidentInvestigating && list[2].CaseID == caseID
	}), "the later incidents were not left with the case")
	_, started, running, _ := env.model.counts()
	require.Equal(t, 1, started, "no second turn runs on a case under investigation")
	require.Equal(t, 1, running)
	require.Len(t, env.autoCases(t), 1)

	// Something on another camera is investigated at once.
	env.incidentWith(t, env.cam2, "person")
	require.True(t, waitFor(func() bool { _, _, running, _ := env.model.counts(); return running == 2 }),
		"the second investigator was not free for another case")
	require.Len(t, env.autoCases(t), 2)

	close(env.model.hold)
	list := env.settled(t, 4)
	for _, in := range list {
		require.Equal(t, store.AIIncidentCaseOpened, in.State, in.Outcome)
	}
	require.Equal(t, "Opened an investigation.", list[0].Outcome)
	require.Equal(t, "Added to an investigation that was already open.", list[1].Outcome)
	require.Equal(t, "Added to an investigation that was already open.", list[2].Outcome)
	require.NotEqual(t, caseID, list[3].CaseID)
	require.Len(t, env.autoCases(t), 2)

	// One more turn covered both: three investigations in all, and the
	// case holds the three events and two turns.
	_, started, running, most := env.model.counts()
	require.Equal(t, 3, started)
	require.Zero(t, running)
	require.Equal(t, 2, most)
	env.model.mu.Lock()
	brief := env.model.briefs[2]
	env.model.mu.Unlock()
	require.Contains(t, brief, "2 more incidents passed triage while this investigation was being worked on")
	require.Contains(t, brief, "Incident 2 of 2")
	require.Contains(t, brief, second)
	require.Contains(t, brief, third)
	d := env.detail(t, caseID)
	ids := []string{}
	for _, it := range d.Items {
		require.Equal(t, defs.CaseItemEvent, it.Kind)
		ids = append(ids, it.Event.ID)
	}
	require.Equal(t, []string{first, second, third}, ids)
	require.Len(t, env.messages(t, caseID), 4)
	// One notification per case: the added incidents scored no higher.
	require.Len(t, env.outbox(t), 2)

	// Nothing is left marked as being worked on.
	run := env.run(t)
	run.caseMu.Lock()
	require.Empty(t, run.caseBusy)
	require.Empty(t, run.casePending)
	run.caseMu.Unlock()
}

// With both investigators busy and their queue full, triage goes on:
// the incident with the lowest score is given up, saying why.
func TestAutoFullInvestigationQueueDoesNotStopTriage(t *testing.T) {
	q := newAutoInvestigationQueue(2)
	scored := func(id string, score int) *store.AIIncident { return &store.AIIncident{ID: id, Score: &score} }
	require.Nil(t, q.push(scored("a", 80)))
	require.Nil(t, q.push(scored("b", 75)))
	require.Equal(t, "b", q.push(scored("c", 90)).ID, "the lowest score goes")
	require.Equal(t, "d", q.push(scored("d", 70)).ID, "also when it is the one just added")
	require.Equal(t, "a", q.push(scored("e", 80)).ID, "the longest-waiting among equals")
	require.Equal(t, "c", q.pop().ID)
	require.Equal(t, "e", q.pop().ID)
	require.Nil(t, q.pop())

	env := newAutoEnv(t)
	ctx := context.Background()
	env.model.hold = make(chan struct{})
	env.model.triage = func(int, string) ai.Turn { return triageReply(80, "person", "Someone in the yard.") }
	env.enable(t, nil)
	env.incidentWith(t, env.cam1, "person")
	env.incidentWith(t, env.cam2, "person")
	require.True(t, waitFor(func() bool { _, _, running, _ := env.model.counts(); return running == 2 }))

	// Sixteen scored incidents wait for an investigator.
	run := env.run(t)
	for i := 0; i < autoInvestigationQueueMax; i++ {
		score := 71 + i
		in := &store.AIIncident{ID: fmt.Sprintf("inc-%02d", i), Score: &score, CreatedAt: env.clock.Now()}
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, in))
		run.queueForInvestigation(in)
	}
	// The next incident is still scored at once, and takes the place
	// of the lowest score waiting.
	env.incidentWith(t, env.cam3, "person")
	require.True(t, waitFor(func() bool {
		in, err := env.api.Store.AIIncidents.Get(ctx, "inc-00")
		return err == nil && in.State == store.AIIncidentFailed
	}), "triage waited for the investigators")
	low, err := env.api.Store.AIIncidents.Get(ctx, "inc-00")
	require.NoError(t, err)
	require.Equal(t,
		"Scored 71, but not investigated: more than 16 incidents were waiting for an investigation, and the higher scores go first.",
		low.Outcome)
	list := env.incidents(t)
	last := list[len(list)-1]
	require.Equal(t, store.AIIncidentPending, last.State)
	require.Equal(t, 80, *last.Score)
	n, _, _, _ := env.model.counts()
	require.Equal(t, 3, n)
}

// The owner reviews a case while another incident waits to be added to
// it. The incident is not thrown away and is not written into a case
// that is now the owner's: it opens its own.
func TestAutoIncidentWaitingForAReviewedCaseOpensItsOwn(t *testing.T) {
	for _, decision := range []string{"dismiss", "confirm"} {
		t.Run(decision, func(t *testing.T) {
			env := newAutoEnv(t)
			env.model.hold = make(chan struct{})
			env.model.triage = func(int, string) ai.Turn { return triageReply(90, "person", "Someone forcing the gate.") }
			env.enable(t, nil)

			first := env.incidentWith(t, env.cam1, "person")
			require.True(t, waitFor(func() bool { _, _, running, _ := env.model.counts(); return running == 1 }))
			second := env.incidentWith(t, env.cam1, "doorbell")
			var caseID string
			require.True(t, waitFor(func() bool {
				list := env.incidents(t)
				if len(list) != 2 {
					return false
				}
				caseID = list[0].CaseID
				return caseID != "" && list[1].State == store.AIIncidentInvestigating && list[1].CaseID == caseID
			}))

			code, body := env.review(t, caseID, decision, nil)
			require.Equal(t, http.StatusOK, code, body)
			close(env.model.hold)

			list := env.settled(t, 2)
			require.Equal(t, store.AIIncidentCaseOpened, list[1].State, list[1].Outcome)
			require.Equal(t, "Opened an investigation.", list[1].Outcome)
			require.NotEqual(t, caseID, list[1].CaseID)
			require.Len(t, env.autoCases(t), 2)

			// The new case holds the waiting incident's event.
			d := env.detail(t, list[1].CaseID)
			require.Equal(t, defs.CaseReviewNeeded, d.Review)
			require.Len(t, d.Items, 1)
			require.Equal(t, second, d.Items[0].Event.ID)

			// The reviewed case got nothing more: one event, one turn.
			reviewed := env.detail(t, caseID)
			if decision == "confirm" {
				require.Equal(t, defs.CaseReviewConfirmed, reviewed.Review)
				require.Equal(t, defs.CaseStateOpen, reviewed.State)
			} else {
				require.Equal(t, defs.CaseStateClosed, reviewed.State)
			}
			require.Len(t, reviewed.Items, 1)
			require.Equal(t, first, reviewed.Items[0].Event.ID)
			require.Len(t, env.messages(t, caseID), 2)

			// The owner is asked to review only the case that still
			// needs it.
			out := env.outbox(t)
			require.Len(t, out, 1)
			require.Equal(t, list[1].CaseID, out[0].Case.ID)
			require.Equal(t, "needs_review", out[0].Case.Review)
		})
	}
}

// The job's tools can look, add to its case, and do the things a guard
// can do with a camera (look at it live, move it, switch its light,
// sound its siren, speak through its loudspeaker, start a spoken
// conversation at it). No other tool speaks, and none removes, exports,
// changes a setting or notifies.
func TestAutoInvestigatorHasNoToolThatActsOutward(t *testing.T) {
	guard := map[string]bool{}
	for _, tool := range guardTools {
		guard[tool.def.Name] = true
	}
	require.Equal(t, map[string]bool{
		"look_live": true, "move_camera": true, "sound_siren": true, "set_light": true, "speak": true, "talk_with": true,
	}, guard)
	for _, tool := range aiToolDefsOf(autoInvestigationTools, aiServiceRole) {
		name := tool.Name
		if guard[name] {
			continue
		}
		switch name {
		case "install_model", "remove_model":
			// These only ask: the owner is shown a card, and nothing is
			// installed or removed until an administrator approves it
			// (TestInstallNeedsAnAdministratorsApproval).
			continue
		case "ask_owner":
			// Puts a question in the owner's inbox; the fixed limits
			// keep it from nagging (TestAskOwnerRefusals).
			continue
		case "merge_profiles":
			// The recorder's own memory, like the tools below.
			continue
		}
		for _, verb := range []string{"delete", "remove", "export", "ptz", "move", "talk", "speak", "notify", "send", "setting", "config", "close", "review", "user"} {
			require.NotContains(t, name, verb, "tool %s", name)
		}
		switch {
		case strings.HasPrefix(name, "add_"), name == "set_summary":
			// Adds to the one case the turn is bound to.
		case name == "delegate":
			// Starts a helper that can only look.
		case name == "raise_alert":
			// Marks an event for the owner's Alerts page; it sends
			// nothing and reaches nobody outside the recorder.
		case name == "remember", name == "update_memory", name == "forget", name == "recall", name == "instruction_done":
			// The recorder's own memory. Working on its own, the
			// assistant may only keep and change its own notes
			// (TestMemoryToolsOnItsOwn).
		default:
			require.True(t, strings.HasPrefix(name, "list_") || strings.HasPrefix(name, "search_") ||
				strings.HasPrefix(name, "get_") || name == "link_to" || name == "audit_summary" ||
				name == "audit_anomalies" || name == "verify_audit_chain", "tool %s is not a read", name)
		}
	}
	require.Equal(t, "high", autoSeverity(85))
	require.Equal(t, "medium", autoSeverity(84))
	require.Equal(t, "medium", autoSeverity(70))
	require.Equal(t, "low", autoSeverity(69))
}
