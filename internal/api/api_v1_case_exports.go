// Package api: the routes of an investigation's download.
//
// POST starts a build and answers at once; the client polls GET until
// the export is ready and then fetches the ZIP. The builder is in
// case_export.go.
package api //nolint:revive

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

func (a *API) registerV1CaseExports(r gin.IRouter) {
	read := rbac.RequirePerm(rbac.PermCaseRead, a.auditEmitter())
	export := rbac.RequirePerm(rbac.PermCaseExport, a.auditEmitter())
	r.POST("/cases/:id/exports", export, a.onV1CaseExportsPost)
	r.GET("/cases/:id/exports/:export", read, a.onV1CaseExportGet)
	r.GET("/cases/:id/exports/:export/download", export, a.onV1CaseExportDownload)
}

// onV1CaseExportsPost queues a build of the case's ZIP. The body is
// not read: a download has no options. A closed case can be
// downloaded like an open one.
func (a *API) onV1CaseExportsPost(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	x := defaultCaseExporter()
	if !x.isRunning() {
		a.writeError(ctx, http.StatusServiceUnavailable,
			errors.New("downloads are not available while the recorder is starting or stopping. Try again in a moment"))
		return
	}
	rc := ctx.Request.Context()
	caseID := ctx.Param("id")

	// One request at a time from here: "none is building" and "add
	// one" must not interleave for the same case.
	x.submit.Lock()
	defer x.submit.Unlock()

	if _, err := a.Store.Cases.Get(rc, caseID); err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	building, err := a.Store.CaseExports.HasBuilding(rc, caseID)
	if err != nil {
		a.writeError(ctx, http.StatusInternalServerError, err)
		return
	}
	if building {
		a.writeCaseError(ctx, caseErrorf(http.StatusConflict,
			"A download of this investigation is already being built. Wait for it to finish."))
		return
	}
	dir, err := a.caseExportDir(rc, caseID)
	if err != nil {
		// The error names folders on the recorder; the caller gets a
		// sentence and the log gets the rest.
		a.Log(logger.Warn, "investigation %s: no folder for the download: %v", caseID, err)
		a.writeError(ctx, http.StatusInternalServerError,
			errors.New("the recorder has no folder it can write the download to. The recorder log has the reason"))
		return
	}

	by := caseCallerFromRequest(ctx)
	e := &store.CaseExport{
		ID:          uuid.NewString(),
		CaseID:      caseID,
		State:       store.CaseExportBuilding,
		Stage:       caseExportStageWaiting,
		RequestedBy: by.Actor.Name,
	}
	// The path is stored now, not when the build ends, so deleting
	// the case mid-build knows which partial file to remove.
	e.FilePath = filepath.Join(dir, e.ID+".zip")
	if err := a.Store.CaseExports.Insert(rc, e); err != nil {
		a.writeCaseError(ctx, err)
		return
	}

	// Only the newest download of a case is kept.
	older, err := a.Store.CaseExports.ListOlder(rc, caseID, e.ID)
	if err != nil {
		a.Log(logger.Warn, "investigation %s: earlier downloads were not removed: %v", caseID, err)
	}
	for _, old := range older {
		if err := removeCaseExportLeftovers(old.FilePath); err != nil {
			// The row stays so the file is not forgotten; the next
			// download tries again.
			a.Log(logger.Warn, "investigation %s: earlier download %s was not removed from disk: %v", caseID, old.ID, err)
			continue
		}
		if err := a.Store.CaseExports.Delete(rc, old.ID); err != nil && !errors.Is(err, store.ErrCaseExportNotFound) {
			a.Log(logger.Warn, "investigation %s: earlier download %s was not removed: %v", caseID, old.ID, err)
		}
	}

	if !x.enqueue(caseExportJob{api: a, caseID: caseID, exportID: e.ID, filePath: e.FilePath, by: by}) {
		// The worker stopped between the check above and here.
		_ = a.Store.CaseExports.MarkFailed(rc, e.ID, caseExportRestartMessage)
		a.writeError(ctx, http.StatusServiceUnavailable,
			errors.New("the recorder is stopping, so the download was not started. Try again once it is back"))
		return
	}
	ctx.JSON(http.StatusAccepted, caseExportToWire(e))
}

func (a *API) onV1CaseExportGet(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	e, err := a.Store.CaseExports.Get(ctx.Request.Context(), ctx.Param("id"), ctx.Param("export"))
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	ctx.JSON(http.StatusOK, caseExportToWire(e))
}

// onV1CaseExportDownload sends the ZIP. http.ServeContent answers
// Range requests, so a download of several gigabytes that breaks off
// can be resumed.
func (a *API) onV1CaseExportDownload(ctx *gin.Context) {
	if !a.casesReady(ctx) {
		return
	}
	rc := ctx.Request.Context()
	caseID := ctx.Param("id")
	e, err := a.Store.CaseExports.Get(rc, caseID, ctx.Param("export"))
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	switch defs.CaseExportState(e.State) {
	case defs.CaseExportReady:
	case defs.CaseExportFailed:
		a.writeCaseError(ctx, caseErrorf(http.StatusConflict, "This download failed and has no file. Start a new one."))
		return
	default:
		a.writeCaseError(ctx, caseErrorf(http.StatusConflict, "This download is still being built. Wait until it is ready."))
		return
	}
	c, err := a.Store.Cases.Get(rc, caseID)
	if err != nil {
		a.writeCaseError(ctx, err)
		return
	}
	f, err := os.Open(e.FilePath)
	if err != nil {
		if os.IsNotExist(err) {
			a.writeCaseError(ctx, caseErrorf(http.StatusNotFound,
				"The file of this download is no longer on the recorder. Start a new one."))
			return
		}
		a.Log(logger.Warn, "investigation %s: download %s could not be opened: %v", caseID, e.ID, err)
		a.writeError(ctx, http.StatusInternalServerError,
			errors.New("the file of this download could not be opened. The recorder log has the reason"))
		return
	}
	defer f.Close()

	when := e.ReadyAt
	if when.IsZero() {
		when = e.CreatedAt
	}
	// The name is a slug of the title and a date: plain ASCII, so it
	// needs no quoting rules and cannot carry anything into a header.
	name := caseSlug(c.Title, "investigation") + "-" + when.In(time.Local).Format("20060102") + ".zip"
	h := ctx.Writer.Header()
	h.Set("Content-Type", "application/zip")
	h.Set("Content-Disposition", `attachment; filename="`+name+`"`)
	h.Set("X-Content-Type-Options", "nosniff")
	if e.SHA256 != "" {
		// Lets a resumed download check it is still the same file.
		h.Set("ETag", `"`+e.SHA256+`"`)
	}
	http.ServeContent(ctx.Writer, ctx.Request, "", when, f)
}

// isCaseExportDownloadPath reports whether path is exactly
// /v1/cases/{id}/exports/{export}/download.
func isCaseExportDownloadPath(path string) bool {
	parts := strings.Split(strings.Trim(path, "/"), "/")
	return len(parts) == 6 && parts[0] == "v1" && parts[1] == "cases" && parts[2] != "" &&
		parts[3] == "exports" && parts[4] != "" && parts[5] == "download"
}
