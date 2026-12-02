package playback

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/conf"
)

// A camera that has never recorded has no per-path directory yet;
// coverage must report "no footage", not a 500 (Phase A live-verify
// finding).
func TestCoverageMissingDirIsEmpty(t *testing.T) {
	pathConf := &conf.Path{
		RecordPath:   filepath.Join(t.TempDir(), "nonexistent", "%path", "%Y-%m-%d_%H-%M-%S-%f"),
		RecordFormat: conf.RecordFormatFMP4,
	}
	entries, err := Coverage(pathConf, "nevercam", time.Time{}, time.Time{})
	require.NoError(t, err)
	require.Empty(t, entries)
}

// A crash or power loss can leave a zero-byte segment behind. It must
// be skipped, not turn the whole window into an error — the console
// shows "no recording" everywhere when coverage fails (found live:
// one empty file per camera hid seven days of footage).
func TestCoverageSkipsUnreadableSegment(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "mypath"), 0o755))

	writeSegment1(t, filepath.Join(dir, "mypath", "2008-11-07_11-22-00-500000.mp4"))
	require.NoError(t, os.WriteFile(
		filepath.Join(dir, "mypath", "2008-11-07_11-30-00-000000.mp4"), nil, 0o644))
	writeSegment1(t, filepath.Join(dir, "mypath", "2008-11-07_11-40-00-500000.mp4"))

	pathConf := &conf.Path{
		RecordPath:   filepath.Join(dir, "%path", "%Y-%m-%d_%H-%M-%S-%f"),
		RecordFormat: conf.RecordFormatFMP4,
	}
	entries, err := Coverage(pathConf, "mypath", time.Time{}, time.Time{})
	require.NoError(t, err)
	require.Len(t, entries, 2)
}
