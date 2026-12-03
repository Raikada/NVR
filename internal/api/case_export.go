// Package api: the download of an investigation.
//
// An export is one ZIP of everything in a case folder: the clips cut
// at original quality, the snapshots and frame sequences as JPEGs, a
// report to read in a browser, a manifest with the SHA-256 of every
// file and a custody record. It is built in the background, one at a
// time across the recorder, because cutting footage is heavy on the
// disk the recorder is also writing to.
//
// This file is the queue, the worker and the builder. The report, the
// custody record and the manifest are in case_export_report.go; the
// routes are in api_v1_case_exports.go.
package api //nolint:revive

import (
	"archive/zip"
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

const (
	// caseExportSubdir is where the ZIPs go, under the recordings
	// volume root, next to the clip exports.
	caseExportSubdir = "case-exports"

	caseExportStageWaiting = "Waiting"

	// caseExportRestartMessage is the error of a build the recorder
	// did not live to finish.
	caseExportRestartMessage = "The recorder restarted while this was being built."

	// caseExportViewSource names these decodes in the viewing audit.
	caseExportViewSource = "case_export"

	// Full-size pictures are kept close to what the camera recorded;
	// the ones inside the report only need to be recognisable.
	caseExportJPEGQuality  = 92
	caseExportThumbQuality = 78
	caseExportThumbWidth   = 480
	// A frame sequence shows a few small frames in the report, not all
	// of them: the full set is in the ZIP.
	caseExportSequenceThumbs     = 6
	caseExportSequenceThumbWidth = 240

	// caseExportFrameTimeout bounds one frame decode, so a damaged
	// recording cannot hold the queue for ever.
	caseExportFrameTimeout = 60 * time.Second

	// caseExportStopWait is how long shutdown waits for the build in
	// hand to notice. A clip being cut cannot be interrupted; if it
	// outlasts this, the next start marks the export failed and
	// removes what it left.
	caseExportStopWait = 10 * time.Second
)

// errCaseExportGone ends a build whose export row or case was removed
// while it ran: there is nobody left to build it for.
var errCaseExportGone = errors.New("the download was removed while it was being built")

// What the person who asked for a download is told when it fails. The
// error itself goes to the recorder log: it can name folders on the
// recorder, which are not for everyone who may read a case.
const (
	caseExportFullMessage = "The recordings volume ran out of space while building the download." +
		" Free some space and start the download again."
	caseExportWriteMessage = "The download could not be written to the recordings volume." +
		" The recorder log has the reason."
	caseExportFailedMessage = "The download could not be built. The recorder log has the reason." +
		" Start the download again."
)

// caseExportWriteError marks a failure to write on the recordings
// volume, as opposed to a failure to read footage. A build that cannot
// write must fail: leaving the item out would hand over a download
// that looks complete and is not.
type caseExportWriteError struct{ err error }

func (e *caseExportWriteError) Error() string {
	return "writing on the recordings volume failed: " + e.err.Error()
}

func (e *caseExportWriteError) Unwrap() error { return e.err }

// caseExportOutOfSpace reports whether an error is the disk, or the
// user's quota on it, being full.
func caseExportOutOfSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// caseExportFailureMessage is the sentence stored on a failed export.
func caseExportFailureMessage(err error) string {
	var werr *caseExportWriteError
	switch {
	case caseExportOutOfSpace(err):
		return caseExportFullMessage
	case errors.As(err, &werr):
		return caseExportWriteMessage
	default:
		return caseExportFailedMessage
	}
}

// caseExportProbeSize is how much is written to find out whether the
// volume still takes writes: more than the muxer's own buffer, so a
// disk too full for the clip is too full for the probe.
const caseExportProbeSize = 64 << 10

// clipCutWriteFailure decides whether a clip that could not be cut
// failed on the output side, and returns that failure. It returns nil
// when the output is sound, which leaves the source footage as the
// reason.
//
// The cut's own error cannot always say: the muxer writes through a
// callback and reports a failed write as an error of its own, without
// the "no space left" underneath. So when the error does not name the
// output file, the temporary file is written to directly, while it
// still holds the space the clip took.
func clipCutWriteFailure(tmp string, err error) error {
	if caseExportOutOfSpace(err) {
		return err
	}
	// Creating the output file is the one step that keeps its error.
	var perr *fs.PathError
	if errors.As(err, &perr) && perr.Path == tmp {
		return err
	}
	f, oerr := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o644)
	if oerr != nil {
		return oerr
	}
	_, werr := f.Write(make([]byte, caseExportProbeSize))
	if werr == nil {
		werr = f.Sync()
	}
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	return werr
}

