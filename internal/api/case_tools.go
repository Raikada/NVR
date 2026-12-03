// Package api: the assistant's tools inside an investigation, and
// get_event, which both chats have.
//
// The case tools are the only tools that write anything, and all they
// can do is add to the one case the conversation belongs to. Each
// goes through addCaseItem or setCaseSummary, the same functions the
// HTTP handlers use, so the assistant can add nothing a person could
// not.
//
// A call that was cut off (the recorder stopped, or a turn failed)
// is never run again by the recorder. What it is taken to be is
// checked: an item's id comes from the call that adds it, so the
// folder says whether the call got that far, and the summary says
// whether it was written.
package api //nolint:revive

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/detect"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// aiCaseActorName is the name a case shows for what the assistant
// added.
const aiCaseActorName = "Copilot"

const (
	// aiEventSnapshotMaxBytes is the largest event snapshot file that
	// is read for the model; above it the thumbnail is used instead.
	aiEventSnapshotMaxBytes = 2 << 20
	// aiEventSnapshotMaxPixels is the largest picture that is decoded
	// to scale it down: a small file can still claim to be enormous.
	aiEventSnapshotMaxPixels = 40 << 20
)

const descCaption = "A short caption saying what this shows and why it matters, up to 500 characters."

// caseTools are the tools a chat inside an investigation has on top
// of aiTools, in a fixed order.
var caseTools = []aiTool{
	{
		def: ai.ToolDef{
			Name:        "get_case",
			Description: "Read this investigation as it stands now: its title, summary, time window and the items in its folder, in order (the newest 100 of a larger folder, with long captions and notes cut short). Call it before adding, so you do not add what is already there.",
			Properties:  map[string]any{},
		},
		perm: rbac.PermCaseRead,
		run:  toolGetCase,
	},
	{
		def: ai.ToolDef{
			Name:        "add_clip",
			Description: "Add a stretch of one camera's footage to this investigation's folder as a clip. The footage is then kept from being removed while the investigation is open. At most 2 hours; keep a clip to the part that matters.",
			Properties: map[string]any{
				"camera":  prop("string", descCamera),
				"from":    prop("string", descFrom),
				"to":      prop("string", descTo),
				"caption": prop("string", descCaption),
			},
			Required: []string{"camera", "from", "to", "caption"},
		},
		perm:         rbac.PermCaseWrite,
		run:          toolAddClip,
		acts:         true,
		afterRestart: caseItemAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "add_snapshot",
			Description: "Add one frame of a camera's footage to this investigation's folder as a snapshot, optionally with a region to show enlarged beside it.",
			Properties: map[string]any{
				"camera": prop("string", descCamera),
				"at":     prop("string", "The moment, RFC 3339 with offset."),
				"crop": map[string]any{
					"type":        "array",
					"items":       map[string]any{"type": "number"},
					"description": "Region to enlarge as [x, y, width, height] in fractions of the picture from its top left, as in get_frames.",
				},
				"caption": prop("string", descCaption),
			},
			Required: []string{"camera", "at", "caption"},
		},
		perm:         rbac.PermCaseWrite,
		run:          toolAddSnapshot,
		acts:         true,
		afterRestart: caseItemAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "add_frame_sequence",
			Description: "Add a series of frames at a steady spacing from one camera to this investigation's folder, to show something unfolding. At most 120 frames over at most two hours.",
			Properties: map[string]any{
				"camera":        prop("string", descCamera),
				"from":          prop("string", descFrom),
				"to":            prop("string", descTo),
				"every_seconds": prop("number", "Seconds between frames, such as 0.5 or 10."),
				"caption":       prop("string", descCaption),
			},
			Required: []string{"camera", "from", "to", "every_seconds", "caption"},
		},
		perm:         rbac.PermCaseWrite,
		run:          toolAddFrameSequence,
		acts:         true,
		afterRestart: caseItemAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "add_event",
			Description: "Add an event (from search_events) to this investigation's folder. A copy is kept, so it stays after the event itself is removed.",
			Properties: map[string]any{
				"event_id": prop("string", "Event id, from search_events."),
				"caption":  prop("string", descCaption+" Optional."),
			},
			Required: []string{"event_id"},
		},
		perm:         rbac.PermCaseWrite,
		run:          toolAddEvent,
		acts:         true,
		afterRestart: caseItemAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "add_audit_excerpt",
			Description: "Add the audit log entries that match a search to this investigation's folder, as they are now (at most the newest 200). The filters work as in search_audit.",
			Properties: map[string]any{
				"from":    prop("string", descFrom),
				"to":      prop("string", descTo),
				"action":  prop("string", "Action to match exactly (auth.login) or by prefix with a trailing .* (recording.*). Leave out for all."),
				"actor":   prop("string", "Actor id to match. Leave out for all."),
				"ip":      prop("string", "Source address to match. Leave out for all."),
				"outcome": map[string]any{"type": "string", "enum": []string{"success", "failure", "denied"}, "description": "Outcome to match. Leave out for all."},
				"caption": prop("string", descCaption),
			},
			Required: []string{"from", "to", "caption"},
		},
		perm:         rbac.PermAuditRead,
		adminOnly:    true,
		run:          toolAddAuditExcerpt,
		acts:         true,
		afterRestart: caseItemAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "add_note",
			Description: "Add a written note to this investigation's folder: an observation, or something still to check. It is marked as written by AI.",
			Properties: map[string]any{
				"text": prop("string", "The note, up to 10000 characters."),
			},
			Required: []string{"text"},
		},
		perm:         rbac.PermCaseWrite,
		run:          toolAddNote,
		acts:         true,
		afterRestart: caseItemAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "set_summary",
			Description: "Write this investigation's summary: the account of what happened, with times. It replaces the summary that is there, so include what should stay. It is marked as written by AI.",
			Properties: map[string]any{
				"text": prop("string", "The whole summary."),
			},
			Required: []string{"text"},
		},
		perm:         rbac.PermCaseWrite,
		run:          toolSetSummary,
		acts:         true,
		afterRestart: summaryAfterRestart,
	},
}

