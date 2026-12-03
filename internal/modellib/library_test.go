package modellib

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/defs"
)

const testPlatform = "linux/amd64"

var testActor = Actor{Kind: defs.AuditActorKindLocalUser, ID: "user-1", SourceIP: "192.0.2.7"}

func sumOf(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	require.NoError(t, err)
	return b
}

// wheel builds a zip shaped like a Python wheel: the wanted library
// among other members.
func wheel(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	add := func(name, body string, mode os.FileMode) {
		hdr := &zip.FileHeader{Name: name, Method: zip.Deflate}
		hdr.SetMode(mode)
		w, err := zw.CreateHeader(hdr)
		require.NoError(t, err)
		_, err = w.Write([]byte(body))
		require.NoError(t, err)
	}
	add("onnxruntime/__init__.py", "print('no')\n", 0o644)
	add("onnxruntime/capi/libonnxruntime.so.1.31.0", "runtime library bytes", 0o755)
	add("onnxruntime/capi/other.so", "other", 0o755)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

// served is a test server that hands out fixed bodies and counts
// requests.
type served struct {
	*httptest.Server
	mu     sync.Mutex
	bodies map[string][]byte
	hits   map[string]int
	agents []string
}

func serve(t *testing.T) *served {
	t.Helper()
	s := &served{bodies: map[string][]byte{}, hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		body, ok := s.bodies[r.URL.Path]
		s.hits[r.URL.Path]++
		s.agents = append(s.agents, r.Header.Get("User-Agent"))
		s.mu.Unlock()
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *served) put(path string, body []byte) string {
	s.mu.Lock()
	s.bodies[path] = body
	s.mu.Unlock()
	return s.URL + path
}

func (s *served) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func entry(id string, f File) Entry {
	return Entry{
		ID: id, Kind: defs.ModelKindRuntime, Name: "Test " + id, Summary: "A test entry.",
		Version: "1.0", Source: "https://example.test/" + id, License: "MIT",
		Files: map[string]File{PlatformAny: f},
	}
}

func bodyFile(url string, body []byte, f File) File {
	f.URL, f.SHA256, f.Size = url, sumOf(body), int64(len(body))
	return f
}

func newLib(t *testing.T, catalog ...Entry) *Library {
	t.Helper()
	return newLibIn(t, filepath.Join(t.TempDir(), "models"), catalog...)
}

func newLibIn(t *testing.T, dir string, catalog ...Entry) *Library {
	t.Helper()
	l, err := New(Options{Dir: dir, Catalog: catalog, Platform: testPlatform, Log: t.Logf})
	require.NoError(t, err)
	t.Cleanup(l.Close)
	return l
}

func ensure(t *testing.T, l *Library, id string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	return l.Ensure(ctx, id, testActor)
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	require.NoError(t, err)
	var out []string
	for _, e := range entries {
		out = append(out, e.Name())
	}
	return out
}

// requireNothingLeft checks that a failed install left nothing behind.
func requireNothingLeft(t *testing.T, l *Library, id string) {
	t.Helper()
	require.Empty(t, names(t, l.tmp), "the temporary folder is not empty")
	_, err := os.Lstat(filepath.Join(l.dir, id))
	require.ErrorIs(t, err, os.ErrNotExist, "something was left under %s/", id)
	_, ok := l.Path(id)
	require.False(t, ok)
}

func mode(t *testing.T, path string) os.FileMode {
	t.Helper()
	st, err := os.Lstat(path)
	require.NoError(t, err)
	return st.Mode().Perm()
}

func TestInstallPlainFile(t *testing.T) {
	srv := serve(t)
	body := []byte("the model's bytes")
	l := newLib(t, entry("plain", bodyFile(srv.put("/model.onnx", body), body, File{As: "model.onnx"})))

	m, ok := l.Get("plain")
	require.True(t, ok)
	require.Equal(t, defs.ModelStateAvailable, m.State)
	require.True(t, m.Supported)
	require.Equal(t, int64(len(body)), m.SizeBytes)
	require.Equal(t, sumOf(body), m.SHA256)
	require.NotNil(t, m.UsedBy)
	_, ok = l.Path("plain")
	require.False(t, ok)

	dir, err := ensure(t, l, "plain")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(l.dir, "plain", "1.0"), dir)
	require.True(t, filepath.IsAbs(dir))
	got, err := os.ReadFile(DetectorModel(dir))
	require.NoError(t, err)
	require.Equal(t, body, got)
	require.Equal(t, os.FileMode(0o640), mode(t, DetectorModel(dir)))
	require.Equal(t, os.FileMode(0o750), mode(t, dir))
	require.Equal(t, os.FileMode(0o750), mode(t, l.dir))

	var man map[string]any
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &man))
	require.Equal(t, "plain", man["id"])
	require.Equal(t, "1.0", man["version"])
	require.Equal(t, sumOf(body), man["sha256"])
	require.Equal(t, "any", man["platform"])
	require.Contains(t, man, "installed_at")
	require.EqualValues(t, 1, man["files"])
	require.EqualValues(t, len(body), man["bytes"])

	m, _ = l.Get("plain")
	require.Equal(t, defs.ModelStateInstalled, m.State)
	require.NotNil(t, m.InstalledAt)
	require.Zero(t, m.DoneBytes)
	p, ok := l.Path("plain")
	require.True(t, ok)
	require.Equal(t, dir, p)
	require.Empty(t, names(t, l.tmp))
	require.Equal(t, []string{"raikada-nvr"}, srv.agents)

	// Installed: nothing is fetched again.
	m, err = l.Install("plain", testActor)
	require.NoError(t, err)
	require.Equal(t, defs.ModelStateInstalled, m.State)
	_, err = ensure(t, l, "plain")
	require.NoError(t, err)
	require.Equal(t, 1, srv.count("/model.onnx"))
}

func TestInstallZipTakesOneMember(t *testing.T) {
	srv := serve(t)
	body := wheel(t)
	l := newLib(t, entry("rt", bodyFile(srv.put("/rt.whl", body), body, File{
		Unpack: UnpackZip, Member: "onnxruntime/capi/libonnxruntime.so.1.31.0", As: "libonnxruntime.so",
	})))
	dir, err := ensure(t, l, "rt")
	require.NoError(t, err)
	got, err := os.ReadFile(RuntimeLib(dir))
	require.NoError(t, err)
	require.Equal(t, "runtime library bytes", string(got))
	require.Equal(t, os.FileMode(0o750), mode(t, RuntimeLib(dir)), "the archive marks it executable")
	require.ElementsMatch(t, []string{"libonnxruntime.so", "manifest.json"}, names(t, dir))
}

func TestInstallZipWithoutTheMemberFails(t *testing.T) {
	srv := serve(t)
	body := wheel(t)
	l := newLib(t, entry("rt", bodyFile(srv.put("/rt.whl", body), body, File{
		Unpack: UnpackZip, Member: "onnxruntime/capi/libonnxruntime.so.9", As: "libonnxruntime.so",
	})))
	_, err := ensure(t, l, "rt")
	require.ErrorContains(t, err, "missing from the archive")
	requireNothingLeft(t, l, "rt")
}

func TestInstallTarStripAndKeep(t *testing.T) {
	srv := serve(t)
	body := fixture(t, "good.tar.bz2")
	l := newLib(t, entry("engine", bodyFile(srv.put("/e.tar.bz2", body), body, File{
		Unpack: UnpackTarBz2, Strip: 1, Keep: []string{"bin/tool", "lib/"},
	})))
	dir, err := ensure(t, l, "engine")
	require.NoError(t, err)

	require.ElementsMatch(t, []string{"bin", "lib", "manifest.json"}, names(t, dir))
	require.Equal(t, []string{"tool"}, names(t, filepath.Join(dir, "bin")), "only the kept program")
	require.ElementsMatch(t, []string{"libx.so", "libx.so.1"}, names(t, filepath.Join(dir, "lib")))

	require.Equal(t, os.FileMode(0o750), mode(t, filepath.Join(dir, "bin", "tool")), "exec bit kept")
	require.Equal(t, os.FileMode(0o640), mode(t, filepath.Join(dir, "lib", "libx.so.1")))
	require.Equal(t, os.FileMode(0o750), mode(t, filepath.Join(dir, "lib")))

	target, err := os.Readlink(filepath.Join(dir, "lib", "libx.so"))
	require.NoError(t, err, "a link inside the folder is kept")
	require.Equal(t, "libx.so.1", target)
	got, err := os.ReadFile(filepath.Join(dir, "lib", "libx.so"))
	require.NoError(t, err)
	require.Equal(t, "library bytes", string(got))
}

