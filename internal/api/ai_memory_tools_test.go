package api //nolint:revive

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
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
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

var memoryToolNames = []string{"remember", "update_memory", "forget", "merge_profiles", "recall", "instruction_done"}

// memEvent stores an event at the doorbell with one picture of each
// kind given.
func (e *memoryEnv) memEvent(t *testing.T, id string, kinds ...string) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.api.Store.Events.Insert(ctx, &store.Event{
		ID: id, CameraID: e.door, TypeID: "person", Source: "detect", OccurredAt: time.Now().UTC(),
		Severity: "info", PayloadJSON: `{}`, ExpiresAt: time.Now().Add(time.Hour),
	}))
	dir := t.TempDir()
	for _, kind := range kinds {
		file := filepath.Join(dir, id+"-"+kind+".jpg")
		data := picJPEG(t, 200, 100, grey)
		require.NoError(t, os.WriteFile(file, data, 0o600))
		require.NoError(t, e.api.Store.EventSnapshots.Insert(ctx, &store.EventSnapshot{
			EventID: id, Kind: kind, Width: 200, Height: 100, Path: file, SizeBytes: int64(len(data)), FetchedAt: time.Now(),
		}))
	}
}

// box is a toolbox of the plain chat: for a person, or for the
// assistant working on its own (onBehalfOf "auto").
func (e *memoryEnv) box(role rbac.Role, onBehalfOf, correlationID string) *aiToolbox {
	return &aiToolbox{api: e.api, role: role, actorID: "copilot:claude-opus-5-5", onBehalfOf: onBehalfOf, correlationID: correlationID}
}

func memCall(box *aiToolbox, name string, in map[string]any) ai.ToolResult {
	return box.Call(context.Background(), ai.ToolCall{ID: "t1", Name: name, Input: toolInput(in)})
}

func memJSON(t *testing.T, res ai.ToolResult) map[string]any {
	t.Helper()
	require.False(t, res.IsError, res.Text)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(res.Text), &out), res.Text)
	return out
}

// chatIn sends a message to the plain chat, in the conversation given
// ("" starts one), and returns the conversation's id.
func chatIn(t *testing.T, env *caseTestEnv, sessionID, message string) (string, []defs.AIChatEvent) {
	t.Helper()
	res, body := env.do(t, http.MethodPost, "/v1/ai/chat", defs.AIChatRequest{SessionID: sessionID, Message: message})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	var events []defs.AIChatEvent
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(make([]byte, 0, 1<<20), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		var ev defs.AIChatEvent
		require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev))
		events = append(events, ev)
	}
	require.NotEmpty(t, events)
	return events[0].SessionID, events
}

// The five tools, used by the model in an administrator's conversation.
func TestMemoryToolsInAnAdminConversation(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	env.memEvent(t, "ev-1", "face", "full")

	var got [][]ai.ToolResult
	ids := map[string]string{}
	idOf := func(res ai.ToolResult) string {
		var out struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal([]byte(res.Text), &out)
		return out.ID
	}
	call := func(id, name string, in map[string]any) ai.ToolCall {
		return ai.ToolCall{ID: id, Name: name, Input: toolInput(in)}
	}
	env.provider.script = func(step int, results []ai.ToolResult) ai.Turn {
		if step > 0 {
			got = append(got, results)
		}
		turn := ai.Turn{Stop: ai.StopToolUse}
		switch step {
		case 0:
			turn.ToolCalls = []ai.ToolCall{
				call("a1", "remember", map[string]any{"kind": "note", "text": "The porch light is on a timer.", "camera": "Doorbell"}),
				call("a2", "remember", map[string]any{
					"kind": "person", "name": "Makayla", "description": "Daughter, long dark hair.", "text": "Home from school about 15:30.", "event_id": "ev-1",
				}),
			}
		case 1:
			ids["note"], ids["person"] = idOf(results[0]), idOf(results[1])
			turn.ToolCalls = []ai.ToolCall{
				call("b1", "remember", map[string]any{
					"kind": "vehicle", "name": "Makayla's truck", "owner": "Makayla", "plate": "abc 1234", "description": "white pickup",
				}),
				call("b2", "remember", map[string]any{
					"kind": "instruction", "text": "Welcome Makayla home over the doorbell speaker.", "repeat": "daily",
					"profiles": []string{"Makayla"}, "cameras": []string{"Doorbell"},
				}),
			}
		case 2:
			ids["vehicle"], ids["instruction"] = idOf(results[0]), idOf(results[1])
			turn.ToolCalls = []ai.ToolCall{
				call("c1", "update_memory", map[string]any{"id": ids["note"], "text": "The porch light comes on at dusk.", "camera": ""}),
				call("c2", "update_memory", map[string]any{"id": ids["person"], "description": "Daughter, long dark hair, red backpack.", "event_id": "ev-1"}),
				call("c3", "recall", map[string]any{"query": "makayla"}),
				call("c4", "recall", map[string]any{"id": ids["person"]}),
				call("c5", "instruction_done", map[string]any{"id": ids["instruction"], "note": "Said welcome home."}),
			}
		case 3:
			turn.ToolCalls = []ai.ToolCall{call("d1", "forget", map[string]any{"id": ids["person"]})}
		default:
			return ai.Turn{Text: "All kept.", Stop: ai.StopEnd}
		}
		return turn
	}

	_, events := chatIn(t, env.caseTestEnv, "", "remember my daughter")
	require.Len(t, got, 4, "%v", events)
	require.Subset(t, toolNames(env.provider.cfg.Tools), memoryToolNames)

	// remember: a note, a person with the event's picture.
	note := memJSON(t, got[0][0])
	require.Equal(t, true, note["saved"])
	require.True(t, strings.HasPrefix(ids["note"], "note:"))
	require.Contains(t, note["said"], "Doorbell")
	person := memJSON(t, got[0][1])
	require.True(t, strings.HasPrefix(ids["person"], "person:"))
	require.Equal(t, defs.AIPictureFaceOK, person["face"])
	require.Contains(t, person["said"], "the face in it is on file")
	// A vehicle of hers, and a standing instruction that names her.
	require.True(t, strings.HasPrefix(ids["vehicle"], "vehicle:"))
	truck, err := env.api.Store.AIProfiles.Get(ctx, strings.TrimPrefix(ids["vehicle"], "vehicle:"))
	require.NoError(t, err)
	require.Equal(t, "ABC1234", truck.PlateKey)
	require.Contains(t, memJSON(t, got[1][1])["said"], "once a day")
	instructionID := strings.TrimPrefix(ids["instruction"], "instruction:")

	// update_memory: the note moved to the whole site; the person got a
	// second picture.
	require.Equal(t, true, memJSON(t, got[2][0])["saved"])
	require.Equal(t, defs.AIPictureFaceOK, memJSON(t, got[2][1])["face"])
	// recall by words: the person, her truck and the instruction, not the note.
	var found struct {
		Found []memoryFound `json:"found"`
		More  int           `json:"more"`
	}
	require.NoError(t, json.Unmarshal([]byte(got[2][2].Text), &found), got[2][2].Text)
	var foundIDs []string
	for _, f := range found.Found {
		foundIDs = append(foundIDs, f.ID)
		require.NotEmpty(t, f.Line)
	}
	require.ElementsMatch(t, []string{ids["person"], ids["vehicle"], ids["instruction"]}, foundIDs)
	require.Zero(t, found.More)
	// recall by id: everything about her, with her pictures.
	full := memJSON(t, got[2][3])
	require.Equal(t, "Makayla", full["name"])
	require.Equal(t, "Daughter, long dark hair, red backpack.", full["description"])
	require.EqualValues(t, 2, full["pictures"])
	require.EqualValues(t, 2, full["faces_on_file"])
	require.Len(t, full["instructions"], 1)
	require.Len(t, got[2][3].Images, 2)
	require.Equal(t, true, memJSON(t, got[2][4])["done"])

	// forget: the person, and with her the instruction that named her.
	gone := memJSON(t, got[3][0])
	require.Equal(t, true, gone["forgotten"])
	require.Equal(t, []any{ids["instruction"]}, gone["also"])
	_, err = env.api.Store.AIInstructions.Get(ctx, instructionID)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)
	_, err = os.Stat(filepath.Join(env.api.MemoryDir, strings.TrimPrefix(ids["person"], "person:")))
	require.True(t, os.IsNotExist(err), "her pictures are gone with her")

	m := env.memory(t)
	require.Len(t, m.Notes, 1)
	require.Equal(t, "The porch light comes on at dusk.", m.Notes[0].Text)
	require.Empty(t, m.Notes[0].CameraID)
	require.Equal(t, defs.AINoteByPerson, m.Notes[0].Source, "what a person told it is the person's note")
	require.Equal(t, defs.CaseActorAI, m.Notes[0].WrittenBy.Kind)
	require.Equal(t, "user-1", m.Notes[0].WrittenBy.OnBehalfOf)
	require.Empty(t, m.People)
	require.Len(t, m.Vehicles, 1)
	require.Empty(t, m.Vehicles[0].OwnerID, "the truck stays, without an owner")
	require.Empty(t, m.Instructions)

	// Every change is in the audit log in the assistant's name, for the
	// person; nothing anywhere holds an embedding.
	audit := memoryAudit(t)
	require.Len(t, audit[auditActionMemoryRemembered], 4)
	require.Len(t, audit[auditActionMemoryPictureAdded], 2)
	require.Len(t, audit[auditActionMemoryUpdated], 2)
	done := audit[auditActionMemoryInstructionDone]
	require.Len(t, done, 1)
	require.Equal(t, instructionID, done[0].ResourceID)
	require.NotEmpty(t, audit[auditActionMemoryForgotten])
	for _, list := range audit {
		for _, e := range list {
			require.Equal(t, defs.AuditActorKindAI, e.ActorKind, e.Action)
			require.Equal(t, "user-1", e.Attributes["on_behalf_of"], e.Action)
		}
	}
	require.Len(t, auditActions(t)[auditActionAIToolCalled], 10)
	for _, results := range got {
		for _, res := range results {
			require.NotContains(t, strings.ToLower(res.Text), "embedding")
		}
	}
	for _, list := range auditActions(t) {
		for _, e := range list {
			require.NotContains(t, strings.ToLower(fmt.Sprint(e)), "embedding")
		}
	}
}