// caseChatTools is every tool of a chat inside an investigation: the
// read-only tools, then the case tools.
var caseChatTools = append(append([]aiTool{}, aiJobTools...), caseTools...)

// caseCaller is the assistant as a case sees it: the AI actor,
// working for the person asking, with that person's role. When ctx
// belongs to a tool call, the item the call adds gets its id from the
// call, so the same call can never add two.
func (t *aiToolbox) caseCaller(ctx context.Context) caseCaller {
	name := t.actorName
	if name == "" {
		name = aiCaseActorName
	}
	by := caseCaller{
		Actor: defs.CaseActor{
			Kind: defs.CaseActorAI, ID: t.actorID, Name: name, OnBehalfOf: t.onBehalfOf,
		},
		Role:          t.role,
		SourceIP:      t.sourceIP,
		CorrelationID: t.correlationID,
	}
	if ref, ok := aiCallRefOf(ctx); ok {
		by.ItemID = aiCallUUID(ref)
	}
	return by
}

// caseItemAfterRestart is the rule for an add_* call that had started
// and has no result: the item's id comes from the call, so the folder
// says whether the call got as far as adding it. Nothing is added here.
func caseItemAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	notDone := aiSettled{Text: aiCutNotDone, Outcome: store.AICallFailed}
	if t.caseID == "" || t.api.Store == nil {
		return notDone
	}
	ref := aiCallRef{ConvID: c.ConversationID, Seq: c.Seq, Position: c.Position}
	it, err := t.api.Store.CaseItems.Get(ctx, t.caseID, aiCallUUID(ref))
	switch {
	case errors.Is(err, store.ErrCaseItemNotFound):
		return notDone
	case err != nil:
		return aiSettled{
			Text: "This call was cut off before its result was recorded, and the recorder could not check whether it added its item. " +
				"Call get_case to see what the investigation holds before you add it again.",
			Outcome: store.AICallUnknown,
		}
	}
	// What addCaseItem does after its insert may have been lost with
	// the stop: the footage is held and the entry is written again.
	t.api.caseItemAdded(ctx, t.caseCaller(context.WithValue(ctx, aiCallKey{}, ref)), it, "done")
	return aiSettled{Text: "Done: added to the investigation as item " + it.ID + ".", Outcome: store.AICallOK}
}

