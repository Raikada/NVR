// Package api: the assistant's memory tools.
//
// remember, update_memory, forget and merge_profiles write to the
// memory through the same rules a person's request goes through
// (ai_memory.go, ai_profiles_auto.go); recall reads it;
// instruction_done says a standing instruction was carried out. All
// are for an administrator's conversation and for the recorder's own
// work: the memory holds people's names and faces.
//
// The safety rule is in the code, not in the prompt. When nobody is
// asking (the assistant works on its own), it may keep and change its
// own notes, and it may add people and vehicles it noticed, but only as
// suggestions: such a profile gives nobody any standing. It can never
// change, add a picture to or remove a profile the owner confirmed,
// never confirm one, never set a vehicle's owner and never add or
// change a standing instruction. So nothing a camera shows or hears can
// become a trusted identity or an order.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// aiMemoryOnlyAPerson is what the assistant is told when it tries, on
// its own, to write what only a person may.
const aiMemoryOnlyAPerson = "Only a person can do that. Working on your own you can add people and vehicles you noticed as suggestions, " +
	"and change, merge or forget those. What the owner confirmed, confirming a profile, a vehicle's owner and standing instructions are the owner's."

// aiRecallPictures is how many of a profile's pictures recall shows.
const aiRecallPictures = 3

const descMemoryID = "The id as the memory shows it: note:…, person:…, vehicle:… or instruction:…"

func stringList(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

// memoryWriteProps are the fields remember and update_memory share.
func memoryWriteProps() map[string]any {
	return map[string]any{
		"text":        prop("string", "A note: what to remember. A person or vehicle: notes about them. An instruction: what to do."),
		"camera":      prop("string", "A note: the camera it is about, by id or name. Leave out for the whole site."),
		"name":        prop("string", "A person or vehicle: their name. Working on your own: a short working title that describes them, never a name."),
		"description": prop("string", "A person or vehicle: what they look like and who they are."),
		"owner":       prop("string", "A vehicle: the person it belongs to, by id or name."),
		"plate":       prop("string", "A vehicle: its plate. Only a plate the owner told you, or one read with certainty."),
		"event_id":    prop("string", "A person or vehicle: keep this event's picture as a picture of them."),
		"frame": map[string]any{
			"type":        "object",
			"description": "A person or vehicle: keep a frame you choose from recorded footage as a picture of them. Look at it first with get_frames, then give the same camera, the frame's time and, to cut it to them, the crop.",
			"properties": map[string]any{
				"camera": prop("string", descCamera),
				"at":     prop("string", "The frame's time, RFC 3339 with offset, as get_frames captioned it."),
				"crop": map[string]any{
					"type": "array", "items": map[string]any{"type": "number"},
					"description": "Region to keep as [x, y, width, height] in fractions of the picture from its top left. Leave out for the whole frame.",
				},
			},
			"required": []string{"camera", "at"},
		},
		"repeat": map[string]any{
			"type": "string", "enum": []string{defs.AIRepeatEachTime, defs.AIRepeatHourly, defs.AIRepeatDaily, defs.AIRepeatOnce},
			"description": "An instruction: how often it may be carried out.",
		},
		"profiles": stringList("An instruction: the people or vehicles it is about, by id or name."),
		"cameras":  stringList("An instruction: the cameras it applies at, by id or name. Leave out for every camera."),
	}
}

func withProps(base map[string]any, more map[string]any) map[string]any {
	for k, v := range more {
		base[k] = v
	}
	return base
}

// memoryTools are the assistant's memory tools, in a fixed order.
var memoryTools = []aiTool{
	{
		def: ai.ToolDef{
			Name: "remember",
			Description: "Keep something in the recorder's memory, which you are shown again in later conversations: a note (something to know about the site or one camera), " +
				"a person or a vehicle, or a standing instruction (something the owner asks you to do whenever it applies, such as greeting someone). " +
				"A person or vehicle the owner tells you about is confirmed; one you add working on your own is only a suggestion until the owner confirms it. " +
				"Remember what will help later, not what an event already records.",
			Properties: withProps(memoryWriteProps(), map[string]any{
				"kind": map[string]any{
					"type": "string", "enum": []string{defs.AIMemoryNote, defs.AIMemoryPerson, defs.AIMemoryVehicle, defs.AIMemoryInstruction},
					"description": "What to keep.",
				},
			}),
			Required: []string{"kind"},
		},
		perm:         rbac.PermSystemSettingsWrite,
		adminOnly:    true,
		run:          toolRemember,
		acts:         true,
		afterRestart: rememberAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name: "update_memory",
			Description: "Change something in the recorder's memory. Give its id and only the fields to change; event_id adds an event's picture to a person or vehicle, and frame adds a frame you choose from the footage. " +
				"When the owner tells you who a suggested person or vehicle is, give its id and the name: that also confirms it.",
			Properties: withProps(memoryWriteProps(), map[string]any{
				"id":      prop("string", descMemoryID),
				"confirm": prop("boolean", "A person or vehicle you suggested: the owner says it is right as it is."),
			}),
			Required: []string{"id"},
		},
		perm:         rbac.PermSystemSettingsWrite,
		adminOnly:    true,
		run:          toolUpdateMemory,
		acts:         true,
		afterRestart: updateMemoryAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name:        "forget",
			Description: "Remove something from the recorder's memory. Removing a person or vehicle also removes their pictures and every standing instruction that names them.",
			Properties:  map[string]any{"id": prop("string", descMemoryID)},
			Required:    []string{"id"},
		},
		perm:         rbac.PermSystemSettingsWrite,
		adminOnly:    true,
		run:          toolForget,
		acts:         true,
		afterRestart: forgetAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name: "merge_profiles",
			Description: "Two profiles are the same person or the same vehicle: fold `other` into `keep`. " +
				"Working on your own you can only merge two profiles you made yourself.",
			Properties: map[string]any{
				"keep":  prop("string", "The profile that stays, as the memory shows it (person:… or vehicle:…)."),
				"other": prop("string", "The profile that is folded into it and then removed."),
			},
			Required: []string{"keep", "other"},
		},
		perm:         rbac.PermSystemSettingsWrite,
		adminOnly:    true,
		run:          toolMergeProfiles,
		acts:         true,
		afterRestart: mergeProfilesAfterRestart,
	},
	{
		def: ai.ToolDef{
			Name: "recall",
			Description: "Look in the recorder's memory. Give query (words to look for) for the 8 best matches, or id for one thing in full; " +
				"a person or vehicle comes with up to 3 of their pictures and the standing instructions that name them. Give exactly one of the two.",
			Properties: map[string]any{
				"query": prop("string", "Words to look for."),
				"id":    prop("string", descMemoryID),
			},
		},
		perm:      rbac.PermSystemSettingsRead,
		adminOnly: true,
		run:       toolRecall,
	},
	{
		def: ai.ToolDef{
			Name:        "instruction_done",
			Description: "Say that a standing instruction was carried out just now, so the recorder knows when it is next due.",
			Properties: map[string]any{
				"id":   prop("string", "The standing instruction's id (instruction:…)."),
				"note": prop("string", "One line on what was done."),
			},
			Required: []string{"id"},
		},
		perm:         rbac.PermSystemSettingsWrite,
		adminOnly:    true,
		run:          toolInstructionDone,
		acts:         true,
		afterRestart: instructionDoneAfterRestart,
	},
}