// caseExportJob is one requested build.
type caseExportJob struct {
	api      *API
	caseID   string
	exportID string
	filePath string
	by       caseCaller
}

// caseExporter is the recorder's one queue of case downloads. It is a
// package singleton, like the hold index, because the builds must be
// one at a time whichever API instance took the request.
type caseExporter struct {
	// submit serialises "is one building? then add one", so two
	// requests for the same case cannot both start.
	submit sync.Mutex

	mu      sync.Mutex
	running bool
	queue   []caseExportJob
	wake    chan struct{}
}

var caseExportsSingleton = &caseExporter{}

func defaultCaseExporter() *caseExporter { return caseExportsSingleton }

func (x *caseExporter) isRunning() bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	return x.running
}

// enqueue hands a job to the worker. It reports false when no worker
// is running.
func (x *caseExporter) enqueue(job caseExportJob) bool {
	x.mu.Lock()
	defer x.mu.Unlock()
	if !x.running {
		return false
	}
	x.queue = append(x.queue, job)
	select {
	case x.wake <- struct{}{}:
	default: // the worker already knows there is work
	}
	return true
}

func (x *caseExporter) next() (caseExportJob, bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if len(x.queue) == 0 {
		return caseExportJob{}, false
	}
	job := x.queue[0]
	x.queue = x.queue[1:]
	return job, true
}

// StartCaseExports starts the worker that builds investigation
// downloads and returns the function that stops it. Core calls it once
// the database is open and stops it before the database closes.
//
// A build does not survive a restart, so anything the database still
// calls "building" is marked failed first, and the files it left are
// removed. Stopping cancels the build in hand and marks it, and any
// still waiting, failed in the same way.
func StartCaseExports(st *store.Store, log logger.Writer) func() {
	x := defaultCaseExporter()
	failUnfinishedCaseExports(st, log)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	wake := make(chan struct{}, 1)

	x.mu.Lock()
	x.running, x.queue, x.wake = true, nil, wake
	x.mu.Unlock()

	go func() {
		defer close(done)
		for {
			job, ok := x.next()
			if !ok {
				select {
				case <-ctx.Done():
					return
				case <-wake:
					continue
				}
			}
			if ctx.Err() != nil {
				return
			}
			job.run(ctx)
		}
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			x.mu.Lock()
			x.running, x.queue = false, nil
			x.mu.Unlock()
			cancel()
			select {
			case <-done:
			case <-time.After(caseExportStopWait):
			}
			failUnfinishedCaseExports(st, log)
		})
	}
}

// failUnfinishedCaseExports marks every export still "building" as
// failed and removes its partial ZIP and temporary clips.
func failUnfinishedCaseExports(st *store.Store, log logger.Writer) {
	if st == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stale, err := st.CaseExports.FailAllBuilding(ctx, caseExportRestartMessage)
	if err != nil {
		if log != nil {
			log.Log(logger.Warn, "[cases] unfinished downloads could not be marked failed: %v", err)
		}
		return
	}
	for _, e := range stale {
		if err := removeCaseExportLeftovers(e.FilePath); err != nil && log != nil {
			log.Log(logger.Warn, "[cases] files of unfinished download %s were not removed: %v", e.ID, err)
		}
	}
}

// caseExportTempPrefix is the start of the temporary files of one
// build: they sit beside the ZIP and carry its name.
func caseExportTempPrefix(zipPath string) string {
	return strings.TrimSuffix(zipPath, ".zip") + ".tmp-"
}

