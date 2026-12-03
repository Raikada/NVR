// Package api: what the recorder can say about its own audit log
// without anyone reading it line by line: a summary against the
// previous 30 days, a list of flagged firsts, and a check that the
// hash chain is intact. Served under /v1/audit and used by the AI
// copilot's audit tools.
package api //nolint:revive

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	auditBaselineWindow = 30 * 24 * time.Hour

	// A failure burst is this many failed sign-ins from one address
	// inside this long.
	auditBurstCount  = 5
	auditBurstWindow = 10 * time.Minute

	// An hour only counts as unusual for an actor with at least this
	// many sign-ins in the baseline.
	auditOddHourMinLogins = 10

	// Footage removed within this long after a retention change is
	// flagged.
	auditRetentionRemovalWindow = 24 * time.Hour
)

func (a *API) registerV1AuditAnalysis(r gin.IRouter) {
	r.GET("/audit/summary", a.requirePermission("audit.read"), a.onV1AuditSummary)
	r.GET("/audit/anomalies", a.requirePermission("audit.read"), a.onV1AuditAnomalies)
	r.GET("/audit/verify", a.requirePermission("audit.read"), a.onV1AuditVerify)
}

// parseAuditWindow reads from/to (RFC 3339). to defaults to now and
// from to 24 hours before to.
func parseAuditWindow(ctx *gin.Context) (time.Time, time.Time, error) {
	to := time.Now().UTC()
	if v := ctx.Query("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid to: %w", err)
		}
		to = t
	}
	from := to.Add(-24 * time.Hour)
	if v := ctx.Query("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("invalid from: %w", err)
		}
		from = t
	}
	if !from.Before(to) {
		return time.Time{}, time.Time{}, fmt.Errorf("from must be before to")
	}
	return from, to, nil
}

func (a *API) onV1AuditSummary(ctx *gin.Context) {
	from, to, err := parseAuditWindow(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	out, err := auditSummary(from, to)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

func (a *API) onV1AuditAnomalies(ctx *gin.Context) {
	from, to, err := parseAuditWindow(ctx)
	if err != nil {
		a.writeError(ctx, http.StatusBadRequest, err)
		return
	}
	out, err := a.auditAnomalies(ctx.Request.Context(), from, to)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

func (a *API) onV1AuditVerify(ctx *gin.Context) {
	var from, to time.Time
	if v := ctx.Query("from"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("invalid from: %w", err))
			return
		}
		from = t
	}
	if v := ctx.Query("to"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, fmt.Errorf("invalid to: %w", err))
			return
		}
		to = t
	}
	out, err := verifyAuditChain(from, to)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

// auditWindowWithBaseline loads the window and the 30 days before it
// in one read, split at from. baselineDays is how much of the
// baseline the log covers.
func auditWindowWithBaseline(from, to time.Time) (window, baseline []defs.AuditLogEntry, baselineFrom time.Time, baselineDays float64, err error) {
	baselineFrom = from.Add(-auditBaselineWindow)
	all, err := auditEntriesBetween(baselineFrom, to)
	if err != nil {
		return nil, nil, baselineFrom, 0, err
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].OccurredAt.Before(all[j].OccurredAt) })
	split := sort.Search(len(all), func(i int) bool { return !all[i].OccurredAt.Before(from) })
	baseline, window = all[:split], all[split:]
	if len(baseline) > 0 {
		baselineDays = from.Sub(baseline[0].OccurredAt).Hours() / 24
	}
	return window, baseline, baselineFrom, baselineDays, nil
}