// memoryTool returns one of the memory tools by name. It panics on a
// name there is no tool for: it is used when tool lists are built.
func memoryTool(name string) aiTool {
	for i := range memoryTools {
		if memoryTools[i].def.Name == name {
			return memoryTools[i]
		}
	}
	panic("there is no memory tool named " + name)
}

// memoryToolArgs is the input of remember and update_memory. A field
// that was not given is nil.
type memoryToolArgs struct {
	ID          string  `json:"id"`
	Kind        string  `json:"kind"`
	Text        *string `json:"text"`
	Camera      *string `json:"camera"`
	Name        *string `json:"name"`
	Description *string `json:"description"`
	Owner       *string `json:"owner"`
	Plate       *string `json:"plate"`
	EventID     *string `json:"event_id"`
	Frame       *struct {
		Camera string    `json:"camera"`
		At     string    `json:"at"`
		Crop   []float64 `json:"crop"`
	} `json:"frame"`
	Repeat   *string   `json:"repeat"`
	Profiles *[]string `json:"profiles"`
	Cameras  *[]string `json:"cameras"`
	Confirm  *bool     `json:"confirm"`
}

func str(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// given names the fields of the list that were given.
func (m *memoryToolArgs) given(names ...string) []string {
	has := map[string]bool{
		"text": m.Text != nil, "camera": m.Camera != nil, "name": m.Name != nil, "description": m.Description != nil,
		"owner": m.Owner != nil, "plate": m.Plate != nil, "event_id": m.EventID != nil, "frame": m.Frame != nil, "repeat": m.Repeat != nil,
		"profiles": m.Profiles != nil, "cameras": m.Cameras != nil, "confirm": m.Confirm != nil,
	}
	var out []string
	for _, n := range names {
		if has[n] {
			out = append(out, n)
		}
	}
	return out
}

// fits refuses the fields that do not belong to a kind of thing.
func (m *memoryToolArgs) fits(kind string) error {
	var wrong []string
	what := "A note"
	switch kind {
	case defs.AIMemoryNote:
		wrong = m.given("name", "description", "owner", "plate", "event_id", "frame", "repeat", "profiles", "cameras", "confirm")
	case defs.AIMemoryPerson:
		what = "A person"
		wrong = m.given("camera", "owner", "plate", "repeat", "profiles", "cameras")
	case defs.AIMemoryVehicle:
		what = "A vehicle"
		wrong = m.given("camera", "repeat", "profiles", "cameras")
	case defs.AIMemoryInstruction:
		what = "A standing instruction"
		wrong = m.given("camera", "name", "description", "owner", "plate", "event_id", "frame", "confirm")
	}
	if len(wrong) > 0 {
		return fmt.Errorf("%s has no %s. Leave it out.", what, strings.Join(wrong, ", ")) //nolint:revive,staticcheck
	}
	return nil
}

// memoryParseID reads an id as the memory shows it ("person:<uuid>").
func memoryParseID(s string) (kind, id string, err error) {
	kind, id, ok := strings.Cut(strings.TrimSpace(s), ":")
	id = strings.TrimSpace(id)
	switch kind {
	case defs.AIMemoryNote, defs.AIMemoryPerson, defs.AIMemoryVehicle, defs.AIMemoryInstruction:
		if ok && id != "" {
			return kind, id, nil
		}
	}
	return "", "", errors.New("give the id as the memory shows it, such as note:… or person:…; recall finds ids")
}

// memoryProfileNamed finds a person or vehicle by id ("person:<uuid>"
// or the bare uuid) or by name. kinds limits what it may be. A name
// nobody or more than one has is an error that lists the choices.
func (t *aiToolbox) memoryProfileNamed(ctx context.Context, s string, kinds ...string) (*store.AIProfile, error) {
	s = strings.TrimSpace(s)
	allowed := func(kind string) bool {
		for _, k := range kinds {
			if k == kind {
				return true
			}
		}
		return len(kinds) == 0
	}
	what := "person or vehicle"
	if len(kinds) == 1 {
		what = kinds[0]
	}
	if s == "" {
		return nil, fmt.Errorf("say which %s, by id or name", what)
	}
	id := s
	if kind, rest, err := memoryParseID(s); err == nil && (kind == defs.AIMemoryPerson || kind == defs.AIMemoryVehicle) {
		id = rest
	}
	if p, err := t.api.Store.AIProfiles.Get(ctx, id); err == nil {
		if !allowed(p.Kind) {
			return nil, fmt.Errorf("%s is a %s, and a %s is needed here", p.Name, p.Kind, what)
		}
		return p, nil
	}
	all, err := t.api.Store.AIProfiles.List(ctx, "")
	if err != nil {
		return nil, err
	}
	var match []*store.AIProfile
	var choices []string
	for _, p := range all {
		if !allowed(p.Kind) {
			continue
		}
		choices = append(choices, fmt.Sprintf("%s (%s:%s)", oneLine(p.Name), p.Kind, p.ID))
		if strings.EqualFold(oneLine(p.Name), oneLine(s)) {
			match = append(match, p)
		}
	}
	switch {
	case len(match) == 1:
		return match[0], nil
	case len(match) > 1:
		choices = choices[:0]
		for _, p := range match {
			choices = append(choices, fmt.Sprintf("%s (%s:%s)", oneLine(p.Name), p.Kind, p.ID))
		}
		return nil, fmt.Errorf("more than one is named %q; give the id of one of: %s", s, strings.Join(choices, ", "))
	case len(choices) == 0:
		return nil, fmt.Errorf("there is no %s in the memory yet", what)
	}
	return nil, fmt.Errorf("there is no %s named %q in the memory. There are: %s", what, s, strings.Join(choices, ", "))
}

// memoryCameraNamed finds a camera by id or by name.
func (t *aiToolbox) memoryCameraNamed(ctx context.Context, s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("say which camera, by id or name")
	}
	if row, _, ok := t.api.memoryCamera(ctx, s); ok {
		return row.ID, nil
	}
	cams, err := t.api.Store.Cameras.List(ctx, store.ListCamerasFilter{Limit: 500})
	if err != nil {
		return "", err
	}
	var match, choices []string
	for _, c := range cams {
		choices = append(choices, fmt.Sprintf("%s (%s)", oneLine(cameraRowName(c)), c.ID))
		if strings.EqualFold(oneLine(cameraRowName(c)), oneLine(s)) || strings.EqualFold(c.Name, s) {
			match = append(match, c.ID)
		}
	}
	switch {
	case len(match) == 1:
		return match[0], nil
	case len(match) > 1:
		return "", fmt.Errorf("more than one camera is named %q; give the id of one of: %s", s, strings.Join(match, ", "))
	case len(choices) == 0:
		return "", errors.New("this recorder has no cameras")
	}
	return "", fmt.Errorf("there is no camera named %q. There are: %s", s, strings.Join(choices, ", "))
}