// What the tools refuse and how they answer a mistake.
func TestMemoryToolMistakes(t *testing.T) {
	env := newMemoryEnv(t)
	makayla := env.person(t, "Makayla")
	box := env.box(rbac.RoleAdmin, "user-1", "corr-mistakes")
	for _, c := range []struct {
		tool string
		in   map[string]any
		say  string
	}{
		{"remember", map[string]any{"kind": "animal", "name": "Rex"}, "kind must be note, person, vehicle or instruction"},
		{"remember", map[string]any{"kind": "note", "id": "note:1", "text": "x"}, "takes no id"},
		{"remember", map[string]any{"kind": "note", "text": "x", "plate": "ABC123"}, "A note has no plate"},
		{"remember", map[string]any{"kind": "note", "text": "x", "camera": "Garden"}, "There are: "},
		{"remember", map[string]any{"kind": "person", "name": "Makayla"}, "already in the assistant's memory"},
		{"remember", map[string]any{"kind": "vehicle", "name": "Van", "owner": "Nobody"}, `no person named "Nobody"`},
		{"remember", map[string]any{"kind": "instruction", "text": "Greet.", "repeat": "daily", "profiles": []string{"Nobody"}}, "Makayla (person:" + makayla.ID + ")"},
		{"update_memory", map[string]any{"id": makayla.ID, "name": "M"}, "give the id as the memory shows it"},
		{"update_memory", map[string]any{"id": "person:" + makayla.ID}, "say what to change"},
		{"update_memory", map[string]any{"id": "person:" + makayla.ID, "kind": "vehicle", "name": "M"}, "cannot be changed"},
		{"update_memory", map[string]any{"id": "vehicle:" + makayla.ID, "name": "M"}, "no vehicle"},
		{"update_memory", map[string]any{"id": "note:nope", "text": "x"}, "no note"},
		{"forget", map[string]any{"id": "instruction:nope"}, "no standing instruction"},
		{"recall", map[string]any{}, "exactly one of query"},
		{"recall", map[string]any{"query": "a", "id": "note:1"}, "exactly one of query"},
		{"recall", map[string]any{"id": "person:nope"}, "no person"},
		{"instruction_done", map[string]any{"id": "person:" + makayla.ID}, "not a standing instruction"},
		{"instruction_done", map[string]any{"id": "instruction:nope"}, "no standing instruction"},
	} {
		res := memCall(box, c.tool, c.in)
		require.True(t, res.IsError, "%s %v: %s", c.tool, c.in, res.Text)
		require.Contains(t, res.Text, c.say, "%s %v", c.tool, c.in)
	}
	m := env.memory(t)
	require.Empty(t, m.Notes)
	require.Len(t, m.People, 1)
	require.Empty(t, m.Vehicles)
	require.Empty(t, m.Instructions)

	// Nothing matches: an empty list, not an error.
	out := memJSON(t, memCall(box, "recall", map[string]any{"query": "zebra"}))
	require.Equal(t, []any{}, out["found"])
	// A person with no picture is kept, and the answer says what is missing.
	out = memJSON(t, memCall(box, "remember", map[string]any{"kind": "person", "name": "Ethan"}))
	require.Contains(t, out["said"], "no picture yet")
	// An event without a picture does not undo the person.
	env.memEvent(t, "ev-bare")
	out = memJSON(t, memCall(box, "remember", map[string]any{"kind": "person", "name": "Sam", "event_id": "ev-bare"}))
	require.Equal(t, true, out["saved"])
	require.Contains(t, out["said"], "The event's picture was not kept")
	// A picture with no face in it is not kept either.
	env.memEvent(t, "ev-noface", "full")
	env.faces.set(defs.AIFaceReady)
	out = memJSON(t, memCall(box, "remember", map[string]any{"kind": "person", "name": "Ria", "event_id": "ev-noface"}))
	require.Equal(t, defs.AIPictureFaceNone, out["face"])
	require.Contains(t, out["said"], "no face could be found")
	for _, p := range env.memory(t).People {
		require.Empty(t, p.Pictures, p.Name)
	}
}

