package api //nolint:revive

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
)

// newCaseExportEnv is the case test environment with the download
// routes and a running export worker.
func newCaseExportEnv(t *testing.T) *caseTestEnv {
	t.Helper()
	env := newCaseTestEnv(t)
	env.api.Version = "v9.9.9-test"

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(rbac.ClaimsContextKey, rbac.Claims{UserID: "user-1", Username: "ethan", Role: env.role})
		setPrincipalOnContext(c, &Principal{Sub: "user-1", PrincipalKind: defs.AuditActorKindLocalUser})
	})
	g := r.Group("/v1")
	env.api.registerV1Cases(g)
	env.api.registerV1CaseExports(g)
	env.srv.Close()
	env.srv = httptest.NewServer(r)
	t.Cleanup(env.srv.Close)

	stop := StartCaseExports(env.api.Store, nil)
	t.Cleanup(stop)
	return env
}

func (e *caseTestEnv) startExport(t *testing.T, caseID string) defs.CaseExport {
	t.Helper()
	var exp defs.CaseExport
	code, body := e.call(t, http.MethodPost, "/v1/cases/"+caseID+"/exports", map[string]any{}, &exp)
	require.Equal(t, http.StatusAccepted, code, body)
	require.Equal(t, defs.CaseExportBuilding, exp.State)
	require.Equal(t, "Waiting", exp.Stage)
	require.Equal(t, "ethan", exp.RequestedBy)
	return exp
}

// waitExport polls like the client does until the build has ended.
func (e *caseTestEnv) waitExport(t *testing.T, caseID, exportID string) defs.CaseExport {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for {
		var exp defs.CaseExport
		code, body := e.call(t, http.MethodGet, "/v1/cases/"+caseID+"/exports/"+exportID, nil, &exp)
		require.Equal(t, http.StatusOK, code, body)
		if exp.State != defs.CaseExportBuilding {
			return exp
		}
		require.True(t, time.Now().Before(deadline), "the export never finished: %s", body)
		time.Sleep(20 * time.Millisecond)
	}
}

func (e *caseTestEnv) exportPath(t *testing.T, caseID, exportID string) string {
	t.Helper()
	row, err := e.api.Store.CaseExports.Get(context.Background(), caseID, exportID)
	require.NoError(t, err)
	return row.FilePath
}

// download fetches the ZIP and returns it with the response.
func (e *caseTestEnv) download(t *testing.T, caseID, exportID string, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, e.srv.URL+"/v1/cases/"+caseID+"/exports/"+exportID+"/download", nil)
	require.NoError(t, err)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res, raw
}

func zipEntries(t *testing.T, raw []byte) (map[string][]byte, []string) {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
	require.NoError(t, err)
	out := map[string][]byte{}
	var names []string
	for _, f := range zr.File {
		rc, err := f.Open()
		require.NoError(t, err)
		data, err := io.ReadAll(rc)
		rc.Close()
		require.NoError(t, err)
		_, dup := out[f.Name]
		require.False(t, dup, "entry %s is in the ZIP twice", f.Name)
		out[f.Name] = data
		names = append(names, f.Name)
		if strings.HasSuffix(f.Name, ".mp4") || strings.HasSuffix(f.Name, ".jpg") {
			require.Equal(t, zip.Store, f.Method, "%s is stored, not compressed", f.Name)
		}
	}
	return out, names
}

func hexSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func leftoverFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil
	}
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