func TestInstallTarKeepAll(t *testing.T) {
	srv := serve(t)
	body := fixture(t, "voice.tar.bz2")
	l := newLib(t, entry("voice", bodyFile(srv.put("/v.tar.bz2", body), body, File{Unpack: UnpackTarBz2, Strip: 1})))
	dir, err := ensure(t, l, "voice")
	require.NoError(t, err)
	model, tokens, data, err := VoiceFiles(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "en_US-ryan-medium.onnx"), model)
	require.Equal(t, filepath.Join(dir, "tokens.txt"), tokens)
	require.Equal(t, filepath.Join(dir, "espeak-ng-data"), data)
	require.FileExists(t, filepath.Join(data, "phontab"))
}

// gate is a handler that sends the first part of a body, waits to be
// released, then sends the rest.
type gate struct {
	body    []byte
	first   int
	release chan struct{}
	hits    atomic.Int32
	once    sync.Once
}

func newGate(body []byte, first int) *gate {
	return &gate{body: body, first: first, release: make(chan struct{})}
}

func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	g.hits.Add(1)
	w.Header().Set("Content-Length", strconv.Itoa(len(g.body)))
	_, _ = w.Write(g.body[:g.first])
	w.(http.Flusher).Flush()
	select {
	case <-g.release:
	case <-r.Context().Done():
		return
	}
	_, _ = w.Write(g.body[g.first:])
}

func gated(t *testing.T, body []byte, first int) (*gate, string) {
	t.Helper()
	g := newGate(body, first)
	srv := httptest.NewServer(g)
	t.Cleanup(srv.Close)
	t.Cleanup(g.open)
	return g, srv.URL + "/file"
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProgressMovesAndEnds(t *testing.T) {
	body := bytes.Repeat([]byte("0123456789"), 5000)
	g, url := gated(t, body, 20000)
	l := newLib(t, entry("slow", bodyFile(url, body, File{As: "f.bin"})))

	done, total, installing := l.Progress("slow")
	require.False(t, installing)
	require.Zero(t, done+total)

	m, err := l.Install("slow", testActor)
	require.NoError(t, err)
	require.Equal(t, defs.ModelStateInstalling, m.State)
	require.Equal(t, int64(len(body)), m.TotalBytes)

	waitFor(t, "the first part of the download", func() bool {
		d, _, _ := l.Progress("slow")
		return d == 20000
	})
	done, total, installing = l.Progress("slow")
	require.True(t, installing)
	require.Equal(t, int64(20000), done)
	require.Equal(t, int64(len(body)), total)
	m, _ = l.Get("slow")
	require.Equal(t, defs.ModelStateInstalling, m.State)
	require.Equal(t, int64(20000), m.DoneBytes)
	_, ok := l.Path("slow")
	require.False(t, ok, "not installed while it downloads")

	g.open()
	_, err = ensure(t, l, "slow")
	require.NoError(t, err)
	_, _, installing = l.Progress("slow")
	require.False(t, installing)
	m, _ = l.Get("slow")
	require.Equal(t, defs.ModelStateInstalled, m.State)
	require.Zero(t, m.DoneBytes)
	require.Zero(t, m.TotalBytes)
}

func TestSecondCallerJoinsTheRunningInstall(t *testing.T) {
	body := []byte("shared download")
	g, url := gated(t, body, 5)
	l := newLib(t, entry("one", bodyFile(url, body, File{As: "f.bin"})))
	var audits atomic.Int32
	l.SetAudit(func(AuditEvent) { audits.Add(1) })

	_, err := l.Install("one", testActor)
	require.NoError(t, err)
	m, err := l.Install("one", Actor{ID: "someone-else"})
	require.NoError(t, err)
	require.Equal(t, defs.ModelStateInstalling, m.State)

	var wg sync.WaitGroup
	dirs := make([]string, 3)
	errs := make([]error, 3)
	for i := range dirs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dirs[i], errs[i] = l.Ensure(context.Background(), "one", testActor)
		}()
	}
	waitFor(t, "the download to start", func() bool { return g.hits.Load() == 1 })
	g.open()
	wg.Wait()
	for i := range dirs {
		require.NoError(t, errs[i])
		require.Equal(t, dirs[0], dirs[i])
	}
	require.Equal(t, int32(1), g.hits.Load(), "one download for all callers")
	require.Equal(t, int32(1), audits.Load())
}

func TestWrongChecksum(t *testing.T) {
	srv := serve(t)
	body := []byte("what the server really sends")
	f := bodyFile(srv.put("/f", body), body, File{As: "f.bin"})
	f.SHA256 = sumOf([]byte("what the catalog expects!!!!"))
	l := newLib(t, entry("bad", f))

	_, err := ensure(t, l, "bad")
	require.ErrorIs(t, err, ErrChecksum)
	u, _ := url.Parse(srv.URL)
	require.Contains(t, err.Error(), u.Host, "the message names the host")
	require.Contains(t, err.Error(), "nothing was installed")
	requireNothingLeft(t, l, "bad")

	m, _ := l.Get("bad")
	require.Equal(t, defs.ModelStateFailed, m.State)
	require.Equal(t, err.Error(), m.Error)
	require.Nil(t, m.InstalledAt)
}

func TestChecksumIsCheckedBeforeUnpacking(t *testing.T) {
	srv := serve(t)
	// A harmful archive with the wrong checksum must fail on the
	// checksum: it is never opened.
	body := fixture(t, "dotdot.tar.bz2")
	f := bodyFile(srv.put("/f", body), body, File{Unpack: UnpackTarBz2})
	f.SHA256 = strings.Repeat("0", 64)
	l := newLib(t, entry("bad", f))
	_, err := ensure(t, l, "bad")
	require.ErrorIs(t, err, ErrChecksum)
	require.NotContains(t, err.Error(), "unpacked")
	requireNothingLeft(t, l, "bad")
}

func TestDownloadFailures(t *testing.T) {
	body := bytes.Repeat([]byte("x"), 4096)
	for _, tc := range []struct {
		name    string
		handler http.HandlerFunc
		want    string
	}{
		{
			name: "status 404",
			handler: func(w http.ResponseWriter, r *http.Request) {
				http.NotFound(w, r)
			},
			want: "the server answered 404",
		},
		{
			name: "content length differs",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "4000")
				_, _ = w.Write(body[:4000])
			},
			want: "is 4000 bytes, not the 4096 expected",
		},
		{
			name: "short body without a length",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.(http.Flusher).Flush()
				_, _ = w.Write(body[:1000])
			},
			want: "it ended after 1000 of 4096 bytes",
		},
		{
			name: "long body without a length",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.(http.Flusher).Flush()
				_, _ = w.Write(body)
				_, _ = w.Write([]byte("more"))
			},
			want: "larger than the 4096 bytes expected",
		},
		{
			name: "connection cut part-way",
			handler: func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Length", "4096")
				_, _ = w.Write(body[:100])
				w.(http.Flusher).Flush()
				conn, _, err := w.(http.Hijacker).Hijack()
				if err == nil {
					conn.Close()
				}
			},
			want: "the download was cut off by",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(tc.handler)
			defer srv.Close()
			l := newLib(t, entry("f", bodyFile(srv.URL+"/f", body, File{As: "f.bin"})))
			_, err := ensure(t, l, "f")
			require.ErrorContains(t, err, tc.want)
			require.NotErrorIs(t, err, ErrChecksum)
			requireNothingLeft(t, l, "f")
			m, _ := l.Get("f")
			require.Equal(t, defs.ModelStateFailed, m.State)
			require.Contains(t, m.Error, tc.want)
		})
	}
}