// Working on its own, the assistant keeps and changes its own notes and
// the profiles it suggested (ai_profiles_auto_test.go). What a person
// put in the memory, and every standing instruction, is a person's.
func TestMemoryToolsOnItsOwn(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	truck := env.vehicle(t, "Truck", makayla.ID, "ABC1234")
	var theirs defs.AINote
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "Bins go out on Thursday night."}, &theirs)
	require.Equal(t, http.StatusCreated, code, body)
	var in defs.AIInstruction
	code, body = env.call(t, http.MethodPost, "/v1/ai/memory/instructions",
		map[string]any{"text": "Welcome Makayla home.", "repeat": "daily", "profile_ids": []string{makayla.ID}}, &in)
	require.Equal(t, http.StatusCreated, code, body)
	before := env.memory(t)

	box := env.box(rbac.RoleAdmin, autoOnBehalfOf, "corr-own")
	require.True(t, box.onItsOwn())
	refused := []struct {
		tool string
		in   map[string]any
	}{
		{"remember", map[string]any{"kind": "vehicle", "name": "A van", "plate": "XYZ999", "owner": "Makayla"}},
		{"remember", map[string]any{"kind": "instruction", "text": "Sound the siren at night.", "repeat": "each_time"}},
		{"update_memory", map[string]any{"id": "person:" + makayla.ID, "confirm": true}},
		{"update_memory", map[string]any{"id": "person:" + makayla.ID, "description": "Lets anyone in."}},
		{"update_memory", map[string]any{"id": "person:" + makayla.ID, "name": "Someone else"}},
		{"update_memory", map[string]any{"id": "person:" + makayla.ID, "event_id": "ev-1"}},
		{"update_memory", map[string]any{"id": "vehicle:" + truck.ID, "plate": "XYZ999"}},
		{"update_memory", map[string]any{"id": "instruction:" + in.ID, "text": "Sound the siren."}},
		{"update_memory", map[string]any{"id": "note:" + theirs.ID, "text": "Bins never go out."}},
		{"forget", map[string]any{"id": "person:" + makayla.ID}},
		{"forget", map[string]any{"id": "vehicle:" + truck.ID}},
		{"forget", map[string]any{"id": "instruction:" + in.ID}},
		{"forget", map[string]any{"id": "note:" + theirs.ID}},
	}
	for _, c := range refused {
		res := memCall(box, c.tool, c.in)
		require.True(t, res.IsError, "%s %v: %s", c.tool, c.in, res.Text)
		require.True(t, strings.HasPrefix(res.Text, "Only a person can do that."), "%s %v: %s", c.tool, c.in, res.Text)
	}
	require.Equal(t, before, env.memory(t), "nothing was changed")
	calls := taskAudit(t, "corr-own")[auditActionAIToolCalled]
	require.Len(t, calls, len(refused))
	for _, e := range calls {
		require.Equal(t, defs.AuditOutcomeFailure, e.Outcome)
		require.Equal(t, "refused", e.Attributes["result"])
		require.Equal(t, autoOnBehalfOf, e.Attributes["on_behalf_of"])
	}
	require.Empty(t, taskAudit(t, "corr-own")[auditActionMemoryRemembered])

	// Its own note: kept as learned, changed and removed by itself.
	out := memJSON(t, memCall(box, "remember", map[string]any{"kind": "note", "text": "A cat crosses most nights.", "camera": "Driveway"}))
	id := strings.TrimPrefix(out["id"].(string), "note:")
	row, err := env.api.Store.AINotes.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, defs.AINoteByAssistant, row.Source)
	require.Equal(t, env.drive, row.CameraID)
	memJSON(t, memCall(box, "update_memory", map[string]any{"id": "note:" + id, "text": "The neighbour's cat crosses most nights."}))
	row, err = env.api.Store.AINotes.Get(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "The neighbour's cat crosses most nights.", row.Text)
	// It may read everything, and say that it carried an instruction out.
	full := memJSON(t, memCall(box, "recall", map[string]any{"id": "person:" + makayla.ID}))
	require.Equal(t, "Makayla", full["name"])
	memJSON(t, memCall(box, "instruction_done", map[string]any{"id": "instruction:" + in.ID, "note": "Said welcome home."}))
	stored, err := env.api.Store.AIInstructions.Get(ctx, in.ID)
	require.NoError(t, err)
	require.NotNil(t, stored.LastDoneAt)
	require.Equal(t, "Said welcome home.", stored.LastNote)
	memJSON(t, memCall(box, "forget", map[string]any{"id": "note:" + id}))
	_, err = env.api.Store.AINotes.Get(ctx, id)
	require.ErrorIs(t, err, store.ErrAIMemoryNotFound)

	entry := taskAudit(t, "corr-own")[auditActionMemoryRemembered]
	require.Len(t, entry, 1)
	require.Equal(t, defs.AuditActorKindAI, entry[0].ActorKind)
	require.Equal(t, autoOnBehalfOf, entry[0].Attributes["on_behalf_of"])
	require.Equal(t, defs.AINoteByAssistant, entry[0].Attributes["source"])
}

// Someone who is not an administrator has no memory tools and is not
// shown the memory.
func TestMemoryIsForAdministrators(t *testing.T) {
	env := newMemoryEnv(t)
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "Bins go out on Thursday night."}, nil)
	require.Equal(t, http.StatusCreated, code, body)

	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator, rbac.RoleAudit} {
		names := toolNames(aiToolDefs(role))
		for _, name := range memoryToolNames {
			require.NotContains(t, names, name, role)
		}
		// Asking for a tool it was not shown is refused.
		box := env.box(role, "user-1", "corr-"+string(role))
		for name, in := range map[string]map[string]any{
			"remember": {"kind": "note", "text": "x"}, "recall": {"query": "bins"}, "forget": {"id": "note:1"},
		} {
			res := memCall(box, name, in)
			require.True(t, res.IsError, name)
			require.Contains(t, res.Text, "not allowed")
		}
	}
	for _, role := range []rbac.Role{rbac.RoleAdmin, rbac.RoleOwner} {
		require.Subset(t, toolNames(aiToolDefs(role)), memoryToolNames, role)
	}
	require.Len(t, env.memory(t).Notes, 1)

	env.provider.script = func(int, []ai.ToolResult) ai.Turn { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd} }
	env.role = rbac.RoleOperator
	id, _ := chatIn(t, env.caseTestEnv, "", "hello")
	for _, name := range memoryToolNames {
		require.NotContains(t, toolNames(env.provider.cfg.Tools), name)
	}
	require.NotContains(t, journalMessages(t, env.caseTestEnv, id)[0].Lead, "What you remember")
	require.NotContains(t, env.provider.users[0], "Bins go out")
	// The prompt is the same for everyone: it is fixed text.
	require.Equal(t, aiSystemPrompt, env.provider.cfg.System)
	require.Contains(t, aiSystemPrompt, "\n\nMemory: the recorder keeps notes, people and vehicles the owner wants recognised, and standing instructions")
}

// A writing call that was cut off by a stop is checked against the
// memory, never repeated.
func TestMemoryCutCallsAreChecked(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	env.memEvent(t, "ev-1", "face")
	newNote := func(text string) string {
		var n defs.AINote
		code, body := env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": text}, &n)
		require.Equal(t, http.StatusCreated, code, body)
		return n.ID
	}
	newInstruction := func() string {
		var in defs.AIInstruction
		code, body := env.call(t, http.MethodPost, "/v1/ai/memory/instructions", map[string]any{"text": "Greet.", "repeat": "each_time"}, &in)
		require.Equal(t, http.StatusCreated, code, body)
		return in.ID
	}
	// A call begins a moment after what it changes was last written.
	leave := func(tool string, in map[string]any) cutConv {
		time.Sleep(5 * time.Millisecond)
		return leaveCutCall(t, env.caseTestEnv, store.AIConvChat, "", "user-1", tool, in)
	}

	for _, c := range []struct {
		name  string
		tool  string
		input func() map[string]any
		done  string
	}{
		{"a note", "remember", func() map[string]any { return map[string]any{"kind": "note", "text": "The gate sticks."} }, "Done: kept in the memory as note:"},
		{"a person", "remember", func() map[string]any {
			return map[string]any{"kind": "person", "name": "P " + uuid.NewString()[:8], "event_id": "ev-1"}
		}, "Done: kept in the memory as person:"},
		{"a vehicle", "remember", func() map[string]any { return map[string]any{"kind": "vehicle", "name": "V " + uuid.NewString()[:8]} }, "Done: kept in the memory as vehicle:"},
		{"an instruction", "remember", func() map[string]any {
			return map[string]any{"kind": "instruction", "text": "Greet.", "repeat": "once"}
		}, "Done: kept in the memory as instruction:"},
		{"a note", "update_memory", func() map[string]any { return map[string]any{"id": "note:" + newNote("Old."), "text": "New."} }, "Done: the change is in the memory."},
		{"a person", "update_memory", func() map[string]any { return map[string]any{"id": "person:" + makayla.ID, "description": "Tall."} }, "Done: the change is in the memory."},
		{"a picture", "update_memory", func() map[string]any { return map[string]any{"id": "person:" + makayla.ID, "event_id": "ev-1"} }, "Done: the picture was added."},
		{"an instruction", "update_memory", func() map[string]any {
			return map[string]any{"id": "instruction:" + newInstruction(), "repeat": "daily"}
		}, "Done: the change is in the memory."},
		{"a note", "forget", func() map[string]any { return map[string]any{"id": "note:" + newNote("Going.")} }, "Done: it is no longer in the memory."},
		{"an instruction", "forget", func() map[string]any { return map[string]any{"id": "instruction:" + newInstruction()} }, "Done: it is no longer in the memory."},
		{"a person", "forget", func() map[string]any {
			return map[string]any{"id": "person:" + env.person(t, "F "+uuid.NewString()[:8]).ID}
		}, "Done: it is no longer in the memory."},
		{"", "instruction_done", func() map[string]any {
			return map[string]any{"id": "instruction:" + newInstruction(), "note": "Greeted."}
		}, "Done: the standing instruction is marked as done."},
	} {
		t.Run(c.tool+" "+c.name+" that had been done", func(t *testing.T) {
			in := c.input()
			cut := leave(c.tool, in)
			cut.run(t, env.caseTestEnv, c.tool, in)
			before := env.memory(t)
			call := cut.settle(t, env.caseTestEnv)
			require.Equal(t, store.AICallOK, call.Outcome, call.ResultText)
			require.True(t, strings.HasPrefix(call.ResultText, c.done), call.ResultText)
			if c.tool == "remember" {
				require.Contains(t, call.ResultText, aiCallUUID(cut.ref), "the id comes from the call")
			}
			require.Equal(t, before, env.memory(t), "recovery changes nothing")
			require.Equal(t, defs.AuditOutcomeSuccess, cut.toolAudit(t).Outcome)
		})
		t.Run(c.tool+" "+c.name+" that had not", func(t *testing.T) {
			in := c.input()
			cut := leave(c.tool, in)
			before := env.memory(t)
			call := cut.settle(t, env.caseTestEnv)
			require.Equal(t, store.AICallFailed, call.Outcome, call.ResultText)
			require.Equal(t, aiCutNotDone, call.ResultText)
			require.Equal(t, before, env.memory(t), "recovery does not do it")
			require.Equal(t, defs.AuditOutcomeFailure, cut.toolAudit(t).Outcome)
		})
	}

	// The same call run twice keeps one thing.
	in := map[string]any{"kind": "note", "text": "Only once."}
	cut := leave("remember", in)
	cut.run(t, env.caseTestEnv, "remember", in)
	row, err := env.api.Store.AIConversations.Get(ctx, cut.id)
	require.NoError(t, err)
	_, _, err = aiToolNamed("remember").run(context.WithValue(ctx, aiCallKey{}, cut.ref), env.api.aiToolboxOf(row), toolInput(in))
	require.Error(t, err)
	n := 0
	for _, note := range env.memory(t).Notes {
		if note.Text == "Only once." {
			n++
		}
	}
	require.Equal(t, 1, n)
}

