package notifications

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/store"
)

// CasePayloadSchema is the schema string of a notification about a case.
const CasePayloadSchema = "raikada.case.v1"

// CaseEventNeedsReview is what a case notification says: an
// investigation was opened or grew, and a person should look at it.
// The value is sent as the X-Raikada-Event header and as "type" in
// the body.
const CaseEventNeedsReview = "case.needs_review"

// caseSummaryMaxRunes keeps a notification short: the full summary is
// one click away in the web client.
const caseSummaryMaxRunes = 500

// externalURLSetting is the system setting holding the address people
// use to reach this recorder.
const externalURLSetting = "external_url"

// CaseNotice is what the caller knows about the case when it asks for
// a notification. The dispatcher adds the site and the link.
type CaseNotice struct {
	CaseID   string // required
	Title    string // required
	Summary  string // cut to 500 characters
	Score    int    // 0..100
	Category string
	Severity string // "high", "medium" or empty
	Origin   string // "auto" for a case the recorder opened
	Review   string // "needs_review" for a case waiting for a person
}

// CasePayload is the JSON body POSTed to webhook targets for a case,
// and what a case row in notification_outbox stores.
type CasePayload struct {
	Schema     string      `json:"schema"`
	DeliveryID string      `json:"delivery_id"`
	Kind       string      `json:"kind"` // always "case"
	Type       string      `json:"type"` // always "case.needs_review"
	Site       SitePayload `json:"site"`
	Case       CaseBody    `json:"case"`
}

// CaseBody is the case itself inside a CasePayload.
type CaseBody struct {
	ID       string `json:"id"`
	Title    string `json:"title"`
	Summary  string `json:"summary"`
	Score    int    `json:"score"`
	Category string `json:"category"`
	Severity string `json:"severity"`
	Origin   string `json:"origin"`
	Review   string `json:"review"`
	// Path is the place in the web client, relative to wherever the
	// client is served. URL is the same place as an absolute address,
	// empty when the recorder does not know its own address.
	Path string `json:"path"`
	URL  string `json:"url"`
}