func (t *aiToolbox) memoryProfileIDs(ctx context.Context, list []string) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, s := range list {
		p, err := t.memoryProfileNamed(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, p.ID)
	}
	return out, nil
}

func (t *aiToolbox) memoryCameraIDs(ctx context.Context, list []string) ([]string, error) {
	out := make([]string, 0, len(list))
	for _, s := range list {
		id, err := t.memoryCameraNamed(ctx, s)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

// memoryCallID is the id of the thing a call creates: made from the
// call when the conversation has a journal, so the same call can never
// create two, and so a cut call can be checked afterwards.
func memoryCallID(ctx context.Context) string {
	if ref, ok := aiCallRefOf(ctx); ok {
		return aiCallUUID(ref)
	}
	return uuid.NewString()
}

// memoryCallPictureID is the id of the picture a remember call adds to
// the profile it creates.
func memoryCallPictureID(profileID string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte("raikada:ai-memory-picture:"+profileID)).String()
}

// memoryRefused marks a call's audit entry as refused when the memory
// said that only a person may do what was asked, and passes the error on.
func memoryRefused(attrs map[string]string, err error) error {
	var me *memoryError
	if errors.As(err, &me) && me == errMemoryOnlyAPerson {
		attrs["result"] = "refused"
	}
	return err
}

// memorySaved is what remember and update_memory answer.
type memorySaved struct {
	ID    string `json:"id"`
	Saved bool   `json:"saved"`
	Face  string `json:"face"`
	Said  string `json:"said"`
}

func memorySavedResult(out memorySaved, summary string) ai.ToolResult {
	return ai.ToolResult{Text: toJSONText(out), Summary: summary}
}

// memoryEventPictureFor adds an event's picture to a profile for a
// tool, and says in a sentence how that went. A picture that could not
// be kept does not undo what was saved.
func (t *aiToolbox) memoryEventPictureFor(ctx context.Context, p *store.AIProfile, pictureID, eventID string) (face, said string) {
	pic, err := t.api.memoryEventPicture(ctx, t.memoryBy(), p.ID, pictureID, eventID, nil)
	var me *memoryError
	switch {
	case err == nil:
		switch pic.FaceState {
		case defs.AIPictureFaceOK:
			return pic.FaceState, " The event's picture was kept, and the face in it is on file."
		case defs.AIPictureFacePending:
			return pic.FaceState, " The event's picture was kept; face recognition is not running, so the face will be read later."
		}
		return pic.FaceState, " The event's picture was kept."
	case errors.As(err, &me) && me.text == memoryNoFace:
		return defs.AIPictureFaceNone, " The event's picture was not kept: no face could be found in it."
	}
	return "", " The event's picture was not kept: " + sentenceOf(err)
}

// memoryFramePictureFor keeps the frame args.Frame names as a picture
// of a profile and says, in a sentence for the tool result, how that
// went. Nothing is said when no frame was given.
func (t *aiToolbox) memoryFramePictureFor(ctx context.Context, p *store.AIProfile, pictureID string, args *memoryToolArgs, attrs map[string]string) (face, said string) {
	if args.Frame == nil {
		return "", ""
	}
	f := args.Frame
	attrs["frame_camera"], attrs["frame_at"] = f.Camera, f.At
	at, err := parseAtTimestamp(f.At)
	if err != nil {
		return "", " The frame was not kept: " + sentenceOf(err)
	}
	if _, _, err := t.guardCameraRow(ctx, f.Camera); err != nil {
		return "", " The frame was not kept: " + sentenceOf(err)
	}
	var crop *frames.Rect
	if len(f.Crop) > 0 {
		if len(f.Crop) != 4 {
			return "", " The frame was not kept: crop must be [x, y, width, height]."
		}
		crop = &frames.Rect{X: f.Crop[0], Y: f.Crop[1], W: f.Crop[2], H: f.Crop[3]}
		if !crop.Valid() {
			return "", " The frame was not kept: crop must lie inside the picture, every value from 0 to 1."
		}
	}
	pic, err := t.api.memoryFootagePicture(ctx, t.memoryBy(), p.ID, pictureID, f.Camera, at, crop)
	if err != nil {
		return "", " The frame was not kept: " + sentenceOf(err)
	}
	switch pic.FaceState {
	case defs.AIPictureFaceOK:
		return pic.FaceState, " The frame was kept, and the face in it is on file."
	case defs.AIPictureFacePending:
		return pic.FaceState, " The frame was kept; face recognition is not running, so the face will be read later."
	case defs.AIPictureFaceNone:
		return pic.FaceState, " The frame was kept. No face was found in it, so it helps you know them by their looks and not face recognition."
	}
	return pic.FaceState, " The frame was kept."
}

func toolRemember(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args memoryToolArgs
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"kind": args.Kind}
	a, by := t.api, t.memoryBy()
	if a.Store == nil {
		return ai.ToolResult{}, attrs, errMemoryUnavailable
	}
	switch args.Kind {
	case defs.AIMemoryNote, defs.AIMemoryPerson, defs.AIMemoryVehicle, defs.AIMemoryInstruction:
	default:
		return ai.ToolResult{}, attrs, errors.New("kind must be note, person, vehicle or instruction")
	}
	if args.ID != "" {
		return ai.ToolResult{}, attrs, errors.New("remember makes something new and takes no id; use update_memory to change what is there")
	}
	if args.Confirm != nil {
		return ai.ToolResult{}, attrs, errors.New("remember takes no confirm; use update_memory on a profile that is there")
	}
	// On its own the assistant never adds a standing instruction, and
	// never gives a vehicle an owner. A person or vehicle it adds is a
	// suggestion: memoryAddProfile sees to that.
	if t.onItsOwn() && (args.Kind == defs.AIMemoryInstruction || strings.TrimSpace(str(args.Owner)) != "") {
		attrs["result"] = "refused"
		return ai.ToolResult{}, attrs, errMemoryOnlyAPerson
	}
	if err := args.fits(args.Kind); err != nil {
		return ai.ToolResult{}, attrs, err
	}
	id := memoryCallID(ctx)

	switch args.Kind {
	case defs.AIMemoryNote:
		cameraID := ""
		if s := strings.TrimSpace(str(args.Camera)); s != "" {
			var err error
			if cameraID, err = t.memoryCameraNamed(ctx, s); err != nil {
				return ai.ToolResult{}, attrs, err
			}
			attrs["camera"] = cameraID
		}
		source := defs.AINoteByPerson
		if t.onItsOwn() {
			source = defs.AINoteByAssistant
		}
		n, err := a.memoryAddNote(ctx, by, id, str(args.Text), cameraID, source, nil)
		if err != nil {
			return ai.ToolResult{}, attrs, err
		}
		attrs["id"] = "note:" + n.ID
		where := "the whole site"
		if cameraID != "" {
			where = t.cameraLabel(ctx, cameraID)
		}
		said := "Kept as a note about " + where + "."
		if source == defs.AINoteByAssistant {
			a.memoryCapLearned(ctx, by, cameraID)
			if _, gerr := a.Store.AINotes.Get(ctx, n.ID); gerr != nil {
				said = "Kept. The notes learned about " + where + " were then merged into fewer; use recall to read them."
			}
		}
		return memorySavedResult(memorySaved{ID: "note:" + n.ID, Saved: true, Said: said}, "Remembered a note about "+where), attrs, nil

	case defs.AIMemoryPerson, defs.AIMemoryVehicle:
		pin := memoryProfileIn{
			Kind: args.Kind, Name: str(args.Name), Description: str(args.Description), Notes: str(args.Text), Plate: str(args.Plate),
		}
		if s := strings.TrimSpace(str(args.Owner)); s != "" {
			owner, err := t.memoryProfileNamed(ctx, s, defs.AIMemoryPerson)
			if err != nil {
				return ai.ToolResult{}, attrs, err
			}
			pin.OwnerID = owner.ID
		}
		p, err := a.memoryAddProfile(ctx, by, id, pin)
		if err != nil {
			return ai.ToolResult{}, attrs, memoryRefused(attrs, err)
		}
		out := memorySaved{ID: p.Kind + ":" + p.ID, Saved: true, Said: p.Name + " is now in the memory as a " + p.Kind + "."}
		if p.Trust == defs.AITrustSuggested {
			out.Said = strconv.Quote(p.Name) + " is now in the memory as a " + p.Kind +
				" you suggested. It gives nobody any standing until the owner confirms it."
		}
		attrs["id"], attrs["trust"] = out.ID, p.Trust
		if eventID := strings.TrimSpace(str(args.EventID)); eventID != "" {
			attrs["event_id"] = eventID
			face, said := t.memoryEventPictureFor(ctx, p, memoryCallPictureID(p.ID), eventID)
			out.Face, out.Said = face, out.Said+said
		} else if args.Frame != nil {
			face, said := t.memoryFramePictureFor(ctx, p, memoryCallPictureID(p.ID), &args, attrs)
			out.Face, out.Said = face, out.Said+said
		} else if p.Kind == defs.AIMemoryPerson && p.Trust != defs.AITrustSuggested {
			out.Said += " They have no picture yet, so they cannot be recognised by face; the owner can add one in Assistant, Memory."
		}
		return memorySavedResult(out, "Remembered "+p.Name), attrs, nil
	}

	// A standing instruction.
	iin := memoryInstructionIn{Text: str(args.Text), Repeat: str(args.Repeat)}
	var err error
	if args.Profiles != nil {
		if iin.ProfileIDs, err = t.memoryProfileIDs(ctx, *args.Profiles); err != nil {
			return ai.ToolResult{}, attrs, err
		}
	}
	if args.Cameras != nil {
		if iin.CameraIDs, err = t.memoryCameraIDs(ctx, *args.Cameras); err != nil {
			return ai.ToolResult{}, attrs, err
		}
	}
	row, err := a.memoryAddInstruction(ctx, by, id, iin)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	attrs["id"] = "instruction:" + row.ID
	return memorySavedResult(memorySaved{
		ID: "instruction:" + row.ID, Saved: true,
		Said: "Kept as a standing instruction (" + memoryRepeatWords[row.Repeat] + "). The recorder will tell you when it applies.",
	}, "Remembered a standing instruction"), attrs, nil
}

