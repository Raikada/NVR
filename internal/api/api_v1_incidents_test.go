package api //nolint:revive

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

func incidentIDs(list defs.AIIncidentList) []string {
	out := []string{}
	for _, in := range list.Items {
		out = append(out, in.ID)
	}
	return out
}

func TestIncidentListPagingAndFilters(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)

	// i0 (oldest) .. i5 (newest), one a minute.
	states := []string{
		store.AIIncidentTriaged, store.AIIncidentCaseOpened, store.AIIncidentTriaged,
		store.AIIncidentFailed, store.AIIncidentFailed, store.AIIncidentPending,
	}
	score := 82
	for i, st := range states {
		at := base.Add(time.Duration(i) * time.Minute)
		in := &store.AIIncident{
			ID: fmt.Sprintf("i%d", i), State: st, StartedAt: at.Add(-2 * time.Minute), EndedAt: at, CreatedAt: at,
			CameraIDs: []string{env.cam1}, EventIDs: []string{"e1", "e2"}, EventKinds: []string{"person"},
		}
		if st == store.AIIncidentCaseOpened {
			in.Score, in.Category, in.Reason = &score, "person", "Someone climbed the gate."
			in.TriageModel, in.Outcome, in.CaseID = "claude-haiku-5-5", "Opened an investigation.", "case-1"
		}
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, in))
	}
	get := func(query string) defs.AIIncidentList {
		t.Helper()
		var out defs.AIIncidentList
		code, body := env.call(t, http.MethodGet, "/v1/ai/incidents"+query, nil, &out)
		require.Equal(t, http.StatusOK, code, body)
		return out
	}

	all := get("")
	require.Equal(t, []string{"i5", "i4", "i3", "i2", "i1", "i0"}, incidentIDs(all))
	require.Nil(t, all.NextBefore, "nothing older remains")

	// Every field of an incident reaches the client.
	opened := all.Items[4]
	require.Equal(t, defs.AIIncidentEvents, opened.Kind)
	require.Equal(t, defs.AIIncidentCaseOpened, opened.State)
	require.NotNil(t, opened.Score)
	require.Equal(t, 82, *opened.Score)
	require.Equal(t, "person", opened.Category)
	require.Equal(t, "Someone climbed the gate.", opened.Reason)
	require.Equal(t, "claude-haiku-5-5", opened.TriageModel)
	require.Equal(t, "Opened an investigation.", opened.Outcome)
	require.Equal(t, "case-1", opened.CaseID)
	require.Equal(t, []string{env.cam1}, opened.CameraIDs)
	require.Equal(t, []string{"e1", "e2"}, opened.EventIDs)
	require.Equal(t, []string{"person"}, opened.EventKinds)
	require.True(t, opened.EndedAt.Equal(base.Add(time.Minute)))
	require.Nil(t, all.Items[0].Score, "not triaged yet")
	require.Nil(t, all.Items[0].Anomaly)

	// Pages follow next_before until there is none.
	page := get("?limit=4")
	require.Equal(t, []string{"i5", "i4", "i3", "i2"}, incidentIDs(page))
	require.NotNil(t, page.NextBefore)
	page = get("?limit=4&before=" + url.QueryEscape(page.NextBefore.Format(time.RFC3339Nano)))
	require.Equal(t, []string{"i1", "i0"}, incidentIDs(page))
	require.Nil(t, page.NextBefore)
	// A page that takes the last incident offers no cursor.
	page = get("?limit=6")
	require.Len(t, page.Items, 6)
	require.Nil(t, page.NextBefore)
	page = get("?limit=3")
	page = get("?limit=3&before=" + url.QueryEscape(page.NextBefore.Format(time.RFC3339Nano)))
	require.Equal(t, []string{"i2", "i1", "i0"}, incidentIDs(page))

	// By outcome, alone and with paging.
	require.Equal(t, []string{"i2", "i0"}, incidentIDs(get("?state=triaged")))
	require.Equal(t, []string{"i1"}, incidentIDs(get("?state=case_opened")))
	require.Empty(t, get("?state=investigating").Items)
	page = get("?state=triaged&limit=1")
	require.Equal(t, []string{"i2"}, incidentIDs(page))
	require.NotNil(t, page.NextBefore)
	page = get("?state=triaged&limit=1&before=" + url.QueryEscape(page.NextBefore.Format(time.RFC3339Nano)))
	require.Equal(t, []string{"i0"}, incidentIDs(page))

	for _, bad := range []string{"?limit=0", "?limit=201", "?limit=x", "?before=yesterday", "?state=done", "?state=notified"} {
		code, body := env.call(t, http.MethodGet, "/v1/ai/incidents"+bad, nil, nil)
		require.Equal(t, http.StatusBadRequest, code, bad+" "+body)
	}

	// Whoever reads cases reads the log; the audit role does not.
	env.role = rbac.RoleViewer
	code, body := env.call(t, http.MethodGet, "/v1/ai/incidents", nil, nil)
	require.Equal(t, http.StatusOK, code, body)
	env.role = rbac.RoleAudit
	code, body = env.call(t, http.MethodGet, "/v1/ai/incidents", nil, nil)
	require.Equal(t, http.StatusForbidden, code, body)
}