// summaryAfterRestart is the rule for a set_summary call that had
// started and has no result: the summary itself says whether it was
// written.
func summaryAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	notDone := aiSettled{Text: aiCutNotDone, Outcome: store.AICallFailed}
	var args struct{ Text string }
	if t.caseID == "" || t.api.Store == nil || decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return notDone
	}
	row, err := t.api.Store.Cases.Get(ctx, t.caseID)
	if err != nil || strings.TrimSpace(args.Text) == "" || strings.TrimSpace(row.Summary) != strings.TrimSpace(args.Text) {
		return notDone
	}
	return aiSettled{Text: "Done: the summary is as you wrote it.", Outcome: store.AICallOK}
}

// toolCaseError turns a refusal from the case functions into what the
// model reads. The message is the same sentence a person would get.
func toolCaseError(err error) error {
	_, msg := caseErrorStatus(err)
	return errors.New(msg)
}

// addToCase adds one item to the conversation's case and returns the
// short confirmation the model and the person both read. what names
// the item ("a clip from Driveway, Dec 1 14:00:00–14:02:00").
func (t *aiToolbox) addToCase(
	ctx context.Context, in defs.CaseItemCreate, what string, attrs map[string]string,
) (ai.ToolResult, map[string]string, error) {
	if attrs == nil {
		attrs = map[string]string{}
	}
	attrs["case_id"] = t.caseID
	if t.caseID == "" {
		return ai.ToolResult{}, attrs, errors.New("this conversation is not inside an investigation")
	}
	item, err := t.api.addCaseItem(ctx, t.caseID, in, t.caseCaller(ctx))
	if err != nil {
		return ai.ToolResult{}, attrs, toolCaseError(err)
	}
	attrs["item_id"] = item.ID
	text := fmt.Sprintf("Added %s to the investigation. Item id: %s.", what, item.ID)
	if caseItemHoldsFootage(string(item.Kind)) && !item.HasFootage {
		text += " Note: no footage is recorded for that time, so the item has nothing to show."
	}
	return ai.ToolResult{Text: text, Summary: "Added " + what}, attrs, nil
}

func toolAddClip(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Camera, From, To, Caption string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	from, to, err := toolRange(args.From, args.To)
	if err != nil {
		return ai.ToolResult{}, nil, err
	}
	what := fmt.Sprintf("a clip from %s, %s", t.cameraLabel(ctx, args.Camera), clockSpan(from, to))
	return t.addToCase(ctx, defs.CaseItemCreate{
		Kind: defs.CaseItemClip, CameraID: args.Camera, From: &from, To: &to, Caption: args.Caption,
	}, what, rangeAttrs(args.Camera, from, to))
}

// snapshotCropPixels turns a crop given in fractions of the picture
// (what the model works in, as in get_frames) into pixels of the
// recording (what a case stores), by looking at the frame itself.
func (t *aiToolbox) snapshotCropPixels(ctx context.Context, camera string, at time.Time, crop []float64) (*defs.CaseCrop, error) {
	if len(crop) != 4 {
		return nil, errors.New("crop must be [x, y, width, height]")
	}
	r := frames.Rect{X: crop[0], Y: crop[1], W: crop[2], H: crop[3]}
	if !r.Valid() {
		return nil, errors.New("crop must lie inside the picture: every value from 0 to 1")
	}
	got, err := t.api.cameraFrames(ctx, camera, frames.Request{
		From: at, To: at.Add(time.Second), Times: []time.Time{at}, Mode: frames.ModeExact, Max: 1, Width: frames.MaxWidth,
	})
	if err != nil {
		return nil, err
	}
	if len(got) == 0 {
		return nil, errors.New("no footage is recorded on this camera at that moment, so there is nothing to crop; add the snapshot without a crop, or pick a moment that was recorded")
	}
	t.observeFrames("ai_frames", camera, at, at, 1)
	b := got[0].Image.Bounds()
	w, h := float64(b.Dx()), float64(b.Dy())
	out := &defs.CaseCrop{
		X: int(math.Round(r.X * w)), Y: int(math.Round(r.Y * h)),
		W: int(math.Round(r.W * w)), H: int(math.Round(r.H * h)),
	}
	if out.W < 1 || out.H < 1 {
		return nil, errors.New("that crop is smaller than one pixel of the recording")
	}
	return out, nil
}