// removeCaseExportLeftovers removes everything a build wrote that is
// not a finished ZIP someone can still download: the ZIP path itself
// (a failed build has none worth keeping), its .partial file and its
// temporary clips.
func removeCaseExportLeftovers(zipPath string) error {
	if zipPath == "" {
		return nil
	}
	err := removeCaseExportFile(zipPath)
	// The folder is listed rather than globbed: a recordings path may
	// contain characters a pattern would read as wildcards.
	prefix := filepath.Base(caseExportTempPrefix(zipPath))
	entries, lerr := os.ReadDir(filepath.Dir(zipPath))
	if lerr != nil {
		return err
	}
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		rerr := os.Remove(filepath.Join(filepath.Dir(zipPath), e.Name()))
		if rerr != nil && !os.IsNotExist(rerr) && err == nil {
			err = rerr
		}
	}
	return err
}

// caseExportDir returns the folder the ZIPs of a case go to, creating
// it: "case-exports" under the recordings volume root of the case's
// first camera, so the big file lands on the disk meant for footage.
// A case without footage (notes only) uses any configured recording
// path.
func (a *API) caseExportDir(ctx context.Context, caseID string) (string, error) {
	recordPath := ""
	if items, err := a.Store.CaseItems.ListByCase(ctx, caseID); err == nil {
		for _, it := range items {
			if it.CameraID == "" {
				continue
			}
			if pc, _, err := a.cameraRecordPath(it.CameraID); err == nil && pc != nil {
				recordPath = pc.RecordPath
			}
			break
		}
	}
	if recordPath == "" {
		paths := a.confPaths()
		names := make([]string, 0, len(paths))
		for name := range paths {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			if p := paths[name]; p != nil && p.RecordPath != "" {
				recordPath = p.RecordPath
				break
			}
		}
	}
	if recordPath == "" {
		return "", errors.New("there is no recordings folder to write the download to: no camera has a recording path")
	}
	root, err := filepath.Abs(volumeRootForPathClip(recordPath))
	if err != nil {
		return "", fmt.Errorf("the recordings folder could not be found: %w", err)
	}
	dir := filepath.Join(root, caseExportSubdir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", fmt.Errorf("the downloads folder could not be created on the recordings disk: %w", err)
	}
	return dir, nil
}

// caseCameraName is the name a camera goes by: the one its owner gave
// it, else its recording path, else its id.
func (a *API) caseCameraName(ctx context.Context, cameraID string) string {
	if cameraID == "" {
		return ""
	}
	if a.Store != nil {
		if c, err := a.Store.Cameras.GetByID(ctx, cameraID); err == nil && c != nil {
			if c.DisplayName != "" {
				return c.DisplayName
			}
			if c.Name != "" {
				return c.Name
			}
		}
	}
	if _, name, err := a.cameraRecordPath(cameraID); err == nil && name != "" {
		return name
	}
	return cameraID
}

// run builds one export and settles its row: ready, failed, or simply
// cleaned up when the case or the export was deleted meanwhile.
func (j caseExportJob) run(ctx context.Context) {
	a := j.api
	err := j.build(ctx)
	if err == nil {
		return
	}
	if rerr := removeCaseExportLeftovers(j.filePath); rerr != nil {
		a.Log(logger.Warn, "investigation %s: files of the failed download were not removed: %v", j.caseID, rerr)
	}
	if errors.Is(err, errCaseExportGone) || errors.Is(err, store.ErrCaseNotFound) {
		return
	}
	reason := caseExportRestartMessage
	if ctx.Err() == nil {
		// The person is told what happened in a sentence; the error
		// with its paths stays in the log.
		reason = caseExportFailureMessage(err)
		a.Log(logger.Warn, "investigation %s: download %s failed: %v", j.caseID, j.exportID, err)
	}
	// The worker's context may be the reason we are here, so the row
	// is settled on one of its own.
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = a.Store.CaseExports.MarkFailed(sctx, j.exportID, reason)
}

