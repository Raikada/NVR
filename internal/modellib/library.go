package modellib

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bluenviron/mediamtx/internal/defs"
)

// Audit actions given to the audit hook.
const (
	ActionInstalled = "model.installed"
	ActionRemoved   = "model.removed"
)

// errClosed is returned once the library has been closed. Like an
// install the closing cut short, it is ErrStopped.
var errClosed = fmt.Errorf("the model library is closed: %w", ErrStopped)

// Actor is who asked, for the audit log.
type Actor struct {
	Kind defs.AuditActorKind
	ID   string
	// For is "" (a person, from the Models block), "local_detection"
	// or "speak".
	For           string
	SourceIP      string
	CorrelationID string
}

// AuditEvent is given to the audit hook once per finished install or
// removal.
type AuditEvent struct {
	// Action is "model.installed" or "model.removed".
	Action string
	OK     bool
	Err    string
	Model  defs.Model
	By     Actor
}

// Options configure a Library.
type Options struct {
	// Dir is <identityDir>/models; created 0750.
	Dir string
	// HTTP is the client downloads use; nil: a client made by New.
	HTTP *http.Client
	// Catalog is what can be installed; nil: Builtin().
	Catalog []Entry
	// Platform is the build wanted; "": Platform().
	Platform string
	// UserAgent is sent with downloads; "": "raikada-nvr".
	UserAgent string
	Log       func(format string, args ...any)
}

// manifest is written beside the unpacked files of an installed model.
type manifest struct {
	ID      string `json:"id"`
	Version string `json:"version"`
	SHA256  string `json:"sha256"`
	// With holds the checksums of the entry's further downloads, in
	// catalog order; absent when it has one.
	With        []string  `json:"with,omitempty"`
	Platform    string    `json:"platform"`
	InstalledAt time.Time `json:"installed_at"`
	// Files and Bytes count what was unpacked.
	Files int   `json:"files"`
	Bytes int64 `json:"bytes"`
}

// job is one running install.
type job struct {
	done  chan struct{}
	total int64
	read  atomic.Int64
	// err is set before done is closed.
	err error
}

// Library installs, lists and removes the catalog's entries.
type Library struct {
	dir       string
	tmp       string
	platform  string
	userAgent string
	client    *http.Client
	catalog   []Entry
	log       func(format string, args ...any)

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu     sync.Mutex
	closed bool
	audit  func(AuditEvent)
	jobs   map[string]*job
	failed map[string]string
}

// New opens the library: it makes Dir, empties Dir/.tmp and drops
// version folders the catalog no longer names.
func New(o Options) (*Library, error) {
	if o.Dir == "" {
		return nil, errors.New("the model library needs a folder")
	}
	dir, err := filepath.Abs(o.Dir)
	if err != nil {
		return nil, err
	}
	l := &Library{
		dir:       dir,
		tmp:       filepath.Join(dir, ".tmp"),
		platform:  o.Platform,
		userAgent: o.UserAgent,
		client:    o.HTTP,
		catalog:   o.Catalog,
		log:       o.Log,
		jobs:      map[string]*job{},
		failed:    map[string]string{},
	}
	if l.platform == "" {
		l.platform = Platform()
	}
	if l.userAgent == "" {
		l.userAgent = "raikada-nvr"
	}
	if l.client == nil {
		l.client = newHTTPClient()
	}
	if l.catalog == nil {
		l.catalog = Builtin()
	}
	if l.log == nil {
		l.log = func(string, ...any) {}
	}
	seen := map[string]bool{}
	for _, e := range l.catalog {
		if !validName(e.ID) || !validName(e.Version) {
			return nil, fmt.Errorf("the model catalog has an entry with an unusable id or version (%q, %q)", e.ID, e.Version)
		}
		if seen[e.ID] {
			return nil, fmt.Errorf("the model catalog names %q twice", e.ID)
		}
		seen[e.ID] = true
	}

	if err := os.MkdirAll(l.dir, dirMode); err != nil {
		return nil, fmt.Errorf("the model library's folder cannot be made: %w", err)
	}
	if err := os.RemoveAll(l.tmp); err != nil {
		return nil, fmt.Errorf("the model library's temporary folder cannot be emptied: %w", err)
	}
	if err := os.Mkdir(l.tmp, dirMode); err != nil {
		return nil, fmt.Errorf("the model library's temporary folder cannot be made: %w", err)
	}
	for _, e := range l.catalog {
		l.dropOtherVersions(e)
	}
	l.ctx, l.cancel = context.WithCancel(context.Background())
	return l, nil
}

// validName reports whether s is safe as one folder name.
func validName(s string) bool {
	if s == "" || s == "." || s == ".." || s[0] == '.' {
		return false
	}
	for _, r := range s {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
		default:
			return false
		}
	}
	return true
}