func TestCaseExportBuildsTheWholeFolder(t *testing.T) {
	env := newCaseExportEnv(t)
	ctx := context.Background()
	require.NoError(t, env.api.Store.Cameras.Insert(ctx, &store.Camera{
		ID: env.cam1, Name: "cam1", DisplayName: "Front Door", SourceType: "rtsp",
		SourceURL: "rtsp://example.invalid/s", Enabled: true,
	}))
	evAt := env.base.Add(2 * time.Second).UTC()
	require.NoError(t, env.api.Store.Events.Insert(ctx, &store.Event{
		ID: "ev-export", CameraID: env.cam1, TypeID: "doorbell", Source: "onvif", OccurredAt: evAt,
		PayloadJSON: `{"message":"Someone rang","button":"main"}`, ExpiresAt: time.Now().Add(time.Hour),
	}))

	c := env.newCase(t, "Parcel theft")
	code, body := env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, map[string]any{"summary": "A parcel was taken."}, nil)
	require.Equal(t, http.StatusOK, code, body)

	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0.5), To: env.at(4), Caption: "The approach",
	})
	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(1),
		Crop: &defs.CaseCrop{X: 8, Y: 4, W: 32, H: 24}, Caption: "Face",
	})
	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemFrameSequence, CameraID: env.cam1, From: env.at(0), To: env.at(4), EverySeconds: 1,
	})
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemEvent, EventID: "ev-export"})
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "Reported to the police on Tuesday."})
	// A note the assistant wrote, to see its mark in the report.
	_, err := env.api.addCaseItem(ctx, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "The van appears twice."},
		caseCaller{Actor: defs.CaseActor{Kind: defs.CaseActorAI, ID: "copilot:test-model", Name: "Copilot", OnBehalfOf: "ethan"}, Role: rbac.RoleAdmin})
	require.NoError(t, err)

	exp := env.startExport(t, c.ID)
	done := env.waitExport(t, c.ID, exp.ID)
	require.Equal(t, defs.CaseExportReady, done.State, done.Error)
	require.Equal(t, 1.0, done.Progress)
	require.Empty(t, done.Skipped)
	require.NotNil(t, done.ReadyAt)

	// The case shows it as its latest export.
	require.Equal(t, exp.ID, env.detail(t, c.ID).Export.ID)

	// The file is where the contract says, under its final name only.
	path := env.exportPath(t, c.ID, exp.ID)
	require.Equal(t, filepath.Join(env.dir, "case-exports", exp.ID+".zip"), path)
	require.Equal(t, []string{exp.ID + ".zip"}, leftoverFiles(t, filepath.Dir(path)), "no partial or temporary files are left")

	res, raw := env.download(t, c.ID, exp.ID, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.Equal(t, "application/zip", res.Header.Get("Content-Type"))
	require.Equal(t,
		`attachment; filename="parcel-theft-`+done.ReadyAt.In(time.Local).Format("20060102")+`.zip"`,
		res.Header.Get("Content-Disposition"))
	require.Equal(t, done.SizeBytes, int64(len(raw)))
	require.Equal(t, done.SHA256, hexSHA256(raw), "the recorded SHA-256 is that of the file")

	// A broken download can be resumed.
	part, tail := env.download(t, c.ID, exp.ID, map[string]string{"Range": "bytes=100-199"})
	require.Equal(t, http.StatusPartialContent, part.StatusCode)
	require.Equal(t, raw[100:200], tail)

	files, names := zipEntries(t, raw)
	stamp := func(sec float64) string { return env.at(sec).In(time.Local).Format("2006-01-02T15-04-05") }
	clip := "clips/01_front-door_" + stamp(0.5) + "_" + stamp(4) + ".mp4"
	snap := "snapshots/02_front-door_" + stamp(1) + ".jpg"
	crop := "snapshots/02_front-door_" + stamp(1) + "_crop.jpg"
	want := []string{clip, snap, crop}
	for i := 0; i < 4; i++ {
		want = append(want, "frames/03_front-door/"+stamp(float64(i))+".jpg")
	}
	want = append(want, "report.html", "custody.txt", "manifest.json")
	require.Equal(t, want, names)

	require.Greater(t, len(files[clip]), 1000, "the clip has video in it")
	require.Equal(t, "ftyp", string(files[clip][4:8]), "the clip is an MP4")
	for _, name := range names {
		if !strings.HasSuffix(name, ".jpg") {
			continue
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(files[name]))
		require.NoError(t, err, name)
		if name == crop {
			require.Equal(t, [2]int{32, 24}, [2]int{cfg.Width, cfg.Height}, "the crop is the region asked for")
		} else {
			require.Equal(t, [2]int{64, 48}, [2]int{cfg.Width, cfg.Height}, "%s is at full resolution", name)
		}
	}

	var m defs.CaseManifest
	require.NoError(t, json.Unmarshal(files["manifest.json"], &m))
	require.Equal(t, c.ID, m.Case.ID)
	require.Equal(t, "Parcel theft", m.Case.Title)
	require.Equal(t, "v9.9.9-test", m.RecorderVersion)
	require.NotEmpty(t, m.TimeZone)
	require.Equal(t, "ethan", m.ExportedBy)
	require.Len(t, m.Items, 6)
	require.Equal(t, []string{clip}, m.Items[0].Files)
	require.Equal(t, "Front Door", m.Items[0].Camera)
	require.Equal(t, []string{snap, crop}, m.Items[1].Files)
	require.Len(t, m.Items[2].Files, 4)
	require.Equal(t, []string{}, m.Items[3].Files)
	require.Equal(t, "doorbell", m.Items[3].Item.Event.Kind)
	require.Equal(t, "Reported to the police on Tuesday.", m.Items[4].Item.Text)
	// Every file but the manifest is listed, with its real hash.
	require.Len(t, m.Files, len(names)-1)
	for _, f := range m.Files {
		data, ok := files[f.Path]
		require.True(t, ok, f.Path)
		require.Equal(t, int64(len(data)), f.SizeBytes, f.Path)
		require.Equal(t, hexSHA256(data), f.SHA256, f.Path)
	}

	custody := string(files["custody.txt"])
	require.Contains(t, custody, "by ethan")
	require.Contains(t, custody, "built by ethan")
	require.Contains(t, custody, "the AI assistant (copilot:test-model) for ethan")
	require.Contains(t, custody, `camera "Front Door"`)
	require.Contains(t, custody, "manifest.json")
	require.Contains(t, custody, exp.ID)
	for _, text := range []string{"Parcel theft", "A parcel was taken", "The approach", "Reported to the police", "The van appears"} {
		require.NotContains(t, custody, text, "the custody record carries no free text")
	}

	report := string(files["report.html"])
	for _, text := range []string{
		"Parcel theft", "A parcel was taken.", "The approach", "Front Door", "Someone rang", "doorbell",
		"Reported to the police on Tuesday.", "The van appears twice.", clip, "data:image/jpeg;base64,",
	} {
		require.Contains(t, report, text)
	}
	require.Equal(t, 1, strings.Count(report, `<span class="ai">Written by AI</span>`),
		"only the assistant's note carries the mark")
	require.NotContains(t, report, "<script")
	require.NotContains(t, report, "http://")
	require.NotContains(t, report, "https://")
	require.NotContains(t, report, "ZgotmplZ", "no picture was refused by the template")

	audit := caseAudit(t, c.ID)
	require.Len(t, audit[auditActionCaseExported], 1)
	entry := audit[auditActionCaseExported][0]
	require.Equal(t, "user-1", entry.ActorID)
	require.Equal(t, exp.ID, entry.Attributes["export_id"])
	require.Equal(t, done.SHA256, entry.Attributes["sha256"])
	require.NotEmpty(t, entry.Attributes["size_bytes"])

	// Taking footage out of the recorder is a viewing like any other.
	viewed := map[string]bool{}
	for action, list := range auditActions(t) {
		for _, e := range list {
			if e.Attributes["source"] == caseExportViewSource && e.ResourceID == env.cam1 {
				viewed[action] = true
			}
		}
	}
	require.True(t, viewed[auditActionRecordingViewed], "the clip is audited as a viewing")
	require.True(t, viewed[auditActionFramesAccessed], "the pictures are audited as frames accessed")
}