// memoryOwnNote refuses, when the assistant works on its own, a note
// that it did not write itself.
func (t *aiToolbox) memoryOwnNote(ctx context.Context, id string) error {
	if !t.onItsOwn() {
		return nil
	}
	n, err := t.api.Store.AINotes.Get(ctx, id)
	if err != nil {
		return memoryNotFound(err, defs.AIMemoryNote)
	}
	if n.Source != defs.AINoteByAssistant {
		return errors.New("Only a person can do that. A note a person wrote is theirs to change.") //nolint:revive,staticcheck
	}
	return nil
}

func toolUpdateMemory(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args memoryToolArgs
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"id": args.ID}
	a, by := t.api, t.memoryBy()
	if a.Store == nil {
		return ai.ToolResult{}, attrs, errMemoryUnavailable
	}
	kind, id, err := memoryParseID(args.ID)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	attrs["kind"] = kind
	if args.Kind != "" && args.Kind != kind {
		return ai.ToolResult{}, attrs, errors.New("the kind of something in the memory cannot be changed")
	}
	if t.onItsOwn() && kind == defs.AIMemoryInstruction {
		attrs["result"] = "refused"
		return ai.ToolResult{}, attrs, errMemoryOnlyAPerson
	}
	if err := args.fits(kind); err != nil {
		return ai.ToolResult{}, attrs, err
	}
	out := memorySaved{ID: kind + ":" + id, Saved: true}

	switch kind {
	case defs.AIMemoryNote:
		if err := t.memoryOwnNote(ctx, id); err != nil {
			attrs["result"] = "refused"
			return ai.ToolResult{}, attrs, err
		}
		var cameraID *string
		if args.Camera != nil {
			v := ""
			if s := strings.TrimSpace(*args.Camera); s != "" {
				if v, err = t.memoryCameraNamed(ctx, s); err != nil {
					return ai.ToolResult{}, attrs, err
				}
			}
			cameraID = &v
		}
		if args.Text == nil && cameraID == nil {
			return ai.ToolResult{}, attrs, errors.New("say what to change: text, camera or both")
		}
		if _, err := a.memoryUpdateNote(ctx, by, id, args.Text, cameraID); err != nil {
			return ai.ToolResult{}, attrs, err
		}
		out.Said = "The note was changed."
		return memorySavedResult(out, "Changed a note"), attrs, nil

	case defs.AIMemoryPerson, defs.AIMemoryVehicle:
		p, err := a.Store.AIProfiles.Get(ctx, id)
		if err != nil || p.Kind != kind {
			return ai.ToolResult{}, attrs, memoryNotFound(store.ErrAIMemoryNotFound, kind)
		}
		patch := memoryProfilePatch{Name: args.Name, Description: args.Description, Notes: args.Text, Plate: args.Plate}
		if args.Owner != nil {
			v := ""
			if s := strings.TrimSpace(*args.Owner); s != "" {
				owner, oerr := t.memoryProfileNamed(ctx, s, defs.AIMemoryPerson)
				if oerr != nil {
					return ai.ToolResult{}, attrs, oerr
				}
				v = owner.ID
			}
			patch.OwnerID = &v
		}
		eventID := strings.TrimSpace(str(args.EventID))
		confirm := args.Confirm != nil && *args.Confirm
		fields := patch.Name != nil || patch.Description != nil || patch.Notes != nil || patch.Plate != nil || patch.OwnerID != nil
		if eventID != "" && args.Frame != nil {
			return ai.ToolResult{}, attrs, errors.New("give event_id or frame, not both; call again for the other")
		}
		if !fields && eventID == "" && args.Frame == nil && !confirm {
			return ai.ToolResult{}, attrs, errors.New("say what to change")
		}
		was := p.Trust
		if by.onItsOwn() && (confirm || ((eventID != "" || args.Frame != nil) && was != defs.AITrustSuggested)) {
			// Refused before anything is changed.
			return ai.ToolResult{}, attrs, memoryRefused(attrs, errMemoryOnlyAPerson)
		}
		if fields {
			if p, err = a.memoryUpdateProfile(ctx, by, id, patch); err != nil {
				return ai.ToolResult{}, attrs, memoryRefused(attrs, err)
			}
			out.Said = p.Name + " was changed."
		}
		if confirm {
			if p, err = a.memoryConfirmProfile(ctx, by, id); err != nil {
				return ai.ToolResult{}, attrs, memoryRefused(attrs, err)
			}
		}
		if was == defs.AITrustSuggested && p.Trust == defs.AITrustConfirmed {
			attrs["confirmed"] = "true"
			out.Said = strings.TrimSpace(out.Said + " " + p.Name + " is now confirmed: a " + p.Kind + " the owner knows.")
		} else if confirm && !fields {
			out.Said = p.Name + " was already confirmed."
		}
		if eventID != "" {
			attrs["event_id"] = eventID
			face, said := t.memoryEventPictureFor(ctx, p, memoryCallID(ctx), eventID)
			out.Face, out.Said = face, strings.TrimSpace(out.Said+said)
		}
		if args.Frame != nil {
			face, said := t.memoryFramePictureFor(ctx, p, memoryCallID(ctx), &args, attrs)
			out.Face, out.Said = face, strings.TrimSpace(out.Said+said)
		}
		return memorySavedResult(out, "Changed "+p.Name), attrs, nil
	}

	// A standing instruction.
	patch := memoryInstructionPatch{Text: args.Text, Repeat: args.Repeat}
	if args.Profiles != nil {
		ids, perr := t.memoryProfileIDs(ctx, *args.Profiles)
		if perr != nil {
			return ai.ToolResult{}, attrs, perr
		}
		patch.ProfileIDs = &ids
	}
	if args.Cameras != nil {
		ids, cerr := t.memoryCameraIDs(ctx, *args.Cameras)
		if cerr != nil {
			return ai.ToolResult{}, attrs, cerr
		}
		patch.CameraIDs = &ids
	}
	if patch.Text == nil && patch.Repeat == nil && patch.ProfileIDs == nil && patch.CameraIDs == nil {
		return ai.ToolResult{}, attrs, errors.New("say what to change")
	}
	if _, err := a.memoryUpdateInstruction(ctx, by, id, patch); err != nil {
		return ai.ToolResult{}, attrs, err
	}
	out.Said = "The standing instruction was changed."
	return memorySavedResult(out, "Changed a standing instruction"), attrs, nil
}