// dropOtherVersions removes every folder under the entry's id that is
// not its current version, and the id's folder when that leaves it
// empty.
func (l *Library) dropOtherVersions(e Entry) {
	idDir := filepath.Join(l.dir, e.ID)
	entries, err := os.ReadDir(idDir)
	if err != nil {
		return
	}
	left := 0
	for _, d := range entries {
		if d.Name() == e.Version {
			left++
			continue
		}
		if err := os.RemoveAll(filepath.Join(idDir, d.Name())); err != nil {
			l.log("model library: could not remove the old %s/%s: %v", e.ID, d.Name(), err)
			left++
		}
	}
	if left == 0 {
		_ = os.Remove(idDir)
	}
}

// SetAudit sets the hook called once per finished install or removal.
func (l *Library) SetAudit(fn func(AuditEvent)) {
	l.mu.Lock()
	l.audit = fn
	l.mu.Unlock()
}

func (l *Library) entry(id string) (Entry, bool) {
	for _, e := range l.catalog {
		if e.ID == id {
			return e, true
		}
	}
	return Entry{}, false
}

// file returns the entry's download for this library's platform and
// the key it was found under.
func (l *Library) file(e Entry) (File, string, bool) {
	if f, ok := e.Files[l.platform]; ok {
		return f, l.platform, true
	}
	if f, ok := e.Files[PlatformAny]; ok {
		return f, PlatformAny, true
	}
	return File{}, "", false
}

func (l *Library) versionDir(e Entry) string {
	return filepath.Join(l.dir, e.ID, e.Version)
}

// installed reads the entry's manifest. Installed means: the manifest
// exists and its id, version and the sha256 of every download equal
// the catalog's. The manifest is written only after every download of
// the entry was fetched and checked.
func (l *Library) installed(e Entry) (manifest, bool) {
	f, _, ok := l.file(e)
	if !ok {
		return manifest{}, false
	}
	raw, err := os.ReadFile(filepath.Join(l.versionDir(e), manifestName))
	if err != nil {
		return manifest{}, false
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return manifest{}, false
	}
	if m.ID != e.ID || m.Version != e.Version || m.SHA256 != f.SHA256 || len(m.With) != len(f.With) {
		return manifest{}, false
	}
	for i, w := range f.With {
		if m.With[i] != w.SHA256 {
			return manifest{}, false
		}
	}
	return m, true
}

// modelLocked describes the entry as it now stands. The caller holds
// l.mu.
func (l *Library) modelLocked(e Entry) defs.Model {
	m := defs.Model{
		ID:      e.ID,
		Kind:    e.Kind,
		Name:    e.Name,
		Summary: e.Summary,
		Version: e.Version,
		Source:  e.Source,
		License: e.License,
		State:   defs.ModelStateAvailable,
		UsedBy:  []string{},
	}
	f, _, ok := l.file(e)
	if !ok {
		// No build for this processor: still say how large it is
		// elsewhere, so the row is not blank.
		for _, key := range []string{"linux/amd64", "linux/arm64"} {
			if other, has := e.Files[key]; has {
				m.SizeBytes = other.TotalSize()
				break
			}
		}
		return m
	}
	m.Supported = true
	m.SizeBytes = f.TotalSize()
	m.SHA256 = f.SHA256
	if j := l.jobs[e.ID]; j != nil {
		m.State = defs.ModelStateInstalling
		m.DoneBytes = j.read.Load()
		m.TotalBytes = j.total
		return m
	}
	if man, yes := l.installed(e); yes {
		m.State = defs.ModelStateInstalled
		at := man.InstalledAt
		m.InstalledAt = &at
		return m
	}
	if msg := l.failed[e.ID]; msg != "" {
		m.State = defs.ModelStateFailed
		m.Error = msg
	}
	return m
}

// List returns every entry in catalog order. UsedBy is left empty.
func (l *Library) List() []defs.Model {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]defs.Model, 0, len(l.catalog))
	for _, e := range l.catalog {
		out = append(out, l.modelLocked(e))
	}
	return out
}

