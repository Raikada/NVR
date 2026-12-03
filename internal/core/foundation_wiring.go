// Package core: Phase 6 foundation-service wiring helpers.
//
// This file holds the small adapters that bridge the foundation
// packages (cameras, retention, notifications) to the recorder's
// pre-existing internal/core surfaces (pathManager, recordstore,
// onvif manager). Keeping them here — rather than in the foundation
// packages themselves — preserves the foundation packages as
// store-/service-only and lets core be the only place that imports
// both layers.
package core

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/bluenviron/mediamtx/internal/api"
	"github.com/bluenviron/mediamtx/internal/camerahealth"
	"github.com/bluenviron/mediamtx/internal/cameras"
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/camvendor/drivers"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/mediasign"
	"github.com/bluenviron/mediamtx/internal/onvif"
	"github.com/bluenviron/mediamtx/internal/recordcleaner"
	"github.com/bluenviron/mediamtx/internal/recordstore"
	"github.com/bluenviron/mediamtx/internal/retention"
	"github.com/bluenviron/mediamtx/internal/snapshots"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/vendorevents"
)

// pathManagerAdapter satisfies cameras.PathManager. It owns a base
// snapshot of operator-supplied conf.Paths (e.g. paths declared in
// mediamtx.yml that aren't camera-backed) and merges in the
// camera-derived specs on every reload. The snapshot is refreshed on
// every conf apply (RefreshDefaults) so paths created after boot —
// e.g. via POST /v1/cameras — are merged against their real conf
// rather than a nil base. pathTemplate carries the validated
// conf.PathDefaults for cameras that have no conf path at all.
type pathManagerAdapter struct {
	pm     *pathManager
	logger logger.Writer

	mu           sync.Mutex
	defaultPaths map[string]*conf.Path
	pathTemplate *conf.Path
}

// newPathManagerAdapter returns an adapter pinned to the recorder's
// running pathManager. defaultPaths is the snapshot of operator-supplied
// paths (e.g. those parsed from mediamtx.yml) that should always be
// present alongside camera-derived paths.
func newPathManagerAdapter(pm *pathManager, defaults map[string]*conf.Path, log logger.Writer) *pathManagerAdapter {
	cp := make(map[string]*conf.Path, len(defaults))
	for k, v := range defaults {
		cp[k] = v
	}
	return &pathManagerAdapter{pm: pm, logger: log, defaultPaths: cp}
}

// RefreshDefaults replaces the adapter's boot-time snapshot with the
// paths (and validated PathDefaults template) from a freshly-applied
// conf. Core calls this on every conf apply so camera paths created
// after boot participate in later merges.
func (a *pathManagerAdapter) RefreshDefaults(c *conf.Conf) {
	if a == nil || c == nil {
		return
	}
	cp := make(map[string]*conf.Path, len(c.Paths))
	for k, v := range c.Paths {
		cp[k] = v
	}
	tmpl := c.PathDefaults
	a.mu.Lock()
	a.defaultPaths = cp
	a.pathTemplate = &tmpl
	a.mu.Unlock()
}

// baseFor returns the merge base for a camera path name plus the
// defaults template, both under the adapter lock.
func (a *pathManagerAdapter) baseFor(name string) (*conf.Path, *conf.Path) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.defaultPaths[name], a.pathTemplate
}

// ReloadFromCameras is the cameras.PathManager seam. It rebuilds the
// path-conf map = defaultPaths + camera-derived specs and calls
// pathManager.ReloadPathConfs.
func (a *pathManagerAdapter) ReloadFromCameras(_ context.Context, specs []cameras.CameraPathSpec) error {
	if a == nil || a.pm == nil {
		return nil
	}
	a.mu.Lock()
	defaults := a.defaultPaths
	tmpl := a.pathTemplate
	a.mu.Unlock()
	merged := make(map[string]*conf.Path, len(defaults)+len(specs))
	for k, v := range defaults {
		merged[k] = v
	}
	for _, spec := range specs {
		if spec.Name == "" {
			continue
		}
		merged[spec.Name] = cameraSpecToConfPath(spec, defaults[spec.Name], tmpl)
	}
	// A path that comes back brings its old recordings back within
	// the sweepers' reach. Hold everything until the investigations'
	// holds have been worked out against the new paths.
	api.InvalidateCaseHolds()
	a.pm.ReloadPathConfs(merged)
	api.RefreshCaseHoldsSoon()
	if a.logger != nil {
		a.logger.Log(logger.Debug,
			"[cameras.bridge] applied %d paths (defaults=%d, cameras=%d)",
			len(merged), len(defaults), len(specs))
	}
	return nil
}