func toolForget(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		ID string `json:"id"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"id": args.ID}
	a, by := t.api, t.memoryBy()
	if a.Store == nil {
		return ai.ToolResult{}, attrs, errMemoryUnavailable
	}
	kind, id, err := memoryParseID(args.ID)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	attrs["kind"] = kind
	if t.onItsOwn() && kind == defs.AIMemoryInstruction {
		attrs["result"] = "refused"
		return ai.ToolResult{}, attrs, errMemoryOnlyAPerson
	}
	also := []string{}
	summary := "Forgot a note"
	switch kind {
	case defs.AIMemoryNote:
		if err := t.memoryOwnNote(ctx, id); err != nil {
			attrs["result"] = "refused"
			return ai.ToolResult{}, attrs, err
		}
		err = a.memoryDeleteNote(ctx, by, id)
	case defs.AIMemoryInstruction:
		summary = "Forgot a standing instruction"
		err = a.memoryDeleteInstruction(ctx, by, id)
	default:
		var p *store.AIProfile
		if p, err = a.Store.AIProfiles.Get(ctx, id); err != nil || p.Kind != kind {
			return ai.ToolResult{}, attrs, memoryNotFound(store.ErrAIMemoryNotFound, kind)
		}
		var instructions []string
		if _, instructions, err = a.memoryDeleteProfile(ctx, by, id); err == nil {
			summary = "Forgot " + p.Name
			for _, inID := range instructions {
				also = append(also, "instruction:"+inID)
			}
		}
	}
	if err != nil {
		return ai.ToolResult{}, attrs, memoryRefused(attrs, err)
	}
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"id": kind + ":" + id, "forgotten": true, "also": also}),
		Summary: summary,
	}, attrs, nil
}

func toolRecall(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Query string `json:"query"`
		ID    string `json:"id"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	args.Query, args.ID = strings.TrimSpace(args.Query), strings.TrimSpace(args.ID)
	a := t.api
	if a.Store == nil {
		return ai.ToolResult{}, nil, errMemoryUnavailable
	}
	if (args.Query == "") == (args.ID == "") {
		return ai.ToolResult{}, nil, errors.New("give exactly one of query (words to look for) and id (one thing in full)")
	}
	d, err := a.memoryLoad(ctx)
	if err != nil {
		return ai.ToolResult{}, nil, err
	}
	now, loc := time.Now(), a.memoryLocation(ctx)
	if args.Query != "" {
		attrs := map[string]string{"query": autoCut(args.Query, aiToolAuditWords)}
		found := memorySearch(d, args.Query, now, loc)
		more := 0
		if len(found) > aiRecallResults {
			more = len(found) - aiRecallResults
			found = found[:aiRecallResults]
		}
		if found == nil {
			found = []memoryFound{}
		}
		return ai.ToolResult{
			Text:    toJSONText(map[string]any{"found": found, "more": more}),
			Summary: fmt.Sprintf("Looked in the memory: %d found", len(found)+more),
		}, attrs, nil
	}

	attrs := map[string]string{"id": args.ID}
	kind, id, err := memoryParseID(args.ID)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	switch kind {
	case defs.AIMemoryNote:
		for _, n := range d.notes {
			if n.ID != id {
				continue
			}
			about := "the whole site"
			if n.CameraID != "" {
				about = d.cameraName(n.CameraID)
			}
			return ai.ToolResult{
				Text: toJSONText(map[string]any{
					"id": "note:" + n.ID, "kind": kind, "text": n.Text, "about": about, "camera": n.CameraID,
					"learned": n.Source == defs.AINoteByAssistant, "updated": n.UpdatedAt.In(loc).Format(time.RFC3339),
				}),
				Summary: "Read a note from the memory",
			}, attrs, nil
		}
	case defs.AIMemoryInstruction:
		for _, row := range d.instructions {
			if row.ID != id {
				continue
			}
			type named struct {
				ID   string `json:"id"`
				Name string `json:"name"`
			}
			profiles, cameras := []named{}, []named{}
			for _, pid := range row.ProfileIDs {
				if p := d.profileOf[pid]; p != nil {
					profiles = append(profiles, named{p.Kind + ":" + p.ID, p.Name})
				}
			}
			for _, cid := range row.CameraIDs {
				cameras = append(cameras, named{cid, d.cameraName(cid)})
			}
			out := map[string]any{
				"id": "instruction:" + row.ID, "kind": kind, "text": row.Text, "repeat": row.Repeat,
				"profiles": profiles, "cameras": cameras, "due": instructionDue(row, now, loc),
			}
			if row.LastDoneAt != nil {
				out["last_done"] = row.LastDoneAt.In(loc).Format(time.RFC3339)
				out["last_note"] = row.LastNote
			}
			return ai.ToolResult{Text: toJSONText(out), Summary: "Read a standing instruction from the memory"}, attrs, nil
		}
	default:
		p := d.profileOf[id]
		if p == nil || p.Kind != kind {
			break
		}
		out := map[string]any{
			"id": p.Kind + ":" + p.ID, "kind": p.Kind, "name": p.Name, "description": p.Description, "notes": p.Notes,
			"trust": profileTrust(p),
		}
		suggested := p.Trust == defs.AITrustSuggested
		if suggested {
			out["name"] = p.Name + " " + memorySuggestedMark
			out["standing"] = "A working title you gave, not a name. Never greet, name aloud or trust anyone because of this profile."
		}
		if p.SeenCount > 0 && !p.LastSeenAt.IsZero() {
			out["seen"] = map[string]any{
				"times": p.SeenCount, "days": max(p.SeenDays, 1),
				"first": profileFirstSeen(p).In(loc).Format(time.RFC3339), "last": p.LastSeenAt.In(loc).Format(time.RFC3339),
				"last_camera": d.cameraName(p.LastSeenCamera),
			}
		}
		if p.Kind == defs.AIMemoryVehicle {
			out["plate"] = p.PlateKey
			if owner := d.profileOf[p.OwnerID]; owner != nil {
				out["owner"] = map[string]string{"id": "person:" + owner.ID, "name": owner.Name}
			}
		} else {
			out["faces_on_file"] = d.pictures[p.ID][1]
		}
		instructions := []string{}
		for _, row := range d.instructions {
			for _, pid := range row.ProfileIDs {
				if pid == p.ID {
					instructions = append(instructions, strings.TrimPrefix(d.instructionLine(row, now, loc), "- "))
					break
				}
			}
		}
		out["instructions"] = instructions
		res := ai.ToolResult{Summary: "Read " + p.Name + " from the memory"}
		pictures, perr := a.Store.AIProfiles.Pictures(ctx, p.ID)
		if perr != nil {
			return ai.ToolResult{}, attrs, perr
		}
		for _, pic := range pictures {
			if len(res.Images) >= aiRecallPictures {
				break
			}
			if jpg, jerr := a.profilePictureJPEG(ctx, pic.ID, aiRecallPictureWidth); jerr == nil {
				res.Images = append(res.Images, jpg)
			}
		}
		out["pictures"] = len(pictures)
		switch n := len(res.Images); {
		case n == 0:
			out["images"] = "No picture is attached."
		default:
			if suggested {
				out["images"] = fmt.Sprintf("The %s that follow are pictures you kept of sightings of them.", plural(n, "image", "images"))
			} else {
				out["images"] = fmt.Sprintf("The %s that follow are pictures the owner keeps of %s.", plural(n, "image", "images"), p.Name)
			}
		}
		res.Text = toJSONText(out)
		return res, attrs, nil
	}
	return ai.ToolResult{}, attrs, memoryNotFound(store.ErrAIMemoryNotFound, kind)
}