func TestCaseExportKeepsTypedTextOutOfPathsAndMarkup(t *testing.T) {
	env := newCaseExportEnv(t)
	ctx := context.Background()
	const hostileName = `"><img src=x onerror=alert(1)>`
	require.NoError(t, env.api.Store.Cameras.Insert(ctx, &store.Camera{
		ID: env.cam1, Name: "cam1", DisplayName: "../../etc", SourceType: "rtsp",
		SourceURL: "rtsp://example.invalid/1", Enabled: true,
	}))
	require.NoError(t, env.api.Store.Cameras.Insert(ctx, &store.Camera{
		ID: env.cam2, Name: "cam2", DisplayName: hostileName, SourceType: "rtsp",
		SourceURL: "rtsp://example.invalid/2", Enabled: true,
	}))

	c := env.newCase(t, `Break-in "</title><script>alert('t')</script>`)
	code, body := env.call(t, http.MethodPatch, "/v1/cases/"+c.ID,
		map[string]any{"summary": "<script>alert('s')</script><img src=x>"}, nil)
	require.Equal(t, http.StatusOK, code, body)
	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0.5), To: env.at(3),
		Caption: "<script>alert('c')</script>",
	})
	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(2), Caption: `"><svg onload=alert(1)>`,
	})
	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemFrameSequence, CameraID: env.cam1, From: env.at(0), To: env.at(2), EverySeconds: 1,
	})
	// cam2's recording is a placeholder, so this one is skipped and its
	// camera's name lands in the skipped list.
	env.addItem(t, c.ID, defs.CaseItemCreate{
		Kind: defs.CaseItemClip, CameraID: env.cam2, From: env.at(1), To: env.at(3),
	})
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "<script>alert('n')</script>\nsecond line"})

	exp := env.startExport(t, c.ID)
	done := env.waitExport(t, c.ID, exp.ID)
	require.Equal(t, defs.CaseExportReady, done.State, done.Error)

	res, raw := env.download(t, c.ID, exp.ID, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
	// The title reaches the file name only as a slug.
	require.Regexp(t, `^attachment; filename="break-in-title-script-alert-t-script-\d{8}\.zip"$`,
		res.Header.Get("Content-Disposition"))

	files, names := zipEntries(t, raw)
	safe := regexp.MustCompile(`^(clips|snapshots|frames)/[a-z0-9_T-]+(/[0-9T-]+)?\.(mp4|jpg)$`)
	footage := 0
	for _, name := range names {
		require.NotContains(t, name, "..")
		require.False(t, strings.HasPrefix(name, "/"), name)
		require.NotContains(t, name, `\`)
		switch name {
		case "report.html", "custody.txt", "manifest.json":
			continue
		}
		footage++
		require.Regexp(t, safe, name)
	}
	require.Equal(t, 4, footage, "a clip, a snapshot and two frames: %v", names)
	stamp := func(sec float64) string { return env.at(sec).In(time.Local).Format("2006-01-02T15-04-05") }
	require.Contains(t, names, "clips/01_etc_"+stamp(0.5)+"_"+stamp(3)+".mp4")
	require.Contains(t, names, "snapshots/02_etc_"+stamp(2)+".jpg")
	require.Contains(t, names, "frames/03_etc/"+stamp(0)+".jpg")

	report := string(files["report.html"])
	for _, raw := range []string{"<script", "</script", "<img src=x", "<svg", "onerror=alert(1)>", "</title><"} {
		require.NotContains(t, report, raw, "typed text must not become markup")
	}
	// It is all there, as text.
	require.Contains(t, report, "&lt;script&gt;alert(&#39;c&#39;)&lt;/script&gt;")
	require.Contains(t, report, "&lt;script&gt;alert(&#39;s&#39;)&lt;/script&gt;&lt;img src=x&gt;")
	require.Contains(t, report, "&lt;script&gt;alert(&#39;n&#39;)&lt;/script&gt;\nsecond line")
	require.Contains(t, report, "&#34;&gt;&lt;img src=x onerror=alert(1)&gt;")
	require.Contains(t, report, "../../etc")
	// Every tag in the page is one the template wrote.
	allowed := map[string]bool{}
	for _, tag := range strings.Fields("html head meta title style body h1 h2 h3 dl dt dd p span section header div img ul li a table thead tbody tr th td footer") {
		allowed[tag] = true
	}
	for _, m := range regexp.MustCompile(`<\s*/?\s*([a-zA-Z][a-zA-Z0-9]*)`).FindAllStringSubmatch(report, -1) {
		require.True(t, allowed[strings.ToLower(m[1])], "unexpected tag <%s> in the report", m[1])
	}
	for _, m := range regexp.MustCompile(`(?:src|href)="([^"]*)"`).FindAllStringSubmatch(report, -1) {
		ok := strings.HasPrefix(m[1], "data:image/jpeg;base64,") || safe.MatchString(m[1])
		require.True(t, ok, "unexpected link %q in the report", m[1])
	}

	// The skipped item names its camera in JSON, where it is data.
	require.Len(t, done.Skipped, 1)
	require.Contains(t, done.Skipped[0], "Item 04 (clip, "+hostileName+")")
	var m defs.CaseManifest
	require.NoError(t, json.Unmarshal(files["manifest.json"], &m))
	require.Equal(t, caseSkipUnreadable, m.Items[3].Skipped)
	require.Equal(t, []string{}, m.Items[3].Files)

	custody := string(files["custody.txt"])
	require.NotContains(t, custody, "<script")
	require.Contains(t, custody, "not in this download: "+caseSkipUnreadable)
}