// cameraSpecToConfPath builds a conf.Path from a CameraPathSpec. When
// an existing default conf.Path is supplied for the same name, its
// recording fields are preserved (operator-customized recordPath /
// segment / part / retention overrides survive). Without a base the
// path is built from the validated PathDefaults template — never from
// a zero value, whose empty RTSPUDPSourcePortRange would panic the
// RTSP dialer (source.go).
func cameraSpecToConfPath(spec cameras.CameraPathSpec, base *conf.Path, tmpl *conf.Path) *conf.Path {
	var p conf.Path
	switch {
	case base != nil:
		p = *base
	case tmpl != nil:
		p = *tmpl
	default:
		p.SetDefaults()
	}
	p.Name = spec.Name
	// Publish-type cameras have no source URL; keep the base/template
	// Source ("publisher"). An empty Source would route into the
	// static-source handler and panic the path goroutine.
	if spec.SourceURL != "" {
		p.Source = spec.SourceURL
	}
	// Record fields: leave as-is from base; the per-camera RecordingPolicy
	// is materialized into mediamtx.yml separately by the existing
	// /v1/cameras flow. The pathBridge's job is just to keep the source
	// URL fresh after a credential rotation. Exception: NoRecord specs
	// (the "<name>_sub" grid streams) must never reach the recorder.
	if spec.NoRecord {
		p.Record = false
	}
	return &p
}

// onvifTeardownAdapter satisfies cameras.OnvifTeardown. On
// TeardownCamera(cameraID) it enumerates the onvif manager's active
// subscriptions, filters by camera id, and calls RemoveSubscription
// for each match.
type onvifTeardownAdapter struct {
	mgr    *onvif.Manager
	logger logger.Writer
}

// newOnvifTeardownAdapter wires an adapter against the running onvif
// manager. The cameras package only ever calls TeardownCamera; the
// adapter abstracts the manager surface so cameras doesn't need an
// onvif import.
func newOnvifTeardownAdapter(mgr *onvif.Manager, log logger.Writer) *onvifTeardownAdapter {
	return &onvifTeardownAdapter{mgr: mgr, logger: log}
}

// TeardownCamera implements cameras.OnvifTeardown.
func (a *onvifTeardownAdapter) TeardownCamera(ctx context.Context, cameraID string) error {
	if a == nil || a.mgr == nil || cameraID == "" {
		return nil
	}
	subs := a.mgr.List()
	for _, s := range subs {
		if s.CameraID != cameraID {
			continue
		}
		if err := a.mgr.RemoveSubscription(ctx, s.ID); err != nil && a.logger != nil {
			a.logger.Log(logger.Warn,
				"[cameras.onvif_teardown] camera=%s sub=%s: %v",
				cameraID, s.ID, err)
		}
	}
	return nil
}

// segmentListerAdapter implements retention.SegmentLister against the
// existing internal/recordstore enumeration. It walks every
// camera-backed path's recordings directory, enumerates segments
// matching the encoded recordPath template, and unlinks any whose
// start time precedes horizon.
type segmentListerAdapter struct {
	pathConfs func() map[string]*conf.Path
	camName   func(ctx context.Context, cameraID string) (string, error)
	logger    logger.Writer
}

// newSegmentListerAdapter constructs an adapter. pathConfs returns the
// current conf.Paths map (so the adapter sees up-to-date recordPath
// values after a conf reload), camName resolves a camera id to its
// configured path name (typically the cameras.name column).
func newSegmentListerAdapter(
	pathConfs func() map[string]*conf.Path,
	camName func(ctx context.Context, cameraID string) (string, error),
	log logger.Writer,
) *segmentListerAdapter {
	return &segmentListerAdapter{pathConfs: pathConfs, camName: camName, logger: log}
}