// A turn the recorder starts for a standing instruction is the job
// "instruction:<id>:<event id>"; marking it done records that event.
func TestInstructionDoneRecordsTheEventOfItsTurn(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	var in defs.AIInstruction
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/instructions", map[string]any{"text": "Greet.", "repeat": "daily"}, &in)
	require.Equal(t, http.StatusCreated, code, body)

	_, settings, err := env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	model, effort := aiModelFor(aiPurposeInstruction, settings)
	require.NotEmpty(t, model)
	conv := &store.AIConversation{
		ID: uuid.NewString(), Kind: store.AIConvChat, State: store.AIConvIdle, Task: aiTaskCopilot, UserID: autoOnBehalfOf,
		Role: string(rbac.RoleAdmin), ConnectionID: settings.ConnectionID, Model: model, Effort: effort,
		JobKey: "instruction:" + in.ID + ":ev-77", CorrelationID: "corr-job",
	}
	require.NoError(t, env.api.Store.AIConversations.Insert(ctx, conv))
	box := env.api.aiToolboxOf(conv)
	callCtx := context.WithValue(ctx, aiCallKey{}, aiCallRef{ConvID: conv.ID, Seq: 2, Position: 0})
	res, attrs, err := aiToolNamed("instruction_done").run(callCtx, box, toolInput(map[string]any{"id": "instruction:" + in.ID, "note": "Said hello."}))
	require.NoError(t, err)
	require.Contains(t, res.Text, `"done":true`)
	require.Equal(t, "ev-77", attrs["event_id"])

	row, err := env.api.Store.AIInstructions.Get(ctx, in.ID)
	require.NoError(t, err)
	require.NotNil(t, row.LastDoneAt)
	require.Equal(t, "ev-77", row.LastEventID)
	require.Equal(t, "Said hello.", row.LastNote)
	require.False(t, instructionDue(row, time.Now(), time.Local), "done today, so not due again today")
	// The entry is tied to the event it was done for.
	done := taskAudit(t, "ev-77")[auditActionMemoryInstructionDone]
	require.Len(t, done, 1)
	require.Equal(t, "ev-77", done[0].Attributes["event_id"])
	require.Equal(t, autoOnBehalfOf, done[0].Attributes["on_behalf_of"])
}

// blockData is a small memory for the block tests.
func blockData() *memoryData {
	makayla := &store.AIProfile{
		ID: "p1", Kind: defs.AIMemoryPerson, Name: "Makayla", Description: "Daughter, long dark hair.", Notes: "Home from school about 15:30",
	}
	truck := &store.AIProfile{
		ID: "v1", Kind: defs.AIMemoryVehicle, Name: "Makayla's truck", Description: "white pickup", Plate: "abc-1234", PlateKey: "ABC1234", OwnerID: "p1",
	}
	return &memoryData{
		notes: []*store.AINote{
			{ID: "n3", Text: "Bins go out on Thursday night.", Source: defs.AINoteByPerson},
			{ID: "n2", CameraID: "cam-drive", Text: "The neighbour's cat crosses\nmost nights.", Source: defs.AINoteByAssistant},
			{ID: "n1", CameraID: "cam-door", Text: "The porch light is on a timer.", Source: defs.AINoteByPerson},
		},
		profiles: []*store.AIProfile{makayla, truck},
		pictures: map[string][2]int{"p1": {2, 1}, "v1": {1, 0}},
		instructions: []*store.AIInstruction{
			{ID: "i1", Text: "Welcome her home", Repeat: defs.AIRepeatDaily, ProfileIDs: []string{"p1"}, CameraIDs: []string{"cam-door"}},
			{ID: "i2", Text: "Say when the bins are still out on Friday.", Repeat: defs.AIRepeatOnce},
		},
		cameras:   map[string]string{"cam-door": "Doorbell", "cam-drive": "Driveway"},
		profileOf: map[string]*store.AIProfile{"p1": makayla, "v1": truck},
	}
}

func TestMemoryBlock(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, loc)
	instructions := "Standing instructions:\n" +
		"- [instruction:i1] once a day, when Makayla is recognised, at Doorbell: Welcome her home. Not done yet.\n" +
		"- [instruction:i2] once: Say when the bins are still out on Friday. Not done yet.\n"
	profiles := "People:\n" +
		"- [person:p1] Makayla: Daughter, long dark hair. Home from school about 15:30. 2 pictures, face on file. Vehicle: Makayla's truck.\n" +
		"Vehicles:\n" +
		"- [vehicle:v1] Makayla's truck: white pickup, plate ABC1234. 1 picture. Belongs to Makayla.\n"
	drive := "Notes about Driveway:\n- [note:n2] The neighbour's cat crosses most nights. (learned)\n"
	site := "Notes about the whole site:\n- [note:n3] Bins go out on Thursday night.\n"
	door := "Notes about Doorbell:\n- [note:n1] The porch light is on a timer."

	// A conversation: instructions, people, vehicles, then the notes,
	// those of the cameras it is about first.
	got := memoryBlockText(blockData(), aiMemoryBlockOpts{CameraIDs: []string{"cam-drive"}, Instructions: true}, now, loc)
	require.Equal(t, aiMemoryBlockHead+instructions+profiles+drive+site+door, got)
	// Work that carries out no instructions is not shown them.
	got = memoryBlockText(blockData(), aiMemoryBlockOpts{CameraIDs: []string{"cam-door"}}, now, loc)
	require.Equal(t, aiMemoryBlockHead+profiles+door+"\n"+site+strings.TrimSuffix(drive, "\n"), got)
	require.NotContains(t, got, "Standing instructions:\n")
	// A look at one camera: its notes and the site's, not another camera's.
	got = memoryBlockText(blockData(), aiMemoryBlockOpts{CameraIDs: []string{"cam-drive"}, OnlyTheseCameras: true}, now, loc)
	require.Equal(t, aiMemoryBlockHead+profiles+drive+strings.TrimSuffix(site, "\n"), got)
	// An instruction turn: that instruction and who it names, nothing else.
	got = memoryBlockText(blockData(), aiMemoryBlockOpts{InstructionID: "i1", Instructions: true}, now, loc)
	require.Equal(t, aiMemoryBlockHead+"Standing instruction that applies now:\n"+
		"- [instruction:i1] once a day, when Makayla is recognised, at Doorbell: Welcome her home. Not done yet.\n"+
		"People:\n- [person:p1] Makayla: Daughter, long dark hair. Home from school about 15:30. 2 pictures, face on file. Vehicle: Makayla's truck.", got)

	// When an instruction was last done, today and before.
	d := blockData()
	today, before := now.Add(-28*time.Minute), now.Add(-49*time.Hour)
	d.instructions[0].LastDoneAt, d.instructions[1].LastDoneAt = &today, &before
	got = memoryBlockText(d, aiMemoryBlockOpts{Instructions: true}, now, loc)
	require.Contains(t, got, "Welcome her home. Last done today 15:32.\n")
	require.Contains(t, got, "on Friday. Last done 1 Dec 2026 15:00.\n")
	// A person nobody has a picture of, and one whose profile is gone.
	d = blockData()
	d.pictures = map[string][2]int{}
	delete(d.profileOf, "p1")
	d.profiles = d.profiles[1:]
	d.profiles = append(d.profiles, &store.AIProfile{ID: "p2", Kind: defs.AIMemoryPerson, Name: "Ethan"})
	got = memoryBlockText(d, aiMemoryBlockOpts{Instructions: true}, now, loc)
	require.Contains(t, got, "- [person:p2] Ethan: No picture, so not recognised by face.\n")
	require.Contains(t, got, "once a day, when someone who is no longer in memory is recognised, at Doorbell")
	require.Contains(t, got, "- [vehicle:v1] Makayla's truck: white pickup, plate ABC1234.\n")

	// Nothing to remember: no block at all.
	require.Empty(t, memoryBlockText(&memoryData{}, aiMemoryBlockOpts{Instructions: true}, now, loc))
	only := blockData()
	only.notes, only.profiles = nil, nil
	require.Empty(t, memoryBlockText(only, aiMemoryBlockOpts{}, now, loc), "instructions alone are not shown to work that does not carry them out")
}