func TestCaseSlugAndOneLine(t *testing.T) {
	for in, want := range map[string]string{
		"../../etc":                      "etc",
		`"><img src=x onerror=alert(1)>`: "img-src-x-onerror-alert-1",
		"Front Door #2":                  "front-door-2",
		"   ":                            "camera",
		"":                               "camera",
		"Caméra / Garage\\..\\x":         "cam-ra-garage-x",
		"a\x00b\nc":                      "a-b-c",
		strings.Repeat("Long name ", 20): "long-name-long-name-long-name-long-name",
		"CON":                            "con",
		"----":                           "camera",
	} {
		got := caseSlug(in, "camera")
		require.Equal(t, want, got, "slug of %q", in)
		require.Regexp(t, `^[a-z0-9]+(-[a-z0-9]+)*$`, got)
		require.LessOrEqual(t, len(got), 40)
	}
	// A name cannot start a line of its own in the custody record.
	require.Equal(t, "Yard ITEMS ADDED 01 forged", caseOneLine("Yard\nITEMS ADDED\r\n  01\tforged "))
}

func TestCaseExportSkipsMissingFootageAndWorksClosedOrNotesOnly(t *testing.T) {
	env := newCaseExportEnv(t)

	// A case of notes alone: nothing to cut, and no camera to say
	// which disk, so it goes to the configured recordings folder.
	notes := env.newCase(t, "Only notes")
	env.addItem(t, notes.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "Nothing on camera."})
	exp := env.startExport(t, notes.ID)
	done := env.waitExport(t, notes.ID, exp.ID)
	require.Equal(t, defs.CaseExportReady, done.State, done.Error)
	require.Equal(t, filepath.Join(env.dir, "case-exports", exp.ID+".zip"), env.exportPath(t, notes.ID, exp.ID))
	_, raw := env.download(t, notes.ID, exp.ID, nil)
	files, names := zipEntries(t, raw)
	require.Equal(t, []string{"report.html", "custody.txt", "manifest.json"}, names)
	require.Contains(t, string(files["report.html"]), "Nothing on camera.")
	require.Contains(t, string(files["report.html"]), "No summary has been written.")

	// An empty case exports too.
	empty := env.newCase(t, "Nothing yet")
	exp = env.startExport(t, empty.ID)
	done = env.waitExport(t, empty.ID, exp.ID)
	require.Equal(t, defs.CaseExportReady, done.State, done.Error)
	require.Equal(t, 1.0, done.Progress)

	// Footage that has gone, footage that cannot be read, and footage
	// that is fine, in one closed case.
	c := env.newCase(t, "Mixed")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam2, From: env.at(1), To: env.at(3)})
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam2, From: env.at(1)})
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemFrameSequence, CameraID: env.cam1, From: env.at(60), To: env.at(64), EverySeconds: 2})
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(1)})
	require.NoError(t, os.Remove(env.seg2))
	closed := defs.CaseStateClosed
	code, body := env.call(t, http.MethodPatch, "/v1/cases/"+c.ID, defs.CaseUpdate{State: &closed}, nil)
	require.Equal(t, http.StatusOK, code, body)

	exp = env.startExport(t, c.ID)
	done = env.waitExport(t, c.ID, exp.ID)
	require.Equal(t, defs.CaseExportReady, done.State, done.Error)
	require.Len(t, done.Skipped, 3)
	require.Contains(t, done.Skipped[0], "Item 01 (clip, cam2): "+caseSkipGone)
	require.Contains(t, done.Skipped[1], "Item 02 (snapshot, cam2): "+caseSkipGone)
	require.Contains(t, done.Skipped[2], "Item 03 (frame sequence, cam1): "+caseSkipNoPicture)

	_, raw = env.download(t, c.ID, exp.ID, nil)
	files, names = zipEntries(t, raw)
	require.Len(t, names, 4, "one snapshot and the three documents: %v", names)
	require.True(t, strings.HasPrefix(names[0], "snapshots/04_cam1_"), names[0])
	var m defs.CaseManifest
	require.NoError(t, json.Unmarshal(files["manifest.json"], &m))
	require.Equal(t, defs.CaseStateClosed, m.Case.State)
	require.Equal(t, caseSkipGone, m.Items[0].Skipped)
	require.Equal(t, caseSkipGone, m.Items[1].Skipped)
	require.Equal(t, caseSkipNoPicture, m.Items[2].Skipped)
	require.Empty(t, m.Items[3].Skipped)
	report := string(files["report.html"])
	require.Equal(t, 3, strings.Count(report, `<p class="missing">Unavailable: `))
	require.Contains(t, report, "closed")
	require.Contains(t, report, "Not included")
	require.Len(t, caseAudit(t, c.ID)[auditActionCaseExported], 1)
}