// SweepCamera implements retention.SegmentLister. Returns the number of
// segments removed.
func (a *segmentListerAdapter) SweepCamera(ctx context.Context, cameraID string, horizon time.Time) (int, error) {
	if a == nil || a.pathConfs == nil {
		return 0, nil
	}
	confs := a.pathConfs()
	if confs == nil {
		return 0, nil
	}
	name := cameraID
	if a.camName != nil {
		if resolved, err := a.camName(ctx, cameraID); err == nil && resolved != "" {
			name = resolved
		}
	}
	pathConf, ok := confs[name]
	if !ok || pathConf == nil {
		return 0, nil
	}

	segs, err := recordstore.FindSegments(pathConf, name, nil, nil)
	if err != nil {
		// ErrNoSegmentsFound is benign — nothing to sweep.
		if err == recordstore.ErrNoSegmentsFound {
			return 0, nil
		}
		return 0, err
	}

	removed := 0
	for _, seg := range segs {
		if !seg.Start.Before(horizon) {
			continue
		}
		// A segment being written, or one a clip or case holds, stays
		// even past its policy's retention.
		if recordstore.IsCurrentSegment(seg.Fpath) || segmentIsHeld(seg.Fpath) {
			continue
		}
		if err := os.Remove(seg.Fpath); err != nil && !os.IsNotExist(err) {
			if a.logger != nil {
				a.logger.Log(logger.Warn,
					"[retention.segments] unlink %s: %v", seg.Fpath, err)
			}
			continue
		}
		removed++
	}
	return removed, nil
}

// segmentIsHeld reports whether a clip or case item holds a segment
// file, by asking the predicate the api package registers with the
// record cleaner. Every path that deletes segments must ask it.
func segmentIsHeld(segmentPath string) bool {
	pinned := recordcleaner.SegmentPinPredicate
	return pinned != nil && pinned(segmentPath)
}

// Disk-full cleanup settings (system_settings keys) and their defaults.
const (
	settingPressureEnabled   = "storage_pressure_enabled"
	settingPressureMinFreeGB = "storage_pressure_min_free_gb"
	settingPressureMinKeepH  = "storage_pressure_min_keep_hours"

	defaultPressureMinFreeGB = 10
	defaultPressureMinKeepH  = 1
)

// newPressureSweeper builds the disk-full cleanup: settings come from
// system_settings on every pass, holds from segmentIsHeld, and each
// cleanup is written to the audit log (through audit) and to the
// storage_pressure_last_* settings the client shows.
func newPressureSweeper(
	st *store.Store,
	pathConfs func() map[string]*conf.Path,
	audit func(action, resourceKind, resourceID string, attrs map[string]string),
	log logger.Writer,
) *retention.PressureSweeper {
	return &retention.PressureSweeper{
		PathConfs: pathConfs,
		Config: func(ctx context.Context) retention.PressureConfig {
			enabled, _ := st.SystemSettings.GetBool(ctx, settingPressureEnabled, true)
			gb, _ := st.SystemSettings.GetInt(ctx, settingPressureMinFreeGB, defaultPressureMinFreeGB)
			keep, _ := st.SystemSettings.GetInt(ctx, settingPressureMinKeepH, defaultPressureMinKeepH)
			if gb < 0 {
				gb = 0
			}
			if keep < 0 {
				keep = 0
			}
			return retention.PressureConfig{
				Enabled:      enabled,
				MinFreeBytes: int64(gb) << 30,
				MinKeep:      time.Duration(keep) * time.Hour,
			}
		},
		Pinned: segmentIsHeld,
		Report: func(ctx context.Context, res retention.PressureResult) {
			_ = st.SystemSettings.UpsertMany(ctx, map[string]string{
				"storage_pressure_last_run_at":           time.Now().UTC().Format(time.RFC3339),
				"storage_pressure_last_volume":           res.MountPath,
				"storage_pressure_last_removed_segments": strconv.Itoa(res.SegmentsRemoved),
				"storage_pressure_last_freed_bytes":      strconv.FormatInt(res.BytesFreed, 10),
				"storage_pressure_last_still_low":        strconv.FormatBool(res.StillLow),
			}, "")
			attrs := map[string]string{
				"mount_path":       res.MountPath,
				"segments_removed": strconv.Itoa(res.SegmentsRemoved),
				"bytes_freed":      strconv.FormatInt(res.BytesFreed, 10),
				"still_low":        strconv.FormatBool(res.StillLow),
			}
			if !res.OldestKept.IsZero() {
				attrs["oldest_kept"] = res.OldestKept.UTC().Format(time.RFC3339)
			}
			volumeID := uuid.NewSHA1(uuid.NameSpaceOID, []byte("storage-volume|"+res.MountPath)).String()
			audit("storage.pressure_cleanup", "storage_volume", volumeID, attrs)
		},
		Logger: log,
	}
}

