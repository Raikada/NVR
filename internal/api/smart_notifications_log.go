// Package api: the triage log of smart notifications.
//
// Every event smart notifications was asked about is kept with what
// was decided and why, whether or not a notification followed. This
// file reads that log. It is pruned by the notification dispatcher,
// which also runs when the card is off.
package api //nolint:revive

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	smartDecisionsDefaultLimit = 50
	smartDecisionsMaxLimit     = 200
)

// smartDecisionToWire converts a stored decision.
func smartDecisionToWire(d *store.SmartDecision) defs.SmartDecision {
	out := defs.SmartDecision{
		EventID:           d.EventID,
		CameraID:          d.CameraID,
		EventKind:         d.EventKind,
		OccurredAt:        d.OccurredAt,
		Action:            defs.SmartDecisionAction(d.Action),
		Urgency:           d.Urgency,
		Title:             d.Title,
		Summary:           d.Summary,
		Reason:            d.Reason,
		Model:             d.Model,
		NotificationID:    d.NotificationID,
		NotificationState: d.NotificationState,
		AfterSent:         d.AfterSent,
		DecidedAt:         d.DecidedAt,
	}
	if len(d.Actions) > 0 {
		out.Actions = d.Actions
	}
	return out
}

func validSmartDecisionAction(s string) bool {
	switch defs.SmartDecisionAction(s) {
	case defs.SmartDecisionSendNow, defs.SmartDecisionGroup, defs.SmartDecisionSuppress, defs.SmartDecisionPassed:
		return true
	}
	return false
}

// listSmartDecisions returns one page of the log, newest first: at
// most limit decisions made before `before` (zero for the newest),
// with the given action ("" for any). NextBefore is set when older
// ones remain.
func (a *API) listSmartDecisions(ctx context.Context, action string, before time.Time, limit int) (*defs.SmartDecisionList, error) {
	repo := a.Store.SmartNotifications
	rows, err := repo.ListDecisions(ctx, store.SmartDecisionFilter{Action: action, Before: before, Limit: limit + 1})
	if err != nil {
		return nil, err
	}
	out := &defs.SmartDecisionList{Items: make([]defs.SmartDecision, 0, len(rows))}
	if len(rows) > limit {
		last := rows[limit-1].DecidedAt
		if rows[limit].DecidedAt.Equal(last) {
			// The page would end between decisions stored in the same
			// millisecond. The next page starts strictly before that
			// instant and would skip the rest of them, so this page
			// takes them all, even if that makes it longer than asked.
			newer := 0
			for newer < limit && rows[newer].DecidedAt.After(last) {
				newer++
			}
			same, err := repo.ListDecisions(ctx, store.SmartDecisionFilter{
				Action: action, NotBefore: last, Before: last.Add(time.Millisecond),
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
	for _, d := range rows {
		out.Items = append(out.Items, smartDecisionToWire(d))
	}
	return out, nil
}

func (a *API) onV1SmartDecisionsList(ctx *gin.Context) {
	if a.Store == nil {
		a.writeError(ctx, http.StatusServiceUnavailable,
			errors.New("the notification log is not available: the recorder database is not open"))
		return
	}
	limit := smartDecisionsDefaultLimit
	if raw := ctx.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > smartDecisionsMaxLimit {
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
	action := ctx.Query("action")
	if action != "" && !validSmartDecisionAction(action) {
		a.writeError(ctx, http.StatusBadRequest, errors.New("action must be send_now, group, suppress or passed"))
		return
	}
	out, err := a.listSmartDecisions(ctx.Request.Context(), action, before, limit)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	ctx.JSON(http.StatusOK, out)
}