func TestFailedInstallCanBeTriedAgain(t *testing.T) {
	srv := serve(t)
	body := []byte("arrives on the second try")
	l := newLib(t, entry("f", bodyFile(srv.URL+"/f", body, File{As: "f.bin"})))
	_, err := ensure(t, l, "f")
	require.ErrorContains(t, err, "answered 404")
	m, _ := l.Get("f")
	require.Equal(t, defs.ModelStateFailed, m.State)

	srv.put("/f", body)
	_, err = ensure(t, l, "f")
	require.NoError(t, err)
	m, _ = l.Get("f")
	require.Equal(t, defs.ModelStateInstalled, m.State)
	require.Empty(t, m.Error)
}

func TestStalledServer(t *testing.T) {
	old := stallTimeout
	stallTimeout = 150 * time.Millisecond
	defer func() { stallTimeout = old }()

	body := bytes.Repeat([]byte("y"), 2000)
	_, url := gated(t, body, 500) // sends 500 bytes, then nothing
	l := newLib(t, entry("stall", bodyFile(url, body, File{As: "f.bin"})))
	start := time.Now()
	_, err := ensure(t, l, "stall")
	require.ErrorContains(t, err, "no data arrived for")
	require.Less(t, time.Since(start), 5*time.Second)
	requireNothingLeft(t, l, "stall")
}

func TestStalledBeforeAnyAnswer(t *testing.T) {
	old := stallTimeout
	stallTimeout = 150 * time.Millisecond
	defer func() { stallTimeout = old }()

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer srv.Close()
	body := []byte("never sent")
	l := newLib(t, entry("stall", bodyFile(srv.URL+"/f", body, File{As: "f.bin"})))
	_, err := ensure(t, l, "stall")
	require.ErrorContains(t, err, "no data arrived for")
	requireNothingLeft(t, l, "stall")
}

func TestRedirects(t *testing.T) {
	body := []byte("behind a redirect")
	plain := serve(t)
	plainURL := plain.put("/f", body)

	t.Run("followed", func(t *testing.T) {
		hop := httptest.NewServer(http.RedirectHandler(plainURL, http.StatusFound))
		defer hop.Close()
		l := newLib(t, entry("r", bodyFile(hop.URL+"/start", body, File{As: "f.bin"})))
		_, err := ensure(t, l, "r")
		require.NoError(t, err)
	})

	t.Run("https to http is refused", func(t *testing.T) {
		before := plain.count("/f")
		secure := httptest.NewTLSServer(http.RedirectHandler(plainURL, http.StatusFound))
		defer secure.Close()
		client := newHTTPClient()
		pool := x509.NewCertPool()
		pool.AddCert(secure.Certificate())
		client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: pool}

		l, err := New(Options{
			Dir: filepath.Join(t.TempDir(), "models"), Platform: testPlatform, HTTP: client,
			Catalog: []Entry{entry("r", bodyFile(secure.URL+"/start", body, File{As: "f.bin"}))},
		})
		require.NoError(t, err)
		defer l.Close()
		_, err = ensure(t, l, "r")
		require.ErrorContains(t, err, "redirected from https to an unprotected address")
		require.Equal(t, before, plain.count("/f"), "the unprotected address was never asked")
		requireNothingLeft(t, l, "r")
	})

	t.Run("too many", func(t *testing.T) {
		var loop *httptest.Server
		loop = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, loop.URL+"/again", http.StatusFound)
		}))
		defer loop.Close()
		l := newLib(t, entry("r", bodyFile(loop.URL+"/start", body, File{As: "f.bin"})))
		_, err := ensure(t, l, "r")
		require.ErrorContains(t, err, "redirected more than 10 times")
	})
}

func TestErrorsDoNotCarryTheRedirectAddress(t *testing.T) {
	// Hosts redirect to signed addresses; a failure there must not put
	// the signature into a message.
	gone := httptest.NewServer(http.NotFoundHandler())
	goneURL := gone.URL
	gone.Close() // nothing listens there now
	hop := httptest.NewServer(http.RedirectHandler(goneURL+"/f?X-Signature=secret-token", http.StatusFound))
	defer hop.Close()
	body := []byte("x")
	l := newLib(t, entry("r", bodyFile(hop.URL+"/start", body, File{As: "f.bin"})))
	var logged []string
	var mu sync.Mutex
	l.log = func(format string, args ...any) {
		mu.Lock()
		logged = append(logged, format)
		for _, a := range args {
			if e, ok := a.(error); ok {
				logged = append(logged, e.Error())
			}
		}
		mu.Unlock()
	}
	_, err := ensure(t, l, "r")
	require.Error(t, err)
	require.NotContains(t, err.Error(), "secret-token")
	m, _ := l.Get("r")
	require.NotContains(t, m.Error, "secret-token")
	mu.Lock()
	require.NotContains(t, strings.Join(logged, "\n"), "secret-token")
	mu.Unlock()
}

func TestArchiveRefusals(t *testing.T) {
	oldMembers, oldBytes := maxMembers, maxUnpacked
	defer func() { maxMembers, maxUnpacked = oldMembers, oldBytes }()

	for _, tc := range []struct {
		fixture string
		want    string
		members int
		bytes   int64
		strip   int
		keep    []string
	}{
		{fixture: "dotdot.tar.bz2", want: "a name that leaves its folder", strip: 1},
		{fixture: "absolute.tar.bz2", want: "an absolute name", strip: 1},
		{fixture: "symlink-escape.tar.bz2", want: "a link that leaves its folder", strip: 1},
		{fixture: "symlink-absolute.tar.bz2", want: "a link that leaves its folder", strip: 1},
		{fixture: "symlink-chain.tar.bz2", want: "a link that leaves its folder", strip: 1},
		{fixture: "symlink-chain-missing.tar.bz2", want: "a link that leaves its folder", strip: 1},
		{fixture: "symlink-loop.tar.bz2", want: "a link that cannot be followed", strip: 1},
		{fixture: "through-link.tar.bz2", want: "writes through a link", strip: 1},
		{fixture: "hardlink.tar.bz2", want: "a hard link", strip: 1},
		{fixture: "fifo.tar.bz2", want: "a device or pipe", strip: 1},
		{fixture: "device.tar.bz2", want: "a device or pipe", strip: 1},
		{fixture: "many.tar.bz2", want: "more than 5 members", members: 5, strip: 1},
		{fixture: "big.tar.bz2", want: "more than 1000 bytes", bytes: 1000, strip: 1},
		// The caps count members that are not kept too: skipping one
		// still means reading it.
		{fixture: "big.tar.bz2", want: "more than 1000 bytes", bytes: 1000, strip: 1, keep: []string{"small.txt"}},
		// A bad name is refused even where it would not be kept.
		{fixture: "dotdot.tar.bz2", want: "a name that leaves its folder", strip: 1, keep: []string{"ok.txt"}},
		// The link's target is judged from where the link ends up
		// after stripping.
		{fixture: "symlink-escape.tar.bz2", want: "a link that leaves its folder", strip: 2},
	} {
		t.Run(tc.fixture+" "+tc.want, func(t *testing.T) {
			maxMembers, maxUnpacked = oldMembers, oldBytes
			if tc.members > 0 {
				maxMembers = tc.members
			}
			if tc.bytes > 0 {
				maxUnpacked = tc.bytes
			}
			srv := serve(t)
			body := fixture(t, tc.fixture)
			l := newLib(t, entry("arc", bodyFile(srv.put("/a", body), body, File{
				Unpack: UnpackTarBz2, Strip: tc.strip, Keep: tc.keep,
			})))
			outside := filepath.Dir(l.dir)
			_, err := ensure(t, l, "arc")
			require.ErrorContains(t, err, tc.want)
			require.ErrorContains(t, err, "could not be unpacked")
			requireNothingLeft(t, l, "arc")
			require.Equal(t, []string{"models"}, names(t, outside), "nothing was written beside the library")
			_, statErr := os.Lstat("/tmp/raikada-evil.txt")
			require.ErrorIs(t, statErr, os.ErrNotExist)
			m, _ := l.Get("arc")
			require.Equal(t, defs.ModelStateFailed, m.State)
		})
	}
}