func TestCaseExportOneAtATimeAndOnlyTheNewestIsKept(t *testing.T) {
	env := newCaseExportEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Twice")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "A note."})

	// Not ready, not found, and other cases' exports are refused.
	code, _ := env.call(t, http.MethodPost, "/v1/cases/"+uuid.NewString()+"/exports", map[string]any{}, nil)
	require.Equal(t, http.StatusNotFound, code)
	code, _ = env.call(t, http.MethodGet, "/v1/cases/"+c.ID+"/exports/"+uuid.NewString(), nil, nil)
	require.Equal(t, http.StatusNotFound, code)

	// A build that is still going (here: a row a worker has not got
	// to) refuses a second one for the same case, and has no file to
	// download yet.
	dir := filepath.Join(env.dir, "case-exports")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	busy := &store.CaseExport{ID: uuid.NewString(), CaseID: c.ID, Stage: "Waiting", RequestedBy: "ethan"}
	busy.FilePath = filepath.Join(dir, busy.ID+".zip")
	require.NoError(t, env.api.Store.CaseExports.Insert(ctx, busy))
	code, body := env.call(t, http.MethodPost, "/v1/cases/"+c.ID+"/exports", map[string]any{}, nil)
	require.Equal(t, http.StatusConflict, code, body)
	require.Contains(t, body, "already being built")
	res, raw := env.download(t, c.ID, busy.ID, nil)
	require.Equal(t, http.StatusConflict, res.StatusCode)
	require.Contains(t, string(raw), "still being built")

	// Another case is not held up by it.
	other := env.newCase(t, "Other")
	oexp := env.startExport(t, other.ID)
	require.Equal(t, defs.CaseExportReady, env.waitExport(t, other.ID, oexp.ID).State)
	res, _ = env.download(t, c.ID, oexp.ID, nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode, "an export is only reachable through its own case")

	// A failed one says so, and no longer blocks.
	require.NoError(t, env.api.Store.CaseExports.MarkFailed(ctx, busy.ID, "It broke."))
	res, raw = env.download(t, c.ID, busy.ID, nil)
	require.Equal(t, http.StatusConflict, res.StatusCode)
	require.Contains(t, string(raw), "failed")

	first := env.startExport(t, c.ID)
	_, err := env.api.Store.CaseExports.Get(ctx, c.ID, busy.ID)
	require.ErrorIs(t, err, store.ErrCaseExportNotFound, "starting a new export removes the older rows")
	require.Equal(t, defs.CaseExportReady, env.waitExport(t, c.ID, first.ID).State)
	firstPath := env.exportPath(t, c.ID, first.ID)
	require.True(t, exists(firstPath))

	second := env.startExport(t, c.ID)
	require.Equal(t, defs.CaseExportReady, env.waitExport(t, c.ID, second.ID).State)
	require.False(t, exists(firstPath), "the older ZIP is removed")
	require.True(t, exists(env.exportPath(t, c.ID, second.ID)))
	rows, err := env.api.Store.CaseExports.ListByCase(ctx, c.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, second.ID, rows[0].ID)

	// Viewers may look at an export's state but not start or fetch one.
	env.role = rbac.RoleViewer
	code, _ = env.call(t, http.MethodGet, "/v1/cases/"+c.ID+"/exports/"+second.ID, nil, nil)
	require.Equal(t, http.StatusOK, code)
	code, _ = env.call(t, http.MethodPost, "/v1/cases/"+c.ID+"/exports", map[string]any{}, nil)
	require.Equal(t, http.StatusForbidden, code)
	res, _ = env.download(t, c.ID, second.ID, nil)
	require.Equal(t, http.StatusForbidden, res.StatusCode)
	env.role = rbac.RoleOperator
	res, _ = env.download(t, c.ID, second.ID, nil)
	require.Equal(t, http.StatusOK, res.StatusCode)
}

