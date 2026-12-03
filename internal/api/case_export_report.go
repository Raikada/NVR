// Package api: what a case download says about itself.
//
// Three files of the ZIP are written here: report.html (the folder as
// a page to read, with nothing loaded from anywhere else),
// manifest.json (every item and the SHA-256 of every file) and
// custody.txt (who made the case, who added what, who built the
// download).
//
// Titles, summaries, captions, notes and camera names are typed by
// people or written by the assistant. In the report every one of them
// goes through html/template; in the custody record none of the free
// text appears at all, and names are kept to one line.
package api //nolint:revive

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"html/template"
	"image"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames"
)

// caseReportItem is one folder item as the report shows it.
type caseReportItem struct {
	Number  string
	Kind    string
	Caption string
	// ByAI marks what the assistant wrote: its caption, and its text
	// when the item is a note.
	ByAI    bool
	AddedBy string
	AddedAt string
	Camera  string
	When    string
	Files   []string
	// Thumbs are small JPEGs as data: URIs. They are built here from
	// pictures this recorder decoded, never from anything typed.
	Thumbs []template.URL
	// Unavailable says why the item's footage is not in the ZIP.
	Unavailable string

	Event      *caseReportEvent
	AuditQuery string
	Audit      []caseReportAuditRow
	IsAudit    bool
	Note       string
}

type caseReportEvent struct {
	Kind     string
	Severity string
	Message  string
	Details  []caseReportPair
}

type caseReportPair struct{ Key, Value string }

type caseReportAuditRow struct {
	When, Actor, Action, Outcome, Resource, Address string
}

// caseReportData is everything report.html shows.
type caseReportData struct {
	Title       string
	State       string
	Window      string
	OpenedBy    string
	OpenedAt    string
	ClosedAt    string
	Summary     string
	SummaryBy   string
	SummaryByAI bool
	Cameras     string
	ExportedBy  string
	ExportedAt  string
	TimeZone    string
	Version     string
	Items       []caseReportItem
	Skipped     []string
}

// addThumb adds a picture to the item, shrunk to at most width pixels
// wide. A picture that will not encode is left out; the full-size
// file is in the ZIP either way.
func (r *caseReportItem) addThumb(img *image.RGBA, width int) {
	jpg, err := frames.JPEG(scaleDown(img, width), caseExportThumbQuality)
	if err != nil {
		return
	}
	//nolint:gosec // base64 of a JPEG encoded here; no typed text reaches this URL
	r.Thumbs = append(r.Thumbs, template.URL("data:image/jpeg;base64,"+base64.StdEncoding.EncodeToString(jpg)))
}

func caseKindLabel(kind defs.CaseItemKind) string {
	switch kind {
	case defs.CaseItemClip:
		return "clip"
	case defs.CaseItemSnapshot:
		return "snapshot"
	case defs.CaseItemFrameSequence:
		return "frame sequence"
	case defs.CaseItemEvent:
		return "event"
	case defs.CaseItemAuditExcerpt:
		return "audit excerpt"
	case defs.CaseItemNote:
		return "note"
	}
	return "item"
}

// caseSentence makes a reason ("the recording is ...") a sentence.
func caseSentence(reason string) string {
	if reason == "" {
		return ""
	}
	return strings.ToUpper(reason[:1]) + reason[1:] + "."
}

// caseOneLine keeps a typed name on one line of a plain-text file: a
// camera named with a line break in it cannot write a line of its own
// into the custody record.
func caseOneLine(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, s)
	return strings.Join(strings.Fields(s), " ")
}

// caseActorLabel names who did something, for the report and the
// custody record.
func caseActorLabel(by defs.CaseActor) string {
	name := caseOneLine(by.Name)
	if name == "" {
		name = caseOneLine(by.ID)
	}
	if by.Kind == defs.CaseActorAI {
		label := "the AI assistant"
		if id := caseOneLine(by.ID); id != "" {
			label += " (" + id + ")"
		}
		if who := caseOneLine(by.OnBehalfOf); who != "" {
			label += " for " + who
		}
		return label
	}
	if name == "" {
		return "an unknown user"
	}
	return name
}

