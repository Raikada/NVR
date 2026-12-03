package modellibtest

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/modellib"
)

// An empty cache and no leave to download: the test that needs a model
// is skipped, and nothing is fetched.
func TestNeedSkipsWithoutLeaveToDownload(t *testing.T) {
	t.Setenv(EnvAssets, filepath.Join(t.TempDir(), "cache"))
	t.Setenv(EnvDownload, "")
	reached := false
	t.Run("needs a model", func(t *testing.T) {
		Need(t, modellib.IDDetector)
		reached = true
	})
	require.False(t, reached, "Need went on without the model")

	t.Run("needs a file", func(t *testing.T) {
		File(t, "picture.jpg", "http://127.0.0.1:1/picture.jpg",
			"23138717208f27df044467fe56d660887e25072490f1ba0c80871860de836cc0", 139197)
		reached = true
	})
	require.False(t, reached, "File went on without the file")
}

// With leave to download, File fetches once into the cache and finds
// it there afterwards. The "internet" here is a local test server.
func TestFileDownloadsOnceIntoTheCache(t *testing.T) {
	if !modellib.Supported() {
		t.Skipf("the helpers skip on this machine (%s)", modellib.Platform())
	}
	body := []byte("a picture, more or less")
	sum := sha256.Sum256(body)
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write(body)
	}))
	defer srv.Close()

	cache := filepath.Join(t.TempDir(), "cache")
	t.Setenv(EnvAssets, cache)
	t.Setenv(EnvDownload, "1")
	path := File(t, "picture.jpg", srv.URL+"/picture.jpg", hex.EncodeToString(sum[:]), int64(len(body)))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, body, got)
	require.Equal(t, "picture.jpg", filepath.Base(path))

	t.Setenv(EnvDownload, "")
	again := File(t, "picture.jpg", srv.URL+"/picture.jpg", hex.EncodeToString(sum[:]), int64(len(body)))
	require.Equal(t, path, again)
	require.Equal(t, int32(1), hits.Load())

	// The catalog's own models are still not there, and are not
	// fetched without leave.
	reached := false
	t.Run("needs a model", func(t *testing.T) {
		Need(t, modellib.IDVoice)
		reached = true
	})
	require.False(t, reached)
}
