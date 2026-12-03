// Package api: the triage log of auto investigations.
//
// Every incident auto investigations looked at is kept with what
// triage made of it and what followed, whether or not a case was
// opened. This file reads that log and keeps it from growing for ever.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	aiIncidentsDefaultLimit = 50
	aiIncidentsMaxLimit     = 200
	// aiIncidentRetention is how long an incident stays in the log.
	aiIncidentRetention = 90 * 24 * time.Hour
)

func (a *API) registerV1Incidents(r gin.IRouter) {
	// The log says what the cameras saw and which cases came of it, so
	// it is read by whoever may read cases.
	r.GET("/ai/incidents", rbac.RequirePerm(rbac.PermCaseRead, a.auditEmitter()), a.onV1AIIncidentsList)
}

// aiIncidentToWire converts a stored incident.
func aiIncidentToWire(in *store.AIIncident) defs.AIIncident {
	out := defs.AIIncident{
		ID:          in.ID,
		Kind:        defs.AIIncidentKind(in.Kind),
		State:       defs.AIIncidentState(in.State),
		StartedAt:   in.StartedAt,
		EndedAt:     in.EndedAt,
		CameraIDs:   in.CameraIDs,
		EventIDs:    in.EventIDs,
		EventKinds:  in.EventKinds,
		Score:       in.Score,
		Category:    in.Category,
		Reason:      in.Reason,
		TriageModel: in.TriageModel,
		Outcome:     in.Outcome,
		CaseID:      in.CaseID,
		CreatedAt:   in.CreatedAt,
		UpdatedAt:   in.UpdatedAt,
	}
	// Lists are never null on the wire.
	for _, list := range []*[]string{&out.CameraIDs, &out.EventIDs, &out.EventKinds} {
		if *list == nil {
			*list = []string{}
		}
	}
	if in.AnomalyJSON != "" {
		var anomaly defs.AuditAnomaly
		if json.Unmarshal([]byte(in.AnomalyJSON), &anomaly) == nil {
			out.Anomaly = &anomaly
		}
	}
	return out
}

func validAIIncidentState(s string) bool {
	switch defs.AIIncidentState(s) {
	case defs.AIIncidentPending, defs.AIIncidentTriaged, defs.AIIncidentInvestigating,
		defs.AIIncidentCaseOpened, defs.AIIncidentFailed:
		return true
	}
	return false
}

// listAIIncidents returns one page of the triage log, newest first:
// at most limit incidents created before `before` (zero for the
// newest), in the given state ("" for any). NextBefore is set when
// older ones remain.
func (a *API) listAIIncidents(ctx context.Context, state string, before time.Time, limit int) (*defs.AIIncidentList, error) {
	rows, err := a.Store.AIIncidents.List(ctx, store.AIIncidentFilter{State: state, Before: before, Limit: limit + 1})
	if err != nil {
		return nil, err
	}
	out := &defs.AIIncidentList{Items: make([]defs.AIIncident, 0, len(rows))}
	if len(rows) > limit {
		last := rows[limit-1].CreatedAt
		if rows[limit].CreatedAt.Equal(last) {
			// The page would end between incidents stored in the same
			// millisecond (several anomalies found by one audit check,
			// say). The next page starts strictly before that instant
			// and would skip the rest of them, so this page takes them
			// all, even if that makes it longer than asked.
			newer := 0
			for newer < limit && rows[newer].CreatedAt.After(last) {
				newer++
			}
			same, err := a.Store.AIIncidents.List(ctx, store.AIIncidentFilter{
				State: state, NotBefore: last, Before: last.Add(time.Millisecond),
			})
			if err != nil {
				return nil, err
			}
			rows = append(rows[:newer:newer], same...)
		} else {
			rows = rows[:limit]
		}
		// Older ones may remain. When none do, the next page is empty
		// and carries no cursor.
		next := last.UTC()
		out.NextBefore = &next
	}
	for _, in := range rows {
		out.Items = append(out.Items, aiIncidentToWire(in))
	}
	return out, nil
}

func (a *API) onV1AIIncidentsList(ctx *gin.Context) {
	if a.Store == nil {
		a.writeError(ctx, http.StatusServiceUnavailable,
			errors.New("the triage log is not available: the recorder database is not open"))
		return
	}
	limit := aiIncidentsDefaultLimit
	if raw := ctx.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > aiIncidentsMaxLimit {
			a.writeError(ctx, http.StatusBadRequest, errors.New("limit must be a number from 1 to 200"))
			return
		}
		limit = n
	}
	var before time.Time
	if raw := ctx.Query("before"); raw != "" {
		t, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			a.writeError(ctx, http.StatusBadRequest, errors.New("before must be a time like 2026-12-01T14:00:00Z"))
			return
		}
		before = t
	}
	state := ctx.Query("state")
	if state != "" && !validAIIncidentState(state) {
		a.writeError(ctx, http.StatusBadRequest,
			errors.New("state must be pending, triaged, investigating, case_opened or failed"))
		return
	}
	out, err := a.listAIIncidents(ctx.Request.Context(), state, before, limit)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}

// pruneAIIncidents removes incidents older than 90 days from the
// triage log and returns how many went. The recorder calls it once a
// day, also while auto investigations is off (RunAutoUpkeep). A case an old incident opened is not touched.
func (a *API) pruneAIIncidents(ctx context.Context, now time.Time) (int64, error) {
	if a.Store == nil {
		return 0, nil
	}
	return a.Store.AIIncidents.PruneOlderThan(ctx, now.Add(-aiIncidentRetention))
}