// settingKeepInteresting is the switch "Keep interesting footage
// longer" (system_settings key). It is off unless it is exactly "true".
const settingKeepInteresting = "retention_keep_interesting"

// keepInteresting reads the switch; an error or a value that is not a boolean is off.
func keepInteresting(st *store.Store) func(ctx context.Context) bool {
	return func(ctx context.Context) bool {
		if st == nil || st.SystemSettings == nil {
			return false
		}
		s, err := st.SystemSettings.Get(ctx, settingKeepInteresting)
		return err == nil && s != nil && s.Value == "true"
	}
}

// newTierSweeper builds the tier pass: the switch, holds from segmentIsHeld, and after a
// pass that removed something the retention_tiers_last_* settings and one audit entry.
func newTierSweeper(
	st *store.Store,
	pathConfs func() map[string]*conf.Path,
	audit func(action, resourceKind, resourceID string, attrs map[string]string),
	log logger.Writer,
) *retention.TierSweeper {
	return &retention.TierSweeper{
		Cameras:   st.Cameras,
		Policies:  st.RecordingPolicies,
		Footage:   st.Footage,
		PathConfs: pathConfs,
		Enabled:   keepInteresting(st),
		Pinned:    segmentIsHeld,
		Report: func(ctx context.Context, res retention.TierResult) {
			removed := res.QuietRemoved + res.MotionRemoved
			_ = st.SystemSettings.UpsertMany(ctx, map[string]string{
				"retention_tiers_last_run_at":           time.Now().UTC().Format(time.RFC3339),
				"retention_tiers_last_removed_segments": strconv.Itoa(removed),
				"retention_tiers_last_freed_bytes":      strconv.FormatInt(res.BytesFreed, 10),
			}, "")
			if audit != nil {
				audit("storage.tier_cleanup", "system", "", map[string]string{
					"quiet_removed":  strconv.Itoa(res.QuietRemoved),
					"motion_removed": strconv.Itoa(res.MotionRemoved),
					"bytes_freed":    strconv.FormatInt(res.BytesFreed, 10),
				})
			}
		},
		Logger: log,
	}
}

// pressureTiers is what the disk-full cleanup asks for the footage to
// take first: nothing while the switch is off or when the records
// cannot be read, otherwise the final records with nothing or only
// movement in them that ended at least retention.TierFloor ago.
func pressureTiers(st *store.Store) func(ctx context.Context) map[string]int {
	enabled := keepInteresting(st)
	return func(ctx context.Context) map[string]int {
		if !enabled(ctx) || st.Footage == nil {
			return nil
		}
		ranks, err := st.Footage.Ranks(ctx, time.Now().Add(-retention.TierFloor))
		if err != nil {
			return nil
		}
		return ranks
	}
}

// Compile-time interface satisfaction checks. Catch signature drift at
// build time rather than wiring time.
var (
	_ cameras.PathManager     = (*pathManagerAdapter)(nil)
	_ cameras.OnvifTeardown   = (*onvifTeardownAdapter)(nil)
	_ retention.SegmentLister = (*segmentListerAdapter)(nil)
)

// makeSignedURLFn builds a signed-URL helper closure for the
// notifications dispatcher. The closure produces a URL like
//
//	https://<api host>/v1/events/<id>/snapshot/full?token=<jwt>
//
// where <jwt> is signed with the localauth signing key. Used by
// webhook payloads so consumers can fetch snapshots/clips without a
// pre-arranged auth token.
//
// signingKey is the localauth ECDSA private key; apiAddr is the
// recorder's API listen address (host:port). The closure handles a
// missing key gracefully by returning an empty string — the foundation
// dispatcher tolerates empty URLs (operators without a public IP
// won't surface external links anyway).
type signURLFn = func(eventID, kind string) string