// auditSummary counts the window's entries by action, actor, address,
// hour and outcome, each next to its per-day rate over the baseline.
func auditSummary(from, to time.Time) (*defs.AuditSummary, error) {
	window, baseline, baselineFrom, days, err := auditWindowWithBaseline(from, to)
	if err != nil {
		return nil, err
	}
	out := &defs.AuditSummary{From: from, To: to, BaselineFrom: baselineFrom, BaselineDays: days, Total: len(window)}

	dims := []struct {
		key func(e *defs.AuditLogEntry) string
		dst *[]defs.AuditCount
	}{
		{func(e *defs.AuditLogEntry) string { return e.Action }, &out.ByAction},
		{func(e *defs.AuditLogEntry) string { return string(e.ActorKind) + ":" + e.ActorID }, &out.ByActor},
		{func(e *defs.AuditLogEntry) string { return e.SourceIP }, &out.BySourceIP},
		{func(e *defs.AuditLogEntry) string { return e.OccurredAt.Local().Format("15") }, &out.ByHour},
		{func(e *defs.AuditLogEntry) string { return string(e.Outcome) }, &out.ByOutcome},
	}
	for _, d := range dims {
		now, before := map[string]int{}, map[string]int{}
		for i := range window {
			if k := d.key(&window[i]); k != "" {
				now[k]++
			}
		}
		for i := range baseline {
			if k := d.key(&baseline[i]); k != "" {
				before[k]++
			}
		}
		rows := make([]defs.AuditCount, 0, len(now))
		for k, n := range now {
			row := defs.AuditCount{Key: k, Count: n}
			if days > 0 {
				// A baseline shorter than a day would overstate the rate.
				row.BaselinePerDay = float64(before[k]) / maxFloat(days, 1)
			}
			rows = append(rows, row)
		}
		sort.Slice(rows, func(i, j int) bool {
			if rows[i].Count != rows[j].Count {
				return rows[i].Count > rows[j].Count
			}
			return rows[i].Key < rows[j].Key
		})
		*d.dst = rows
	}
	// Hours read better in clock order.
	sort.Slice(out.ByHour, func(i, j int) bool { return out.ByHour[i].Key < out.ByHour[j].Key })
	return out, nil
}