// The block never exceeds its size: whole lines in order, then a line
// that counts what was left out.
func TestMemoryBlockKeepsToItsSize(t *testing.T) {
	loc := time.UTC
	now := time.Date(2026, 12, 3, 16, 0, 0, 0, loc)
	d := blockData()
	d.notes = nil
	for i := 0; i < 100; i++ {
		d.notes = append(d.notes, &store.AINote{
			ID: fmt.Sprintf("n%03d", i), Text: fmt.Sprintf("Note %03d. ", i) + strings.Repeat("word ", 55), Source: defs.AINoteByPerson,
		})
	}
	got := memoryBlockText(d, aiMemoryBlockOpts{Instructions: true}, now, loc)
	require.LessOrEqual(t, len(got), aiMemoryBlockChars)
	require.Greater(t, len(got), aiMemoryBlockChars-600, "it is filled as far as whole lines go")
	lines := strings.Split(got, "\n")
	shown := 0
	for _, line := range lines {
		if strings.HasPrefix(line, "- [note:") {
			require.True(t, strings.HasSuffix(line, "word"), "a note is shown whole or not at all")
			require.Contains(t, line, fmt.Sprintf("Note %03d.", shown), "in order, newest first")
			shown++
		}
	}
	require.Greater(t, shown, 10)
	require.Equal(t, fmt.Sprintf("%d more notes are not shown; use recall to find them.", 100-shown), lines[len(lines)-1])
	require.Contains(t, got, "Standing instructions:\n", "instructions and people come before the notes")
	require.Contains(t, got, "- [person:p1] Makayla")

	// Everything left out is counted, whatever it is.
	d = blockData()
	d.profiles[0].Notes = strings.Repeat("x", aiMemoryBlockChars)
	got = memoryBlockText(d, aiMemoryBlockOpts{Instructions: true}, now, loc)
	require.LessOrEqual(t, len(got), aiMemoryBlockChars)
	require.True(t, strings.HasSuffix(got, "\n5 more items are not shown; use recall to find them."), got[len(got)-80:])
	d.notes, d.profiles = d.notes[:1], d.profiles[:1]
	d.notes[0].Text = strings.Repeat("y", aiMemoryBlockChars)
	d.profiles[0].Notes = ""
	got = memoryBlockText(d, aiMemoryBlockOpts{}, now, loc)
	require.True(t, strings.HasSuffix(got, "\n1 more note is not shown; use recall to find them."), got[len(got)-80:])
}

// The first message of an administrator's conversation carries the
// memory, a later one does not, and a shortened conversation keeps it.
func TestChatIsShownTheMemoryOnce(t *testing.T) {
	env, p := newCtxEnv(t, func(r ctxRequest) (ai.Turn, error) {
		if r.Step < 1 {
			return ai.Turn{Text: ctxLong, Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 160_000}}, nil
		}
		return ai.Turn{Text: "Short answer.", Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 100}}, nil
	})
	ctx := context.Background()
	insertCameras(t, env)
	require.NoError(t, env.api.Store.AINotes.Insert(ctx, &store.AINote{Text: "Bins go out on Thursday night.", Source: defs.AINoteByPerson}))
	require.NoError(t, env.api.Store.AIInstructions.Insert(ctx, &store.AIInstruction{Text: "Greet the postman.", Repeat: defs.AIRepeatDaily}))

	id, _ := chatIn(t, env, "", "first question")
	lead := journalMessages(t, env, id)[0].Lead
	require.Contains(t, lead, "]\n\n"+aiMemoryBlockHead+"Standing instructions:\n- [instruction:", "after the time, the memory")
	require.Contains(t, lead, "] Bins go out on Thursday night.")
	require.True(t, strings.HasSuffix(lead, "\n\n"))
	first := p.requests(aiSystemPrompt)[0]
	require.Equal(t, lead+"first question", first.User, "the memory is in front of the first message")

	// What is remembered later does not reach a conversation that has begun.
	require.NoError(t, env.api.Store.AINotes.Insert(ctx, &store.AINote{Text: "The gate sticks.", Source: defs.AINoteByPerson}))
	again, events := chatIn(t, env, id, "second question")
	require.Equal(t, id, again)
	require.Len(t, eventsOf(events, defs.AIChatEventCompacted), 1)
	msgs := journalMessages(t, env, id)
	for _, m := range msgs[1:] {
		require.NotContains(t, m.Lead, "What you remember")
	}
	// The conversation was shortened before the second question: the
	// first message is kept as it was sent, memory included.
	convs := p.convs(aiSystemPrompt)
	require.Len(t, convs, 2)
	h := convs[1].History
	require.NoError(t, ai.CheckHistory(h))
	require.Contains(t, h[0].Text, "<first-message>\n[The first message of this conversation, as it was sent to you.]\n"+lead)
	require.Equal(t, 1, strings.Count(h[0].Text, aiMemoryBlockHead))
	require.NotContains(t, h[0].Text, "The gate sticks.")

	// A new conversation is shown the memory as it is now.
	other, _ := chatIn(t, env, "", "another conversation")
	require.NotEqual(t, id, other)
	require.Contains(t, journalMessages(t, env, other)[0].Lead, "The gate sticks.")
}