func TestArchiveWithinTheCapsInstalls(t *testing.T) {
	srv := serve(t)
	body := fixture(t, "many.tar.bz2")
	l := newLib(t, entry("arc", bodyFile(srv.put("/a", body), body, File{Unpack: UnpackTarBz2, Strip: 1})))
	dir, err := ensure(t, l, "arc")
	require.NoError(t, err)
	require.Len(t, names(t, dir), 7)
}

func TestNotAnArchive(t *testing.T) {
	srv := serve(t)
	body := []byte("this is neither a zip nor a tar.bz2")
	l := newLib(t,
		entry("tar", bodyFile(srv.put("/a", body), body, File{Unpack: UnpackTarBz2})),
		entry("zip", bodyFile(srv.put("/b", body), body, File{Unpack: UnpackZip, Member: "x", As: "x"})),
	)
	_, err := ensure(t, l, "tar")
	require.ErrorContains(t, err, "not a readable tar.bz2 archive")
	requireNothingLeft(t, l, "tar")
	_, err = ensure(t, l, "zip")
	require.ErrorContains(t, err, "not a zip archive")
	requireNothingLeft(t, l, "zip")
}

func TestEnsureContextEndsTheWaitNotTheInstall(t *testing.T) {
	body := []byte("keeps downloading after the caller left")
	g, url := gated(t, body, 10)
	l := newLib(t, entry("bg", bodyFile(url, body, File{As: "f.bin"})))

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := l.Ensure(ctx, "bg", testActor)
		errCh <- err
	}()
	waitFor(t, "the download to start", func() bool {
		d, _, _ := l.Progress("bg")
		return d == 10
	})
	cancel()
	require.ErrorIs(t, <-errCh, context.Canceled)

	_, _, installing := l.Progress("bg")
	require.True(t, installing, "the install is still running")
	g.open()
	dir, err := ensure(t, l, "bg")
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(dir, "f.bin"))
	require.Equal(t, int32(1), g.hits.Load(), "the later Ensure joined the same download")
}

func TestRemove(t *testing.T) {
	srv := serve(t)
	body := []byte("to be removed")
	l := newLib(t, entry("rm", bodyFile(srv.put("/f", body), body, File{As: "f.bin"})))

	require.ErrorIs(t, l.Remove("nope", testActor), ErrUnknown)
	require.NoError(t, l.Remove("rm", testActor), "not installed: nothing to do")

	_, err := ensure(t, l, "rm")
	require.NoError(t, err)
	require.NoError(t, l.Remove("rm", testActor))
	requireNothingLeft(t, l, "rm")
	m, _ := l.Get("rm")
	require.Equal(t, defs.ModelStateAvailable, m.State)

	// And it installs again afterwards.
	_, err = ensure(t, l, "rm")
	require.NoError(t, err)
	require.Equal(t, 2, srv.count("/f"))
}

func TestRemoveWhileInstallingIsBusy(t *testing.T) {
	body := []byte("still on its way")
	g, url := gated(t, body, 4)
	l := newLib(t, entry("busy", bodyFile(url, body, File{As: "f.bin"})))
	_, err := l.Install("busy", testActor)
	require.NoError(t, err)
	require.ErrorIs(t, l.Remove("busy", testActor), ErrBusy)
	g.open()
	_, err = ensure(t, l, "busy")
	require.NoError(t, err, "the refused removal did not disturb the install")
}

func TestUnknownAndUnsupported(t *testing.T) {
	e := entry("arm-only", File{})
	e.Files = map[string]File{"linux/arm64": {URL: "http://127.0.0.1:1/f", SHA256: strings.Repeat("a", 64), Size: 77, As: "f"}}
	l := newLib(t, e)

	_, err := l.Install("nope", testActor)
	require.ErrorIs(t, err, ErrUnknown)
	_, err = l.Ensure(context.Background(), "nope", testActor)
	require.ErrorIs(t, err, ErrUnknown)
	_, ok := l.Get("nope")
	require.False(t, ok)
	_, ok = l.Entry("nope")
	require.False(t, ok)
	_, ok = l.Path("nope")
	require.False(t, ok)

	m, err := l.Install("arm-only", testActor)
	require.ErrorIs(t, err, ErrUnsupported)
	require.False(t, m.Supported)
	require.Empty(t, m.SHA256)
	require.Equal(t, defs.ModelStateAvailable, m.State)
	require.Equal(t, int64(77), m.SizeBytes)
	_, err = l.Ensure(context.Background(), "arm-only", testActor)
	require.ErrorIs(t, err, ErrUnsupported)
	_, _, installing := l.Progress("arm-only")
	require.False(t, installing)

	got, ok := l.Entry("arm-only")
	require.True(t, ok)
	require.Equal(t, "arm-only", got.ID)
}

func TestPlatformBuildIsPreferredOverAny(t *testing.T) {
	srv := serve(t)
	mine, other := []byte("the amd64 build"), []byte("the build for anything")
	e := entry("p", File{})
	e.Files = map[string]File{
		testPlatform: bodyFile(srv.put("/amd64", mine), mine, File{As: "f.bin"}),
		PlatformAny:  bodyFile(srv.put("/any", other), other, File{As: "f.bin"}),
	}
	l := newLib(t, e)
	dir, err := ensure(t, l, "p")
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, "f.bin"))
	require.NoError(t, err)
	require.Equal(t, mine, got)
	require.Zero(t, srv.count("/any"))
}

func TestNewClearsTmpAndOldVersions(t *testing.T) {
	srv := serve(t)
	body := []byte("version one")
	dir := filepath.Join(t.TempDir(), "models")
	v1 := entry("m", bodyFile(srv.put("/v1", body), body, File{As: "f.bin"}))
	l := newLibIn(t, dir, v1)
	_, err := ensure(t, l, "m")
	require.NoError(t, err)
	l.Close()

	// Leftovers of a crash, a version the catalog no longer names, and
	// a folder that is not the library's.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, ".tmp", "m-123", "out"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".tmp", "m-123", "download"), []byte("half"), 0o640))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "m", "0.9"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "someone-elses"), 0o750))

	l = newLibIn(t, dir, v1)
	require.Empty(t, names(t, filepath.Join(dir, ".tmp")))
	require.Equal(t, []string{"1.0"}, names(t, filepath.Join(dir, "m")))
	require.DirExists(t, filepath.Join(dir, "someone-elses"), "what the catalog does not name is left alone")
	_, ok := l.Path("m")
	require.True(t, ok, "the current version survives a restart")
	l.Close()

	// The catalog moves on: the old version goes, the new one is not
	// installed yet.
	body2 := []byte("version two")
	v2 := entry("m", bodyFile(srv.put("/v2", body2), body2, File{As: "f.bin"}))
	v2.Version = "2.0"
	l = newLibIn(t, dir, v2)
	_, err = os.Lstat(filepath.Join(dir, "m"))
	require.ErrorIs(t, err, os.ErrNotExist)
	m, _ := l.Get("m")
	require.Equal(t, defs.ModelStateAvailable, m.State)
	_, err = ensure(t, l, "m")
	require.NoError(t, err)
	require.Equal(t, []string{"2.0"}, names(t, filepath.Join(dir, "m")))
}