func TestCaseExportRestartFailsUnfinishedBuilds(t *testing.T) {
	env := newCaseTestEnv(t)
	ctx := context.Background()
	c := env.newCase(t, "Interrupted")
	dir := filepath.Join(env.dir, "case-exports")
	require.NoError(t, os.MkdirAll(dir, 0o755))

	// What a recorder killed mid-build leaves behind.
	stale := &store.CaseExport{ID: uuid.NewString(), CaseID: c.ID, Progress: 0.4, Stage: "Cutting clip 2 of 5", RequestedBy: "ethan"}
	stale.FilePath = filepath.Join(dir, stale.ID+".zip")
	require.NoError(t, env.api.Store.CaseExports.Insert(ctx, stale))
	require.NoError(t, os.WriteFile(stale.FilePath+".partial", []byte("half a zip"), 0o644))
	require.NoError(t, os.WriteFile(caseExportTempPrefix(stale.FilePath)+"02", []byte("half a clip"), 0o644))
	// A finished export of another case is left alone.
	okCase := env.newCase(t, "Finished")
	ready := &store.CaseExport{ID: uuid.NewString(), CaseID: okCase.ID, RequestedBy: "ethan"}
	ready.FilePath = filepath.Join(dir, ready.ID+".zip")
	require.NoError(t, env.api.Store.CaseExports.Insert(ctx, ready))
	require.NoError(t, os.WriteFile(ready.FilePath, []byte("a zip"), 0o644))
	require.NoError(t, env.api.Store.CaseExports.MarkReady(ctx, ready.ID, ready.FilePath, 5, "abc", ""))

	stop := StartCaseExports(env.api.Store, nil)
	got, err := env.api.Store.CaseExports.Get(ctx, c.ID, stale.ID)
	require.NoError(t, err)
	require.Equal(t, store.CaseExportFailed, got.State)
	require.Equal(t, "The recorder restarted while this was being built.", got.Error)
	require.Equal(t, []string{ready.ID + ".zip"}, leftoverFiles(t, dir), "the partial ZIP and the temporary clip are removed")
	kept, err := env.api.Store.CaseExports.Get(ctx, okCase.ID, ready.ID)
	require.NoError(t, err)
	require.Equal(t, store.CaseExportReady, kept.State)

	// Stopping fails whatever is still waiting, and nothing is
	// accepted afterwards.
	require.True(t, defaultCaseExporter().isRunning())
	waiting := &store.CaseExport{ID: uuid.NewString(), CaseID: c.ID, Stage: "Waiting", RequestedBy: "ethan"}
	waiting.FilePath = filepath.Join(dir, waiting.ID+".zip")
	require.NoError(t, env.api.Store.CaseExports.Insert(ctx, waiting))
	stop()
	stop() // a second call is harmless
	got, err = env.api.Store.CaseExports.Get(ctx, c.ID, waiting.ID)
	require.NoError(t, err)
	require.Equal(t, store.CaseExportFailed, got.State)
	require.Equal(t, "The recorder restarted while this was being built.", got.Error)
	require.False(t, defaultCaseExporter().isRunning())
	require.False(t, defaultCaseExporter().enqueue(caseExportJob{api: env.api, caseID: c.ID, exportID: waiting.ID}))
}