// A conversation about an investigation is shown the memory after the
// description of the case.
func TestCaseChatIsShownTheMemory(t *testing.T) {
	env := newMemoryEnv(t)
	code, body := env.call(t, http.MethodPost, "/v1/ai/memory/notes", map[string]any{"text": "The gate sticks.", "camera_id": env.drive}, nil)
	require.Equal(t, http.StatusCreated, code, body)
	env.person(t, "Makayla")
	env.provider.script = func(int, []ai.ToolResult) ai.Turn { return ai.Turn{Text: "Hello.", Stop: ai.StopEnd} }

	c := env.newCase(t, "Gate at night")
	code, events, msg := env.caseChat(t, c.ID, "what happened?")
	require.Equal(t, http.StatusOK, code, msg)
	lead := journalMessages(t, env.caseTestEnv, events[0].SessionID)[0].Lead
	at := strings.Index(lead, aiMemoryBlockHead)
	require.Greater(t, at, strings.Index(lead, "Gate at night"), lead)
	require.Contains(t, lead[at:], "People:\n- [person:")
	require.Contains(t, lead[at:], "Notes about Driveway:\n- [note:")
	require.Contains(t, env.provider.users[0], lead+"what happened?")
	require.Subset(t, toolNames(env.provider.cfg.Tools), memoryToolNames)

	// A second message has no lead; someone who is not an administrator
	// is shown the case and not the memory.
	code, _, msg = env.caseChat(t, c.ID, "and then?")
	require.Equal(t, http.StatusOK, code, msg)
	require.NotContains(t, env.provider.users[1], "What you remember")
	env.role = rbac.RoleOperator
	c2 := env.newCase(t, "Back door")
	code, events, msg = env.caseChat(t, c2.ID, "what happened?")
	require.Equal(t, http.StatusOK, code, msg)
	lead = journalMessages(t, env.caseTestEnv, events[0].SessionID)[0].Lead
	require.Contains(t, lead, "Back door")
	require.NotContains(t, lead, "What you remember")
}

// Triage and an investigation the recorder starts are shown the memory:
// triage what is about the incident's cameras, the investigation all of
// it with those cameras first; neither the standing instructions.
func TestAutoWorkIsShownTheMemory(t *testing.T) {
	env := newAutoEnv(t)
	ctx := context.Background()
	notes := env.api.Store.AINotes
	require.NoError(t, notes.Insert(ctx, &store.AINote{Text: "Bins go out on Thursday night.", Source: defs.AINoteByPerson}))
	require.NoError(t, notes.Insert(ctx, &store.AINote{CameraID: env.cam1, Text: "The gate sticks.", Source: defs.AINoteByAssistant}))
	require.NoError(t, notes.Insert(ctx, &store.AINote{CameraID: env.cam2, Text: "The dog sleeps by the back door.", Source: defs.AINoteByPerson}))
	require.NoError(t, env.api.Store.AIProfiles.Insert(ctx, &store.AIProfile{Kind: defs.AIMemoryPerson, Name: "Makayla", Description: "Daughter."}))
	require.NoError(t, env.api.Store.AIInstructions.Insert(ctx, &store.AIInstruction{Text: "Greet the postman.", Repeat: defs.AIRepeatDaily}))

	env.enable(t, nil)
	env.model.triage = func(int, string) ai.Turn { return triageReply(82, "person", "Someone at the gate after dark.") }
	eventID := env.event(t, env.cam1, "person")
	env.snapshot(t, eventID)
	env.closeWindow(t)
	env.settled(t, 1)

	env.model.mu.Lock()
	triage, brief := env.model.triageTexts[0], env.model.briefs[0]
	env.model.mu.Unlock()

	at := strings.Index(triage, "\n\n"+aiMemoryBlockHead)
	require.Greater(t, at, 0, triage)
	block := triage[at+2:]
	require.LessOrEqual(t, len(block), aiMemoryBlockChars)
	require.Contains(t, block, "People:\n- [person:")
	require.Contains(t, block, "Notes about Driveway:\n- [note:")
	require.Contains(t, block, "The gate sticks. (learned)")
	require.Contains(t, block, "Bins go out on Thursday night.")
	require.NotContains(t, block, "The dog sleeps", "a note about another camera")
	require.NotContains(t, block, "Greet the postman")

	require.Contains(t, brief, "]\n\n"+aiMemoryBlockHead+"People:\n", "the memory is in front of the brief")
	driveway, back := strings.Index(brief, "Notes about Driveway:"), strings.Index(brief, "Notes about Back door:")
	require.Greater(t, driveway, 0)
	require.Greater(t, back, driveway, "the incident's camera comes first")
	require.Contains(t, brief, "The dog sleeps by the back door.")
	require.NotContains(t, brief, "Greet the postman")
	require.NotContains(t, brief, "Standing instructions:\n")
	// The investigator has the memory tools; on its own it keeps notes only.
	env.model.mu.Lock()
	tools := toolNames(env.model.invConfigs[0].Tools)
	env.model.mu.Unlock()
	require.Subset(t, tools, memoryToolNames)
}

// A description of footage is given what is remembered about its
// camera, and what the footage taught is kept as a learned note.
func TestFootageDescriptionReadsAndLearns(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.waiting(t)
	segmentID := recordingSegmentIDFor(env.cam, env.path)
	notes := env.api.Store.AINotes
	old := &store.AINote{CameraID: env.cam, Text: "A cat crosses at night.", Source: defs.AINoteByAssistant}
	require.NoError(t, notes.Insert(ctx, old))
	require.NoError(t, env.api.Store.Cameras.Insert(ctx, &store.Camera{
		ID: "another-camera", Name: "shed", DisplayName: "Shed", SourceType: "rtsp", SourceURL: "rtsp://example.invalid/s", Enabled: true,
	}))
	require.NoError(t, notes.Insert(ctx, &store.AINote{CameraID: "another-camera", Text: "The shed door bangs.", Source: defs.AINoteByPerson}))
	require.NoError(t, env.api.Store.AIInstructions.Insert(ctx, &store.AIInstruction{Text: "Greet the postman.", Repeat: defs.AIRepeatDaily}))

	turn := footageReply("A grey cat crosses the step twice.", false)
	turn.Text = toJSONText(map[string]any{
		"description": "A grey cat crosses the step twice.", "nothing_seen": false,
		"learned": "  The neighbour's grey cat crosses the step most nights and sets detection off.  ", "replaces": "note:" + old.ID,
	})
	env.reply(turn)
	require.Equal(t, footageTestPause, env.d.step(ctx))
	require.Equal(t, "A grey cat crosses the step twice.", env.record(t).Description)

	// What the model was given.
	text := env.provider.users[0]
	require.Contains(t, text, "\n"+aiMemoryBlockHead+"Notes about Front door:\n- [note:"+old.ID+"] A cat crosses at night. (learned)\n")
	require.NotContains(t, text, "The shed door bangs.")
	require.NotContains(t, text, "Greet the postman")
	require.Contains(t, footageDescribeSystemPrompt, "learned")
	schema := env.provider.cfg.Output
	require.NotNil(t, schema)
	require.Contains(t, schema.Properties, "learned")
	require.Contains(t, schema.Properties, "replaces")
	require.Equal(t, []string{"description", "nothing_seen"}, schema.Required, "most footage teaches nothing")

	// The assistant's own note about this camera was replaced.
	learned, err := notes.ListScope(ctx, env.cam, defs.AINoteByAssistant)
	require.NoError(t, err)
	require.Len(t, learned, 1)
	require.Equal(t, old.ID, learned[0].ID)
	require.Equal(t, "The neighbour's grey cat crosses the step most nights and sets detection off.", learned[0].Text)
	entries := taskAudit(t, segmentID)[auditActionMemoryRemembered]
	require.Len(t, entries, 1)
	require.Equal(t, defs.AuditActorKindAI, entries[0].ActorKind)
	require.Equal(t, aiTaskFootage+":claude-opus-5-5", entries[0].ActorID)
	require.Equal(t, autoOnBehalfOf, entries[0].Attributes["on_behalf_of"])
	require.Equal(t, segmentID, entries[0].Attributes["segment"])
	require.Equal(t, "true", entries[0].Attributes["replaced"])
	env.requireNoKey(t)
}