const caseReadableTime = "2006-01-02 15:04:05 MST"

// caseTimeZoneLabel names the recorder's time zone for a reader: the
// zone's name when the system knows it, and always the offset.
func caseTimeZoneLabel(now time.Time) string {
	label := now.Format("MST (UTC-07:00)")
	if name := now.Location().String(); name != "" && name != "Local" {
		label = name + ", " + label
	}
	return label
}

// caseItemWhen describes the footage or moment an item points at.
func caseItemWhen(it *defs.CaseItem, loc *time.Location) string {
	if it.From == nil {
		return ""
	}
	from := it.From.In(loc).Format(caseReadableTime)
	switch it.Kind {
	case defs.CaseItemClip:
		if it.To != nil {
			return from + " to " + it.To.In(loc).Format(caseReadableTime)
		}
	case defs.CaseItemFrameSequence:
		if it.To != nil {
			return fmt.Sprintf("%s to %s, a frame every %g seconds",
				from, it.To.In(loc).Format(caseReadableTime), it.EverySeconds)
		}
	}
	return from
}

func caseAuditQueryLabel(q *defs.CaseAuditQuery, loc *time.Location) string {
	if q == nil {
		return ""
	}
	var parts []string
	if q.From != nil {
		parts = append(parts, "from "+q.From.In(loc).Format(caseReadableTime))
	}
	if q.To != nil {
		parts = append(parts, "to "+q.To.In(loc).Format(caseReadableTime))
	}
	for _, p := range []struct{ name, v string }{
		{"action", q.Action}, {"actor", q.Actor}, {"address", q.IP}, {"outcome", q.Outcome},
	} {
		if p.v != "" {
			parts = append(parts, p.name+" "+p.v)
		}
	}
	if len(parts) == 0 {
		return "Every entry"
	}
	return "Entries " + strings.Join(parts, ", ")
}

// reportItem starts an item's entry in the report; the builder adds
// its pictures, files and whether its footage was there.
func (b *caseExportBuild) reportItem(it *defs.CaseItem, num, camera string) caseReportItem {
	rep := caseReportItem{
		Number:  num,
		Kind:    strings.ToUpper(caseKindLabel(it.Kind)[:1]) + caseKindLabel(it.Kind)[1:],
		Caption: it.Caption,
		ByAI:    it.AddedBy.Kind == defs.CaseActorAI,
		AddedBy: caseActorLabel(it.AddedBy),
		AddedAt: it.CreatedAt.In(b.loc).Format(caseReadableTime),
		Camera:  camera,
		When:    caseItemWhen(it, b.loc),
		Note:    it.Text,
	}
	if it.Kind == defs.CaseItemSnapshot && it.Crop != nil {
		rep.When += fmt.Sprintf(", with a crop %d by %d pixels at %d, %d", it.Crop.W, it.Crop.H, it.Crop.X, it.Crop.Y)
	}
	if ev := it.Event; ev != nil {
		e := &caseReportEvent{Kind: ev.Kind, Severity: string(ev.Severity), Message: ev.Message}
		keys := make([]string, 0, len(ev.Attributes))
		for k := range ev.Attributes {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			e.Details = append(e.Details, caseReportPair{Key: k, Value: ev.Attributes[k]})
		}
		rep.Event = e
	}
	if it.Kind == defs.CaseItemAuditExcerpt {
		rep.IsAudit = true
		rep.AuditQuery = caseAuditQueryLabel(it.AuditQuery, b.loc)
		for _, e := range it.AuditEntries {
			row := caseReportAuditRow{
				When:    e.OccurredAt.In(b.loc).Format(caseReadableTime),
				Actor:   string(e.ActorKind),
				Action:  e.Action,
				Outcome: string(e.Outcome),
				Address: e.SourceIP,
			}
			if e.ActorID != "" {
				row.Actor += " " + e.ActorID
			}
			row.Resource = e.ResourceKind
			if e.ResourceID != "" {
				row.Resource += " " + e.ResourceID
			}
			rep.Audit = append(rep.Audit, row)
		}
	}
	return rep
}