func TestManifestThatDoesNotMatchIsNotInstalled(t *testing.T) {
	srv := serve(t)
	body := []byte("first bytes")
	dir := filepath.Join(t.TempDir(), "models")
	e := entry("m", bodyFile(srv.put("/f", body), body, File{As: "f.bin"}))
	l := newLibIn(t, dir, e)
	installed, err := ensure(t, l, "m")
	require.NoError(t, err)
	l.Close()

	// Same version, different pinned checksum.
	body2 := []byte("other bytes under the same version")
	e2 := entry("m", bodyFile(srv.put("/f", body2), body2, File{As: "f.bin"}))
	l = newLibIn(t, dir, e2)
	_, ok := l.Path("m")
	require.False(t, ok)
	m, _ := l.Get("m")
	require.Equal(t, defs.ModelStateAvailable, m.State)
	_, err = ensure(t, l, "m")
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(installed, "f.bin"))
	require.NoError(t, err)
	require.Equal(t, body2, got, "the folder was replaced")
	require.Empty(t, names(t, l.tmp))

	// A broken or missing manifest.
	require.NoError(t, os.WriteFile(filepath.Join(installed, "manifest.json"), []byte("{not json"), 0o640))
	_, ok = l.Path("m")
	require.False(t, ok)
	require.NoError(t, os.Remove(filepath.Join(installed, "manifest.json")))
	_, ok = l.Path("m")
	require.False(t, ok)
	m, _ = l.Get("m")
	require.Equal(t, defs.ModelStateAvailable, m.State)
}

func TestAuditHook(t *testing.T) {
	srv := serve(t)
	body := []byte("audited")
	good := entry("good", bodyFile(srv.put("/good", body), body, File{As: "f.bin"}))
	bad := entry("bad", bodyFile(srv.URL+"/missing", body, File{As: "f.bin"}))
	l := newLib(t, good, bad)

	var mu sync.Mutex
	var got []AuditEvent
	l.SetAudit(func(ev AuditEvent) {
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
	})
	detection := Actor{Kind: defs.AuditActorKindSystem, ID: "recorder", For: defs.ModelUserLocalDetection}
	speaker := Actor{Kind: defs.AuditActorKindAI, ID: "ai:assistant", For: defs.ModelUserSpeak, CorrelationID: "conv-1"}

	_, err := l.Ensure(context.Background(), "good", detection)
	require.NoError(t, err)
	_, err = l.Ensure(context.Background(), "good", speaker) // installed: no second event
	require.NoError(t, err)
	_, err = l.Ensure(context.Background(), "bad", speaker)
	require.Error(t, err)
	require.NoError(t, l.Remove("good", testActor))
	require.NoError(t, l.Remove("good", testActor)) // nothing there: no event

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, got, 3)

	require.Equal(t, ActionInstalled, got[0].Action)
	require.True(t, got[0].OK)
	require.Empty(t, got[0].Err)
	require.Equal(t, detection, got[0].By)
	require.Equal(t, "good", got[0].Model.ID)
	require.Equal(t, defs.ModelStateInstalled, got[0].Model.State)
	require.Equal(t, sumOf(body), got[0].Model.SHA256)

	require.Equal(t, ActionInstalled, got[1].Action)
	require.False(t, got[1].OK)
	require.Contains(t, got[1].Err, "answered 404")
	require.Equal(t, speaker, got[1].By)
	require.Equal(t, "bad", got[1].Model.ID)
	require.Equal(t, defs.ModelStateFailed, got[1].Model.State)

	require.Equal(t, ActionRemoved, got[2].Action)
	require.True(t, got[2].OK)
	require.Equal(t, testActor, got[2].By)
	require.Equal(t, "good", got[2].Model.ID)
}

func TestCloseCancelsARunningInstall(t *testing.T) {
	body := []byte("never finishes")
	_, url := gated(t, body, 3)
	l := newLib(t, entry("c", bodyFile(url, body, File{As: "f.bin"})))
	var audits atomic.Int32
	l.SetAudit(func(AuditEvent) { audits.Add(1) })

	errCh := make(chan error, 1)
	go func() {
		_, err := l.Ensure(context.Background(), "c", testActor)
		errCh <- err
	}()
	waitFor(t, "the download to start", func() bool {
		d, _, _ := l.Progress("c")
		return d == 3
	})
	closed := make(chan struct{})
	go func() {
		l.Close()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("Close did not return")
	}
	err := <-errCh
	require.ErrorContains(t, err, "shutting down")
	require.ErrorIs(t, err, ErrStopped, "whoever waited can tell a shutdown from a failure")
	requireNothingLeft(t, l, "c")
	require.Zero(t, audits.Load(), "a shutdown is not an outcome")

	_, err = l.Install("c", testActor)
	require.ErrorIs(t, err, errClosed)
	l.Close() // a second Close is harmless
}

func TestListIsInCatalogOrder(t *testing.T) {
	l2, err := New(Options{Dir: filepath.Join(t.TempDir(), "models"), Platform: "linux/arm64"})
	require.NoError(t, err)
	defer l2.Close()

	items := l2.List()
	require.Len(t, items, 6)
	var ids []string
	for _, m := range items {
		ids = append(ids, m.ID)
		require.True(t, m.Supported)
		require.Equal(t, defs.ModelStateAvailable, m.State)
		require.NotNil(t, m.UsedBy)
		require.Empty(t, m.UsedBy)
	}
	require.Equal(t, []string{IDOnnxRuntime, IDDetector, IDSpeechEngine, IDVoice, IDFace, IDSpeech}, ids)
	require.Equal(t, int64(21413529), items[0].SizeBytes)
	require.Equal(t, "37c7dfe398550afdf9670a29315dbb88e49d8afc473ffaf1f410376efbb9c80a", items[0].SHA256)

	// A machine the catalog has no builds for: the two that fit any
	// processor are still offered.
	mac, err := New(Options{Dir: filepath.Join(t.TempDir(), "models"), Platform: "darwin/arm64"})
	require.NoError(t, err)
	defer mac.Close()
	byID := map[string]defs.Model{}
	for _, m := range mac.List() {
		byID[m.ID] = m
	}
	require.False(t, byID[IDOnnxRuntime].Supported)
	require.Empty(t, byID[IDOnnxRuntime].SHA256)
	require.False(t, byID[IDSpeechEngine].Supported)
	require.True(t, byID[IDDetector].Supported)
	require.True(t, byID[IDVoice].Supported)
}

func TestNewRefusesABadCatalog(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "models")
	_, err := New(Options{Dir: dir, Catalog: []Entry{entry("a", File{}), entry("a", File{})}})
	require.ErrorContains(t, err, "twice")
	_, err = New(Options{Dir: dir, Catalog: []Entry{entry("../up", File{})}})
	require.ErrorContains(t, err, "unusable id")
	bad := entry("a", File{})
	bad.Version = ".tmp"
	_, err = New(Options{Dir: dir, Catalog: []Entry{bad}})
	require.ErrorContains(t, err, "unusable id or version")
	_, err = New(Options{})
	require.Error(t, err)
}

func TestCatalogFileNamesAreChecked(t *testing.T) {
	srv := serve(t)
	body := []byte("x")
	l := newLib(t,
		entry("up", bodyFile(srv.put("/f", body), body, File{As: "../f.bin"})),
		entry("man", bodyFile(srv.put("/f", body), body, File{As: "manifest.json"})),
	)
	for _, id := range []string{"up", "man"} {
		_, err := ensure(t, l, id)
		require.ErrorContains(t, err, "is not usable")
		requireNothingLeft(t, l, id)
	}
}

