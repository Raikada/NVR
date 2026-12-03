package core

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/cameras"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/recordcleaner"
	"github.com/bluenviron/mediamtx/internal/retention"
	"github.com/bluenviron/mediamtx/internal/store"
)

// A camera added after boot has no entry in the adapter's boot-time
// defaults; the synthesized path must inherit real per-path defaults
// (not a zero-value conf.Path, whose empty RTSPUDPSourcePortRange
// panics the RTSP dialer).
func TestCameraSpecToConfPathNilBaseUsesTemplate(t *testing.T) {
	var tmpl conf.Path
	tmpl.SetDefaults()

	p := cameraSpecToConfPath(cameras.CameraPathSpec{
		Name:      "post_boot_cam",
		SourceURL: "rtsp://u:p@192.0.2.1:554/stream",
	}, nil, &tmpl)

	require.Equal(t, "post_boot_cam", p.Name)
	require.Equal(t, "rtsp://u:p@192.0.2.1:554/stream", p.Source)
	require.Len(t, p.RTSPUDPSourcePortRange, 2)
}

// An operator-supplied base path must keep taking precedence over the
// template so customized recording fields survive credential rotations.
func TestCameraSpecToConfPathBasePreserved(t *testing.T) {
	var tmpl conf.Path
	tmpl.SetDefaults()

	base := &conf.Path{RecordPath: "/custom/%path/%s"}
	base.SetDefaults()
	base.RecordPath = "/custom/%path/%s"

	p := cameraSpecToConfPath(cameras.CameraPathSpec{
		Name:      "cam1",
		SourceURL: "rtsp://u:p@192.0.2.1:554/stream",
	}, base, &tmpl)

	require.Equal(t, "/custom/%path/%s", p.RecordPath)
	require.Equal(t, "rtsp://u:p@192.0.2.1:554/stream", p.Source)
}

// A NoRecord spec (the "<name>_sub" grid stream, Phase A B7) must never
// record, even when the base/template has recording on.
func TestCameraSpecToConfPathNoRecord(t *testing.T) {
	var tmpl conf.Path
	tmpl.SetDefaults()
	tmpl.Record = true

	p := cameraSpecToConfPath(cameras.CameraPathSpec{
		Name:      "cam1_sub",
		SourceURL: "rtsp://u:p@192.0.2.1:554/sub",
		NoRecord:  true,
	}, nil, &tmpl)

	require.False(t, p.Record)
	require.Equal(t, "rtsp://u:p@192.0.2.1:554/sub", p.Source)
}

// A publish-type camera has no source URL; the spec must keep the
// base/template Source ("publisher") instead of overwriting it with ""
// — an empty Source routes into the static-source handler and panics
// the path goroutine (crashes the whole recorder on camera POST).
func TestCameraSpecToConfPathEmptySourceKeepsPublisher(t *testing.T) {
	var tmpl conf.Path
	tmpl.SetDefaults()

	p := cameraSpecToConfPath(cameras.CameraPathSpec{
		Name:      "pushcam",
		SourceURL: "",
	}, nil, &tmpl)

	require.Equal(t, "publisher", p.Source)
}

// RefreshDefaults must fold paths created after boot (e.g. via
// POST /v1/cameras + APIConfigSet) into the adapter, so a subsequent
// credential rotation merges against the real path conf instead of a
// nil base.
func TestPathManagerAdapterRefreshDefaults(t *testing.T) {
	bootPath := &conf.Path{}
	bootPath.SetDefaults()
	bootPath.Name = "boot_cam"

	a := newPathManagerAdapter(nil, map[string]*conf.Path{"boot_cam": bootPath}, nil)

	newPath := &conf.Path{}
	newPath.SetDefaults()
	newPath.Name = "post_boot_cam"
	newPath.RecordPath = "/from/api/%path/%s"

	c := &conf.Conf{Paths: map[string]*conf.Path{
		"boot_cam":      bootPath,
		"post_boot_cam": newPath,
	}}
	c.PathDefaults.SetDefaults()

	a.RefreshDefaults(c)

	base, tmpl := a.baseFor("post_boot_cam")
	require.NotNil(t, base)
	require.Equal(t, "/from/api/%path/%s", base.RecordPath)
	require.NotNil(t, tmpl)
	require.Len(t, tmpl.RTSPUDPSourcePortRange, 2)
}

func openTierWiringStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "recorder.db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	return st
}

// The switch is on only for exactly "true".
func TestTierWiringKeepInteresting(t *testing.T) {
	ctx := context.Background()
	st := openTierWiringStore(t)
	on := keepInteresting(st)

	// The migration seeds the key as off; with no key it is off too.
	require.False(t, on(ctx), "as seeded")
	require.NoError(t, st.WithTx(ctx, func(tx *sql.Tx) error {
		_, err := tx.Exec(`DELETE FROM system_settings WHERE key = ?`, settingKeepInteresting)
		return err
	}))
	require.False(t, on(ctx), "missing key")

	for _, v := range []string{"false", "yes", "1", "TRUE", "True", "", " true", "on"} {
		require.NoError(t, st.SystemSettings.Upsert(ctx, settingKeepInteresting, v, ""))
		require.False(t, on(ctx), "value %q", v)
	}
	require.NoError(t, st.SystemSettings.Upsert(ctx, settingKeepInteresting, "true", ""))
	require.True(t, on(ctx))

	// A database that cannot be read is off.
	require.NoError(t, st.Close())
	require.False(t, on(ctx), "closed database")
	require.False(t, keepInteresting(nil)(ctx), "no store")
}

type tierWiringAudit struct {
	action, kind, id string
	attrs            map[string]string
}

// tierWiringSegment writes a one-hour segment of camera "front" that
// ended age ago, with a final record of the given class.
func tierWiringSegment(
	t *testing.T, st *store.Store, dir string, age time.Duration, class store.FootageClass,
) string {
	t.Helper()
	start := time.Now().Add(-age - time.Hour).Truncate(time.Second)
	p := filepath.Join(dir, "front", start.Format("2006-01-02_15-04-05")+"-000000.mp4")
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, make([]byte, 2048), 0o644))
	require.NoError(t, st.Footage.Upsert(context.Background(), &store.FootageSegment{
		CameraID: "id-front", Path: p, StartedAt: start, EndedAt: start.Add(time.Hour),
		Final: true, WatchedPct: 100, Class: class,
	}, false))
	return p
}