// memoryInstructionEvent is the event an instruction turn is about: the
// recorder starts such a turn as the job "instruction:<id>:<event id>".
// It is empty in any other conversation.
func (t *aiToolbox) memoryInstructionEvent(ctx context.Context, instructionID string) string {
	ref, ok := aiCallRefOf(ctx)
	if !ok || t.api.Store == nil {
		return ""
	}
	c, err := t.api.Store.AIConversations.Get(ctx, ref.ConvID)
	if err != nil || c == nil {
		return ""
	}
	if eventID, ok := strings.CutPrefix(c.JobKey, "instruction:"+instructionID+":"); ok {
		return eventID
	}
	return ""
}

func memoryInstructionID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if kind, id, err := memoryParseID(s); err == nil {
		if kind != defs.AIMemoryInstruction {
			return "", errors.New("that is not a standing instruction; give an id that starts with instruction:")
		}
		return id, nil
	}
	if s == "" || strings.Contains(s, ":") {
		return "", errors.New("give the standing instruction's id (instruction:…)")
	}
	return s, nil
}

func toolInstructionDone(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"id": args.ID, "kind": defs.AIMemoryInstruction}
	id, err := memoryInstructionID(args.ID)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	eventID := t.memoryInstructionEvent(ctx, id)
	if eventID != "" {
		attrs["event_id"] = eventID
	}
	by := t.memoryBy()
	if err := t.api.markInstructionDone(ctx, id, time.Now(), eventID, args.Note, by.actor); err != nil {
		return ai.ToolResult{}, attrs, err
	}
	return ai.ToolResult{
		Text:    toJSONText(map[string]any{"id": "instruction:" + id, "done": true}),
		Summary: "Marked a standing instruction as done",
	}, attrs, nil
}