// makeSignedURL returns a signURLFn pinned to apiAddr, minting SP4
// HMAC-signed media URLs (webhook consumers fetch them without auth
// headers; 24h TTL — notification links outlive the SPA's 15min ones).
// A nil signer disables URL surfacing (empty string; the dispatcher
// tolerates it).
func makeSignedURL(apiAddr string, signer *mediasign.Signer) signURLFn {
	return func(eventID, kind string) string {
		if signer == nil {
			return ""
		}
		path := fmt.Sprintf("/v1/media/snapshots/%s/%s", eventID, kind)
		exp, sig := signer.Sign(path, 24*time.Hour)
		base := url.URL{
			Scheme:   "https",
			Host:     apiHostPort(apiAddr),
			Path:     path,
			RawQuery: fmt.Sprintf("exp=%d&sig=%s", exp, sig),
		}
		return base.String()
	}
}

// apiHostPort turns the API listen address into the host:port used in
// links the recorder hands out. A listen address without a host (":9997")
// has no name anyone else could use, so it becomes localhost.
func apiHostPort(apiAddr string) string {
	host, port, err := net.SplitHostPort(apiAddr)
	if err != nil {
		host = ""
		port = "9997"
	}
	if host == "" {
		host = "localhost"
	}
	return net.JoinHostPort(host, port)
}

// apiBaseURL is where the web client is served when the operator has
// not set the external_url setting: the same address the signed media
// links use. Links in case notifications fall back to it.
func apiBaseURL(apiAddr string) string {
	return (&url.URL{Scheme: "https", Host: apiHostPort(apiAddr)}).String()
}

// getSiteName looks up the site_name system_setting, falling back to
// "My NVR" when missing/empty. Used to populate notification payloads.
func getSiteName(ctx context.Context, st *store.Store) string {
	if st == nil || st.SystemSettings == nil {
		return "My NVR"
	}
	row, err := st.SystemSettings.Get(ctx, "site_name")
	if err != nil || row == nil || row.Value == "" {
		return "My NVR"
	}
	return row.Value
}

// resolveCameraName resolves a camera id to its name column. Used by
// segmentListerAdapter to find the right pathConf entry. Returns the
// id unchanged when the lookup fails.
func resolveCameraName(repo *store.CamerasRepo) func(ctx context.Context, id string) (string, error) {
	return func(ctx context.Context, id string) (string, error) {
		if repo == nil {
			return id, nil
		}
		cam, err := repo.GetByID(ctx, id)
		if err != nil || cam == nil {
			return id, err
		}
		return cam.Name, nil
	}
}

// snapshotPathConfs returns a defensive copy of pathManager.pathConfs
// suitable for stashing as the segment lister adapter's "current map"
// callback. The pathManager.pathConfs map is mutated in-place from the
// run() loop; the adapter reads from it concurrently from the retention
// goroutine. The defensive copy prevents map-mutation races while still
// surfacing fresh values after each conf reload.
func snapshotPathConfs(pm *pathManager) map[string]*conf.Path {
	if pm == nil {
		return nil
	}
	// pathManager.pathConfs is set under the run-loop's chReloadConf
	// dispatch; reads from outside the run loop are racy by construction.
	// In practice the read is best-effort: a concurrent reload either
	// shows the old map or the new — both are well-formed because
	// doReloadConf assigns the whole pointer.
	confs := pm.pathConfs
	if confs == nil {
		return nil
	}
	out := make(map[string]*conf.Path, len(confs))
	for k, v := range confs {
		out[k] = v
	}
	return out
}

// pathDefaultsFromConf returns the operator-supplied paths from the
// recorder's loaded conf, minus any that look like camera-managed paths
// (those whose names match a UUID-shaped identifier or a known camera
// name in the store). The returned map is the "base" the
// pathManagerAdapter merges camera-derived specs onto.
//
// Phase 6 v1 is conservative: it includes every path. The caller (Core
// at startup) can refine the base set later if camera-managed paths
// need to be excluded explicitly.
func pathDefaultsFromConf(c *conf.Conf) map[string]*conf.Path {
	if c == nil {
		return nil
	}
	out := make(map[string]*conf.Path, len(c.Paths))
	for k, v := range c.Paths {
		out[k] = v
	}
	return out
}