func (b *caseExportBuild) reportData(d *defs.CaseDetail, exportedBy string) caseReportData {
	data := caseReportData{
		Title:      d.Title,
		State:      string(d.State),
		OpenedBy:   caseActorLabel(d.OpenedBy),
		OpenedAt:   d.CreatedAt.In(b.loc).Format(caseReadableTime),
		Summary:    d.Summary,
		ExportedBy: exportedBy,
		ExportedAt: b.now.In(b.loc).Format(caseReadableTime),
		TimeZone:   caseTimeZoneLabel(b.now.In(b.loc)),
		Version:    b.job.api.Version,
		Items:      b.report,
		Skipped:    b.skipped,
	}
	if d.WindowStart != nil && d.WindowEnd != nil {
		data.Window = d.WindowStart.In(b.loc).Format(caseReadableTime) + " to " + d.WindowEnd.In(b.loc).Format(caseReadableTime)
	}
	if d.ClosedAt != nil {
		data.ClosedAt = d.ClosedAt.In(b.loc).Format(caseReadableTime)
	}
	if d.SummaryBy != nil {
		data.SummaryBy = caseActorLabel(*d.SummaryBy)
		data.SummaryByAI = d.SummaryBy.Kind == defs.CaseActorAI
	}
	names := make([]string, 0, len(d.CameraIDs))
	for _, id := range d.CameraIDs {
		names = append(names, b.cameraName(id))
	}
	data.Cameras = strings.Join(names, ", ")
	return data
}