// countingWriter counts what has gone through it: the size of the ZIP
// without asking the disk.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// ctxReader stops a long copy (a clip of several gigabytes) soon after
// the build is cancelled.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// caseExportBuild is one build in progress.
type caseExportBuild struct {
	job caseExportJob
	ctx context.Context
	zw  *zip.Writer
	now time.Time
	loc *time.Location

	names   map[string]bool
	files   []defs.CaseManifestFile
	items   []defs.CaseManifestItem
	report  []caseReportItem
	skipped []string
	// cameras remembers each camera's name for the length of the build.
	cameras map[string]string

	total int
	// counts of footage items by kind, for "clip 3 of 7".
	ofKind  map[defs.CaseItemKind]int
	numKind map[defs.CaseItemKind]int
	width   int
}

// build writes the ZIP. Every byte goes to "<name>.partial" through a
// hash, and the file only takes its real name once it is complete, so
// a download can never serve half a ZIP.
func (j caseExportJob) build(ctx context.Context) (err error) {
	a := j.api
	detail, err := a.loadCaseDetail(ctx, j.caseID)
	if err != nil {
		return err
	}
	if err := j.stillWanted(ctx); err != nil {
		return err
	}

	partial := j.filePath + ".partial"
	f, err := os.OpenFile(partial, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return fmt.Errorf("the download file could not be created: %w", err)
	}
	closed := false
	defer func() {
		if !closed {
			f.Close()
		}
	}()

	hash := sha256.New()
	bw := bufio.NewWriterSize(io.MultiWriter(f, hash), 1<<20)
	cw := &countingWriter{w: bw}
	b := &caseExportBuild{
		job: j, ctx: ctx, zw: zip.NewWriter(cw),
		now: time.Now(), loc: time.Local,
		names:   map[string]bool{},
		cameras: map[string]string{},
		total:   len(detail.Items),
		ofKind:  map[defs.CaseItemKind]int{},
		numKind: map[defs.CaseItemKind]int{},
		width:   2,
	}
	for _, it := range detail.Items {
		b.ofKind[it.Kind]++
		if n := len(fmt.Sprint(it.Position)); n > b.width {
			b.width = n
		}
	}

	for i := range detail.Items {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A deleted case or a replaced export stops here instead of
		// cutting the rest of its footage for nobody.
		if err := j.stillWanted(ctx); err != nil {
			return err
		}
		if err := b.addItem(i, &detail.Items[i]); err != nil {
			return err
		}
	}

	b.progress(len(detail.Items), "Writing the report")
	exportedBy := j.by.Actor.Name
	html, err := renderCaseReport(b.reportData(detail, exportedBy))
	if err != nil {
		return fmt.Errorf("the report could not be written: %w", err)
	}
	if err := b.addBytes("report.html", zip.Deflate, html); err != nil {
		return err
	}
	if err := b.addBytes("custody.txt", zip.Deflate, []byte(b.custody(detail, exportedBy))); err != nil {
		return err
	}
	// The manifest is last: it lists the hash of every other file, the
	// report and the custody record included.
	manifest, err := json.MarshalIndent(b.manifest(detail, exportedBy), "", "  ")
	if err != nil {
		return err
	}
	if err := b.writeEntry("manifest.json", zip.Deflate, strings.NewReader(string(manifest)), false); err != nil {
		return err
	}

	if err := b.zw.Close(); err != nil {
		return err
	}
	if err := bw.Flush(); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	closed = true
	if err := f.Close(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(partial, j.filePath); err != nil {
		// The case was deleted and took the partial file with it.
		if os.IsNotExist(err) {
			return errCaseExportGone
		}
		return err
	}

	sum := hex.EncodeToString(hash.Sum(nil))
	skippedJSON := ""
	if len(b.skipped) > 0 {
		raw, _ := json.Marshal(b.skipped)
		skippedJSON = string(raw)
	}
	// Not the worker's context: the file is whole, and a shutdown in
	// this instant should not throw it away.
	sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := a.Store.CaseExports.MarkReady(sctx, j.exportID, j.filePath, cw.n, sum, skippedJSON); err != nil {
		if errors.Is(err, store.ErrCaseExportNotFound) {
			return errCaseExportGone
		}
		return err
	}
	a.auditCase(j.by, auditActionCaseExported, j.caseID, map[string]string{
		"export_id":  j.exportID,
		"sha256":     sum,
		"size_bytes": fmt.Sprint(cw.n),
		"item_count": fmt.Sprint(len(detail.Items)),
		"skipped":    fmt.Sprint(len(b.skipped)),
	})
	return nil
}

// stillWanted reports errCaseExportGone when the export row is gone
// (its case was deleted) or is no longer building.
func (j caseExportJob) stillWanted(ctx context.Context) error {
	e, err := j.api.Store.CaseExports.Get(ctx, j.caseID, j.exportID)
	if errors.Is(err, store.ErrCaseExportNotFound) {
		return errCaseExportGone
	}
	if err != nil {
		return err
	}
	if e.State != store.CaseExportBuilding {
		return errCaseExportGone
	}
	return nil
}

func (b *caseExportBuild) progress(done int, stage string) {
	frac := 1.0
	if b.total > 0 {
		frac = float64(done) / float64(b.total)
	}
	b.progressAt(frac, stage)
}

func (b *caseExportBuild) progressAt(frac float64, stage string) {
	// Ready is what says 1; until then the bar stops just short.
	if frac > 0.99 {
		frac = 0.99
	}
	_ = b.job.api.Store.CaseExports.SetProgress(b.ctx, b.job.exportID, frac, stage)
}

// entryName makes a name unique within the ZIP. Names are already
// distinct by item position; this only matters for two frames of a
// sequence that fall in the same second.
func (b *caseExportBuild) entryName(base, ext string) string {
	name := base + ext
	for n := 2; b.names[name]; n++ {
		name = fmt.Sprintf("%s-%d%s", base, n, ext)
	}
	b.names[name] = true
	return name
}

// writeEntry streams one file into the ZIP, hashing it on the way. It
// is listed in the manifest unless it is the manifest.
func (b *caseExportBuild) writeEntry(name string, method uint16, r io.Reader, list bool) error {
	w, err := b.zw.CreateHeader(&zip.FileHeader{Name: name, Method: method, Modified: b.now})
	if err != nil {
		return err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), ctxReader{ctx: b.ctx, r: r})
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	if list {
		b.files = append(b.files, defs.CaseManifestFile{
			Path: name, SizeBytes: n, SHA256: hex.EncodeToString(h.Sum(nil)),
		})
	}
	return nil
}