func TestCaseExportCancelledBuildCleansUp(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Cancelled")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0.5), To: env.at(4)})
	dir, err := env.api.caseExportDir(context.Background(), c.ID)
	require.NoError(t, err)
	row := &store.CaseExport{ID: uuid.NewString(), CaseID: c.ID, Stage: "Waiting", RequestedBy: "ethan"}
	row.FilePath = filepath.Join(dir, row.ID+".zip")
	require.NoError(t, env.api.Store.CaseExports.Insert(context.Background(), row))

	// The build finds its context already cancelled: the recorder is
	// stopping.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	caseExportJob{
		api: env.api, caseID: c.ID, exportID: row.ID, filePath: row.FilePath,
		by: caseCaller{Actor: defs.CaseActor{Kind: defs.CaseActorUser, ID: "user-1", Name: "ethan"}},
	}.run(ctx)

	require.Empty(t, leftoverFiles(t, dir), "nothing is left on disk")
	got, err := env.api.Store.CaseExports.Get(context.Background(), c.ID, row.ID)
	require.NoError(t, err)
	require.Equal(t, store.CaseExportFailed, got.State)
	require.Equal(t, "The recorder restarted while this was being built.", got.Error)
	require.Empty(t, caseAudit(t, c.ID)[auditActionCaseExported])
}

func TestCaseExportFollowsItsCase(t *testing.T) {
	env := newCaseExportEnv(t)
	c := env.newCase(t, "To delete")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemSnapshot, CameraID: env.cam1, From: env.at(1)})
	exp := env.startExport(t, c.ID)
	require.Equal(t, defs.CaseExportReady, env.waitExport(t, c.ID, exp.ID).State)
	path := env.exportPath(t, c.ID, exp.ID)
	require.True(t, exists(path))

	// Deleting the case takes its ZIP with it.
	code, body := env.call(t, http.MethodDelete, "/v1/cases/"+c.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	require.False(t, exists(path))
	require.Empty(t, leftoverFiles(t, filepath.Dir(path)))
	res, _ := env.download(t, c.ID, exp.ID, nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)

	// A build whose case is deleted before the worker reaches it
	// leaves nothing: no file, no row, no audit entry.
	gone := env.newCase(t, "Gone before it was built")
	env.addItem(t, gone.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "x"})
	dir := filepath.Dir(path)
	row := &store.CaseExport{ID: uuid.NewString(), CaseID: gone.ID, Stage: "Waiting", RequestedBy: "ethan"}
	row.FilePath = filepath.Join(dir, row.ID+".zip")
	require.NoError(t, env.api.Store.CaseExports.Insert(context.Background(), row))
	code, body = env.call(t, http.MethodDelete, "/v1/cases/"+gone.ID, nil, nil)
	require.Equal(t, http.StatusNoContent, code, body)
	caseExportJob{api: env.api, caseID: gone.ID, exportID: row.ID, filePath: row.FilePath}.run(context.Background())
	require.Empty(t, leftoverFiles(t, dir))
	require.Empty(t, caseAudit(t, gone.ID)[auditActionCaseExported])

	// A ready export whose file has been lost says so plainly.
	lost := env.newCase(t, "Lost file")
	exp = env.startExport(t, lost.ID)
	require.Equal(t, defs.CaseExportReady, env.waitExport(t, lost.ID, exp.ID).State)
	require.NoError(t, os.Remove(env.exportPath(t, lost.ID, exp.ID)))
	res, raw := env.download(t, lost.ID, exp.ID, nil)
	require.Equal(t, http.StatusNotFound, res.StatusCode)
	require.Contains(t, string(raw), "no longer on the recorder")
}