func TestSpeechEngineFindsItsFiles(t *testing.T) {
	dir := t.TempDir()
	_, _, err := SpeechEngine(dir)
	require.ErrorContains(t, err, "program sherpa-onnx-offline-tts is missing")

	// As the archive unpacks with one leading part stripped.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "bin"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bin", "sherpa-onnx-offline-tts"), []byte("#!/bin/sh\n"), 0o750))
	_, _, err = SpeechEngine(dir)
	require.ErrorContains(t, err, "lib folder is missing")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "lib"), 0o750))
	bin, lib, err := SpeechEngine(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "bin", "sherpa-onnx-offline-tts"), bin)
	require.Equal(t, filepath.Join(dir, "lib"), lib)

	// One level deeper (an archive that was not stripped).
	deep := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(deep, "sherpa-1.13.8", "bin"), 0o750))
	require.NoError(t, os.MkdirAll(filepath.Join(deep, "sherpa-1.13.8", "lib"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(deep, "sherpa-1.13.8", "bin", "sherpa-onnx-offline-tts"), nil, 0o750))
	bin, lib, err = SpeechEngine(deep)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(deep, "sherpa-1.13.8", "bin", "sherpa-onnx-offline-tts"), bin)
	require.Equal(t, filepath.Join(deep, "sherpa-1.13.8", "lib"), lib)

	// Deeper than three levels is not looked at.
	far := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(far, "a", "b", "c"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(far, "a", "b", "c", "sherpa-onnx-offline-tts"), nil, 0o750))
	_, _, err = SpeechEngine(far)
	require.ErrorContains(t, err, "is missing")

	_, _, err = SpeechEngine(filepath.Join(dir, "not-there"))
	require.ErrorContains(t, err, "cannot be read")
}

func TestVoiceFilesFindsItsFiles(t *testing.T) {
	dir := t.TempDir()
	_, _, _, err := VoiceFiles(dir)
	require.ErrorContains(t, err, "model file (*.onnx) is missing")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "en_US-ryan-medium.onnx"), []byte("m"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "en_US-ryan-medium.onnx.json"), []byte("{}"), 0o640))
	_, _, _, err = VoiceFiles(dir)
	require.ErrorContains(t, err, "tokens.txt is missing")

	require.NoError(t, os.WriteFile(filepath.Join(dir, "tokens.txt"), []byte("t"), 0o640))
	_, _, _, err = VoiceFiles(dir)
	require.ErrorContains(t, err, "espeak-ng-data folder is missing")

	require.NoError(t, os.MkdirAll(filepath.Join(dir, "espeak-ng-data", "lang"), 0o750))
	// A model-like file inside the data folder is not the voice.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "espeak-ng-data", "aaa.onnx"), nil, 0o640))
	model, tokens, data, err := VoiceFiles(dir)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(dir, "en_US-ryan-medium.onnx"), model)
	require.Equal(t, filepath.Join(dir, "tokens.txt"), tokens)
	require.Equal(t, filepath.Join(dir, "espeak-ng-data"), data)

	// One level deeper.
	deep := t.TempDir()
	sub := filepath.Join(deep, "vits-piper-en_US-ryan-medium")
	require.NoError(t, os.MkdirAll(filepath.Join(sub, "espeak-ng-data"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "voice.onnx"), nil, 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(sub, "tokens.txt"), nil, 0o640))
	model, tokens, data, err = VoiceFiles(deep)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(sub, "voice.onnx"), model)
	require.Equal(t, filepath.Join(sub, "tokens.txt"), tokens)
	require.Equal(t, filepath.Join(sub, "espeak-ng-data"), data)
}

func TestPathHelpers(t *testing.T) {
	require.Equal(t, filepath.Join("d", "libonnxruntime.so"), RuntimeLib("d"))
	require.Equal(t, filepath.Join("d", "model.onnx"), DetectorModel("d"))
	require.Equal(t, filepath.Join("d", "face_detection_yunet_2023mar.onnx"), FaceFinderModel("d"))
	require.Equal(t, filepath.Join("d", "face_recognition_sface_2021dec.onnx"), FaceEmbedderModel("d"))
	require.Contains(t, Platform(), "/")
	require.Equal(t, Platform() == "linux/amd64" || Platform() == "linux/arm64", Supported())
}

func TestBuiltinCatalogIsWellFormed(t *testing.T) {
	hex64 := regexp.MustCompile(`^[0-9a-f]{64}$`)
	catalog := Builtin()
	require.Len(t, catalog, 6)
	seen := map[string]bool{}
	var ids []string
	for _, e := range catalog {
		ids = append(ids, e.ID)
		require.False(t, seen[e.ID], "id %s is used twice", e.ID)
		seen[e.ID] = true
		require.True(t, validName(e.ID), e.ID)
		require.True(t, validName(e.Version), e.Version)
		for _, s := range []string{e.Name, e.Summary, e.Version, e.License} {
			require.NotEmpty(t, s, e.ID)
		}
		require.True(t, strings.HasPrefix(e.Source, "https://"), e.ID)
		require.Contains(t, []defs.ModelKind{defs.ModelKindRuntime, defs.ModelKindDetector, defs.ModelKindVoice, defs.ModelKindFace, defs.ModelKindSpeech}, e.Kind)

		_, anyBuild := e.Files[PlatformAny]
		_, amd := e.Files["linux/amd64"]
		_, arm := e.Files["linux/arm64"]
		require.True(t, (anyBuild && len(e.Files) == 1) || (amd && arm && len(e.Files) == 2),
			"%s must have both platforms or any", e.ID)

		for key, first := range e.Files {
			written := map[string]bool{}
			for _, f := range first.all() {
				u, err := url.Parse(f.URL)
				require.NoError(t, err)
				require.Equal(t, "https", u.Scheme, "%s %s", e.ID, key)
				require.NotEmpty(t, u.Host)
				require.Regexp(t, hex64, f.SHA256, "%s %s", e.ID, key)
				require.Positive(t, f.Size)
				switch f.Unpack {
				case UnpackNone:
					_, err := plainFileName(f.As)
					require.NoError(t, err)
				case UnpackZip:
					require.NotEmpty(t, f.Member)
					_, err := plainFileName(f.As)
					require.NoError(t, err)
				case UnpackTarBz2:
					require.True(t, strings.HasSuffix(f.URL, ".tar.bz2"))
					require.Empty(t, f.As)
				default:
					t.Fatalf("%s %s: unknown unpack %q", e.ID, key, f.Unpack)
				}
				if f.As != "" {
					require.False(t, written[f.As], "%s %s writes %s twice", e.ID, key, f.As)
					written[f.As] = true
				}
			}
			for _, w := range first.With {
				require.Empty(t, w.With, "%s %s: a further download has none of its own", e.ID, key)
			}
		}
		if e.Kind == defs.ModelKindDetector {
			require.Len(t, e.Labels, 80)
			require.Equal(t, 640, e.InputSize)
		} else {
			require.Empty(t, e.Labels)
			require.Zero(t, e.InputSize)
		}
	}
	require.Equal(t, []string{IDOnnxRuntime, IDDetector, IDSpeechEngine, IDVoice, IDFace, IDSpeech}, ids)

	// Spot checks against the contract.
	det := catalog[1]
	require.Equal(t, "person", det.Labels[0])
	require.Equal(t, "car", det.Labels[2])
	require.Equal(t, "dog", det.Labels[16])
	require.Equal(t, "toothbrush", det.Labels[79])
	require.Equal(t, int64(9890454), det.Files[PlatformAny].Size)
	require.Equal(t, "cda08d9440217e243e075ee839f40383c59b3f973e493f9f6c7452922a69436e", det.Files[PlatformAny].SHA256)
	require.Equal(t, "model.onnx", det.Files[PlatformAny].As)

	rt := catalog[0].Files
	require.Equal(t, int64(23753636), rt["linux/amd64"].Size)
	require.Equal(t, "d4092b78fc5bab77ce6522393098cdb2535423045ecdcff15cc0d022162d6b66", rt["linux/amd64"].SHA256)
	require.Equal(t, "37c7dfe398550afdf9670a29315dbb88e49d8afc473ffaf1f410376efbb9c80a", rt["linux/arm64"].SHA256)
	require.Equal(t, "onnxruntime/capi/libonnxruntime.so.1.31.0", rt["linux/arm64"].Member)
	require.Equal(t, "libonnxruntime.so", rt["linux/amd64"].As)
	require.Equal(t,
		"https://files.pythonhosted.org/packages/a6/72/6c57163b63b5343853d7f0619c4f424a6e53ee762d7263667ff004bfede1/onnxruntime-1.31.0-cp311-cp311-manylinux_2_28_x86_64.whl",
		rt["linux/amd64"].URL)

	tts := catalog[2].Files
	require.Equal(t, "c0bdb7907d3a74bba1d55d22bf4d9fa75586cf1530614ebe88a27b9118e015c4", tts["linux/amd64"].SHA256)
	require.Equal(t, int64(28156791), tts["linux/amd64"].Size)
	require.Equal(t, "4e3734f82bc1379fd91f219f5869c7e9d03b7a4f7561907d8abca4849c51a789", tts["linux/arm64"].SHA256)
	require.Equal(t, int64(28091778), tts["linux/arm64"].Size)
	require.Equal(t, 1, tts["linux/arm64"].Strip)
	require.Equal(t, []string{"bin/sherpa-onnx-offline-tts", "lib/"}, tts["linux/amd64"].Keep)

	voice := catalog[3].Files[PlatformAny]
	require.Equal(t, "c546af78b6395b4e7c4ce1ed899438b64426a362f5d4ec5fecd090ded9ad7505", voice.SHA256)
	require.Equal(t, int64(67213100), voice.Size)
	require.Equal(t, 1, voice.Strip)
	require.Empty(t, voice.Keep)

	// Builtin hands out a fresh copy each time.
	catalog[1].Labels[0] = "changed"
	require.Equal(t, "person", Builtin()[1].Labels[0])
}