func TestIncidentListKeepsIncidentsOfOneInstantTogether(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	// One audit check found three anomalies and stored them in the
	// same millisecond, between an older and a newer incident.
	times := map[string]time.Time{
		"old": base, "a1": base.Add(time.Minute), "a2": base.Add(time.Minute), "a3": base.Add(time.Minute), "new": base.Add(2 * time.Minute),
	}
	for id, at := range times {
		in := &store.AIIncident{ID: id, StartedAt: at, EndedAt: at, CreatedAt: at, State: store.AIIncidentTriaged}
		if id[0] == 'a' {
			in.Kind = store.AIIncidentKindAudit
			in.DedupeKey = "key-" + id
			in.AnomalyJSON = `{"kind":"failed_logins","occurred_at":"2026-12-01T22:00:00Z","summary":"Five failed sign-ins from one address.","source_ip":"203.0.113.9","entry_ids":["x","y"],"count":5}`
		}
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, in))
	}
	var page defs.AIIncidentList
	code, body := env.call(t, http.MethodGet, "/v1/ai/incidents?limit=2", nil, &page)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, []string{"new", "a3", "a2", "a1"}, incidentIDs(page), "a page never ends inside one instant")
	require.NotNil(t, page.NextBefore)

	anomaly := page.Items[1]
	require.Equal(t, defs.AIIncidentAudit, anomaly.Kind)
	require.NotNil(t, anomaly.Anomaly)
	require.Equal(t, "Five failed sign-ins from one address.", anomaly.Anomaly.Summary)
	require.Equal(t, 5, anomaly.Anomaly.Count)
	require.Equal(t, []string{"x", "y"}, anomaly.Anomaly.EntryIDs)
	require.Equal(t, []string{}, anomaly.CameraIDs)

	code, body = env.call(t, http.MethodGet, "/v1/ai/incidents?limit=2&before="+url.QueryEscape(page.NextBefore.Format(time.RFC3339Nano)), nil, &page)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, []string{"old"}, incidentIDs(page))
	require.Nil(t, page.NextBefore)
}

func TestIncidentPruneAfterNinetyDays(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC()
	for id, age := range map[string]time.Duration{"fresh": time.Hour, "kept": 89 * 24 * time.Hour, "gone": 91 * 24 * time.Hour} {
		at := now.Add(-age)
		require.NoError(t, env.api.Store.AIIncidents.Insert(ctx, &store.AIIncident{ID: id, StartedAt: at, EndedAt: at, CreatedAt: at, State: store.AIIncidentTriaged}))
	}
	n, err := env.api.pruneAIIncidents(ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	var list defs.AIIncidentList
	code, body := env.call(t, http.MethodGet, "/v1/ai/incidents", nil, &list)
	require.Equal(t, http.StatusOK, code, body)
	require.Equal(t, []string{"fresh", "kept"}, incidentIDs(list))
}
