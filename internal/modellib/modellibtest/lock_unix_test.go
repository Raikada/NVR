//go:build unix

package modellibtest

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// While another test program downloads into the cache it holds the
// cache's lock, and opening the cache waits instead of emptying the
// temporary folder under it.
func TestOpeningWaitsForADownloadInProgress(t *testing.T) {
	cache := filepath.Join(t.TempDir(), "cache")
	t.Setenv(EnvAssets, cache)

	// The other program: it holds the lock and has a download half
	// written.
	unlock, err := lockFile(cache + ".lock")
	require.NoError(t, err)
	half := filepath.Join(cache, ".tmp", "voice-123", "download")
	require.NoError(t, os.MkdirAll(filepath.Dir(half), 0o750))
	require.NoError(t, os.WriteFile(half, []byte("half"), 0o640))

	opened := make(chan struct{})
	go func() {
		defer close(opened)
		Library(t)
	}()
	select {
	case <-opened:
		unlock()
		t.Fatal("the cache was opened while another program held it")
	case <-time.After(300 * time.Millisecond):
	}
	require.FileExists(t, half, "the download in progress was removed")

	unlock()
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the cache was not opened after the lock was given back")
	}
}