func (b *caseExportBuild) addBytes(name string, method uint16, data []byte) error {
	return b.writeEntry(name, method, strings.NewReader(string(data)), true)
}

func (b *caseExportBuild) cameraName(id string) string {
	if id == "" {
		return ""
	}
	if name, ok := b.cameras[id]; ok {
		return name
	}
	name := b.job.api.caseCameraName(b.ctx, id)
	b.cameras[id] = name
	return name
}

// view records that the exporter saw footage: a download hands the
// pictures to a person just as playback does.
func (b *caseExportBuild) view(action, cameraID string, from, to time.Time, n int) {
	by := b.job.by
	kind := by.PrincipalKind
	if kind == "" {
		kind = defs.AuditActorKindLocalUser
	}
	defaultViewTracker().Observe(viewObservation{
		Action:        action,
		ActorKind:     kind,
		ActorID:       by.Actor.ID,
		SourceIP:      by.SourceIP,
		Camera:        cameraID,
		Source:        caseExportViewSource,
		From:          from,
		To:            to,
		Frames:        n,
		CorrelationID: by.CorrelationID,
	})
}

// Why an item is not in the ZIP, as the report and the manifest say it.
const (
	caseSkipGone       = "the recording is no longer on the recorder"
	caseSkipUnreadable = "the recording could not be read"
	caseSkipNoPicture  = "there is no picture at that time in the recording"
)