func TestKept(t *testing.T) {
	keep := []string{"bin/tool", "lib/"}
	for rel, want := range map[string]bool{
		"bin/tool":       true,
		"bin/tool2":      false,
		"bin":            false,
		"lib":            true,
		"lib/x.so":       true,
		"lib/sub/y.so":   true,
		"library/x.so":   false,
		"include/x.h":    false,
		"bin/tool/inner": false,
	} {
		require.Equal(t, want, kept(rel, keep), rel)
	}
	require.True(t, kept("anything/at/all", nil))
}

// A link is judged by following it by hand, so the answer does not
// depend on where the folder stands while it is unpacked.
func TestLinksStayInside(t *testing.T) {
	out := filepath.Join(t.TempDir(), "a", "b", "out")
	link := func(rel, to string) string {
		t.Helper()
		p := filepath.Join(out, filepath.FromSlash(rel))
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o750))
		require.NoError(t, os.Symlink(to, p))
		return p
	}
	// To a file beside it, to a folder above it, to the top folder,
	// and to something that was not kept: all stay inside.
	require.NoError(t, os.MkdirAll(filepath.Join(out, "lib"), 0o750))
	require.NoError(t, os.WriteFile(filepath.Join(out, "lib", "x.so.1"), []byte("x"), 0o640))
	fine := []string{
		link("lib/x.so", "x.so.1"),
		link("bin/libs", "../lib"),
		link("p/q/top", "../.."),
		link("lib/gone.so", "not-kept.so.1"),
		link("bin/through", "libs/../lib/x.so"),
	}
	require.NoError(t, linksStayInside(out, fine))

	// Through "top" this one climbs out of the folder. What it names
	// does not exist anywhere, which must not excuse it.
	bad := link("p/q/r/s/t", "../../top/../../../identity.key")
	require.ErrorContains(t, linksStayInside(out, []string{bad}), "leaves its folder")
	require.ErrorContains(t, linksStayInside(out, []string{bad}), "p/q/r/s/t")

	loop := link("loop/a", "b")
	link("loop/b", "a")
	require.ErrorContains(t, linksStayInside(out, []string{loop}), "cannot be followed")
}

// Everything an install wrote is flushed to the disk before the folder
// gets its final name, and the folder that holds the name after.
func TestInstallIsFlushedBeforeItIsMovedIntoPlace(t *testing.T) {
	srv := serve(t)
	body := fixture(t, "good.tar.bz2")
	l := newLib(t, entry("engine", bodyFile(srv.put("/e.tar.bz2", body), body, File{
		Unpack: UnpackTarBz2, Strip: 1, Keep: []string{"bin/tool", "lib/"},
	})))
	final := filepath.Join(l.dir, "engine", "1.0")

	type flushed struct {
		rel     string
		isDir   bool
		inPlace bool
	}
	var mu sync.Mutex
	var seen []flushed
	real := syncPath
	defer func() { syncPath = real }()
	syncPath = func(path string, isDir bool) error {
		_, err := os.Lstat(final)
		rel := filepath.Base(path)
		if i := strings.Index(path, string(filepath.Separator)+"out"); i >= 0 {
			rel = filepath.ToSlash(path[i+1:])
		}
		mu.Lock()
		seen = append(seen, flushed{rel: rel, isDir: isDir, inPlace: err == nil})
		mu.Unlock()
		return real(path, isDir)
	}

	_, err := ensure(t, l, "engine")
	require.NoError(t, err)

	mu.Lock()
	defer mu.Unlock()
	var before []string
	for _, f := range seen[:len(seen)-1] {
		require.False(t, f.inPlace, "%s was flushed after the move", f.rel)
		before = append(before, f.rel)
	}
	require.ElementsMatch(t, []string{
		"out/bin/tool", "out/lib/libx.so.1", "out/" + manifestName,
		"out/bin", "out/lib", "out",
	}, before)
	require.Equal(t, "out", before[len(before)-1], "the folder itself is flushed last")
	require.Equal(t, flushed{rel: "engine", isDir: true, inPlace: true}, seen[len(seen)-1])
}

// A file that cannot be flushed fails the install and leaves nothing.
func TestInstallFailsWhenItCannotBeFlushed(t *testing.T) {
	srv := serve(t)
	body := []byte("model bytes")
	l := newLib(t, entry("m", bodyFile(srv.put("/m", body), body, File{As: "f.bin"})))
	real := syncPath
	defer func() { syncPath = real }()
	syncPath = func(path string, isDir bool) error {
		if filepath.Base(path) == "f.bin" {
			return errors.New("input/output error")
		}
		return real(path, isDir)
	}
	_, err := ensure(t, l, "m")
	require.ErrorContains(t, err, "could not be written to disk")
	requireNothingLeft(t, l, "m")
}

// The face entry is one model made of two pinned files, the same for
// every processor.
func TestBuiltinFaceEntry(t *testing.T) {
	var face Entry
	for _, e := range Builtin() {
		if e.ID == IDFace {
			face = e
		}
	}
	require.Equal(t, "face", face.ID)
	require.Equal(t, defs.ModelKindFace, face.Kind)
	require.Equal(t, "Face recognition (YuNet + SFace)", face.Name)
	require.Equal(t, "MIT (YuNet), Apache-2.0 (SFace)", face.License)
	require.Len(t, face.Files, 1)
	finder, ok := face.Files[PlatformAny]
	require.True(t, ok)
	require.Equal(t,
		"https://huggingface.co/opencv/face_detection_yunet/resolve/3cc26e7f1014a5ee5d74a42acee58bafc9d0a310/face_detection_yunet_2023mar.onnx",
		finder.URL)
	require.Equal(t, int64(232589), finder.Size)
	require.Equal(t, "8f2383e4dd3cfbb4553ea8718107fc0423210dc964f9f4280604804ed2552fa4", finder.SHA256)
	require.Equal(t, "face_detection_yunet_2023mar.onnx", finder.As)
	require.Equal(t, UnpackNone, finder.Unpack)

	require.Len(t, finder.With, 1)
	embedder := finder.With[0]
	require.Equal(t,
		"https://huggingface.co/opencv/face_recognition_sface/resolve/3d7082438a6e4551e840c9b2bb60b71e8da4b524/face_recognition_sface_2021dec.onnx",
		embedder.URL)
	require.Equal(t, int64(38696353), embedder.Size)
	require.Equal(t, "0ba9fbfa01b5270c96627c4ef784da859931e02f04419c829e83484087c34e79", embedder.SHA256)
	require.Equal(t, "face_recognition_sface_2021dec.onnx", embedder.As)
	require.Equal(t, UnpackNone, embedder.Unpack)
	require.Equal(t, int64(232589+38696353), finder.TotalSize())

	// The library shows it as one model whose size is the sum.
	l, err := New(Options{Dir: filepath.Join(t.TempDir(), "models"), Platform: "linux/arm64", Log: t.Logf})
	require.NoError(t, err)
	t.Cleanup(l.Close)
	m, ok := l.Get(IDFace)
	require.True(t, ok)
	require.True(t, m.Supported)
	require.Equal(t, defs.ModelStateAvailable, m.State)
	require.Equal(t, int64(38928942), m.SizeBytes)
	n := 0
	for _, item := range l.List() {
		if item.ID == IDFace {
			n++
		}
	}
	require.Equal(t, 1, n)
}