func maxFloat(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func isLoginSuccess(e *defs.AuditLogEntry) bool {
	return e.Outcome == defs.AuditOutcomeSuccess && (e.Action == "auth.login" || e.Action == "auth.session_started")
}

func isLoginFailure(e *defs.AuditLogEntry) bool {
	return e.Outcome != defs.AuditOutcomeSuccess &&
		(e.Action == "auth.login" || e.Action == "auth.failed_login" || e.Action == "auth.session_started")
}

// bareIP drops a port from "host:port" (the auth middleware records
// the remote address with its port; a new port is not a new address).
func bareIP(addr string) string {
	if addr == "" {
		return ""
	}
	if strings.HasPrefix(addr, "[") {
		if i := strings.LastIndex(addr, "]"); i > 0 {
			return addr[1:i]
		}
	}
	if strings.Count(addr, ":") == 1 {
		return addr[:strings.IndexByte(addr, ':')]
	}
	return addr
}

func isRetentionChange(e *defs.AuditLogEntry) bool {
	switch e.Action {
	case "event_retention.updated", "policy.schedule_replaced":
		return true
	case "config.applied":
		return e.ResourceKind == "recording_policy"
	case "system.settings_updated":
		// Only the settings that decide what footage is removed.
		keys := e.Attributes["keys"]
		return strings.Contains(keys, "storage_pressure") || strings.Contains(keys, "retention_keep_interesting")
	}
	return false
}

func isFootageRemoval(e *defs.AuditLogEntry) bool {
	switch e.Action {
	case "recording.delete", "recording_segment.delete", "storage.pressure_cleanup", "storage.tier_cleanup", "system.retention_swept":
		return true
	}
	return false
}

// auditAnomalies flags the firsts and bursts in a window. Each rule
// is deliberately simple and explainable in one sentence; this is a
// pointer for a reviewer, not a verdict.
func (a *API) auditAnomalies(ctx context.Context, from, to time.Time) (*defs.AuditAnomalies, error) {
	window, baseline, baselineFrom, days, err := auditWindowWithBaseline(from, to)
	if err != nil {
		return nil, err
	}
	out := &defs.AuditAnomalies{From: from, To: to, BaselineFrom: baselineFrom, BaselineDays: days, Items: []defs.AuditAnomaly{}}

	// What the baseline knows.
	knownIP, knownDevice := map[string]bool{}, map[string]bool{}
	loginHours := map[string]*[24]int{} // actor -> sign-ins per local hour
	loginTotal := map[string]int{}
	for i := range baseline {
		e := &baseline[i]
		if !isLoginSuccess(e) {
			continue
		}
		if ip := bareIP(e.SourceIP); ip != "" {
			knownIP[ip] = true
		}
		if e.ClientFingerprint != "" {
			knownDevice[e.ClientFingerprint] = true
		}
		if e.ActorID != "" {
			h := loginHours[e.ActorID]
			if h == nil {
				h = &[24]int{}
				loginHours[e.ActorID] = h
			}
			h[e.OccurredAt.Local().Hour()]++
			loginTotal[e.ActorID]++
		}
	}
	// With no baseline at all, every address would be "new"; say
	// nothing rather than flag the owner's first day.
	haveBaseline := len(baseline) > 0

	failures := map[string][]*defs.AuditLogEntry{}
	var retentionChanges []*defs.AuditLogEntry
	// Changes shortly before the window still explain removals in it.
	for i := range baseline {
		if e := &baseline[i]; isRetentionChange(e) && from.Sub(e.OccurredAt) <= auditRetentionRemovalWindow {
			retentionChanges = append(retentionChanges, e)
		}
	}

	for i := range window {
		e := &window[i]
		ip := bareIP(e.SourceIP)

		if isLoginSuccess(e) && haveBaseline {
			if ip != "" && !knownIP[ip] {
				knownIP[ip] = true // once per address per window
				out.Items = append(out.Items, defs.AuditAnomaly{
					Kind: defs.AuditAnomalyNewIP, OccurredAt: e.OccurredAt,
					Summary:   fmt.Sprintf("Sign-in from %s, an address not seen in the %d days before", ip, int(days+0.5)),
					ActorKind: string(e.ActorKind), ActorID: e.ActorID, SourceIP: ip, EntryIDs: []string{e.ID}, Count: 1,
				})
			}
			if fp := e.ClientFingerprint; fp != "" && !knownDevice[fp] {
				knownDevice[fp] = true
				out.Items = append(out.Items, defs.AuditAnomaly{
					Kind: defs.AuditAnomalyNewDevice, OccurredAt: e.OccurredAt,
					Summary:   "Sign-in from a device not seen before",
					ActorKind: string(e.ActorKind), ActorID: e.ActorID, SourceIP: ip, EntryIDs: []string{e.ID}, Count: 1,
				})
			}
			if h := loginHours[e.ActorID]; h != nil && loginTotal[e.ActorID] >= auditOddHourMinLogins {
				hour := e.OccurredAt.Local().Hour()
				if h[hour] == 0 && h[(hour+23)%24] == 0 && h[(hour+1)%24] == 0 {
					h[hour]++ // once per actor and hour per window
					out.Items = append(out.Items, defs.AuditAnomaly{
						Kind: defs.AuditAnomalyOddHourLogin, OccurredAt: e.OccurredAt,
						Summary:   fmt.Sprintf("Sign-in at %s, an hour this user has not signed in at before", e.OccurredAt.Local().Format("15:04")),
						ActorKind: string(e.ActorKind), ActorID: e.ActorID, SourceIP: ip, EntryIDs: []string{e.ID}, Count: 1,
					})
				}
			}
		}

		if isLoginFailure(e) && ip != "" {
			failures[ip] = append(failures[ip], e)
		}

		if isRetentionChange(e) {
			retentionChanges = append(retentionChanges, e)
		}
		if isFootageRemoval(e) {
			for j := len(retentionChanges) - 1; j >= 0; j-- {
				c := retentionChanges[j]
				gap := e.OccurredAt.Sub(c.OccurredAt)
				if gap < 0 {
					continue
				}
				if gap > auditRetentionRemovalWindow {
					break
				}
				out.Items = append(out.Items, defs.AuditAnomaly{
					Kind: defs.AuditAnomalyRetentionThenRemoval, OccurredAt: e.OccurredAt,
					Summary: fmt.Sprintf("Footage was removed (%s) %s after retention settings were changed (%s)",
						e.Action, gap.Round(time.Minute), c.Action),
					ActorKind: string(e.ActorKind), ActorID: e.ActorID, SourceIP: ip,
					EntryIDs: []string{c.ID, e.ID}, Count: 1,
				})
				break
			}
		}
	}

	ips := make([]string, 0, len(failures))
	for ip := range failures {
		ips = append(ips, ip)
	}
	sort.Strings(ips)
	for _, ip := range ips {
		list := failures[ip]
		// Slide over the failures; report each burst once.
		for i := 0; i+auditBurstCount <= len(list); {
			j := i
			for j+1 < len(list) && list[j+1].OccurredAt.Sub(list[i].OccurredAt) <= auditBurstWindow {
				j++
			}
			n := j - i + 1
			if n < auditBurstCount {
				i++
				continue
			}
			ids := make([]string, 0, n)
			for k := i; k <= j; k++ {
				ids = append(ids, list[k].ID)
			}
			out.Items = append(out.Items, defs.AuditAnomaly{
				Kind: defs.AuditAnomalyFailureBurst, OccurredAt: list[i].OccurredAt,
				Summary:  fmt.Sprintf("%d failed sign-ins from %s within %s", n, ip, list[j].OccurredAt.Sub(list[i].OccurredAt).Round(time.Second)),
				SourceIP: ip, EntryIDs: ids, Count: n,
			})
			i = j + 1
		}
	}

	out.Items = append(out.Items, a.cameraOfflineAnomalies(ctx, from, to)...)

	sort.SliceStable(out.Items, func(i, j int) bool { return out.Items[i].OccurredAt.Before(out.Items[j].OccurredAt) })
	return out, nil
}

// cameraOfflineAnomalies flags cameras that went offline in the
// window although they are switched on and their policy records. One
// item per camera, with how often it happened. These come from the
// event store, not the audit log: a camera dropping out is not an
// action anyone took, but it is what someone hiding their tracks
// would cause.
func (a *API) cameraOfflineAnomalies(ctx context.Context, from, to time.Time) []defs.AuditAnomaly {
	if a.Store == nil {
		return nil
	}
	evs, _, err := a.Store.Events.List(ctx, store.ListEventsFilter{
		TypeIDs: []string{"camera_offline"}, From: from, To: to, Limit: 500,
	})
	if err != nil || len(evs) == 0 {
		return nil
	}
	type agg struct {
		first time.Time
		n     int
	}
	byCam := map[string]*agg{}
	for _, ev := range evs {
		g := byCam[ev.CameraID]
		if g == nil {
			g = &agg{first: ev.OccurredAt}
			byCam[ev.CameraID] = g
		}
		if ev.OccurredAt.Before(g.first) {
			g.first = ev.OccurredAt
		}
		g.n++
	}
	var out []defs.AuditAnomaly
	for camID, g := range byCam {
		cam, err := a.Store.Cameras.GetByID(ctx, camID)
		if err != nil || !cam.Enabled {
			continue
		}
		policyID := cam.RecordingPolicyID
		if policyID == "" {
			policyID = "policy_default"
		}
		if pol, err := a.Store.RecordingPolicies.GetByID(ctx, policyID); err == nil && pol.Mode == "off" {
			continue
		}
		name := cam.DisplayName
		if name == "" {
			name = cam.Name
		}
		summary := fmt.Sprintf("%s went offline while set to record", name)
		if g.n > 1 {
			summary = fmt.Sprintf("%s went offline %d times while set to record", name, g.n)
		}
		out = append(out, defs.AuditAnomaly{
			Kind: defs.AuditAnomalyCameraOffline, OccurredAt: g.first, Summary: summary, CameraID: camID, Count: g.n,
		})
	}
	return out
}

// verifyAuditChain recomputes every entry's hash and checks each
// entry links to the one before it. With the durable log it walks the
// whole log on disk and reports on the entries inside [from, to]
// (zero bounds are open); the walk always starts at the log's first
// record, because a link can only be checked against its predecessor.
func verifyAuditChain(from, to time.Time) (*defs.AuditChainVerification, error) {
	out := &defs.AuditChainVerification{Intact: true}
	prev := ""
	check := func(e defs.AuditLogEntry) bool {
		inRange := (from.IsZero() || !e.OccurredAt.Before(from)) && (to.IsZero() || !e.OccurredAt.After(to))
		fail := func(reason string) bool {
			out.Intact, out.BreakAtID, out.BreakReason = false, e.ID, reason
			return false
		}
		linked := prev == "" || e.PrevHash == prev
		prev = e.EntryHash
		if !inRange {
			return true
		}
		out.EntriesChecked++
		t := e.OccurredAt
		if out.First == nil {
			out.First = &t
		}
		out.Last = &t
		sum, err := defs.ComputeAuditEntryHash(e)
		if err != nil {
			return fail("the entry could not be hashed: " + err.Error())
		}
		if sum != e.EntryHash {
			return fail("the entry's contents do not match its hash: it was changed after it was written")
		}
		if !linked {
			return fail("the entry does not link to the one before it: entries were removed or inserted")
		}
		return true
	}

	sink := defaultAuditSink()
	if disk, ok := sink.(*AuditDiskBuffer); ok {
		out.Durable = true
		if err := disk.Scan(check); err != nil {
			out.Intact = false
			if out.BreakReason == "" {
				out.BreakReason = err.Error()
			}
		}
		return out, nil
	}
	for _, e := range sink.Snapshot() {
		if !check(e) {
			break
		}
	}
	return out, nil
}