// runCaseExportDirect builds one export on the caller's goroutine, to
// a ZIP path the test knows before the build starts.
func runCaseExportDirect(t *testing.T, env *caseTestEnv, caseID string, prepare func(row *store.CaseExport)) (*store.CaseExport, string) {
	t.Helper()
	dir, err := env.api.caseExportDir(context.Background(), caseID)
	require.NoError(t, err)
	row := &store.CaseExport{ID: uuid.NewString(), CaseID: caseID, Stage: "Waiting", RequestedBy: "ethan"}
	row.FilePath = filepath.Join(dir, row.ID+".zip")
	if prepare != nil {
		prepare(row)
	}
	require.NoError(t, env.api.Store.CaseExports.Insert(context.Background(), row))
	caseExportJob{
		api: env.api, caseID: caseID, exportID: row.ID, filePath: row.FilePath,
		by: caseCaller{Actor: defs.CaseActor{Kind: defs.CaseActorUser, ID: "user-1", Name: "ethan"}},
	}.run(context.Background())
	got, err := env.api.Store.CaseExports.Get(context.Background(), caseID, row.ID)
	require.NoError(t, err)
	return got, dir
}

// A volume that fills up while a clip is cut must fail the build. The
// muxer hides the "no space left" behind an error of its own, which
// used to read as unreadable footage: the clip was left out and the
// download still ended ready.
func TestCaseExportFullDiskWhileCuttingFailsTheBuild(t *testing.T) {
	if _, err := os.Stat("/dev/full"); err != nil {
		t.Skip("needs /dev/full, a device every write to which fails with 'no space left'")
	}
	env := newCaseTestEnv(t)
	c := env.newCase(t, "Full disk")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemClip, CameraID: env.cam1, From: env.at(0.5), To: env.at(4)})

	got, dir := runCaseExportDirect(t, env, c.ID, func(row *store.CaseExport) {
		// The clip's temporary file is a link to the full device, so
		// the cut runs out of space exactly where a real one would.
		require.NoError(t, os.Symlink("/dev/full", caseExportTempPrefix(row.FilePath)+"01"))
	})

	require.Equal(t, store.CaseExportFailed, got.State, "a clip that could not be written must not be skipped")
	require.Equal(t, caseExportFullMessage, got.Error)
	require.True(t, strings.HasPrefix(got.Error, "The recordings volume ran out of space while building the download."))
	require.Empty(t, got.SkippedJSON)
	require.Empty(t, leftoverFiles(t, dir), "nothing is left on disk")
	require.Empty(t, caseAudit(t, c.ID)[auditActionCaseExported])
}

func TestCaseExportClipCutWriteFailure(t *testing.T) {
	dir := t.TempDir()
	muxer := errors.New("write trailer: Unknown error occurred")

	// The output takes writes: the footage is what could not be read.
	sound := filepath.Join(dir, "sound.tmp-01")
	require.NoError(t, clipCutWriteFailure(sound, muxer))

	// The cut's own error says the disk or the quota is full.
	full := clipCutWriteFailure(sound, &os.PathError{Op: "write", Path: "elsewhere", Err: syscall.EDQUOT})
	require.ErrorIs(t, full, syscall.EDQUOT)
	require.Equal(t, caseExportFullMessage, caseExportFailureMessage(&caseExportWriteError{err: full}))

	// The output file could not even be created.
	missing := filepath.Join(dir, "no-such-folder", "x.tmp-01")
	created := &os.PathError{Op: "open", Path: missing, Err: syscall.EIO}
	require.ErrorIs(t, clipCutWriteFailure(missing, created), syscall.EIO)
	// ...and still cannot be, whatever the muxer said.
	werr := clipCutWriteFailure(missing, muxer)
	require.Error(t, werr)
	require.Equal(t, caseExportWriteMessage, caseExportFailureMessage(&caseExportWriteError{err: werr}))
}

// What a failed download tells its readers is a sentence. The error
// with the recorder's folders in it is for the log.
func TestCaseExportFailureHidesServerPaths(t *testing.T) {
	env := newCaseTestEnv(t)
	c := env.newCase(t, "No folder")
	env.addItem(t, c.ID, defs.CaseItemCreate{Kind: defs.CaseItemNote, Text: "Nothing on camera."})

	got, dir := runCaseExportDirect(t, env, c.ID, func(row *store.CaseExport) {
		// A folder that is not there: the ZIP cannot be created.
		row.FilePath = filepath.Join(filepath.Dir(row.FilePath), "gone", row.ID+".zip")
	})

	require.Equal(t, store.CaseExportFailed, got.State)
	require.Equal(t, caseExportFailedMessage, got.Error)
	require.NotContains(t, got.Error, dir)
	require.NotContains(t, got.Error, string(filepath.Separator))
}