// addItem writes the files of one item and its entries in the report
// and the manifest. Footage that is gone or unreadable skips the item
// with a reason; only a failure to write the ZIP, or a cancellation,
// is an error.
func (b *caseExportBuild) addItem(index int, it *defs.CaseItem) error {
	b.numKind[it.Kind]++
	nth, of := b.numKind[it.Kind], b.ofKind[it.Kind]
	camera := b.cameraName(it.CameraID)
	num := fmt.Sprintf("%0*d", b.width, it.Position)
	rep := b.reportItem(it, num, camera)

	var files []string
	var skip string
	var err error
	switch it.Kind {
	case defs.CaseItemClip:
		b.progress(index, fmt.Sprintf("Cutting clip %d of %d", nth, of))
		files, skip, err = b.addClip(it, num, camera, &rep)
	case defs.CaseItemSnapshot:
		b.progress(index, fmt.Sprintf("Saving snapshot %d of %d", nth, of))
		files, skip, err = b.addSnapshot(it, num, camera, &rep)
	case defs.CaseItemFrameSequence:
		b.progress(index, fmt.Sprintf("Saving frame sequence %d of %d", nth, of))
		files, skip, err = b.addFrameSequence(index, it, num, camera, &rep)
	default:
		b.progress(index, "Writing the folder")
	}
	if err != nil {
		return err
	}
	if files == nil {
		files = []string{}
	}
	if skip != "" {
		rep.Unavailable = caseSentence(skip)
		line := fmt.Sprintf("Item %s (%s", num, caseKindLabel(it.Kind))
		if camera != "" {
			line += ", " + caseOneLine(camera)
		}
		b.skipped = append(b.skipped, line+"): "+skip+".")
	}
	rep.Files = files
	b.report = append(b.report, rep)
	b.items = append(b.items, defs.CaseManifestItem{Item: *it, Camera: camera, Files: files, Skipped: skip})
	return nil
}

// frameSegments turns an item's segments into what the frame decoder
// takes.
func (b *caseExportBuild) frameSegments(it *defs.CaseItem) ([]frames.Segment, string) {
	segs, err := b.job.api.caseItemSegments(it)
	if err != nil {
		b.job.api.Log(logger.Warn, "investigation %s: %v", b.job.caseID, err)
		return nil, caseSkipUnreadable
	}
	if len(segs) == 0 {
		return nil, caseSkipGone
	}
	out := make([]frames.Segment, 0, len(segs))
	for _, s := range segs {
		out = append(out, frames.Segment{Path: s.path, Start: s.started})
	}
	return out, ""
}

// frameAt decodes the one picture at a moment, at the width asked for.
// It returns nil when the recording has no picture there. Decoding one
// frame per call keeps a long sequence of 4K pictures from ever being
// in memory together.
func (b *caseExportBuild) frameAt(segs []frames.Segment, at time.Time, width int) (*frames.Frame, error) {
	ctx, cancel := context.WithTimeout(b.ctx, caseExportFrameTimeout)
	defer cancel()
	got, err := frames.Extract(ctx, frames.Request{
		Segments: segs,
		From:     at,
		To:       at.Add(time.Second),
		Times:    []time.Time{at},
		Mode:     frames.ModeExact,
		Max:      1,
		Width:    width,
	})
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil || len(got) == 0 {
		// A decode that timed out or found nothing reads as "no
		// picture"; the item is skipped, the export goes on.
		return nil, nil //nolint:nilerr
	}
	return &got[0], nil
}