// loggerWriter is a tiny adapter that satisfies logger.Writer using a
// plain func. Used for retention sweeper logger when Core's *Core is
// already the logger.Writer of choice but we need a child-prefixed
// version.
type loggerWriter struct {
	parent logger.Writer
	prefix string
}

func (l *loggerWriter) Log(level logger.Level, format string, args ...any) {
	if l == nil || l.parent == nil {
		return
	}
	if l.prefix != "" {
		format = l.prefix + format
	}
	l.parent.Log(level, format, args...)
}

// stripIdentityPrefix removes the conf.IdentityDir + "/" prefix from a
// path so log lines stay readable. Used by the TLS reload logger.
func stripIdentityPrefix(path, identityDir string) string {
	if path == "" || identityDir == "" {
		return path
	}
	rel, err := filepath.Rel(identityDir, path)
	if err != nil || strings.HasPrefix(rel, "..") {
		return path
	}
	return rel
}

// defaultRecordingsRoot returns the directory prefix for recordings,
// derived from conf.PathDefaults.RecordPath. The default record path is
// "./recordings/%path/..." so this returns "./recordings"; operators
// who override the recording path get the matching prefix. Returns ""
// when the prefix can't be extracted (e.g., the template starts with
// "%path/..." with no static prefix).
func defaultRecordingsRoot(c *conf.Conf) string {
	if c == nil {
		return ""
	}
	rp := c.PathDefaults.RecordPath
	if rp == "" {
		return ""
	}
	// Strip everything from the first '%' onward; the remaining prefix
	// is the static recordings directory. "./recordings/%path/..." ->
	// "./recordings/".
	idx := strings.Index(rp, "%")
	if idx < 0 {
		return filepath.Dir(rp)
	}
	prefix := rp[:idx]
	prefix = strings.TrimRight(prefix, "/")
	return prefix
}

// discoveryProberAdapter satisfies discovery.Prober with a fresh
// onvif.Discoverer per round (the Discoverer is single-shot).
type discoveryProberAdapter struct{}

func (discoveryProberAdapter) Probe(ctx context.Context) ([]onvif.DiscoveredDevice, error) {
	d := &onvif.Discoverer{}
	return d.Run(ctx)
}

// pathListerAdapter satisfies camerahealth.PathLister off the running
// pathManager. The pointer is swappable (SetPathManager) because core
// recreates the path manager on some conf reloads — pinning it would
// leave the health collector polling a closed instance (same stale-
// snapshot class as the PathBridge F2 bug).
type pathListerAdapter struct {
	mu sync.Mutex
	pm *pathManager
}

// SetPathManager swaps the polled instance. Called by core whenever the
// path manager is (re)created.
func (a *pathListerAdapter) SetPathManager(pm *pathManager) {
	a.mu.Lock()
	a.pm = pm
	a.mu.Unlock()
}

func (a *pathListerAdapter) ListPaths(_ context.Context) ([]camerahealth.PathSnapshot, error) {
	if a == nil {
		return nil, fmt.Errorf("path manager not available")
	}
	a.mu.Lock()
	pm := a.pm
	a.mu.Unlock()
	if pm == nil {
		return nil, fmt.Errorf("path manager not available")
	}
	list, err := pm.APIPathsList()
	if err != nil {
		return nil, err
	}
	out := make([]camerahealth.PathSnapshot, 0, len(list.Items))
	for _, item := range list.Items {
		snap := camerahealth.PathSnapshot{Name: item.Name, Online: item.Online}
		switch {
		case item.ReadyTime != nil:
			snap.LastFrameAt = *item.ReadyTime
		case item.OnlineTime != nil:
			snap.LastFrameAt = *item.OnlineTime
		}
		out = append(out, snap)
	}
	return out, nil
}

// vendorChannelResolver builds the vendorevents.Resolver: store camera
// row → ChannelCamera with the CGI host (hostname only — vendor HTTP
// services live on their default port, not the RTSP port), the
// capability probe's events XAddr, and a late-bound credentials
// closure so plaintext never sits in a struct field.
// camVendors are the camera drivers, shared by everything that needs
// to know what a camera is: the registry remembers what it learns
// about cameras whose record names no make.
var camVendors = drivers.Default()

