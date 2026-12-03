package defs

import (
	"encoding/json"
	"testing"
	"time"
)

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// The client reads these shapes by name: the names and what is left
// out when empty are the contract.
func TestAssistantHomeWireShapes(t *testing.T) {
	at := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	for name, c := range map[string]struct {
		value any
		want  string
	}{
		"an empty list of conversations": {
			AIConversationList{Items: []AIConversationSummary{}},
			`{"items":[]}`,
		},
		"a chat without a message": {
			AIConversationSummary{ID: "c1", Kind: AIConversationChat, Title: "New chat", State: "idle", CreatedAt: at},
			`{"id":"c1","kind":"chat","title":"New chat","state":"idle","waiting":0,"created_at":"2026-12-03T09:00:00Z"}`,
		},
		"the inbox with something waiting": {
			AIConversationSummary{ID: "i", Kind: AIConversationInbox, Title: "From the assistant", State: "idle", Waiting: 2, CreatedAt: at, LastMessageAt: &at},
			`{"id":"i","kind":"inbox","title":"From the assistant","state":"idle","waiting":2,"created_at":"2026-12-03T09:00:00Z","last_message_at":"2026-12-03T09:00:00Z"}`,
		},
		"a conversation's detail has the summary's fields beside its items": {
			AIConversationDetail{
				AIConversationSummary: AIConversationSummary{ID: "c1", Kind: AIConversationChat, Title: "Gate", State: "idle", CreatedAt: at},
				Items:                 []AIChatItem{},
			},
			`{"id":"c1","kind":"chat","title":"Gate","state":"idle","waiting":0,"created_at":"2026-12-03T09:00:00Z","items":[]}`,
		},
		"a user message with pictures that answers a question": {
			AIChatItem{Kind: AIChatItemMessage, At: at, Message: &AIChatMessage{
				Turn: 2, Role: "user", Text: "That is Sam.", Pictures: []string{"p1"}, QuestionID: "q1",
			}},
			`{"kind":"message","at":"2026-12-03T09:00:00Z","message":{"turn":2,"role":"user","text":"That is Sam.","pictures":["p1"],"question_id":"q1"}}`,
		},
		"an assistant message with a tool call that looked at a stored picture": {
			AIChatItem{Kind: AIChatItemMessage, At: at, Message: &AIChatMessage{
				Turn: 2, Role: "assistant", Ended: "answered",
				Parts: []CaseMessagePart{
					{Tool: &AIChatTool{ID: "t1", Name: "look", State: "finished", Summary: "Looked at the gate.", Pictures: []string{"p2"}}},
					{Text: "Nobody is there."},
				},
			}},
			`{"kind":"message","at":"2026-12-03T09:00:00Z","message":{"turn":2,"role":"assistant","parts":[{"tool":{"id":"t1","name":"look","state":"finished","summary":"Looked at the gate.","pictures":["p2"]}},{"text":"Nobody is there."}],"ended":"answered"}}`,
		},
		"an assistant message that was cut": {
			AIChatMessage{Turn: 1, Role: "assistant", Cut: true},
			`{"turn":1,"role":"assistant","cut":true}`,
		},
		"an open question about a profile": {
			AIChatItem{Kind: AIChatItemQuestion, At: at, Question: &AIQuestion{
				ID: "q1", State: AIQuestionOpen, Text: "Who is this?", Choices: []string{}, AskedAt: at,
				About: &AIAbout{Kind: AIAboutProfile, ID: "p1", Name: "Man in a green jacket", ProfileKind: AIMemoryPerson, PictureIDs: []string{"pic1"}},
			}},
			`{"kind":"question","at":"2026-12-03T09:00:00Z","question":{"id":"q1","state":"open","text":"Who is this?","choices":[],"about":{"kind":"profile","id":"p1","name":"Man in a green jacket","profile_kind":"person","picture_ids":["pic1"]},"asked_at":"2026-12-03T09:00:00Z"}}`,
		},
		"an answered question about an event that is gone": {
			AIQuestion{
				ID: "q2", State: AIQuestionAnswered, Text: "Was that the gardener?", Choices: []string{"Yes", "No"},
				About:  &AIAbout{Kind: AIAboutEvent, ID: "e1", CameraID: "cam", At: &at, PictureIDs: []string{}, Gone: true},
				Answer: "Yes", AnsweredBy: "ethan", AskedAt: at, ClosedAt: &at,
			},
			`{"id":"q2","state":"answered","text":"Was that the gardener?","choices":["Yes","No"],"about":{"kind":"event","id":"e1","camera_id":"cam","at":"2026-12-03T09:00:00Z","picture_ids":[],"gone":true},"answer":"Yes","answered_by":"ethan","asked_at":"2026-12-03T09:00:00Z","closed_at":"2026-12-03T09:00:00Z"}`,
		},
		"a withdrawn question": {
			AIQuestion{ID: "q3", State: AIQuestionWithdrawn, Text: "t", Choices: []string{}, ClosedWhy: "The profile was removed.", AskedAt: at, ClosedAt: &at},
			`{"id":"q3","state":"withdrawn","text":"t","choices":[],"closed_why":"The profile was removed.","asked_at":"2026-12-03T09:00:00Z","closed_at":"2026-12-03T09:00:00Z"}`,
		},
		"a pending request to install a model": {
			AIChatItem{Kind: AIChatItemApproval, At: at, Approval: &AIApproval{
				ID: "a1", Action: AIApprovalInstallModel, State: AIApprovalPending, Reason: "To know faces.",
				Model: AIApprovalModel{
					ID: "sface", Name: "Face recognition", Summary: "Tells faces apart.", SizeBytes: 38000000,
					SourceHost: "github.com", Also: []string{"Face detector"}, Effects: []string{"Switches Local detection on."},
				},
				ConversationID: "c1", AskedAt: at, ExpiresAt: at.Add(24 * time.Hour),
			}},
			`{"kind":"approval","at":"2026-12-03T09:00:00Z","approval":{"id":"a1","action":"install_model","state":"pending","reason":"To know faces.","model":{"id":"sface","name":"Face recognition","summary":"Tells faces apart.","size_bytes":38000000,"source_host":"github.com","also":["Face detector"],"effects":["Switches Local detection on."]},"conversation_id":"c1","asked_at":"2026-12-03T09:00:00Z","expires_at":"2026-12-04T09:00:00Z"}}`,
		},
		"a request to remove a model, while it works": {
			AIApproval{
				ID: "a2", Action: AIApprovalRemoveModel, State: AIApprovalWorking, Reason: "r",
				Model:          AIApprovalModel{ID: "yolo", Name: "Detector", Also: []string{}, Effects: []string{}},
				ConversationID: "inbox", AskedAt: at, ExpiresAt: at, DecidedBy: "ethan", DecidedAt: &at, DoneBytes: 5, TotalBytes: 10,
			},
			`{"id":"a2","action":"remove_model","state":"working","reason":"r","model":{"id":"yolo","name":"Detector","summary":"","size_bytes":0,"source_host":"","also":[],"effects":[]},"conversation_id":"inbox","asked_at":"2026-12-03T09:00:00Z","expires_at":"2026-12-03T09:00:00Z","decided_by":"ethan","decided_at":"2026-12-03T09:00:00Z","done_bytes":5,"total_bytes":10}`,
		},
		"a request that failed": {
			AIApproval{
				ID: "a3", Action: AIApprovalInstallModel, State: AIApprovalFailed, Reason: "r",
				Model:          AIApprovalModel{ID: "m", Name: "M", Also: []string{}, Effects: []string{}},
				ConversationID: "c1", AskedAt: at, ExpiresAt: at, FinishedAt: &at, Detail: "The download stopped half way.",
			},
			`{"id":"a3","action":"install_model","state":"failed","reason":"r","model":{"id":"m","name":"M","summary":"","size_bytes":0,"source_host":"","also":[],"effects":[]},"conversation_id":"c1","asked_at":"2026-12-03T09:00:00Z","expires_at":"2026-12-03T09:00:00Z","finished_at":"2026-12-03T09:00:00Z","detail":"The download stopped half way."}`,
		},
		"the inbox before the assistant wrote": {
			AIInboxStatus{},
			`{"waiting":0,"questions":0,"approvals":0}`,
		},
		"the inbox with things waiting": {
			AIInboxStatus{ConversationID: "i", Waiting: 3, Questions: 2, Approvals: 1},
			`{"conversation_id":"i","waiting":3,"questions":2,"approvals":1}`,
		},
		"the three small bodies": {
			[]any{AIConversationPatch{Title: "Gate"}, AIProfileMerge{OtherID: "p2"}, AIPictureMove{ProfileID: "p1"}},
			`[{"title":"Gate"},{"other_id":"p2"},{"profile_id":"p1"}]`,
		},
		"a plain chat request is as it was": {
			AIChatRequest{SessionID: "s", Message: "hello"},
			`{"session_id":"s","message":"hello"}`,
		},
		"a chat request with a picture, answering a question": {
			AIChatRequest{SessionID: "i", Message: "That is Sam.", Images: [][]byte{[]byte("jpg")}, QuestionID: "q1"},
			`{"session_id":"i","message":"That is Sam.","images":["anBn"],"question_id":"q1"}`,
		},
		"a retry": {
			AIChatRequest{SessionID: "s", Retry: true},
			`{"session_id":"s","message":"","retry":true}`,
		},
		"an approval event of the chat stream": {
			AIChatEvent{Type: AIChatEventApproval, Approval: &AIApproval{
				ID: "a1", Action: AIApprovalInstallModel, State: AIApprovalPending, Reason: "r",
				Model:          AIApprovalModel{ID: "m", Name: "M", Also: []string{}, Effects: []string{}},
				ConversationID: "c1", AskedAt: at, ExpiresAt: at,
			}},
			`{"type":"approval","approval":{"id":"a1","action":"install_model","state":"pending","reason":"r","model":{"id":"m","name":"M","summary":"","size_bytes":0,"source_host":"","also":[],"effects":[]},"conversation_id":"c1","asked_at":"2026-12-03T09:00:00Z","expires_at":"2026-12-03T09:00:00Z"}}`,
		},
		"a text event is as it was": {
			AIChatEvent{Type: AIChatEventText, Text: "hi"},
			`{"type":"text","text":"hi"}`,
		},
		"a tool on the live stream": {
			AIChatTool{ID: "t", Name: "look", State: "finished", Thumbnails: [][]byte{[]byte("jpg")}},
			`{"id":"t","name":"look","state":"finished","thumbnails":["anBn"]}`,
		},
		"a suggested profile that was seen": {
			AIProfile{
				ID: "p1", Kind: AIMemoryPerson, Name: "Man in a green jacket", Pictures: []AIProfilePicture{},
				CreatedAt: at, UpdatedAt: at, Trust: AITrustSuggested, SeenCount: 4, SeenDays: 3,
				FirstSeenAt: &at, LastSeenAt: &at, LastSeenCameraID: "gate",
			},
			`{"id":"p1","kind":"person","name":"Man in a green jacket","description":"","notes":"","pictures":[],"faces":0,"written_by":{"kind":"","id":"","name":""},"created_at":"2026-12-03T09:00:00Z","updated_at":"2026-12-03T09:00:00Z","trust":"suggested","seen_count":4,"seen_days":3,"first_seen_at":"2026-12-03T09:00:00Z","last_seen_at":"2026-12-03T09:00:00Z","last_seen_camera_id":"gate"}`,
		},
		"a confirmed profile that was never seen": {
			AIProfile{ID: "p2", Kind: AIMemoryPerson, Name: "Makayla", Pictures: []AIProfilePicture{}, CreatedAt: at, UpdatedAt: at, Trust: AITrustConfirmed},
			`{"id":"p2","kind":"person","name":"Makayla","description":"","notes":"","pictures":[],"faces":0,"written_by":{"kind":"","id":"","name":""},"created_at":"2026-12-03T09:00:00Z","updated_at":"2026-12-03T09:00:00Z","trust":"confirmed","seen_count":0,"seen_days":0}`,
		},
		"a recognition with a person": {
			EventRecognition{Person: &EventPerson{
				Match: PersonMatchLikely, How: PersonHowLook, ProfileID: "p1", Name: "Man in a green jacket",
				Trust: AITrustSuggested, Description: "tall, green jacket", Model: "m",
			}},
			`{"person":{"match":"likely","how":"look","profile_id":"p1","name":"Man in a green jacket","trust":"suggested","description":"tall, green jacket","model":"m"}}`,
		},
		"a person nobody knows": {
			EventPerson{Match: PersonMatchNone},
			`{"match":"none"}`,
		},
		"a vehicle with its profile's trust": {
			EventVehicle{Match: VehicleMatchLikely, How: VehicleHowLook, ProfileID: "v1", Trust: AITrustSuggested},
			`{"match":"likely","how":"look","profile_id":"v1","plate_readable":false,"trust":"suggested"}`,
		},
		"a vehicle as it was before": {
			EventVehicle{Match: VehicleMatchNone},
			`{"match":"none","plate_readable":false}`,
		},
	} {
		if got := mustJSON(t, c.value); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
	}
}

