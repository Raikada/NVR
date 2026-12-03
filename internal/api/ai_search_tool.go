// Package api: the assistant's search_footage tool. It reads the same
// notes about recorded footage as GET /v1/footage/search, through the
// same store query.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// aiToolMaxFootageRows is the most stretches one call returns.
	aiToolMaxFootageRows = 30
	// aiToolAuditWords is how much of the searched words the audit
	// entry keeps, in characters.
	aiToolAuditWords = 80
)

// searchFootageTool is the tool's entry in aiReadTools.
var searchFootageTool = aiTool{
	def: ai.ToolDef{
		Name: "search_footage",
		Description: "Search the notes the recorder keeps about recorded footage. Each result is one stretch of one camera's recording with how much movement it had, the objects local detection saw (people, vehicles, animals and things such as a bag or a chair), the events that fell in it, moments worth looking at, and a short written description when there is one. " +
			"Use it to find when something happened by what it looked like (\"red van\", \"parcel\"), or to list the stretches with people or movement in a range, before looking at frames. Newest first. " +
			"A stretch with no description has not been described; that does not mean nothing happened.",
		Properties: map[string]any{
			"camera":     prop("string", descCamera+" Leave out for all cameras."),
			"from":       prop("string", descFrom+" Leave out to search back as far as the notes go."),
			"to":         prop("string", descTo+" Leave out for up to now."),
			"words":      prop("string", "Words to find in the descriptions and in what was seen, such as \"white van\". All must match."),
			"kind":       prop("string", "Only stretches with this in them: person, vehicle, animal, object, motion, or an event type id such as doorbell."),
			"min_motion": prop("integer", "Only stretches with movement in at least this percent of the time, 0 to 100."),
		},
	},
	perm: rbac.PermRecordingPlayback,
	run:  toolSearchFootage,
}

func toolSearchFootage(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct {
		Camera    string `json:"camera"`
		From      string `json:"from"`
		To        string `json:"to"`
		Words     string `json:"words"`
		Kind      string `json:"kind"`
		MinMotion int    `json:"min_motion"`
	}
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	q := store.FootageQuery{Words: args.Words, MinMotion: args.MinMotion, Limit: aiToolMaxFootageRows}
	var err error
	if args.From != "" {
		if q.From, err = parseAtTimestamp(args.From); err != nil {
			return ai.ToolResult{}, nil, errors.New("from must be an RFC 3339 time with an offset, such as 2026-12-01T14:00:00-06:00")
		}
	}
	if args.To != "" {
		if q.To, err = parseAtTimestamp(args.To); err != nil {
			return ai.ToolResult{}, nil, errors.New("to must be an RFC 3339 time with an offset, such as 2026-12-01T14:10:00-06:00")
		}
	}
	if !q.From.IsZero() && !q.To.IsZero() && !q.To.After(q.From) {
		return ai.ToolResult{}, nil, errors.New("to must be after from")
	}

	attrs := map[string]string{}
	if args.Camera != "" {
		attrs["camera"] = args.Camera
		q.CameraIDs = []string{args.Camera}
	}
	if !q.From.IsZero() {
		attrs["from"] = q.From.UTC().Format(time.RFC3339)
	}
	if !q.To.IsZero() {
		attrs["to"] = q.To.UTC().Format(time.RFC3339)
	}
	if args.Kind != "" {
		attrs["kind"] = args.Kind
		q.Kinds = []string{args.Kind}
	}
	if args.MinMotion != 0 {
		attrs["min_motion"] = strconv.Itoa(args.MinMotion)
	}
	if args.Words != "" {
		words := []rune(args.Words)
		if len(words) > aiToolAuditWords {
			words = words[:aiToolAuditWords]
		}
		attrs["words"] = string(words)
	}
	if args.Kind != "" && !footageKindPattern.MatchString(args.Kind) {
		return ai.ToolResult{}, attrs, errors.New("kind must be person, vehicle, animal, object, motion or an event type id such as doorbell")
	}
	if args.MinMotion < 0 || args.MinMotion > 100 {
		return ai.ToolResult{}, attrs, errors.New("min_motion must be a whole number from 0 to 100")
	}
	if t.api.Store == nil || t.api.Store.Footage == nil {
		return ai.ToolResult{}, attrs, errors.New("the notes about footage are not available")
	}

	segs, next, err := t.api.Store.Footage.Search(ctx, q)
	if err != nil {
		return ai.ToolResult{}, attrs, err
	}
	type moment struct {
		At   string `json:"at"`
		What string `json:"what"`
	}
	type row struct {
		Camera          string   `json:"camera"`
		From            string   `json:"from"`
		To              string   `json:"to"`
		InProgress      bool     `json:"in_progress,omitempty"`
		OpenAt          string   `json:"open_at"`
		MovementPercent *int     `json:"movement_percent,omitempty"`
		Objects         []string `json:"objects"`
		Events          []string `json:"events"`
		Moments         []moment `json:"moments"`
		Description     string   `json:"description,omitempty"`
		Described       bool     `json:"described"`
	}
	local := func(at time.Time) string { return at.Local().Format(time.RFC3339) }
	counts := func(list []store.FootageCount) []string {
		out := make([]string, 0, len(list))
		for _, c := range list {
			out = append(out, fmt.Sprintf("%s ×%d", c.Label, c.Count))
		}
		return out
	}
	rows := make([]row, 0, len(segs))
	for _, s := range segs {
		r := row{
			Camera: s.CameraID, From: local(s.StartedAt), To: local(s.EndedAt), InProgress: !s.Final,
			OpenAt:  local(footageOpenAt(s, q.Kinds)),
			Objects: counts(s.Objects), Events: counts(s.Events),
			Moments:     make([]moment, 0, len(s.Moments)),
			Description: s.Description,
			Described:   s.DescState == store.FootageDescDone,
		}
		if s.WatchedPct >= footageWatchedPercent {
			pct := s.MotionPct
			r.MovementPercent = &pct
		}
		for _, m := range s.Moments {
			r.Moments = append(r.Moments, moment{At: local(m.At), What: m.What})
		}
		rows = append(rows, r)
	}
	out := map[string]any{"footage": rows}
	if next != "" {
		out["note"] = fmt.Sprintf("Only the first %d are shown; narrow the range or add words to see the rest.", len(rows))
	}
	summary := fmt.Sprintf("Found %d stretches of footage", len(rows))
	if !q.From.IsZero() && !q.To.IsZero() {
		summary += ", " + clockSpan(q.From, q.To)
	}
	return ai.ToolResult{Text: toJSONText(out), Summary: summary}, attrs, nil
}