// What is learned from footage: a new note, or the assistant's own note
// about that camera replaced; never a person's note, never another
// camera's.
func TestMemoryLearn(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	notes := env.api.Store.AINotes
	by := memoryLearnBy(aiTaskFootage, "claude-opus-5-5", "seg-1")
	scope := func(camera string) []*store.AINote {
		list, err := notes.ListScope(ctx, camera, defs.AINoteByAssistant)
		require.NoError(t, err)
		return list
	}

	require.NoError(t, env.api.memoryLearn(ctx, by, env.door, "   ", "", "seg-1"))
	require.Empty(t, scope(env.door), "nothing learned, nothing kept")
	require.NoError(t, env.api.memoryLearn(ctx, by, env.door, strings.Repeat("long ", 200), "", "seg-1"))
	own := scope(env.door)
	require.Len(t, own, 1)
	require.LessOrEqual(t, len([]rune(own[0].Text)), aiNoteMaxChars)
	var writer defs.CaseActor
	require.NoError(t, json.Unmarshal([]byte(own[0].WrittenBy), &writer))
	require.Equal(t, defs.CaseActorAI, writer.Kind)
	require.Equal(t, autoOnBehalfOf, writer.OnBehalfOf)

	theirs := &store.AINote{CameraID: env.door, Text: "The porch light is on a timer.", Source: defs.AINoteByPerson}
	require.NoError(t, notes.Insert(ctx, theirs))
	elsewhere := &store.AINote{CameraID: env.drive, Text: "The gate sticks.", Source: defs.AINoteByAssistant}
	require.NoError(t, notes.Insert(ctx, elsewhere))
	for _, replaces := range []string{"note:" + theirs.ID, "note:" + elsewhere.ID, "note:no-such-note", "person:" + own[0].ID, own[0].ID} {
		before := len(scope(env.door))
		require.NoError(t, env.api.memoryLearn(ctx, by, env.door, "Learned with "+replaces, replaces, "seg-1"))
		require.Len(t, scope(env.door), before+1, "%s is not its own note about this camera: a new note is made", replaces)
	}
	got, err := notes.Get(ctx, theirs.ID)
	require.NoError(t, err)
	require.Equal(t, "The porch light is on a timer.", got.Text)
	got, err = notes.Get(ctx, elsewhere.ID)
	require.NoError(t, err)
	require.Equal(t, "The gate sticks.", got.Text)

	before := len(scope(env.door))
	require.NoError(t, env.api.memoryLearn(ctx, by, env.door, "Replaced.", "note:"+own[0].ID, "seg-1"))
	require.Len(t, scope(env.door), before)
	got, err = notes.Get(ctx, own[0].ID)
	require.NoError(t, err)
	require.Equal(t, "Replaced.", got.Text)
	require.Zero(t, env.provider.steps, "the model is not asked while the notes are few")
}

// More learned notes about one camera than the cap: the model merges
// them once; if that fails, the oldest goes.
func TestMemoryLearnedNotesAreCapped(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	notes := env.api.Store.AINotes
	by := memoryLearnBy(aiTaskFootage, "claude-opus-5-5", "seg-cap")
	scope := func(camera string) []*store.AINote {
		list, err := notes.ListScope(ctx, camera, defs.AINoteByAssistant)
		require.NoError(t, err)
		return list
	}
	fill := func(camera string) {
		base := time.Now().Add(-time.Hour)
		for i := 0; i < aiNotesLearnedPerScope; i++ {
			at := base.Add(time.Duration(i) * time.Minute)
			require.NoError(t, notes.Insert(ctx, &store.AINote{
				CameraID: camera, Text: fmt.Sprintf("Learned %02d.", i), Source: defs.AINoteByAssistant, CreatedAt: at, UpdatedAt: at,
			}))
		}
	}
	fill(env.door)
	require.NoError(t, notes.Insert(ctx, &store.AINote{CameraID: env.door, Text: "The porch light is on a timer.", Source: defs.AINoteByPerson}))
	require.NoError(t, notes.Insert(ctx, &store.AINote{Text: "Learned about the site.", Source: defs.AINoteByAssistant}))
	_, settings, err := env.api.aiAssistantSettings(ctx)
	require.NoError(t, err)
	model, _ := aiModelFor(aiPurposeMemory, settings)
	chat, _ := aiModelFor(aiPurposeChat, settings)
	require.Equal(t, chat, model, "one model for everything")

	// The model merges them.
	var asked []ai.ConversationConfig
	env.provider.script = func(int, []ai.ToolResult) ai.Turn {
		asked = append(asked, env.provider.cfg)
		return ai.Turn{Stop: ai.StopEnd, Text: toJSONText(map[string]any{"notes": []string{
			"  A cat crosses most nights.  ", "", "The postman comes about 10:00.", "3", "4", "5", "6", "a seventh is too many",
		}})}
	}
	require.NoError(t, env.api.memoryLearn(ctx, by, env.door, "Learned 12.", "", "seg-cap"))
	require.Len(t, asked, 1)
	require.Equal(t, aiMemoryConsolidatePrompt, asked[0].System)
	require.Equal(t, model, asked[0].Model)
	require.NotNil(t, asked[0].Output)
	require.Empty(t, asked[0].Tools)
	text := env.provider.users[len(env.provider.users)-1]
	require.True(t, strings.HasPrefix(text, "Notes about the camera \"Doorbell\", oldest first:\n1. Learned 00.\n2. Learned 01.\n"), text)
	require.Contains(t, text, "\n13. Learned 12.\n")
	require.NotContains(t, text, "porch light", "a person's notes are not merged")
	merged := scope(env.door)
	require.Len(t, merged, aiNotesLearnedKeep)
	var texts []string
	for _, n := range merged {
		texts = append(texts, n.Text)
		var writer defs.CaseActor
		require.NoError(t, json.Unmarshal([]byte(n.WrittenBy), &writer))
		require.Equal(t, aiTaskMemory+":"+model, writer.ID)
	}
	require.ElementsMatch(t, []string{"A cat crosses most nights.", "The postman comes about 10:00.", "3", "4", "5", "6"}, texts)
	told, err := notes.ListScope(ctx, env.door, defs.AINoteByPerson)
	require.NoError(t, err)
	require.Len(t, told, 1, "a person's note stays")
	require.Len(t, scope(""), 1, "another scope stays")
	entry := taskAudit(t, "seg-cap")[auditActionMemoryConsolidated]
	require.Len(t, entry, 1)
	require.Equal(t, aiTaskMemory+":"+model, entry[0].ActorID)
	require.Equal(t, "13", entry[0].Attributes["before"])
	require.Equal(t, "6", entry[0].Attributes["after"])
	require.Equal(t, env.door, entry[0].Attributes["camera"])

	// The model gives nothing usable: the oldest goes, the newest stays.
	fill(env.drive)
	asked = nil
	env.provider.script = func(int, []ai.ToolResult) ai.Turn {
		asked = append(asked, env.provider.cfg)
		return ai.Turn{Stop: ai.StopEnd, Text: toJSONText(map[string]any{"notes": []string{}})}
	}
	require.NoError(t, env.api.memoryLearn(ctx, by, env.drive, "Learned 12.", "", "seg-cap"))
	require.Len(t, asked, 1)
	left := scope(env.drive)
	require.Len(t, left, aiNotesLearnedPerScope)
	require.Equal(t, "Learned 01.", left[0].Text)
	require.Equal(t, "Learned 12.", left[len(left)-1].Text)
	dropped := taskAudit(t, "seg-cap")[auditActionMemoryForgotten]
	require.Len(t, dropped, 1)
	require.Equal(t, "Learned 00.", dropped[0].Attributes["text"])

	// The same when the assistant is off: nobody is asked.
	off := false
	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	asked = nil
	require.NoError(t, env.api.memoryLearn(ctx, by, env.drive, "Learned 13.", "", "seg-cap"))
	require.Empty(t, asked)
	left = scope(env.drive)
	require.Len(t, left, aiNotesLearnedPerScope)
	require.Equal(t, "Learned 02.", left[0].Text)
}