// Get returns one entry as it now stands.
func (l *Library) Get(id string) (defs.Model, bool) {
	e, ok := l.entry(id)
	if !ok {
		return defs.Model{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.modelLocked(e), true
}

// Entry returns the catalog's entry for id.
func (l *Library) Entry(id string) (Entry, bool) {
	return l.entry(id)
}

// Hosts returns the hosts the entry's downloads for this platform come
// from, each once, in the order they are fetched.
func (l *Library) Hosts(id string) []string {
	e, ok := l.entry(id)
	if !ok {
		return nil
	}
	f, _, ok := l.file(e)
	if !ok {
		return nil
	}
	var hosts []string
	seen := map[string]bool{}
	for _, part := range f.all() {
		u, err := url.Parse(part.URL)
		if err != nil || u.Hostname() == "" || seen[u.Hostname()] {
			continue
		}
		seen[u.Hostname()] = true
		hosts = append(hosts, u.Hostname())
	}
	return hosts
}

// startLocked makes sure an install of e is running and returns it; nil
// when e is already installed. The caller holds l.mu.
func (l *Library) startLocked(e Entry, by Actor) (*job, error) {
	if j := l.jobs[e.ID]; j != nil {
		return j, nil
	}
	f, key, ok := l.file(e)
	if !ok {
		return nil, ErrUnsupported
	}
	if _, yes := l.installed(e); yes {
		return nil, nil
	}
	if l.closed {
		return nil, errClosed
	}
	j := &job{done: make(chan struct{}), total: f.TotalSize()}
	l.jobs[e.ID] = j
	delete(l.failed, e.ID)
	l.wg.Add(1)
	go l.run(e, f, key, j, by)
	return j, nil
}

// Install starts an install in the background unless one is running or
// it is installed. It returns the model as it now stands. ErrUnknown,
// ErrUnsupported.
func (l *Library) Install(id string, by Actor) (defs.Model, error) {
	e, ok := l.entry(id)
	if !ok {
		return defs.Model{}, ErrUnknown
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, err := l.startLocked(e, by)
	return l.modelLocked(e), err
}

// Ensure installs if needed and waits. ctx ends the wait only, never
// the install. It returns the installed folder.
func (l *Library) Ensure(ctx context.Context, id string, by Actor) (string, error) {
	e, ok := l.entry(id)
	if !ok {
		return "", ErrUnknown
	}
	l.mu.Lock()
	j, err := l.startLocked(e, by)
	l.mu.Unlock()
	if err != nil {
		return "", err
	}
	if j == nil {
		return l.versionDir(e), nil
	}
	select {
	case <-j.done:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	if j.err != nil {
		return "", j.err
	}
	return l.versionDir(e), nil
}

// Path returns the installed folder. It never touches the network.
//
// For "face" the folder holds both model files, under the names
// FaceFinderModel and FaceEmbedderModel give; internal/detect is its
// only user.
func (l *Library) Path(id string) (string, bool) {
	e, ok := l.entry(id)
	if !ok {
		return "", false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.jobs[id] != nil {
		return "", false
	}
	if _, yes := l.installed(e); !yes {
		return "", false
	}
	return l.versionDir(e), true
}

// Progress reports the download of a running install.
func (l *Library) Progress(id string) (done, total int64, installing bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	j := l.jobs[id]
	if j == nil {
		return 0, 0, false
	}
	return j.read.Load(), j.total, true
}

// Remove deletes an installed model. ErrUnknown, ErrBusy; nil when it
// is not installed.
func (l *Library) Remove(id string, by Actor) error {
	e, ok := l.entry(id)
	if !ok {
		return ErrUnknown
	}
	l.mu.Lock()
	if l.jobs[id] != nil {
		l.mu.Unlock()
		return ErrBusy
	}
	before := l.modelLocked(e)
	idDir := filepath.Join(l.dir, e.ID)
	if _, err := os.Lstat(idDir); errors.Is(err, os.ErrNotExist) {
		l.mu.Unlock()
		return nil
	}
	// Out of sight first, deleted second: a half-removed model is
	// never seen as installed.
	gone, err := os.MkdirTemp(l.tmp, "remove-")
	if err == nil {
		err = os.Rename(idDir, filepath.Join(gone, "x"))
	}
	audit := l.audit
	l.mu.Unlock()

	if err == nil {
		err = os.RemoveAll(gone)
	} else if gone != "" {
		_ = os.RemoveAll(gone)
	}
	ev := AuditEvent{Action: ActionRemoved, OK: err == nil, Model: before, By: by}
	if err != nil {
		err = fmt.Errorf("%s could not be removed: %w", e.Name, err)
		ev.Err = err.Error()
		l.log("model library: %v", err)
	} else {
		l.log("model library: removed %s %s", e.ID, e.Version)
	}
	if audit != nil {
		audit(ev)
	}
	return err
}

// Close cancels running installs and waits for them.
func (l *Library) Close() {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	l.cancel()
	l.wg.Wait()
}

// run is one install, start to finish.
func (l *Library) run(e Entry, f File, key string, j *job, by Actor) {
	defer l.wg.Done()
	err := l.install(e, f, key, j)

	l.mu.Lock()
	delete(l.jobs, e.ID)
	stopped := err != nil && l.ctx.Err() != nil
	if err != nil && !stopped {
		l.failed[e.ID] = err.Error()
	}
	model := l.modelLocked(e)
	audit := l.audit
	l.mu.Unlock()

	switch {
	case stopped:
		err = fmt.Errorf("the install of %s was stopped: %w", e.Name, ErrStopped)
	case err != nil:
		l.log("model library: installing %s %s failed: %v", e.ID, e.Version, err)
	default:
		l.log("model library: installed %s %s", e.ID, e.Version)
	}
	// An install cut short by shutdown is not an outcome: it starts
	// again when it is next asked for.
	if audit != nil && !stopped {
		ev := AuditEvent{Action: ActionInstalled, OK: err == nil, Model: model, By: by}
		if err != nil {
			ev.Err = err.Error()
		}
		audit(ev)
	}
	j.err = err
	close(j.done)
}