func (b *caseExportBuild) addClip(it *defs.CaseItem, num, camera string, rep *caseReportItem) ([]string, string, error) {
	a := b.job.api
	from, to := timeOrZero(it.From), timeOrZero(it.To)
	segs, err := a.caseItemSegments(it)
	if err != nil {
		a.Log(logger.Warn, "investigation %s: %v", b.job.caseID, err)
		return nil, caseSkipUnreadable, nil
	}
	if len(segs) == 0 {
		return nil, caseSkipGone, nil
	}
	paths := make([]string, len(segs))
	for i, s := range segs {
		paths[i] = s.path
	}

	// The muxer needs a file it can seek in, so the clip is cut to a
	// temporary file beside the ZIP (same disk, room for footage) and
	// then streamed in.
	tmp := caseExportTempPrefix(b.job.filePath) + num
	defer os.Remove(tmp)
	size, _, err := stitchSegments(paths, tmp, buildTrimPlan(segs, from, to))
	if cerr := b.ctx.Err(); cerr != nil {
		return nil, "", cerr
	}
	if err != nil {
		// Only footage that cannot be read skips the clip. A volume
		// that cannot be written to fails the build.
		if werr := clipCutWriteFailure(tmp, err); werr != nil {
			return nil, "", &caseExportWriteError{err: fmt.Errorf("clip %s could not be cut (%v): %w", num, err, werr)}
		}
		a.Log(logger.Warn, "investigation %s: clip %s could not be cut: %v", b.job.caseID, num, err)
		return nil, caseSkipUnreadable, nil
	}
	if size == 0 {
		return nil, caseSkipGone, nil
	}
	f, err := os.Open(tmp)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	name := b.entryName(fmt.Sprintf("clips/%s_%s_%s_%s", num, caseSlug(camera, "camera"),
		caseFileTime(from, b.loc), caseFileTime(to, b.loc)), ".mp4")
	if err := b.writeEntry(name, zip.Store, f, true); err != nil {
		return nil, "", err
	}
	b.view(auditActionRecordingViewed, it.CameraID, from, to, 0)

	// A still from the start of the clip, so the report shows what
	// the clip is of without playing it.
	fsegs := make([]frames.Segment, 0, len(segs))
	for _, s := range segs {
		fsegs = append(fsegs, frames.Segment{Path: s.path, Start: s.started})
	}
	fr, err := b.frameAt(fsegs, from, caseExportThumbWidth)
	if err != nil {
		return nil, "", err
	}
	if fr != nil {
		rep.addThumb(fr.Image, caseExportThumbWidth)
	}
	return []string{name}, "", nil
}

func (b *caseExportBuild) addSnapshot(it *defs.CaseItem, num, camera string, rep *caseReportItem) ([]string, string, error) {
	at := timeOrZero(it.From)
	segs, skip := b.frameSegments(it)
	if skip != "" {
		return nil, skip, nil
	}
	fr, err := b.frameAt(segs, at, frames.MaxWidth)
	if err != nil {
		return nil, "", err
	}
	if fr == nil {
		return nil, caseSkipNoPicture, nil
	}
	b.view(auditActionFramesAccessed, it.CameraID, at, at, 1)

	base := fmt.Sprintf("snapshots/%s_%s_%s", num, caseSlug(camera, "camera"), caseFileTime(at, b.loc))
	jpg, err := frames.JPEG(fr.Image, caseExportJPEGQuality)
	if err != nil {
		return nil, "", err
	}
	name := b.entryName(base, ".jpg")
	if err := b.addBytes(name, zip.Store, jpg); err != nil {
		return nil, "", err
	}
	files := []string{name}
	rep.addThumb(fr.Image, caseExportThumbWidth)

	if it.Crop != nil {
		// The crop is in pixels of the recording. One that reaches
		// past the picture is cut to it; one wholly outside has
		// nothing to show and is left out.
		if region := cropRegion(fr.Image, it.Crop); region != nil {
			cjpg, err := frames.JPEG(region, caseExportJPEGQuality)
			if err != nil {
				return nil, "", err
			}
			cname := b.entryName(base+"_crop", ".jpg")
			if err := b.addBytes(cname, zip.Store, cjpg); err != nil {
				return nil, "", err
			}
			files = append(files, cname)
			rep.addThumb(region, caseExportThumbWidth)
		}
	}
	return files, "", nil
}