func toolAddSnapshot(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Camera, At, Caption string
		Crop                []float64
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	at, err := parseAtTimestamp(args.At)
	if err != nil {
		return ai.ToolResult{}, nil, errors.New("at must be an RFC 3339 time with an offset")
	}
	attrs := map[string]string{"camera": args.Camera, "at": at.UTC().Format(time.RFC3339)}
	create := defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: args.Camera, From: &at, Caption: args.Caption}
	if len(args.Crop) > 0 {
		attrs["crop"] = "yes"
		if _, _, err := t.api.cameraRecordPath(args.Camera); err != nil {
			return ai.ToolResult{}, attrs, fmt.Errorf("there is no camera with the id %q", args.Camera)
		}
		if create.Crop, err = t.snapshotCropPixels(ctx, args.Camera, at, args.Crop); err != nil {
			return ai.ToolResult{}, attrs, err
		}
	}
	what := fmt.Sprintf("a snapshot from %s, %s", t.cameraLabel(ctx, args.Camera), at.Local().Format("Jan 2 15:04:05"))
	return t.addToCase(ctx, create, what, attrs)
}

func toolAddFrameSequence(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Camera, From, To, Caption string
		EverySeconds              float64 `json:"every_seconds"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	from, to, err := toolRange(args.From, args.To)
	if err != nil {
		return ai.ToolResult{}, nil, err
	}
	what := fmt.Sprintf("a frame sequence from %s, %s", t.cameraLabel(ctx, args.Camera), clockSpan(from, to))
	return t.addToCase(ctx, defs.CaseItemCreate{
		Kind: defs.CaseItemFrameSequence, CameraID: args.Camera, From: &from, To: &to,
		EverySeconds: args.EverySeconds, Caption: args.Caption,
	}, what, rangeAttrs(args.Camera, from, to))
}

func toolAddEvent(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		EventID string `json:"event_id"`
		Caption string
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	return t.addToCase(ctx, defs.CaseItemCreate{
		Kind: defs.CaseItemEvent, EventID: args.EventID, Caption: args.Caption,
	}, "an event", map[string]string{"event_id": args.EventID})
}

func toolAddAuditExcerpt(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ From, To, Action, Actor, IP, Outcome, Caption string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	from, to, err := toolRange(args.From, args.To)
	if err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := rangeAttrs("", from, to)
	if args.Action != "" {
		attrs["action"] = args.Action
	}
	switch args.Outcome {
	case "", "success", "failure", "denied":
	default:
		return ai.ToolResult{}, attrs, errors.New("outcome must be success, failure or denied")
	}
	what := "an audit excerpt, " + clockSpan(from, to)
	return t.addToCase(ctx, defs.CaseItemCreate{
		Kind:    defs.CaseItemAuditExcerpt,
		Caption: args.Caption,
		AuditQuery: &defs.CaseAuditQuery{
			From: &from, To: &to, Action: args.Action, Actor: args.Actor, IP: args.IP, Outcome: args.Outcome,
		},
	}, what, attrs)
}

func toolAddNote(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Text string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	// The text is not an audit attribute: the log says a note was
	// added, not what it says.
	return t.addToCase(ctx, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: args.Text}, "a note", nil)
}

func toolSetSummary(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Text string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"case_id": t.caseID}
	if t.caseID == "" {
		return ai.ToolResult{}, attrs, errors.New("this conversation is not inside an investigation")
	}
	if strings.TrimSpace(args.Text) == "" {
		return ai.ToolResult{}, attrs, errors.New("the summary needs some text")
	}
	// setCaseSummary does not look at the case's state; the assistant
	// writes to an open case only, like everything else it adds.
	c, err := t.api.Store.Cases.Get(ctx, t.caseID)
	if err != nil {
		return ai.ToolResult{}, attrs, toolCaseError(err)
	}
	if defs.CaseState(c.State) != defs.CaseStateOpen {
		return ai.ToolResult{}, attrs, errors.New("the investigation is closed; a person has to reopen it before anything is added")
	}
	if err := t.api.setCaseSummary(ctx, t.caseID, args.Text, t.caseCaller(ctx)); err != nil {
		return ai.ToolResult{}, attrs, toolCaseError(err)
	}
	return ai.ToolResult{Text: "The summary of the investigation was replaced.", Summary: "Wrote the summary"}, attrs, nil
}

func toolGetCase(ctx context.Context, t *aiToolbox, _ json.RawMessage) (ai.ToolResult, map[string]string, error) {
	attrs := map[string]string{"case_id": t.caseID}
	if t.caseID == "" {
		return ai.ToolResult{}, attrs, errors.New("this conversation is not inside an investigation")
	}
	d, err := t.api.loadCaseDetail(ctx, t.caseID)
	if err != nil {
		return ai.ToolResult{}, attrs, toolCaseError(err)
	}
	brief := t.caseBrief(ctx, d)
	return ai.ToolResult{
		Text:    toJSONText(brief),
		Summary: fmt.Sprintf("Read the investigation: %d items", brief.ItemCount),
	}, attrs, nil
}

// Limits of the compact description of a case given to the model. A
// folder may hold 500 items with 500-character captions; in full that
// is hundreds of kilobytes on every get_case.
const (
	caseBriefSummaryRunes = 6000
	// caseBriefTextRunes cuts a caption, a note or an event's text.
	caseBriefTextRunes = 200
	// caseBriefMaxItems is how many items, the newest, are listed.
	caseBriefMaxItems = 100
)

// clipRunes cuts s to n characters and marks it as cut, so the model
// does not take a shortened text for the whole of it.
func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n]) + "… [cut]"
}

// caseBriefItem is one folder item as the model reads it.
type caseBriefItem struct {
	ID      string  `json:"id"`
	Kind    string  `json:"kind"`
	Camera  string  `json:"camera,omitempty"`
	Name    string  `json:"camera_name,omitempty"`
	From    string  `json:"from,omitempty"`
	To      string  `json:"to,omitempty"`
	Every   float64 `json:"every_seconds,omitempty"`
	Caption string  `json:"caption,omitempty"`
	Event   string  `json:"event,omitempty"`
	Audit   string  `json:"audit,omitempty"`
	Text    string  `json:"text,omitempty"`
	AddedBy string  `json:"added_by,omitempty"`
	// NoFootage is set when the item points at footage that is gone.
	NoFootage bool `json:"no_footage,omitempty"`
}

// caseBrief is a case as the model reads it: get_case returns it, and
// a new conversation starts with it.
type caseBrief struct {
	Title     string          `json:"title"`
	State     string          `json:"state"`
	Window    string          `json:"window,omitempty"`
	Summary   string          `json:"summary,omitempty"`
	SummaryBy string          `json:"summary_written_by,omitempty"`
	ItemCount int             `json:"item_count"`
	Items     []caseBriefItem `json:"items"`
	Note      string          `json:"note,omitempty"`
}

func caseBriefActor(a defs.CaseActor) string {
	if a.Kind == defs.CaseActorAI {
		return "AI assistant"
	}
	if a.Name != "" {
		return a.Name
	}
	return a.ID
}

// caseBrief describes a case compactly: only the newest items of a
// big folder, with a count of the rest, and long captions, notes and
// the summary cut. What it returns stays in the conversation and is
// paid for on every later turn.
func (t *aiToolbox) caseBrief(ctx context.Context, d *defs.CaseDetail) caseBrief {
	rfc := func(at *time.Time) string {
		if at == nil {
			return ""
		}
		return at.Local().Format(time.RFC3339)
	}
	out := caseBrief{
		Title:     d.Title,
		State:     string(d.State),
		Summary:   clipRunes(d.Summary, caseBriefSummaryRunes),
		ItemCount: len(d.Items),
		Items:     []caseBriefItem{},
	}
	if d.WindowStart != nil && d.WindowEnd != nil {
		out.Window = rfc(d.WindowStart) + " to " + rfc(d.WindowEnd)
	}
	if d.SummaryBy != nil && d.Summary != "" {
		out.SummaryBy = caseBriefActor(*d.SummaryBy)
	}
	items := d.Items
	if len(items) > caseBriefMaxItems {
		out.Note = fmt.Sprintf("Only the newest %d of %d items are listed; the %d older ones are left out. The person can see them all in the folder.",
			caseBriefMaxItems, len(items), len(items)-caseBriefMaxItems)
		items = items[len(items)-caseBriefMaxItems:]
	}
	names := map[string]string{}
	for i := range items {
		it := &items[i]
		row := caseBriefItem{
			ID: it.ID, Kind: string(it.Kind), Camera: it.CameraID, Caption: clipRunes(it.Caption, caseBriefTextRunes),
			Every: it.EverySeconds, AddedBy: caseBriefActor(it.AddedBy),
		}
		if it.CameraID != "" {
			if _, ok := names[it.CameraID]; !ok {
				names[it.CameraID] = t.cameraLabel(ctx, it.CameraID)
			}
			if names[it.CameraID] != it.CameraID {
				row.Name = names[it.CameraID]
			}
		}
		switch it.Kind {
		case defs.CaseItemClip, defs.CaseItemFrameSequence:
			row.From, row.To = rfc(it.From), rfc(it.To)
			row.NoFootage = !it.HasFootage
		case defs.CaseItemSnapshot:
			row.From = rfc(it.From)
			row.NoFootage = !it.HasFootage
		case defs.CaseItemEvent:
			row.From = rfc(it.From)
			if it.Event != nil {
				row.Event = strings.TrimSpace(it.Event.Kind + " " + clipRunes(it.Event.Message, caseBriefTextRunes))
			}
		case defs.CaseItemAuditExcerpt:
			if q := it.AuditQuery; q != nil {
				row.From, row.To = rfc(q.From), rfc(q.To)
				var parts []string
				for _, kv := range [][2]string{{"action", q.Action}, {"actor", q.Actor}, {"ip", q.IP}, {"outcome", q.Outcome}} {
					if kv[1] != "" {
						parts = append(parts, kv[0]+"="+kv[1])
					}
				}
				parts = append(parts, fmt.Sprintf("%d entries", len(it.AuditEntries)))
				row.Audit = strings.Join(parts, ", ")
			}
		case defs.CaseItemNote:
			row.Text = clipRunes(it.Text, caseBriefTextRunes)
		}
		out.Items = append(out.Items, row)
	}
	return out
}

// ---- get_event (both chats) ------------------------------------------

// scaleDownJPEG returns a picture (JPEG or PNG) as a JPEG no wider
// than width. The picture is always decoded in full and written
// again, also when it already fits: a camera's own file can pass a
// look at its header and still be cut short or in a form the AI
// provider refuses, and one refused picture stops the whole
// conversation. It fails when the picture cannot be decoded or is too
// large to try.
func scaleDownJPEG(data []byte, width int) ([]byte, error) {
	isJPEG := len(data) > 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF
	decodeConfig, decode := png.DecodeConfig, png.Decode
	if isJPEG {
		decodeConfig, decode = jpeg.DecodeConfig, jpeg.Decode
	}
	cfg, err := decodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > aiEventSnapshotMaxPixels {
		return nil, errors.New("the picture is too large to scale down")
	}
	src, err := decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	sw, sh := src.Bounds().Dx(), src.Bounds().Dy()
	rgba := image.NewRGBA(image.Rect(0, 0, sw, sh))
	draw.Draw(rgba, rgba.Bounds(), src, src.Bounds().Min, draw.Src)
	if sw <= width {
		return frames.JPEG(rgba, 0)
	}
	dw, dh := width, max(1, sh*width/sw)
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	// Each output pixel is the average of the block of source pixels
	// it covers, which keeps small detail better than picking one.
	for y := 0; y < dh; y++ {
		y0 := y * sh / dh
		y1 := max((y+1)*sh/dh, y0+1)
		for x := 0; x < dw; x++ {
			x0 := x * sw / dw
			x1 := max((x+1)*sw/dw, x0+1)
			var r, g, b, n uint32
			for sy := y0; sy < y1; sy++ {
				row := rgba.Pix[sy*rgba.Stride+x0*4 : sy*rgba.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					r += uint32(row[i])
					g += uint32(row[i+1])
					b += uint32(row[i+2])
					n++
				}
			}
			o := dst.Pix[y*dst.Stride+x*4:]
			o[0], o[1], o[2], o[3] = uint8(r/n), uint8(g/n), uint8(b/n), 0xFF
		}
	}
	return frames.JPEG(dst, 0)
}

// eventSnapshotKinds are an event's stored pictures in the order the
// assistant is shown them: the first that can be read is used.
var eventSnapshotKinds = []string{detect.SnapshotKindBest, "full", "thumb"}

// eventSnapshotJPEG returns the picture kept with an event, no wider
// than the frames the model is otherwise shown: a camera's own
// snapshot can be megabytes, and a picture given to the model is sent
// again with every later message. kind says which stored picture it
// came from: "best" (the one local detection kept, which has the
// thing in it), then "full" (the camera's), then "thumb" (the
// fallback when the others are too big or cannot be read). It is
// empty with a nil picture when the event has none that can be read.
// stored says whether the event has a picture on record at all.
func (t *aiToolbox) eventSnapshotJPEG(ctx context.Context, eventID string) (jpg []byte, kind string, stored bool) {
	if t.api.Store == nil {
		return nil, "", false
	}
	for _, k := range eventSnapshotKinds {
		row, err := t.api.Store.EventSnapshots.Get(ctx, eventID, k)
		if err != nil || row == nil {
			continue
		}
		stored = true
		fi, err := os.Stat(row.Path)
		if err != nil || fi.Size() == 0 || fi.Size() > aiEventSnapshotMaxBytes {
			continue
		}
		data, err := os.ReadFile(row.Path)
		if err != nil {
			continue
		}
		if out, err := scaleDownJPEG(data, aiFrameWidth); err == nil {
			return out, k, true
		}
	}
	return nil, "", stored
}

// eventTrail is a stored event's trail, oldest first; nil for an event
// from before events kept one, or when it cannot be read.
func eventTrail(ev *store.Event) []defs.EventStep {
	if ev.StepsJSON == "" {
		return nil
	}
	var steps []defs.EventStep
	if json.Unmarshal([]byte(ev.StepsJSON), &steps) != nil {
		return nil
	}
	return steps
}

// eventJudgement is what the assistant made of a stored event; nil
// when it has not judged it.
func eventJudgement(ev *store.Event) *defs.EventAssistant {
	if ev.AssistantJSON == "" {
		return nil
	}
	var j defs.EventAssistant
	if json.Unmarshal([]byte(ev.AssistantJSON), &j) != nil || j.Summary == "" {
		return nil
	}
	return &j
}

func toolGetEvent(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		EventID string `json:"event_id"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"event_id": args.EventID}
	if args.EventID == "" {
		return ai.ToolResult{}, attrs, errors.New("give the event's id, from search_events")
	}
	type row struct {
		ID         string            `json:"id"`
		Camera     string            `json:"camera,omitempty"`
		CameraName string            `json:"camera_name,omitempty"`
		Kind       string            `json:"kind"`
		At         string            `json:"at"`
		Severity   string            `json:"severity,omitempty"`
		Source     string            `json:"source,omitempty"`
		Message    string            `json:"message,omitempty"`
		Details    json.RawMessage   `json:"details,omitempty"`
		Attributes map[string]string `json:"attributes,omitempty"`
		// Thing, Reports and Until are as in search_events. ReportedBy
		// is the event's trail, oldest first: who said what about it.
		// Assistant is what the assistant made of it earlier.
		Thing      string               `json:"thing,omitempty"`
		Reports    int                  `json:"reports,omitempty"`
		Until      string               `json:"until,omitempty"`
		ReportedBy []defs.EventStep     `json:"reported_by,omitempty"`
		Assistant  *defs.EventAssistant `json:"assistant,omitempty"`
		Snapshot   string               `json:"snapshot"`
	}
	var out row
	var at time.Time
	found := false
	if t.api.Store != nil {
		if ev, err := t.api.Store.Events.GetByID(ctx, args.EventID); err == nil && ev != nil {
			found = true
			at = ev.OccurredAt
			out = row{ID: ev.ID, Camera: ev.CameraID, Kind: ev.TypeID, Severity: ev.Severity, Source: ev.Source}
			if len(ev.PayloadJSON) > 2 && len(ev.PayloadJSON) <= 4000 && json.Valid([]byte(ev.PayloadJSON)) {
				out.Details = json.RawMessage(ev.PayloadJSON)
			}
			out.Thing = ev.Label
			if ev.Reports > 1 {
				out.Reports = ev.Reports
				if !ev.LastAt.IsZero() {
					out.Until = ev.LastAt.Local().Format(time.RFC3339)
				}
			}
			out.ReportedBy, out.Assistant = eventTrail(ev), eventJudgement(ev)
		}
	}
	if !found {
		// Events about the recorder itself are kept in memory.
		ev, ok := t.api.eventStore().GetByID(args.EventID)
		if !ok {
			return ai.ToolResult{}, attrs, errAINoSuchEvent
		}
		at = ev.OccurredAt
		out = row{ID: ev.ID, Kind: ev.Kind, Severity: string(ev.Severity), Message: ev.Message, Attributes: ev.Attributes}
		if ev.SubjectKind == defs.EventSubjectKindCamera {
			out.Camera = ev.SubjectID
		}
	}
	out.At = at.Local().Format(time.RFC3339)
	label := out.Kind + " event"
	if out.Camera != "" {
		attrs["camera"] = out.Camera
		if name := t.cameraLabel(ctx, out.Camera); name != out.Camera {
			out.CameraName = name
		}
		label += " on " + t.cameraLabel(ctx, out.Camera)
	}
	label += ", " + at.Local().Format("Jan 2 15:04:05")

	res := ai.ToolResult{Summary: "Read the " + label}
	jpg, kind, stored := t.eventSnapshotJPEG(ctx, args.EventID)
	switch {
	case jpg != nil:
		out.Snapshot = fmt.Sprintf("The image that follows is the picture the camera sent with this event, at most %d pixels wide.", aiFrameWidth)
		if kind == detect.SnapshotKindBest {
			out.Snapshot = fmt.Sprintf("The image that follows is the picture local detection kept of this event, the one in which it saw the thing best, at most %d pixels wide.", aiFrameWidth)
		}
		if kind == "thumb" {
			out.Snapshot = "The full picture the camera sent with this event is too large or could not be read, so the image that follows is only its small thumbnail. Use get_frames around the event's time for a better look."
		}
		res.Images = [][]byte{jpg}
		res.Frames = 1
		res.Summary = "Looked at the " + label
		t.observeFrames("ai_event_snapshot", out.Camera, at, at, 1)
	case stored:
		out.Snapshot = "This event has a snapshot, but it could not be read, so no image is attached. Use get_frames around its time to see what the camera recorded."
	default:
		out.Snapshot = "This event has no snapshot. Use get_frames around its time to see what the camera recorded."
	}
	res.Text = toJSONText(out)
	return res, attrs, nil
}