// The page loads nothing: its styles are inline, its pictures are
// data: URIs, and the content policy forbids scripts and requests
// outright, so opening evidence in a browser tells nobody about it.
var caseReportTemplate = template.Must(template.New("report").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta http-equiv="Content-Security-Policy" content="default-src 'none'; img-src data:; style-src 'unsafe-inline'">
<title>{{.Title}}</title>
<style>
:root { color-scheme: light dark; --fg: #1b1f24; --muted: #5c6670; --line: #d5dae0; --bg: #ffffff; --panel: #f5f7f9; --mark-bg: #fff1cc; --mark-fg: #6b4a00; --warn: #a12b1f; }
@media (prefers-color-scheme: dark) {
  :root { --fg: #e6e9ec; --muted: #9aa4ae; --line: #343b43; --bg: #14171a; --panel: #1c2025; --mark-bg: #4a3a0c; --mark-fg: #ffdf8a; --warn: #ff9c8f; }
}
* { box-sizing: border-box; }
body { margin: 0 auto; padding: 32px 24px 64px; max-width: 920px; background: var(--bg); color: var(--fg); font: 15px/1.5 system-ui, -apple-system, "Segoe UI", sans-serif; }
h1 { font-size: 26px; line-height: 1.25; margin: 0 0 16px; overflow-wrap: anywhere; }
h2 { font-size: 18px; margin: 36px 0 12px; }
h3 { font-size: 15px; margin: 0; }
dl { display: grid; grid-template-columns: max-content 1fr; gap: 4px 16px; margin: 0; }
dt { color: var(--muted); }
dd { margin: 0; overflow-wrap: anywhere; }
.text { white-space: pre-wrap; overflow-wrap: anywhere; margin: 0; }
.ai { display: inline-block; padding: 1px 8px; border-radius: 10px; background: var(--mark-bg); color: var(--mark-fg); font-size: 12px; font-weight: 600; vertical-align: middle; }
.item { border: 1px solid var(--line); border-radius: 8px; padding: 16px; margin: 0 0 16px; background: var(--panel); break-inside: avoid; }
.item header { display: flex; flex-wrap: wrap; gap: 8px; align-items: baseline; margin-bottom: 10px; }
.num { color: var(--muted); font-variant-numeric: tabular-nums; }
.meta { color: var(--muted); font-size: 13px; margin: 8px 0 0; overflow-wrap: anywhere; }
.thumbs { display: flex; flex-wrap: wrap; gap: 8px; margin: 10px 0; }
.thumbs img { max-width: 100%; height: auto; border-radius: 4px; display: block; }
.missing { color: var(--warn); font-weight: 600; margin: 8px 0; }
.files { margin: 8px 0 0; padding-left: 18px; font-size: 13px; overflow-wrap: anywhere; }
.scroll { overflow-x: auto; }
table { border-collapse: collapse; width: 100%; font-size: 13px; }
th, td { text-align: left; padding: 4px 10px 4px 0; border-bottom: 1px solid var(--line); vertical-align: top; }
th { color: var(--muted); font-weight: 600; }
a { color: inherit; }
footer { margin-top: 40px; color: var(--muted); font-size: 13px; }
</style>
</head>
<body>
<h1>{{.Title}}</h1>
<dl>
<dt>State</dt><dd>{{.State}}{{if .ClosedAt}}, closed {{.ClosedAt}}{{end}}</dd>
{{if .Window}}<dt>Time window</dt><dd>{{.Window}}</dd>{{end}}
<dt>Opened by</dt><dd>{{.OpenedBy}}, {{.OpenedAt}}</dd>
{{if .Cameras}}<dt>Cameras</dt><dd>{{.Cameras}}</dd>{{end}}
<dt>Downloaded by</dt><dd>{{.ExportedBy}}, {{.ExportedAt}}</dd>
<dt>Times shown in</dt><dd>{{.TimeZone}}</dd>
</dl>

<h2>Summary {{if .SummaryByAI}}<span class="ai">Written by AI</span>{{end}}</h2>
{{if .Summary}}<p class="text">{{.Summary}}</p>
{{if .SummaryBy}}<p class="meta">Written by {{.SummaryBy}}</p>{{end}}
{{else}}<p class="meta">No summary has been written.</p>{{end}}

{{if .Skipped}}<h2>Not included</h2>
<ul>{{range .Skipped}}<li>{{.}}</li>{{end}}</ul>{{end}}

<h2>Folder</h2>
{{if not .Items}}<p class="meta">The folder is empty.</p>{{end}}
{{range .Items}}<section class="item">
<header><span class="num">{{.Number}}</span><h3>{{.Kind}}</h3>{{if .ByAI}}<span class="ai">Written by AI</span>{{end}}</header>
{{if .Caption}}<p class="text">{{.Caption}}</p>{{end}}
{{if .Note}}<p class="text">{{.Note}}</p>{{end}}
{{if .Unavailable}}<p class="missing">Unavailable: {{.Unavailable}}</p>{{end}}
{{if .Thumbs}}<div class="thumbs">{{range .Thumbs}}<img src="{{.}}" alt="">{{end}}</div>{{end}}
{{with .Event}}<dl>
<dt>Event</dt><dd>{{.Kind}}</dd>
{{if .Severity}}<dt>Severity</dt><dd>{{.Severity}}</dd>{{end}}
{{if .Message}}<dt>Message</dt><dd>{{.Message}}</dd>{{end}}
{{range .Details}}<dt>{{.Key}}</dt><dd>{{.Value}}</dd>{{end}}
</dl>{{end}}
{{if .IsAudit}}<p class="meta">{{.AuditQuery}}</p>
{{if .Audit}}<div class="scroll"><table>
<thead><tr><th>Time</th><th>Who</th><th>Action</th><th>Outcome</th><th>On</th><th>Address</th></tr></thead>
<tbody>{{range .Audit}}<tr><td>{{.When}}</td><td>{{.Actor}}</td><td>{{.Action}}</td><td>{{.Outcome}}</td><td>{{.Resource}}</td><td>{{.Address}}</td></tr>{{end}}</tbody>
</table></div>{{else}}<p class="meta">No audit entries matched when this was added.</p>{{end}}{{end}}
<p class="meta">{{if .Camera}}Camera {{.Camera}}. {{end}}{{if .When}}{{.When}}. {{end}}Added by {{.AddedBy}}, {{.AddedAt}}.</p>
{{if .Files}}<ul class="files">{{range .Files}}<li><a href="{{.}}">{{.}}</a></li>{{end}}</ul>{{end}}
</section>
{{end}}
<footer>Raikada recorder {{.Version}}. The SHA-256 of every file in this download is in manifest.json; custody.txt says who added what.</footer>
</body>
</html>
`))

func renderCaseReport(data caseReportData) ([]byte, error) {
	var buf bytes.Buffer
	if err := caseReportTemplate.Execute(&buf, data); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// manifest lists the case, every item with its files, and every file
// with its size and SHA-256.
func (b *caseExportBuild) manifest(d *defs.CaseDetail, exportedBy string) defs.CaseManifest {
	items := b.items
	if items == nil {
		items = []defs.CaseManifestItem{}
	}
	files := b.files
	if files == nil {
		files = []defs.CaseManifestFile{}
	}
	return defs.CaseManifest{
		Case:            d.Case,
		RecorderID:      b.job.api.recorderID(),
		RecorderVersion: b.job.api.Version,
		TimeZone:        caseTimeZoneLabel(b.now.In(b.loc)),
		ExportedAt:      b.now.UTC(),
		ExportedBy:      exportedBy,
		Items:           items,
		Files:           files,
	}
}

// custody writes the plain-text record of who handled the case. It
// carries names, kinds, cameras and times only: no title, summary,
// caption or note, so the record cannot be made to say something by
// what someone typed into the case.
func (b *caseExportBuild) custody(d *defs.CaseDetail, exportedBy string) string {
	at := func(t time.Time) string { return t.In(b.loc).Format(caseReadableTime) }
	var sb strings.Builder
	line := func(format string, args ...any) { fmt.Fprintf(&sb, format+"\n", args...) }

	line("CUSTODY RECORD")
	line("")
	line("Investigation: %s", d.ID)
	if id := b.job.api.recorderID(); id != "" {
		line("Recorder:      %s", id)
	}
	line("Version:       %s", caseOneLine(b.job.api.Version))
	line("Times are in:  %s", caseTimeZoneLabel(b.now.In(b.loc)))
	line("")
	line("CREATED")
	line("  %s  by %s", at(d.CreatedAt), caseActorLabel(d.OpenedBy))
	if d.ClosedAt != nil {
		line("  %s  closed", at(*d.ClosedAt))
	}
	line("")
	line("ITEMS ADDED")
	if len(b.items) == 0 {
		line("  None.")
	}
	for _, mi := range b.items {
		it := mi.Item
		what := caseKindLabel(it.Kind)
		if mi.Camera != "" {
			what += fmt.Sprintf(", camera %q", caseOneLine(mi.Camera))
		}
		if it.From != nil {
			what += ", " + at(*it.From)
			if it.To != nil && !it.To.Equal(*it.From) {
				what += " to " + at(*it.To)
			}
		}
		line("  %0*d  %s  by %s", b.width, it.Position, at(it.CreatedAt), caseActorLabel(it.AddedBy))
		line("      %s", what)
		switch {
		case mi.Skipped != "":
			line("      not in this download: %s", mi.Skipped)
		case len(mi.Files) == 1:
			line("      file: %s", mi.Files[0])
		case len(mi.Files) > 1:
			line("      files: %d, the first is %s", len(mi.Files), mi.Files[0])
		}
	}
	line("")
	line("THIS DOWNLOAD")
	line("  %s  built by %s", at(b.now), caseOneLine(exportedBy))
	line("  Download id: %s", b.job.exportID)
	line("")
	line("HOW TO VERIFY")
	line("  manifest.json lists the SHA-256 and the size of every other file in")
	line("  this download, this one included. Work out a file's SHA-256 (for")
	line("  example with \"sha256sum <file>\", or \"shasum -a 256 <file>\") and")
	line("  compare it with the manifest. The SHA-256 of the whole ZIP is kept")
	line("  by the recorder with the download, and in its audit log under")
	line("  case.exported.")
	return sb.String()
}