func (b *caseExportBuild) addFrameSequence(index int, it *defs.CaseItem, num, camera string, rep *caseReportItem) ([]string, string, error) {
	from, to := timeOrZero(it.From), timeOrZero(it.To)
	segs, skip := b.frameSegments(it)
	if skip != "" {
		return nil, skip, nil
	}
	every := time.Duration(it.EverySeconds * float64(time.Second))
	if every <= 0 {
		return nil, caseSkipNoPicture, nil
	}
	var times []time.Time
	for t := from; t.Before(to) && len(times) < caseMaxFrames; t = t.Add(every) {
		times = append(times, t)
	}
	// Which frames get a small picture in the report: a handful,
	// spread over the sequence.
	thumbEvery := 1
	if len(times) > caseExportSequenceThumbs {
		thumbEvery = (len(times) + caseExportSequenceThumbs - 1) / caseExportSequenceThumbs
	}

	dir := fmt.Sprintf("frames/%s_%s/", num, caseSlug(camera, "camera"))
	stage := fmt.Sprintf("Saving frame sequence %d of %d", b.numKind[it.Kind], b.ofKind[it.Kind])
	var files []string
	for i, t := range times {
		fr, err := b.frameAt(segs, t, frames.MaxWidth)
		if err != nil {
			return nil, "", err
		}
		if fr == nil {
			continue
		}
		jpg, err := frames.JPEG(fr.Image, caseExportJPEGQuality)
		if err != nil {
			return nil, "", err
		}
		name := b.entryName(dir+caseFileTime(fr.At, b.loc), ".jpg")
		if err := b.addBytes(name, zip.Store, jpg); err != nil {
			return nil, "", err
		}
		files = append(files, name)
		if i%thumbEvery == 0 {
			rep.addThumb(fr.Image, caseExportSequenceThumbWidth)
		}
		if i%10 == 9 && b.total > 0 {
			b.progressAt((float64(index)+float64(i+1)/float64(len(times)))/float64(b.total), stage)
		}
	}
	if len(files) == 0 {
		return nil, caseSkipNoPicture, nil
	}
	b.view(auditActionFramesAccessed, it.CameraID, from, to, len(files))
	return files, "", nil
}

// cropRegion returns the part of a picture a crop asks for, or nil
// when none of it is inside the picture.
func cropRegion(img *image.RGBA, crop *defs.CaseCrop) *image.RGBA {
	r := image.Rect(crop.X, crop.Y, crop.X+crop.W, crop.Y+crop.H).
		Add(img.Bounds().Min).Intersect(img.Bounds())
	if r.Empty() {
		return nil
	}
	out := image.NewRGBA(image.Rect(0, 0, r.Dx(), r.Dy()))
	draw.Draw(out, out.Bounds(), img, r.Min, draw.Src)
	return out
}

// scaleDown shrinks a picture to at most maxW wide by averaging the
// pixels each new pixel covers. A picture already that narrow is
// returned as it is.
func scaleDown(img *image.RGBA, maxW int) *image.RGBA {
	sw, sh := img.Bounds().Dx(), img.Bounds().Dy()
	if sw <= maxW || sw == 0 || sh == 0 {
		return img
	}
	dw := maxW
	dh := sh * dw / sw
	if dh < 1 {
		dh = 1
	}
	out := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < dh; y++ {
		y0, y1 := y*sh/dh, (y+1)*sh/dh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < dw; x++ {
			x0, x1 := x*sw/dw, (x+1)*sw/dw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, n uint32
			for sy := y0; sy < y1; sy++ {
				row := img.Pix[sy*img.Stride+x0*4 : sy*img.Stride+x1*4]
				for i := 0; i < len(row); i += 4 {
					r += uint32(row[i])
					g += uint32(row[i+1])
					bl += uint32(row[i+2])
					n++
				}
			}
			o := out.Pix[y*out.Stride+x*4:]
			o[0], o[1], o[2], o[3] = uint8(r/n), uint8(g/n), uint8(bl/n), 0xff
		}
	}
	return out
}

// caseSlug turns a name someone typed into a piece of a file name:
// lower-case ASCII letters, digits and single hyphens, nothing else.
// A camera called "../../etc" becomes "etc". An empty result is
// replaced by fallback.
func caseSlug(name, fallback string) string {
	const maxLen = 40
	var sb strings.Builder
	hyphen := false
	for _, r := range strings.ToLower(name) {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			if hyphen && sb.Len() > 0 {
				sb.WriteByte('-')
			}
			hyphen = false
			sb.WriteRune(r)
		default:
			hyphen = true
		}
		// Room for a hyphen and one more character, or stop: the name
		// never ends in a hyphen and never passes maxLen.
		if sb.Len() >= maxLen-1 && (hyphen || sb.Len() >= maxLen) {
			break
		}
	}
	s := sb.String()
	if s == "" {
		return fallback
	}
	return s
}

// caseFileTime writes a time for a file name, in the recorder's time
// zone: 2026-12-01T14-00-05.
func caseFileTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02T15-04-05")
}