// twoFiles is an entry made of two plain downloads.
func twoFiles(srv *served, first, second []byte) Entry {
	f := bodyFile(srv.put("/first", first), first, File{As: "first.onnx"})
	f.With = []File{bodyFile(srv.put("/second", second), second, File{As: "second.onnx"})}
	return entry("two", f)
}

func TestInstallTwoFiles(t *testing.T) {
	srv := serve(t)
	first, second := []byte("the finder's bytes"), []byte("the embedder's bytes, which are more")
	l := newLib(t, twoFiles(srv, first, second))

	m, _ := l.Get("two")
	require.Equal(t, defs.ModelStateAvailable, m.State)
	require.Equal(t, int64(len(first)+len(second)), m.SizeBytes, "the size is the sum")
	require.Equal(t, sumOf(first), m.SHA256)

	dir, err := ensure(t, l, "two")
	require.NoError(t, err)
	got, err := os.ReadFile(filepath.Join(dir, "first.onnx"))
	require.NoError(t, err)
	require.Equal(t, first, got)
	got, err = os.ReadFile(filepath.Join(dir, "second.onnx"))
	require.NoError(t, err)
	require.Equal(t, second, got)
	require.ElementsMatch(t, []string{"first.onnx", "second.onnx", manifestName}, names(t, dir))
	require.Equal(t, 1, srv.count("/first"))
	require.Equal(t, 1, srv.count("/second"))
	require.Empty(t, names(t, l.tmp))

	var man manifest
	raw, err := os.ReadFile(filepath.Join(dir, manifestName))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &man))
	require.Equal(t, sumOf(first), man.SHA256)
	require.Equal(t, []string{sumOf(second)}, man.With)
	require.Equal(t, 2, man.Files)
	require.Equal(t, int64(len(first)+len(second)), man.Bytes)

	m, _ = l.Get("two")
	require.Equal(t, defs.ModelStateInstalled, m.State)
	path, ok := l.Path("two")
	require.True(t, ok)
	require.Equal(t, dir, path)

	// Installed: asking again downloads nothing.
	_, err = ensure(t, l, "two")
	require.NoError(t, err)
	require.Equal(t, 1, srv.count("/first"))
	require.Equal(t, 1, srv.count("/second"))
}

func TestWrongChecksumOnTheSecondFileInstallsNothing(t *testing.T) {
	srv := serve(t)
	first, second := []byte("a good first file"), []byte("what the server sends second")
	e := twoFiles(srv, first, second)
	f := e.Files[PlatformAny]
	f.With[0].SHA256 = sumOf([]byte("what the catalog expects second"))
	l := newLib(t, e)

	_, err := ensure(t, l, "two")
	require.ErrorIs(t, err, ErrChecksum)
	require.Contains(t, err.Error(), "nothing was installed")
	require.Equal(t, 1, srv.count("/first"), "the first file was fetched")
	require.Equal(t, 1, srv.count("/second"))
	requireNothingLeft(t, l, "two")
	m, _ := l.Get("two")
	require.Equal(t, defs.ModelStateFailed, m.State)
	require.Nil(t, m.InstalledAt)

	// With the right file there, a second try installs both.
	f.With[0].SHA256 = sumOf(second)
	_, err = ensure(t, l, "two")
	require.NoError(t, err)
	_, ok := l.Path("two")
	require.True(t, ok)
}

func TestMissingSecondFileInstallsNothing(t *testing.T) {
	srv := serve(t)
	e := twoFiles(srv, []byte("first"), []byte("second"))
	f := e.Files[PlatformAny]
	f.With[0].URL = srv.URL + "/not-there"
	l := newLib(t, e)

	_, err := ensure(t, l, "two")
	require.ErrorContains(t, err, "the server answered 404")
	requireNothingLeft(t, l, "two")
}

func TestRemoveTwoFiles(t *testing.T) {
	srv := serve(t)
	l := newLib(t, twoFiles(srv, []byte("first"), []byte("second")))
	dir, err := ensure(t, l, "two")
	require.NoError(t, err)

	require.NoError(t, l.Remove("two", testActor))
	requireNothingLeft(t, l, "two")
	_, err = os.Lstat(dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	m, _ := l.Get("two")
	require.Equal(t, defs.ModelStateAvailable, m.State)
}

// Progress of an entry with two files counts both: the total is the
// sum and the bytes of the first stay counted while the second arrives.
func TestProgressOfTwoFiles(t *testing.T) {
	srv := serve(t)
	first := bytes.Repeat([]byte("a"), 3000)
	second := bytes.Repeat([]byte("b"), 5000)
	g, url := gated(t, second, 1000)
	f := bodyFile(srv.put("/first", first), first, File{As: "first.onnx"})
	f.With = []File{bodyFile(url, second, File{As: "second.onnx"})}
	l := newLib(t, entry("two", f))

	_, err := l.Install("two", testActor)
	require.NoError(t, err)
	waitFor(t, "the second download to be under way", func() bool {
		done, _, installing := l.Progress("two")
		return installing && done >= 4000
	})
	done, total, _ := l.Progress("two")
	require.Equal(t, int64(8000), total)
	require.Less(t, done, int64(8000))
	_, ok := l.Path("two")
	require.False(t, ok, "not installed while the second file is on its way")
	g.open()
	_, err = ensure(t, l, "two")
	require.NoError(t, err)
}

// A manifest that does not name every file of the entry is not an
// install: the catalog gained a file since.
func TestManifestWithoutTheSecondFileIsNotInstalled(t *testing.T) {
	srv := serve(t)
	first, second := []byte("first"), []byte("second")
	one := entry("two", bodyFile(srv.put("/first", first), first, File{As: "first.onnx"}))
	dir := filepath.Join(t.TempDir(), "models")
	l := newLibIn(t, dir, one)
	_, err := ensure(t, l, "two")
	require.NoError(t, err)
	l.Close()

	l2 := newLibIn(t, dir, twoFiles(srv, first, second))
	_, ok := l2.Path("two")
	require.False(t, ok)
	got, err := ensure(t, l2, "two")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"first.onnx", "second.onnx", manifestName}, names(t, got))
}

func TestTwoFilesWithOneNameAreRefused(t *testing.T) {
	srv := serve(t)
	body := []byte("same name")
	f := bodyFile(srv.put("/a", body), body, File{As: "x.onnx"})
	f.With = []File{bodyFile(srv.put("/b", body), body, File{As: "x.onnx"})}
	l := newLib(t, entry("two", f))
	_, err := ensure(t, l, "two")
	require.ErrorContains(t, err, "twice")
	requireNothingLeft(t, l, "two")
}

func TestHostsAreThoseOfTheRealDownloads(t *testing.T) {
	l := newLib(t, Entry{
		ID: "h", Name: "H", Version: "1", Source: "https://project.example/page",
		Files: map[string]File{PlatformAny: {
			URL: "https://files.one.example/a.bin",
			With: []File{
				{URL: "https://files.two.example/b.bin"},
				{URL: "https://files.one.example/c.bin"},
			},
		}},
	})
	require.Equal(t, []string{"files.one.example", "files.two.example"}, l.Hosts("h"))
	require.Empty(t, l.Hosts("no-such"))
}