// NormalizeExternalURL checks a value for the external_url setting and
// returns it in the form it is stored: scheme and host only, no
// trailing slash. Empty stays empty (the setting is optional).
func NormalizeExternalURL(raw string) (string, error) {
	v := strings.TrimSpace(raw)
	if v == "" {
		return "", nil
	}
	const example = "for example https://nvr.example.net:9997"
	u, err := url.Parse(v)
	if err != nil {
		return "", fmt.Errorf("The address of this recorder is not a valid URL; enter something like %s.", strings.TrimPrefix(example, "for example "))
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", fmt.Errorf("The address of this recorder must start with http:// or https://, %s.", example)
	}
	if u.Hostname() == "" || u.Opaque != "" {
		return "", fmt.Errorf("The address of this recorder needs a host name, %s.", example)
	}
	if u.User != nil {
		return "", errors.New("The address of this recorder must not contain a user name or password.")
	}
	if (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.HasSuffix(v, "#") {
		return "", fmt.Errorf("The address of this recorder must end after the host and port, with no path, %s.", example)
	}
	return u.Scheme + "://" + u.Host, nil
}

// CaseLink returns where a case lives in the web client: the path
// inside the client, and the absolute URL under base. An empty caseID
// links to the list of investigations. An empty base gives an empty
// URL; the path is always set.
func CaseLink(base, caseID string) (path, absolute string) {
	path = "#/investigations"
	if caseID != "" {
		path += "/" + url.PathEscape(caseID)
	}
	base = strings.TrimRight(strings.TrimSpace(base), "/")
	if base == "" {
		return path, ""
	}
	return path, base + "/" + path
}

// SetFallbackBaseURL sets the address used for links while the
// external_url setting is empty, normally built from the API listen
// address. Call it before Run.
func (d *Dispatcher) SetFallbackBaseURL(base string) {
	d.mu.Lock()
	d.fallbackBaseURL = strings.TrimRight(strings.TrimSpace(base), "/")
	d.mu.Unlock()
}

// CaseURL returns the path and absolute URL of a case in the web
// client.
func (d *Dispatcher) CaseURL(ctx context.Context, caseID string) (path, absolute string) {
	return CaseLink(d.clientBaseURL(ctx), caseID)
}

// clientBaseURL is the address people reach the web client at, with
// no trailing slash, or empty when the recorder does not know it. The
// external_url setting wins and is read each time, so a change applies
// to the next notification; without it the fallback address is used.
func (d *Dispatcher) clientBaseURL(ctx context.Context) string {
	base := ""
	if s, err := d.store.SystemSettings.Get(ctx, externalURLSetting); err == nil && s != nil {
		// The API validates on write, but the row can also be edited by
		// hand; a value that does not pass is ignored, not sent out.
		if v, err := NormalizeExternalURL(s.Value); err == nil {
			base = v
		}
	}
	if base == "" {
		d.mu.RLock()
		base = d.fallbackBaseURL
		d.mu.RUnlock()
	}
	return base
}

// NotifyCase queues one notification about a case for every enabled
// target and returns how many were queued. It does not go
// through subscriptions: those select camera events, and a case is not
// one. Delivery is done by the same retrying outbox as events, so this
// returns as soon as the rows are stored. A target whose row could not
// be stored is reported in err while the others are still queued.
func (d *Dispatcher) NotifyCase(ctx context.Context, n CaseNotice) (queued int, err error) {
	title := strings.TrimSpace(n.Title)
	if title == "" {
		return 0, errors.New("a case notification needs a title")
	}
	if n.CaseID == "" {
		return 0, errors.New("a case notification needs the id of its case")
	}
	targets, err := d.store.NotificationTargets.ListEnabled(ctx)
	if err != nil {
		return 0, fmt.Errorf("list notification targets: %w", err)
	}
	if len(targets) == 0 {
		return 0, nil
	}

	path, absolute := d.CaseURL(ctx, n.CaseID)
	body := CaseBody{
		ID: n.CaseID, Title: title,
		Summary: truncateRunes(strings.TrimSpace(n.Summary), caseSummaryMaxRunes),
		Score:   n.Score, Category: n.Category, Severity: n.Severity,
		Origin: n.Origin, Review: n.Review,
		Path: path, URL: absolute,
	}
	now := time.Now().UTC()
	var errs []error
	for _, t := range targets {
		p := CasePayload{
			Schema: CasePayloadSchema, DeliveryID: uuid.New().String(),
			Kind: store.NotificationKindCase, Type: CaseEventNeedsReview,
			Site: d.site, Case: body,
		}
		raw, merr := json.Marshal(p)
		if merr != nil {
			errs = append(errs, merr)
			continue
		}
		row := &store.NotificationOutboxRow{
			ID: p.DeliveryID, TargetID: t.ID,
			Kind: store.NotificationKindCase, CaseID: n.CaseID,
			PayloadJSON: string(raw), State: "pending",
			NextAttemptAt: now, CreatedAt: now,
		}
		if ierr := d.store.NotificationOutbox.Insert(ctx, row); ierr != nil {
			errs = append(errs, fmt.Errorf("queue notification for target %s: %w", t.ID, ierr))
			continue
		}
		queued++
	}
	return queued, errors.Join(errs...)
}

// truncateRunes cuts s to at most max characters without splitting one.
func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// caseEmailTemplate is deliberately plain: mail clients differ, and the
// title and summary can be text a model wrote, so every value goes
// through html/template's escaping and nothing is marked safe.
const caseEmailTemplate = `<!DOCTYPE html>
<html><body style="font-family: sans-serif">
<h2>Needs review: {{.Case.Title}}</h2>
<p>{{.Site.Name}}</p>
{{if .Case.Summary}}<p style="white-space: pre-wrap">{{.Case.Summary}}</p>
{{end}}<p><strong>Score:</strong> {{.Case.Score}} of 100{{if .Case.Severity}} ({{.Case.Severity}}){{end}}</p>
{{if .Case.Category}}<p><strong>Category:</strong> {{.Case.Category}}</p>
{{end}}{{if .Case.URL}}<p><a href="{{.Case.URL}}">Open the investigation</a></p>
{{end}}<p style="color: #666">Auto investigations opened this. Confirm or dismiss it in the web client.</p>
</body></html>`

var caseEmailTmpl = template.Must(template.New("case_email").Parse(caseEmailTemplate))

// RenderCaseEmail returns the subject and HTML body of the email about
// a case. The subject is one line of plain text: line breaks and other
// control characters in the title are replaced, because a line break
// in a subject would start a new mail header.
func RenderCaseEmail(p *CasePayload) (subject, htmlBody string, err error) {
	var buf bytes.Buffer
	if err := caseEmailTmpl.Execute(&buf, p); err != nil {
		return "", "", err
	}
	subject = oneLine(fmt.Sprintf("[%s] Needs review: %s", p.Site.Name, p.Case.Title))
	return subject, buf.String(), nil
}

// oneLine replaces every control character with a space.
func oneLine(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			return ' '
		}
		return r
	}, s))
}