// What the client sends is read by the same names.
func TestAssistantHomeBodiesAreRead(t *testing.T) {
	var req AIChatRequest
	if err := json.Unmarshal([]byte(`{"session_id":"i","message":"That is Sam.","images":["anBn","anBn"],"question_id":"q1"}`), &req); err != nil {
		t.Fatal(err)
	}
	if req.SessionID != "i" || req.Message != "That is Sam." || len(req.Images) != 2 || string(req.Images[1]) != "jpg" || req.QuestionID != "q1" || req.Retry {
		t.Fatalf("chat request: %+v", req)
	}
	req = AIChatRequest{}
	if err := json.Unmarshal([]byte(`{"session_id":"s","retry":true}`), &req); err != nil || !req.Retry || req.Message != "" || req.Images != nil {
		t.Fatalf("retry: %+v err %v", req, err)
	}
	if err := json.Unmarshal([]byte(`{"message":"m","images":["not base64!"]}`), &req); err == nil {
		t.Fatal("a picture that is not base64 was read")
	}
	var patch AIConversationPatch
	var merge AIProfileMerge
	var move AIPictureMove
	for body, into := range map[string]any{`{"title":"Gate"}`: &patch, `{"other_id":"p2"}`: &merge, `{"profile_id":"p1"}`: &move} {
		if err := json.Unmarshal([]byte(body), into); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
	if patch.Title != "Gate" || merge.OtherID != "p2" || move.ProfileID != "p1" {
		t.Fatalf("bodies: %+v %+v %+v", patch, merge, move)
	}
	// A recognition stored before the person existed still reads.
	var rec EventRecognition
	if err := json.Unmarshal([]byte(`{"faces":[{"box":[0,0,1,1],"match":"sure","profile_id":"p1"}],"vehicle":{"match":"none","plate_readable":false}}`), &rec); err != nil ||
		rec.Person != nil || len(rec.Faces) != 1 || rec.Vehicle == nil || rec.Vehicle.Trust != "" {
		t.Fatalf("an older recognition: %+v err %v", rec, err)
	}
}
