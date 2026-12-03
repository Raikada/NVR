// Package modellibtest gives tests the real files of the model library
// from a cache shared by the whole repository.
//
// It is the only code in the repository that may reach the internet
// from a test, and only when RAIKADA_TEST_DOWNLOAD=1.
package modellibtest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/modellib"
)

const (
	// EnvAssets names the cache folder; unset, it is
	// <module root>/.cache/ai-test-assets.
	EnvAssets = "RAIKADA_AI_TEST_ASSETS"
	// EnvDownload, set to 1, lets Need and File download what the
	// cache lacks.
	EnvDownload = "RAIKADA_TEST_DOWNLOAD"

	downloadLimit = 30 * time.Minute
)

// cacheDir returns the shared test cache.
func cacheDir(t testing.TB) string {
	t.Helper()
	if dir := os.Getenv(EnvAssets); dir != "" {
		return dir
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("modellibtest: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, ".cache", "ai-test-assets")
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("modellibtest: no go.mod above the test's folder; set %s", EnvAssets)
		}
		dir = parent
	}
}

// cacheMu is the lock between the tests of one process; the lock file
// is the lock between processes.
var cacheMu sync.Mutex

// lockCache takes the cache for the caller alone until the function it
// returns is called.
//
// Opening a library empties the cache's temporary folder, and that is
// where a download in progress lives. Several test programs share the
// cache (go test runs packages side by side unless told -p 1), so
// opening and downloading each happen under this lock: nobody opens
// the cache while somebody else downloads into it.
func lockCache(t testing.TB) func() {
	t.Helper()
	dir := cacheDir(t)
	if err := os.MkdirAll(filepath.Dir(dir), 0o750); err != nil {
		t.Fatalf("modellibtest: %v", err)
	}
	cacheMu.Lock()
	unlock, err := lockFile(dir + ".lock")
	if err != nil {
		cacheMu.Unlock()
		t.Fatalf("modellibtest: locking the test cache: %v", err)
	}
	return func() {
		unlock()
		cacheMu.Unlock()
	}
}

func open(t testing.TB, catalog []modellib.Entry) *modellib.Library {
	t.Helper()
	defer lockCache(t)()
	lib, err := modellib.New(modellib.Options{
		Dir:       cacheDir(t),
		Catalog:   catalog,
		UserAgent: "raikada-nvr-tests",
		Log:       t.Logf,
	})
	if err != nil {
		t.Fatalf("modellibtest: %v", err)
	}
	t.Cleanup(lib.Close)
	return lib
}

// Library is a library over the shared test cache: $RAIKADA_AI_TEST_ASSETS,
// or <module root>/.cache/ai-test-assets. Use it to look at what is
// installed; download with Need or File, which hold the cache's lock
// while they do.
func Library(t testing.TB) *modellib.Library {
	t.Helper()
	return open(t, nil)
}

// skipUnsupported skips the test on a machine the catalog has no builds
// for, before anything is written to the cache.
func skipUnsupported(t testing.TB) {
	t.Helper()
	if !modellib.Supported() {
		t.Skipf("the model library has no build for this machine (%s)", modellib.Platform())
	}
}

// need returns the installed folder of id, downloading it only when
// that is allowed and skipping the test otherwise.
func need(t testing.TB, lib *modellib.Library, id string) string {
	t.Helper()
	defer lockCache(t)()
	if dir, ok := lib.Path(id); ok {
		return dir
	}
	if m, ok := lib.Get(id); !ok || !m.Supported {
		t.Skipf("the model library has no build of %q for this machine (%s)", id, modellib.Platform())
	}
	if os.Getenv(EnvDownload) != "1" {
		t.Skipf("%q is not in the test cache (%s); run once with %s=1 to download it",
			id, cacheDir(t), EnvDownload)
	}
	ctx, cancel := context.WithTimeout(context.Background(), downloadLimit)
	defer cancel()
	dir, err := lib.Ensure(ctx, id, modellib.Actor{Kind: defs.AuditActorKindSystem, ID: "test"})
	if err != nil {
		t.Fatalf("modellibtest: downloading %q: %v", id, err)
	}
	return dir
}

// Need returns the installed folder of each id, in order. A missing one
// is downloaded only when RAIKADA_TEST_DOWNLOAD=1; otherwise the test
// is skipped with a message that names that variable. It also skips
// when the catalog has no build for the machine the test runs on.
func Need(t testing.TB, ids ...string) []string {
	t.Helper()
	skipUnsupported(t)
	lib := Library(t)
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, need(t, lib, id))
	}
	return out
}

// File does the same for one extra file that is not in the catalog. It
// returns the file's path.
func File(t testing.TB, name, url, sha256 string, size int64) string {
	t.Helper()
	skipUnsupported(t)
	if name == "" || strings.ContainsAny(name, `/\`) {
		t.Fatalf("modellibtest: %q is not a plain file name", name)
	}
	if len(sha256) < 12 {
		t.Fatalf("modellibtest: %q needs its SHA-256", name)
	}
	id := "file-" + strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			return r
		}
		return '_'
	}, name)
	lib := open(t, []modellib.Entry{{
		ID:      id,
		Kind:    defs.ModelKindDetector,
		Name:    name,
		Version: sha256[:12],
		Source:  url,
		Files: map[string]modellib.File{
			modellib.PlatformAny: {URL: url, SHA256: sha256, Size: size, Unpack: modellib.UnpackNone, As: name},
		},
	}})
	return filepath.Join(need(t, lib, id), name)
}