func TestTierWiringSweeperReportsAndAudits(t *testing.T) {
	ctx := context.Background()
	st := openTierWiringStore(t)
	dir := filepath.Join(t.TempDir(), "recordings")
	confs := map[string]*conf.Path{"front": {
		Name:         "front",
		RecordPath:   filepath.Join(dir, "%path/%Y-%m-%d_%H-%M-%S-%f"),
		RecordFormat: conf.RecordFormatFMP4,
	}}
	require.NoError(t, st.Cameras.Insert(ctx, &store.Camera{
		ID: "id-front", Name: "front", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/front", Enabled: true,
	}))
	// The default policy keeps 14 days: quiet footage 3.5, motion 7.
	quiet := tierWiringSegment(t, st, dir, 5*24*time.Hour, store.FootageQuiet)
	motion := tierWiringSegment(t, st, dir, 8*24*time.Hour, store.FootageMotion)
	kept := tierWiringSegment(t, st, dir, 9*24*time.Hour, store.FootageInteresting)

	held := map[string]bool{quiet: true, motion: true}
	prev := recordcleaner.SegmentPinPredicate
	recordcleaner.SegmentPinPredicate = func(p string) bool { return held[p] }
	t.Cleanup(func() { recordcleaner.SegmentPinPredicate = prev })

	var audits []tierWiringAudit
	sw := newTierSweeper(st, func() map[string]*conf.Path { return confs },
		func(action, kind, id string, attrs map[string]string) {
			audits = append(audits, tierWiringAudit{action, kind, id, attrs})
		}, nil)
	require.NotNil(t, sw.Pinned, "the tier pass must ask for holds")
	require.NotNil(t, sw.Enabled)
	require.NotNil(t, sw.Report)
	require.NotNil(t, sw.Cameras)
	require.NotNil(t, sw.Policies)
	require.NotNil(t, sw.Footage)
	require.NotNil(t, sw.PathConfs)
	require.Equal(t, "tiers", sw.Name())

	lastRun := func() string {
		all, err := st.SystemSettings.GetAll(ctx)
		require.NoError(t, err)
		return all["retention_tiers_last_run_at"]
	}

	// Switch off (as seeded): nothing happens.
	require.NoError(t, sw.Sweep(ctx))
	require.FileExists(t, quiet)
	require.FileExists(t, motion)
	require.Empty(t, audits)
	require.Empty(t, lastRun())

	// Switch on, but a clip or a case holds both: nothing happens.
	require.NoError(t, st.SystemSettings.Upsert(ctx, settingKeepInteresting, "true", ""))
	require.NoError(t, sw.Sweep(ctx))
	require.FileExists(t, quiet)
	require.FileExists(t, motion)
	require.Empty(t, audits)
	require.Empty(t, lastRun())

	// Released: both go, the interesting one stays.
	held = map[string]bool{}
	before := time.Now().UTC().Truncate(time.Second)
	require.NoError(t, sw.Sweep(ctx))
	require.NoFileExists(t, quiet)
	require.NoFileExists(t, motion)
	require.FileExists(t, kept)

	all, err := st.SystemSettings.GetAll(ctx)
	require.NoError(t, err)
	at, err := time.Parse(time.RFC3339, all["retention_tiers_last_run_at"])
	require.NoError(t, err)
	require.False(t, at.Before(before), "last run %s is before the pass at %s", at, before)
	require.Equal(t, "2", all["retention_tiers_last_removed_segments"])
	require.Equal(t, strconv.Itoa(2*2048), all["retention_tiers_last_freed_bytes"])

	require.Len(t, audits, 1)
	require.Equal(t, "storage.tier_cleanup", audits[0].action)
	require.Equal(t, "system", audits[0].kind)
	require.Equal(t, "", audits[0].id)
	require.Equal(t, map[string]string{
		"quiet_removed":  "1",
		"motion_removed": "1",
		"bytes_freed":    strconv.Itoa(2 * 2048),
	}, audits[0].attrs)

	// A pass that removes nothing writes nothing more.
	require.NoError(t, sw.Sweep(ctx))
	require.Len(t, audits, 1)
	require.FileExists(t, kept)
}

// The disk-full cleanup is told which footage to take first only
// while the switch is on, and only footage that ended a day ago.
func TestTierWiringPressureRanks(t *testing.T) {
	ctx := context.Background()
	st := openTierWiringStore(t)
	dir := filepath.Join(t.TempDir(), "recordings")
	require.NoError(t, st.Cameras.Insert(ctx, &store.Camera{
		ID: "id-front", Name: "front", SourceType: "rtsp", SourceURL: "rtsp://192.0.2.1/front", Enabled: true,
	}))
	quiet := tierWiringSegment(t, st, dir, 30*time.Hour, store.FootageQuiet)
	motion := tierWiringSegment(t, st, dir, 40*time.Hour, store.FootageMotion)
	tierWiringSegment(t, st, dir, 50*time.Hour, store.FootageInteresting)
	tierWiringSegment(t, st, dir, 60*time.Hour, store.FootageUnknown)
	tierWiringSegment(t, st, dir, retention.TierFloor-2*time.Hour, store.FootageQuiet) // too young

	ranks := pressureTiers(st)
	require.Nil(t, ranks(ctx), "switch off")

	require.NoError(t, st.SystemSettings.Upsert(ctx, settingKeepInteresting, "true", ""))
	require.Equal(t, map[string]int{quiet: 0, motion: 1}, ranks(ctx))

	require.NoError(t, st.SystemSettings.Upsert(ctx, settingKeepInteresting, "false", ""))
	require.Nil(t, ranks(ctx), "switched off again")

	require.NoError(t, st.Close())
	require.Nil(t, ranks(ctx), "closed database")
}