// ---- a call that was cut off ---------------------------------------------------
//
// The rules below say what a writing call that had started and has no
// result is taken to be. They only read the memory.

var (
	memoryCutNotDone = aiSettled{Text: aiCutNotDone, Outcome: store.AICallFailed}
	memoryCutUnknown = aiSettled{
		Text: "This call was cut off before its result was recorded, and the recorder could not check whether it changed the memory. " +
			"Use recall to see what the memory holds before you do it again.",
		Outcome: store.AICallUnknown,
	}
)

// memoryCutCheck turns the outcome of looking for something into what
// a cut call is taken to be: there, not there, or not known.
func memoryCutCheck(err error, done string) aiSettled {
	switch {
	case err == nil:
		return aiSettled{Text: done, Outcome: store.AICallOK}
	case errors.Is(err, store.ErrAIMemoryNotFound):
		return memoryCutNotDone
	}
	return memoryCutUnknown
}

// rememberAfterRestart: the thing's id comes from the call, so the
// memory says whether the call got as far as keeping it.
func rememberAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args memoryToolArgs
	if t.api.Store == nil || decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return memoryCutNotDone
	}
	id := aiCallUUID(aiCallRef{ConvID: c.ConversationID, Seq: c.Seq, Position: c.Position})
	var err error
	switch args.Kind {
	case defs.AIMemoryNote:
		_, err = t.api.Store.AINotes.Get(ctx, id)
	case defs.AIMemoryPerson, defs.AIMemoryVehicle:
		_, err = t.api.Store.AIProfiles.Get(ctx, id)
	case defs.AIMemoryInstruction:
		_, err = t.api.Store.AIInstructions.Get(ctx, id)
	default:
		return memoryCutNotDone
	}
	done := "Done: kept in the memory as " + args.Kind + ":" + id + "."
	if args.EventID != nil && (args.Kind == defs.AIMemoryPerson || args.Kind == defs.AIMemoryVehicle) {
		done += " Use recall on it to see whether the event's picture was kept too."
	}
	return memoryCutCheck(err, done)
}