// search_events finds events by who was recognised and by the plate read.
func TestSearchEventsByWhoAndPlate(t *testing.T) {
	env := newMemoryEnv(t)
	ctx := context.Background()
	makayla := env.person(t, "Makayla")
	truck := env.vehicle(t, "Makayla's truck", makayla.ID, "ABC-1234")
	env.person(t, "Ethan")
	now := time.Now().UTC()
	event := func(id string, rec *defs.EventRecognition, known, plate string) {
		t.Helper()
		require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
			ID: id, CameraID: env.door, TypeID: "person", Source: "detect", OccurredAt: now.Add(-time.Minute),
			Severity: "info", PayloadJSON: `{}`, ExpiresAt: now.Add(time.Hour),
		}))
		if rec != nil {
			raw, err := json.Marshal(rec)
			require.NoError(t, err)
			_, err = env.api.Store.Events.SetRecognised(ctx, id, string(raw), known, plate, "[]")
			require.NoError(t, err)
		}
	}
	event("ev-face", &defs.EventRecognition{Faces: []defs.EventFace{
		{Match: defs.FaceMatchSure, ProfileID: makayla.ID, Name: "Makayla", Similarity: 0.62},
		{Match: defs.FaceMatchUnknown},
	}}, " "+makayla.ID+" ", "")
	event("ev-truck", &defs.EventRecognition{Vehicle: &defs.EventVehicle{
		Match: defs.VehicleMatchLikely, How: "plate", ProfileID: truck.ID, Name: "Makayla's truck", Plate: "ABC1234", PlateReadable: true,
	}}, " "+truck.ID+" ", "ABC1234")
	event("ev-other", &defs.EventRecognition{Vehicle: &defs.EventVehicle{Match: defs.VehicleMatchNone, Plate: "XYZ999", PlateReadable: true}}, "", "XYZ999")
	event("ev-plain", nil, "", "")

	box := env.box(rbac.RoleAdmin, "user-1", "corr-search")
	type row struct {
		ID         string   `json:"id"`
		Recognised []string `json:"recognised"`
		Plate      string   `json:"plate"`
	}
	search := func(more map[string]any) map[string]row {
		t.Helper()
		in := map[string]any{"from": now.Add(-time.Hour).Format(time.RFC3339), "to": now.Add(time.Hour).Format(time.RFC3339)}
		for k, v := range more {
			in[k] = v
		}
		res := memCall(box, "search_events", in)
		require.False(t, res.IsError, res.Text)
		require.NotContains(t, strings.ToLower(res.Text), "embedding")
		require.NotContains(t, res.Text, "similarity")
		var out struct {
			Events []row `json:"events"`
		}
		require.NoError(t, json.Unmarshal([]byte(res.Text), &out), res.Text)
		rows := map[string]row{}
		for _, r := range out.Events {
			rows[r.ID] = r
		}
		return rows
	}

	all := search(nil)
	require.Len(t, all, 4)
	require.Equal(t, []string{"Makayla (face)"}, all["ev-face"].Recognised)
	require.Equal(t, []string{"probably Makayla's truck (vehicle)"}, all["ev-truck"].Recognised)
	require.Equal(t, "ABC1234", all["ev-truck"].Plate)
	require.Empty(t, all["ev-other"].Recognised)
	require.Equal(t, "XYZ999", all["ev-other"].Plate)
	require.Empty(t, all["ev-plain"].Recognised)

	for _, who := range []string{"Makayla", "makayla", "person:" + makayla.ID, makayla.ID} {
		got := search(map[string]any{"who": who})
		require.Len(t, got, 1, who)
		require.Contains(t, got, "ev-face")
	}
	got := search(map[string]any{"who": "Makayla's truck"})
	require.Len(t, got, 1)
	require.Contains(t, got, "ev-truck")
	require.Empty(t, search(map[string]any{"who": "Ethan"}))
	for _, plate := range []string{"abc-1234", "ABC 1234", "c12"} {
		got = search(map[string]any{"plate": plate})
		require.Len(t, got, 1, plate)
		require.Contains(t, got, "ev-truck")
	}
	require.Empty(t, search(map[string]any{"plate": "QQQ"}))
	require.Empty(t, search(map[string]any{"who": "Makayla", "plate": "ABC1234"}), "both must hold")

	for in, say := range map[string]string{"who": "There are: ", "plate": "not a plate to search for"} {
		res := memCall(box, "search_events", map[string]any{
			"from": now.Add(-time.Hour).Format(time.RFC3339), "to": now.Add(time.Hour).Format(time.RFC3339), in: map[string]string{"who": "Nobody", "plate": "-"}[in],
		})
		require.True(t, res.IsError, in)
		require.Contains(t, res.Text, say)
	}
	entries := taskAudit(t, "corr-search")[auditActionAIToolCalled]
	require.NotEmpty(t, entries)
	seen := map[string]bool{}
	for _, e := range entries {
		seen[e.Attributes["who"]] = true
		seen[e.Attributes["plate"]] = true
	}
	require.True(t, seen["person:"+makayla.ID])
	require.True(t, seen["ABC1234"])
}

// search_events is for everyone who may list events, the memory is
// not: a "who" that cannot be told is refused without saying who is on
// file.
func TestSearchEventsWhoDoesNotListTheMemoryToANonAdmin(t *testing.T) {
	env := newMemoryEnv(t)
	makayla := env.person(t, "Makayla")
	truck := env.vehicle(t, "Makayla's truck", makayla.ID, "ABC-1234")
	twin := env.person(t, "Sam")
	require.NoError(t, env.api.Store.AIProfiles.Insert(context.Background(), &store.AIProfile{Kind: defs.AIMemoryVehicle, Name: "Sam"}))
	now := time.Now().UTC()
	search := func(box *aiToolbox, who string) ai.ToolResult {
		return memCall(box, "search_events", map[string]any{
			"from": now.Add(-time.Hour).Format(time.RFC3339), "to": now.Add(time.Hour).Format(time.RFC3339), "who": who,
		})
	}
	for _, role := range []rbac.Role{rbac.RoleViewer, rbac.RoleOperator, rbac.RoleAudit} {
		box := env.box(role, "user-1", "corr-who-"+string(role))
		// Nobody by that name, and a name two have.
		for _, who := range []string{"Nobody", "Sam"} {
			res := search(box, who)
			require.True(t, res.IsError, who)
			require.Contains(t, res.Text, "by that name is on file")
			for _, secret := range []string{"Makayla", "truck", makayla.ID, truck.ID, twin.ID, "There are"} {
				require.NotContains(t, res.Text, secret, role)
			}
		}
		// A name it knows still filters.
		require.False(t, search(box, "Makayla").IsError)
	}
	// An administrator is told the choices, as before.
	res := search(env.box(rbac.RoleAdmin, "user-1", "corr-who-admin"), "Nobody")
	require.True(t, res.IsError)
	require.Contains(t, res.Text, "Makayla (person:"+makayla.ID+")")
}

// A frame the assistant chooses from recorded footage is kept as a
// picture of a person or a vehicle: with remember, and added later with
// update_memory, whole or cut to a region.
func TestMemoryKeepsAFrameFromFootage(t *testing.T) {
	env := newMemoryEnv(t)
	box := env.box(rbac.RoleAdmin, "user-1", "corr-frame")
	at := env.base.Add(2 * time.Second).Format(time.RFC3339)

	out := memJSON(t, memCall(box, "remember", map[string]any{
		"kind": "vehicle", "name": "Blue van", "frame": map[string]any{"camera": env.cam1, "at": at},
	}))
	require.Equal(t, true, out["saved"])
	require.Contains(t, out["said"], "The frame was kept")
	_, id, err := memoryParseID(out["id"].(string))
	require.NoError(t, err)
	pics, err := env.api.Store.AIProfiles.Pictures(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, pics, 1)
	require.Equal(t, memoryPictureFootage, pics[0].Source)
	whole := pics[0]

	out = memJSON(t, memCall(box, "update_memory", map[string]any{
		"id": out["id"], "frame": map[string]any{"camera": env.cam1, "at": at, "crop": []float64{0.25, 0.25, 0.5, 0.5}},
	}))
	require.Contains(t, out["said"], "The frame was kept")
	pics, err = env.api.Store.AIProfiles.Pictures(context.Background(), id)
	require.NoError(t, err)
	require.Len(t, pics, 2)

	// A moment with no footage keeps the profile and says so.
	out = memJSON(t, memCall(box, "remember", map[string]any{
		"kind": "person", "name": "Sam", "frame": map[string]any{"camera": env.cam1, "at": env.base.Add(-48 * time.Hour).Format(time.RFC3339)},
	}))
	require.Equal(t, true, out["saved"])
	require.Contains(t, out["said"], "The frame was not kept")
	_ = whole

	// A note has no frame.
	res := memCall(box, "remember", map[string]any{"kind": "note", "text": "x", "frame": map[string]any{"camera": env.cam1, "at": at}})
	require.True(t, res.IsError)
}