// makeOf is the camera's make: what its record says, else what the
// drivers have learnt by asking it (which may be nothing yet).
func makeOf(cam *store.Camera) string {
	if strings.TrimSpace(cam.Manufacturer) != "" {
		return cam.Manufacturer
	}
	return camVendors.LearntMake(cam.ID)
}

// identifyForEvents asks an unrecorded camera for its make, for the
// vendor event manager.
func identifyForEvents(ctx context.Context, cc vendorevents.ChannelCamera) string {
	return camVendors.Identified(ctx, camvendor.Camera{
		ID: cc.ID, Host: cc.Host, Credentials: cc.Credentials,
	}).Manufacturer
}

func vendorChannelResolver(st *store.Store, camerasService *cameras.Service) vendorevents.Resolver {
	return func(cam *store.Camera) vendorevents.ChannelCamera {
		cc := vendorevents.ChannelCamera{
			ID:           cam.ID,
			Name:         cam.Name,
			Manufacturer: makeOf(cam),
			OnvifXAddr:   cam.OnvifXAddr,
			Channel:      cam.EventChannel,
		}
		if u, err := url.Parse(cam.SourceURL); err == nil {
			cc.Host = u.Hostname()
		}
		if st != nil {
			if caps, err := st.CameraCapabilities.Get(context.Background(), cam.ID); err == nil {
				var vendor struct {
					EventsXAddr string `json:"events_xaddr"`
				}
				if json.Unmarshal([]byte(caps.VendorCapabilitiesJSON), &vendor) == nil {
					cc.EventsXAddr = vendor.EventsXAddr
				}
			}
		}
		id := cam.ID
		cc.Credentials = func(ctx context.Context) (string, string, error) {
			return camerasService.PlaintextCredentials(ctx, id)
		}
		return cc
	}
}

// notImplementedChannelFactory is the registry stub for vendors whose
// adapters haven't shipped (Hikvision ISAPI, Reolink) — the interface
// contract they'll implement later.
func notImplementedChannelFactory(vendor string) vendorevents.AdapterFactory {
	return func(_ context.Context, cam vendorevents.ChannelCamera) (vendorevents.Adapter, error) {
		return nil, fmt.Errorf("%s event channel not implemented (camera %s): %w",
			vendor, cam.ID, vendorevents.ErrUnsupported)
	}
}

// snapshotCameraResolver builds the snapshots.Resolver: camera id →
// fetch-ladder inputs (vendor host, capability-probe snapshot URI,
// resolved channel, creds closure).
func snapshotCameraResolver(st *store.Store, camerasService *cameras.Service) snapshots.Resolver {
	return func(ctx context.Context, cameraID string) (snapshots.CameraInfo, error) {
		cam, err := st.Cameras.GetByID(ctx, cameraID)
		if err != nil {
			return snapshots.CameraInfo{}, err
		}
		info := snapshots.CameraInfo{
			ID:      cam.ID,
			Name:    cam.Name,
			Channel: vendorevents.SelectChannel(cam.EventChannel, makeOf(cam), cam.OnvifXAddr),
		}
		if u, err := url.Parse(cam.SourceURL); err == nil {
			info.Host = u.Hostname()
		}
		if caps, err := st.CameraCapabilities.Get(ctx, cam.ID); err == nil {
			var vendor struct {
				SnapshotURI string `json:"snapshot_uri"`
			}
			if json.Unmarshal([]byte(caps.VendorCapabilitiesJSON), &vendor) == nil {
				info.SnapshotURI = vendor.SnapshotURI
			}
		}
		id := cam.ID
		info.Credentials = func(cctx context.Context) (string, string, error) {
			return camerasService.PlaintextCredentials(cctx, id)
		}
		return info, nil
	}
}

// snapshotRootFn resolves the snapshot storage root: the operator's
// system_settings value when set, else <recordPath common prefix>/snapshots.
func snapshotRootFn(st *store.Store, defaultRecordPath string) func() string {
	fallback := filepath.Join(recordstore.CommonPath(defaultRecordPath), "snapshots")
	return func() string {
		if st != nil {
			if row, err := st.SystemSettings.Get(context.Background(), "snapshot_root"); err == nil &&
				row != nil && strings.TrimSpace(row.Value) != "" {
				return row.Value
			}
		}
		return fallback
	}
}