// forgetAfterRestart: gone means done.
func forgetAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct {
		ID string `json:"id"`
	}
	if t.api.Store == nil || decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return memoryCutNotDone
	}
	kind, id, err := memoryParseID(args.ID)
	if err != nil {
		return memoryCutNotDone
	}
	switch kind {
	case defs.AIMemoryNote:
		_, err = t.api.Store.AINotes.Get(ctx, id)
	case defs.AIMemoryInstruction:
		_, err = t.api.Store.AIInstructions.Get(ctx, id)
	default:
		_, err = t.api.Store.AIProfiles.Get(ctx, id)
	}
	switch {
	case errors.Is(err, store.ErrAIMemoryNotFound):
		return aiSettled{Text: "Done: it is no longer in the memory.", Outcome: store.AICallOK}
	case err == nil:
		return memoryCutNotDone
	}
	return memoryCutUnknown
}

// memoryCutSince reports whether a moment is not before a cut call began.
func memoryCutSince(at time.Time, c *store.AIToolCall) bool {
	return !c.StartedAt.IsZero() && !at.Before(c.StartedAt.Truncate(time.Millisecond))
}

// updateMemoryAfterRestart: done when the thing was changed since the
// call began (or the picture the call adds is there), else not done.
func updateMemoryAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args memoryToolArgs
	if t.api.Store == nil || decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return memoryCutNotDone
	}
	kind, id, err := memoryParseID(args.ID)
	if err != nil {
		return memoryCutNotDone
	}
	var changed time.Time
	switch kind {
	case defs.AIMemoryNote:
		var n *store.AINote
		if n, err = t.api.Store.AINotes.Get(ctx, id); err == nil {
			changed = n.UpdatedAt
		}
	case defs.AIMemoryInstruction:
		var in *store.AIInstruction
		if in, err = t.api.Store.AIInstructions.Get(ctx, id); err == nil {
			changed = in.UpdatedAt
		}
	default:
		var p *store.AIProfile
		if p, err = t.api.Store.AIProfiles.Get(ctx, id); err == nil {
			changed = p.UpdatedAt
			picture := aiCallUUID(aiCallRef{ConvID: c.ConversationID, Seq: c.Seq, Position: c.Position})
			if _, perr := t.api.Store.AIProfiles.GetPicture(ctx, picture); perr == nil {
				return aiSettled{Text: "Done: the picture was added.", Outcome: store.AICallOK}
			}
		}
	}
	switch {
	case errors.Is(err, store.ErrAIMemoryNotFound):
		return memoryCutNotDone
	case err != nil:
		return memoryCutUnknown
	case memoryCutSince(changed, c):
		return aiSettled{Text: "Done: the change is in the memory.", Outcome: store.AICallOK}
	}
	return memoryCutNotDone
}

// instructionDoneAfterRestart: done when the instruction was marked
// since the call began, else not done.
func instructionDoneAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct {
		ID   string `json:"id"`
		Note string `json:"note"`
	}
	if t.api.Store == nil || decodeToolInput(json.RawMessage(c.InputJSON), &args) != nil {
		return memoryCutNotDone
	}
	id, err := memoryInstructionID(args.ID)
	if err != nil {
		return memoryCutNotDone
	}
	in, err := t.api.Store.AIInstructions.Get(ctx, id)
	switch {
	case errors.Is(err, store.ErrAIMemoryNotFound):
		return memoryCutNotDone
	case err != nil:
		return memoryCutUnknown
	case in.LastDoneAt != nil && memoryCutSince(*in.LastDoneAt, c):
		return aiSettled{Text: "Done: the standing instruction is marked as done.", Outcome: store.AICallOK}
	}
	return memoryCutNotDone
}
