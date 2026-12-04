// Package api contains the API server.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"reflect"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/bluenviron/mediamtx/internal/auth"
	"github.com/bluenviron/mediamtx/internal/cameracred"
	"github.com/bluenviron/mediamtx/internal/cameras"
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/conf"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/discovery"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/extensions"
	"github.com/bluenviron/mediamtx/internal/identity"
	"github.com/bluenviron/mediamtx/internal/listen"
	"github.com/bluenviron/mediamtx/internal/localauth"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/mdns"
	"github.com/bluenviron/mediamtx/internal/mediasign"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/onvif"
	"github.com/bluenviron/mediamtx/internal/protocols/httpp"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/remoteaccess"
	"github.com/bluenviron/mediamtx/internal/retention"
	"github.com/bluenviron/mediamtx/internal/schedule"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/web"
)

const (
	maxInboundConfigSize = 10 * 1024 * 1024
)

func interfaceIsEmpty(i any) bool {
	return reflect.ValueOf(i).Kind() != reflect.Pointer || reflect.ValueOf(i).IsNil()
}

func sortedKeys(paths map[string]*conf.Path) []string {
	ret := make([]string, len(paths))
	i := 0
	for name := range paths {
		ret[i] = name
		i++
	}
	sort.Strings(ret)
	return ret
}

func paramName(ctx *gin.Context) (string, bool) {
	name := ctx.Param("name")

	if len(name) < 2 || name[0] != '/' {
		return "", false
	}

	return name[1:], true
}

type apiAuthManager interface {
	Authenticate(req *auth.Request) (string, *auth.Error)
	AuthenticateWithClaims(req *auth.Request) (string, auth.Claims, *auth.Error)
}

type apiParent interface {
	logger.Writer
	APIConfigSet(conf *conf.Conf)
}

// API is an API server.
type API struct {
	Version        string
	Started        time.Time
	Address        string
	DumpPackets    bool
	Encryption     bool
	ServerKey      string
	ServerCert     string
	AllowOrigins   []string
	TrustedProxies conf.IPNetworks
	ReadTimeout    conf.Duration
	WriteTimeout   conf.Duration
	Conf           *conf.Conf
	AuthManager    apiAuthManager
	Identity       *identity.Identity
	LocalAuth      *localauth.Manager
	MDNS           *mdns.Service
	PathManager    defs.APIPathManager
	RTSPServer     defs.APIRTSPServer
	RTSPSServer    defs.APIRTSPServer
	RTMPServer     defs.APIRTMPServer
	RTMPSServer    defs.APIRTMPServer
	HLSServer      defs.APIHLSServer
	WebRTCServer   defs.APIWebRTCServer
	SRTServer      defs.APISRTServer
	Parent         apiParent

	// Phase 5 wiring: foundation services. Set by Core (Phase 6) via direct
	// struct initialization. May be nil during early bootstrap or in tests
	// — handlers must defensively check before use.
	Store            *store.Store
	CamerasService   *cameras.Service
	EventsService    *events.Service
	ScheduleResolver *schedule.Resolver
	NotifDispatcher  *notifications.Dispatcher
	RetentionMgr     *retention.Manager
	// Extensions is the registry of optional built-in features, nil
	// until core has opened the database.
	Extensions *extensions.Registry
	// Models is the model library; nil when there is no data directory.
	Models *modellib.Library
	Vault  *cameracred.Vault

	// SP2 wiring: LAN discovery cache + ONVIF capability probe.
	// ProbeCapabilitiesFn defaults to onvif.ProbeCapabilities when nil;
	// tests inject fakes.
	Discovery           *discovery.Service
	ProbeCapabilitiesFn func(ctx context.Context, xaddr, username, password string) (*onvif.CapabilityReport, error)

	// SP4 wiring: HMAC signer for short-TTL media URLs (snapshots,
	// clip downloads).
	Signer *mediasign.Signer

	// Phase A B5 test seams: PTZ client + reboot call injection.
	NewPTZClientFn func(xaddr, username, password string) PTZController
	RebootCameraFn func(ctx context.Context, xaddr, username, password string) (string, error)

	// Vendors are the camera drivers (maker APIs, then standards).
	// Nil means the ones the recorder ships with.
	Vendors *camvendor.Registry
	// talk is what two-way audio remembers between requests.
	talk talkState
	// remote is remote access through the cloud; nil when the recorder
	// has no store or identity (api_v1_remote_access.go).
	remote *remoteaccess.Service
	// MicPaths is the path manager: a conversation reads a camera's
	// microphone from its stream through it. Nil means no camera can be
	// listened to.
	MicPaths listen.Paths
	// voiceSt is what the spoken conversations at cameras keep (voice.go).
	voiceSt voiceState

	// EventMediaRoot is the directory event media (snapshots, talk
	// audio) is written under. Nil disables keeping talk audio.
	EventMediaRoot func() string

	// Same-origin media proxy targets ("host:port" of the local HLS /
	// playback listeners). Empty disables the respective proxy. See
	// media_proxy.go.
	HLSProxyTarget      string
	PlaybackProxyTarget string

	httpServer   *httpp.Server
	mutex        sync.RWMutex
	networkProbe *networkProbe

	// Wave 6: software-update applier. Wired by Core at startup when a
	// pinned Raikada release public key is configured. Guarded by
	// a.mutex.
	softwareUpdateApplier softwareUpdateApplierField

	// updatePollState is a process-wide cache of approved update
	// lifecycle rows for this recorder. Read-only access from the
	// /v1/recorder/identity handler.
	updatePollState UpdatePollSnapshot

	// Faces is local face recognition; nil on a recorder without it.
	// Every face feature then reports "not installed".
	Faces FaceFinder
	// MemoryDir is the folder the assistant's profile pictures are kept
	// in (<identity folder>/memory). Empty: pictures cannot be kept.
	MemoryDir string
	// Detections is what local detection sees on a camera at a moment,
	// as JSON; nil without local detection.
	Detections func(cameraID string, at time.Time) json.RawMessage

	// snapshotCapture is the snapshots service's on-demand fetch ladder
	// (vendor CGI → ONVIF URI → live frame grab). Wired by Core via
	// SetSnapshotCapture; the /v1/recorder/cameras/:id/snapshot handler
	// falls back to it when no live HLS muxer is producing (console
	// thumbnails must work for cameras nobody is watching). Guarded by
	// a.mutex.
	snapshotCapture func(ctx context.Context, cameraID string) ([]byte, error)
}

// SetSnapshotCapture wires the on-demand snapshot ladder. Called by
// Core after constructing the snapshots service; nil clears it.
func (a *API) SetSnapshotCapture(fn func(ctx context.Context, cameraID string) ([]byte, error)) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.snapshotCapture = fn
}

// UpdatePollSnapshot is the minimal projection of internal/updatepoll
// State that the API needs. Defined here so internal/api doesn't import
// internal/updatepoll (and vice-versa).
type UpdatePollSnapshot interface {
	Pending() *PendingSoftwareUpdate
	LastPoll() time.Time
}

// PendingSoftwareUpdate mirrors updatepoll.PendingUpdate. Owned by the
// API package because the /v1/recorder/identity wire shape lives here;
// the updatepoll package adapts to it through a thin core-level shim.
type PendingSoftwareUpdate struct {
	LifecycleID    string `json:"lifecycle_id"`
	State          string `json:"state"`
	StateChangedAt string `json:"state_changed_at,omitempty"`
	ManifestID     string `json:"manifest_id,omitempty"`
	Version        string `json:"version,omitempty"`
	Channel        string `json:"channel,omitempty"`
	ReleaseNotes   string `json:"release_notes_url,omitempty"`
}

// SetUpdatePollState wires the update-poll snapshot accessor. Called
// by Core after constructing the poller. nil clears the wiring
// (used by tests).
func (a *API) SetUpdatePollState(s UpdatePollSnapshot) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.updatePollState = s
}

// Initialize initializes API.
//
// Authentication / authorization model (Phase 5 Task 5.9):
//
//   - middlewareAuth runs before every request. It honors the
//     isPreAuthBypassPath list (login, /v1/info, /v1/system/setup-status,
//     /v1/system/info, the SPA static assets) by stashing an
//     unauthenticated principal and letting the handler proceed. All
//     other routes require the auth manager to validate the JWT (or
//     legacy internal/HTTP credentials). On success, the per-request
//     Principal AND an rbac.Claims projection are stored on
//     gin.Context — the latter is what rbac.RequirePerm reads.
//
//   - Existing /v1/* handlers continue to gate via a.requirePermission(...)
//     which reads the legacy Principal.Scope. Phase 5 NEW handlers gate
//     via rbac.RequirePerm(rbac.Perm*, a.auditEmitter()) which reads
//     rbac.Claims.Role. The two coexist; both write the same
//     auth.permission_denied audit row on denial.
//
//   - /v1/health is authenticated but un-gated (no permission required)
//     since it's the standard liveness probe operators run.
func (a *API) Initialize() error {
	router := gin.New()
	router.SetTrustedProxies(a.TrustedProxies.ToTrustedProxies()) //nolint:errcheck

	router.Use(a.middlewarePreflightRequests)
	router.Use(a.middlewareAuth)

	// The Raikada API roots at /v1 per ADR 0009 §D1. MediaMTX's /v3 lineage
	// is not aliased; there is no deprecation window.
	group := router.Group("/v1")

	// /v1/info is anonymous: it surfaces the recorder's tenant_id +
	// version + start time and is the liveness probe operator UIs use
	// before the user authenticates. No permission gate.
	group.GET("/info", a.onInfo)

	// Recorder-local pre-pairing operator authentication (slice
	// 2026-05-06). Login is reachable without authentication via the
	// pre-auth bypass list in middlewareAuth above; password change
	// requires a recorder-local JWT but is intentionally NOT gated on
	// a specific permission so users with must_change_password=true can
	// still rotate.
	group.POST("/recorder/login", a.onV1RecorderLogin)
	group.POST("/recorder/local-users/me/password", a.onV1RecorderLocalUsersMePasswordPost)

	// Phase 5: consumer-friendly auth endpoints. Login/me/password are
	// aliases over the recorder-local authentication path. Logout is new.
	// Login is anonymous (pre-auth bypass list above); the others gate
	// on the standard authenticated principal.
	group.POST("/auth/login", a.onV1AuthLogin)
	group.POST("/auth/logout", a.onV1AuthLogout)
	group.POST("/auth/password", a.onV1AuthPassword)
	group.POST("/auth/refresh", a.onV1AuthRefresh)
	group.GET("/auth/me", a.onV1AuthMe)

	// Phase 5 Task 5.2: per-camera credentials, probe, health,
	// recording-state. Additive surfaces alongside the existing /v1/cameras
	// CRUD which remains rooted in the path manager.
	a.registerV1CameraExtensions(group)

	// SP2: LAN discovery + adopt + capability probe.
	a.registerV1Discovery(group)

	// SP4: signed media fetch + event-to-clip.
	a.registerV1Media(group)

	// Phase A B5: PTZ + camera reboot.
	a.registerV1PTZ(group)

	// Two-way audio: talk to a camera's loudspeaker.
	a.registerV1Talk(group)

	// Spoken conversations with a visitor at a camera.
	a.registerV1Voice(group)

	// Phase A B6: camera stats + per-user UI prefs.
	a.registerV1StatsPrefs(group)

	// Phase 5 Task 5.3: camera groups CRUD.
	a.registerV1CameraGroups(group)

	// Phase 5 Task 5.4: recording policy schedule windows.
	a.registerV1RecordingSchedules(group)

	// Phase 5 Task 5.5: events ack + SSE stream + event-types + event-retention.
	a.registerV1EventsExtensions(group)

	// Phase 5 Task 5.6: notification targets/subs/outbox + test endpoint.
	a.registerV1Notifications(group)

	// Phase 5 Task 5.7: system settings/TLS/retention sweep + anonymous
	// setup-status/info probes.
	a.registerV1SystemEndpoints(group)

	// Phase 5 Task 5.8: audit log export/purge + user management.
	a.registerV1AuditExtensions(group)
	a.registerV1AuditAnalysis(group)
	a.registerV1Frames(group)
	a.registerV1Footage(group)
	a.registerV1Extensions(group)
	a.registerV1Models(group)
	a.registerV1AI(group)
	a.registerV1Cases(group)
	a.registerV1Incidents(group)
	a.registerV1CaseExports(group)
	a.registerV1CaseChat(group)
	a.registerV1Users(group)
	a.registerV1RemoteAccess(group)

	// Auth endpoint renamed mechanism-neutrally per ADR 0009 §D7.
	// ADR 0011 picked JWT/JWKS for user-facing flows and mTLS X.509
	// for service-to-service connections; the mechanism-neutral name
	// was kept anyway because the endpoint signals "refresh your
	// cached issuer material now" — the JWKS endpoint URL today, but
	// extensible to additional issuer-material kinds (e.g., the trust
	// roots for mTLS validation) without a rename. System-level
	// operation; no permission gate (the auth manager itself is the
	// caller).
	group.POST("/auth/refresh-issuer-material", a.onV1AuthRefreshIssuerMaterial)

	// Per-route ADR 0010 permission gating per slice 4-D. Each
	// /v1 endpoint names its required permission; the requirePermission
	// middleware short-circuits on denial with auth.permission_denied
	// + 403. guardAdminAction (ADR 0006 D6 buffer-degraded gate) is
	// orthogonal and applied inside the handler bodies for write paths.

	// Cameras (ADR 0009 §D5 Cameras).
	group.GET("/cameras", a.requirePermission("camera.list"), a.onV1CamerasList)
	group.GET("/cameras/:id", a.requirePermission("camera.read"), a.onV1CamerasGet)
	group.POST("/cameras", a.requirePermission("camera.create"), a.onV1CamerasPost)
	group.PATCH("/cameras/:id", a.requirePermission("camera.update"), a.onV1CamerasPatch)
	group.PUT("/cameras/:id", a.requirePermission("camera.update"), a.onV1CamerasPut)
	group.DELETE("/cameras/:id", a.requirePermission("camera.delete"), a.onV1CamerasDelete)
	// Pre-flight reachability probe for the manual-add UI; treated as
	// part of the create flow.
	group.POST("/cameras/probe", a.requirePermission("camera.create"), a.onV1CamerasProbe)

	// Recording policies (ADR 0009 §D5 Recording policies).
	group.GET("/recording-policies", a.requirePermission("policy.list"), a.onV1RecordingPoliciesList)
	group.GET("/recording-policies/:id", a.requirePermission("policy.read"), a.onV1RecordingPoliciesGet)
	group.POST("/recording-policies", a.requirePermission("policy.create"), a.onV1RecordingPoliciesPost)
	group.PATCH("/recording-policies/:id", a.requirePermission("policy.update"), a.onV1RecordingPoliciesPatch)
	group.DELETE("/recording-policies/:id", a.requirePermission("policy.delete"), a.onV1RecordingPoliciesDelete)

	// Streams (ADR 0009 §D5 Streams) — unified runtime-session surface
	// folding 25 protocol-specific endpoints into 3.
	group.GET("/streams", a.requirePermission("stream.list"), a.onV1StreamsList)
	group.GET("/streams/:id", a.requirePermission("stream.read"), a.onV1StreamsGet)
	group.DELETE("/streams/:id", a.requirePermission("stream.kick"), a.onV1StreamsDelete)

	// Recordings (ADR 0009 §D5 Recordings).
	group.GET("/recordings", a.requirePermission("recording.list"), a.onV1RecordingsList)
	group.GET("/recordings/:id", a.requirePermission("recording.read"), a.onV1RecordingsGet)
	group.GET("/recordings/:id/playback", a.requirePermission("recording.playback"), a.onV1RecordingsPlayback)
	group.DELETE("/recordings/:id", a.requirePermission("recording.delete"), a.onV1RecordingsDelete)

	// Recording segments (ADR 0009 §D5 Recording segments).
	group.GET("/recording-segments", a.requirePermission("recording_segment.list"), a.onV1RecordingSegmentsList)
	group.GET("/recording-segments/:id", a.requirePermission("recording_segment.read"), a.onV1RecordingSegmentsGet)
	group.DELETE("/recording-segments/:id", a.requirePermission("recording_segment.delete"), a.onV1RecordingSegmentsDelete)

	// Events (ADR 0009 §D5 Events).
	group.GET("/events", a.requirePermission("event.list"), a.onV1EventsList)
	group.GET("/events/:id", a.requirePermission("event.read"), a.onV1EventsGet)

	// Audit log (ADR 0006). GET-only — the chain is append-only.
	// Pre-slice-4-D this endpoint was ungated — closing that hole
	// per ADR 0010 D2's audit.read permission.
	group.GET("/audit", a.requirePermission("audit.read"), a.onV1AuditList)

	// Clips (ADR 0009 §D5 follow-up; recorder-authoritative for
	// preparation per ARCHITECTURE.md §5 item 6).
	group.POST("/clips", a.requirePermission("clip.create"), a.onV1ClipsPost)
	group.GET("/clips", a.requirePermission("clip.list"), a.onV1ClipsList)
	group.GET("/clips/:id", a.requirePermission("clip.read"), a.onV1ClipsGet)
	group.DELETE("/clips/:id", a.requirePermission("clip.delete"), a.onV1ClipsDelete)
	group.GET("/clips/:id/download", a.requirePermission("clip.download"), a.onV1ClipsDownload)

	// Health (ADR 0009 §D5 Health). ADR 0011 D7 documents this as an
	// explicitly-anonymous path when configured open via
	// globalAuthOpenURLs; the recorder treats it as authenticated
	// today via middlewareAuth, but we don't gate further on a
	// permission since /v1/health is the standard liveness/readiness
	// probe.
	group.GET("/health", a.onV1HealthGet)

	// Storage volumes (ADR 0009 §D5 Storage volumes).
	group.GET("/storage-volumes", a.requirePermission("storage.list"), a.onV1StorageVolumesList)
	// Per-content-type rollup landed Wave 5 (2026-05-06 amendment;
	// see RecordingSegment.content_type). Registered before the
	// `:id` variant so the literal path doesn't collide with UUID
	// parsing in onV1StorageVolumesGet.
	group.GET("/storage-volumes/breakdown", a.requirePermission("storage.read"), a.onV1StorageVolumesBreakdown)
	group.GET("/storage-volumes/:id", a.requirePermission("storage.read"), a.onV1StorageVolumesGet)

	// Recorder-localized escape hatch (ADR 0009 §D6).
	group.GET("/recorder/config", a.requirePermission("recorder_config.read"), a.onV1RecorderConfigGet)
	group.PATCH("/recorder/config", a.requirePermission("recorder_config.manage"), a.onV1RecorderConfigPatch)
	// Identity card (UI-driven; small additive surface that pairs the
	// hostname/timezone read-only signals with the operator-set
	// location field on conf.ServerLocation).
	group.GET("/recorder/identity", a.requirePermission("recorder_config.read"), a.onV1RecorderIdentityGet)
	group.PATCH("/recorder/identity", a.requirePermission("recorder_config.manage"), a.onV1RecorderIdentityPatch)
	// System actions for the Settings page. Admin-gated + audited.
	// config-restore is intentionally absent (see api_v1_recorder_system.go).
	group.POST("/recorder/reboot", a.requirePermission("recorder_config.manage"), a.onV1RecorderRebootPost)
	group.GET("/recorder/config-backup", a.requirePermission("recorder_config.manage"), a.onV1RecorderConfigBackup)
	group.POST("/recorder/config-restore", a.requirePermission("recorder_config.manage"), a.onV1RecorderConfigRestore)
	group.GET("/recorder/network-info", a.requirePermission("health.read"), a.onV1RecorderNetworkInfo)
	// Wave 7 / ADR 0015 device-lifecycle:
	//   - factory-wipe    (D8)  destructive, two-stage confirmation
	//   - recovery-bundle (D19) signed manifest, no private keys
	group.POST("/recorder/factory-wipe", a.requirePermission("device_lifecycle.manage"), a.onV1RecorderFactoryWipePost)
	group.POST("/recorder/recovery-bundle", a.requirePermission("device_lifecycle.manage"), a.onV1RecorderRecoveryBundleExport)
	// Wave 6: software-update apply endpoint.
	group.POST("/recorder/software-updates/apply", a.requirePermission("software_update.manage"), a.onV1RecorderSoftwareUpdateApplyPost)
	// Diagnostics suite (cross-platform; no shell-outs). ping + ntp
	// are recorder-config-manage; rtsp-probe targets a camera and
	// is gated on camera.create (the typical caller is the manual-add
	// wizard reaching for a still-being-defined camera).
	group.POST("/diagnostics/ping", a.requirePermission("recorder_config.manage"), a.onV1DiagnosticsPing)
	group.POST("/diagnostics/ntp", a.requirePermission("recorder_config.manage"), a.onV1DiagnosticsNTP)
	group.POST("/diagnostics/rtsp-probe", a.requirePermission("camera.create"), a.onV1DiagnosticsRTSPProbe)
	group.GET("/recorder/camera-defaults", a.requirePermission("recorder_config.read"), a.onV1RecorderCameraDefaultsGet)
	group.PATCH("/recorder/camera-defaults", a.requirePermission("recorder_config.manage"), a.onV1RecorderCameraDefaultsPatch)
	group.GET("/recorder/cameras/:id/source-config", a.requirePermission("recorder_config.read"), a.onV1RecorderCameraSourceConfigGet)
	group.PATCH("/recorder/cameras/:id/source-config", a.requirePermission("recorder_config.manage"), a.onV1RecorderCameraSourceConfigPatch)
	group.GET("/recorder/cameras/:id/hooks", a.requirePermission("recorder_config.read"), a.onV1RecorderCameraHooksGet)
	group.PATCH("/recorder/cameras/:id/hooks", a.requirePermission("recorder_config.manage"), a.onV1RecorderCameraHooksPatch)
	// Per-camera motion-detection config (Wave 4). Recorder-local
	// escape hatch — see canonical-divergences.md "motion_config" entry.
	group.GET("/recorder/cameras/:id/motion-config", a.requirePermission("recorder_config.read"), a.onV1RecorderCameraMotionConfigGet)
	group.PATCH("/recorder/cameras/:id/motion-config", a.requirePermission("recorder_config.manage"), a.onV1RecorderCameraMotionConfigPatch)
	group.POST("/recorder/cameras/:id/motion-config/test", a.requirePermission("recorder_config.manage"), a.onV1RecorderCameraMotionConfigTest)

	if !interfaceIsEmpty(a.HLSServer) {
		// HLS muxer state mirrors the canonical Stream surface; gate
		// on stream.list / stream.read to keep it consistent with
		// /v1/streams (HLS muxers are one stream-runtime detail).
		group.GET("/recorder/hls-muxers", a.requirePermission("stream.list"), a.onV1RecorderHLSMuxersList)
		group.GET("/recorder/hls-muxers/:id", a.requirePermission("stream.read"), a.onV1RecorderHLSMuxersGet)
		// Live snapshot is a live-view operation per ADR 0010 D2.
		group.GET("/recorder/cameras/:id/snapshot", a.requirePermission("camera.live.view"), a.auditFramesServed("snapshot"), a.onV1RecorderCameraSnapshot)
	}

	// ONVIF subsystem (Wave 3). Discovery + device-info gate on
	// camera.create — same gate as /v1/cameras/probe and the manual-
	// add wizard. Event subscriptions gate on event.read since
	// subscribing is a "read events from this camera" right.
	group.POST("/onvif/discover", a.requirePermission("camera.create"), a.onV1OnvifDiscover)
	group.POST("/onvif/device-info", a.requirePermission("camera.create"), a.onV1OnvifDeviceInfo)
	group.GET("/onvif/event-subscriptions", a.requirePermission("event.read"), a.onV1OnvifEventSubscriptionsList)
	group.POST("/onvif/event-subscriptions", a.requirePermission("event.read"), a.onV1OnvifEventSubscriptionsPost)
	group.DELETE("/onvif/event-subscriptions/:id", a.requirePermission("event.read"), a.onV1OnvifEventSubscriptionsDelete)

	// Same-origin media proxy (/hls/*, /playback/*) so the HTTPS
	// console can reach the plain-HTTP media listeners without mixed
	// content. Authenticated like /v1 (bearer, or the session cookie
	// promoted in middlewareAuth).
	a.registerMediaProxies(router)

	// Static SPA bundle. Registered AFTER the /v1 group so the API
	// surface takes precedence; gin's NoRoute catches every other
	// GET and serves the SPA's index.html so hash-routed deep links
	// work. See internal/web/web.go.
	if err := web.Register(router); err != nil {
		return fmt.Errorf("registering embedded web UI: %w", err)
	}

	a.httpServer = &httpp.Server{
		Address:           a.Address,
		AllowOrigins:      a.AllowOrigins,
		DumpPackets:       a.DumpPackets,
		DumpPacketsPrefix: "api_server_conn",
		ReadTimeout:       time.Duration(a.ReadTimeout),
		WriteTimeout:      time.Duration(a.WriteTimeout),
		Encryption:        a.Encryption,
		ServerCert:        a.ServerCert,
		ServerKey:         a.ServerKey,
		Handler:           router,
		Parent:            a,
	}
	err := a.httpServer.Initialize()
	if err != nil {
		return err
	}

	a.startRemoteAccess(router)

	str := "listener opened on " + a.Address
	if !a.Encryption {
		str += " (TCP/HTTP)"
	} else {
		str += " (TCP/HTTPS)"
	}
	a.Log(logger.Info, str)

	return nil
}

// Close closes the API.
func (a *API) Close() {
	a.Log(logger.Info, "listener is closing")
	a.talk.hangUp()
	if a.remote != nil {
		a.remote.Close()
	}
	a.httpServer.Close()
}

// Log implements logger.Writer.
func (a *API) Log(level logger.Level, format string, args ...any) {
	if a.Parent == nil {
		return
	}
	a.Parent.Log(level, "[API] "+format, args...)
}

func (a *API) writeError(ctx *gin.Context, status int, err error) {
	// show error in logs
	a.Log(logger.Error, err.Error())

	// add error to response
	ctx.AbortWithStatusJSON(status, &defs.APIError{
		Status: defs.APIErrorStatusError,
		Error:  err.Error(),
	})
}

func (a *API) writeErrorNoLog(ctx *gin.Context, status int, err error) {
	ctx.AbortWithStatusJSON(status, &defs.APIError{
		Status: defs.APIErrorStatusError,
		Error:  err.Error(),
	})
}

func (a *API) writeOK(ctx *gin.Context) {
	ctx.JSON(http.StatusOK, &defs.APIOK{Status: defs.APIOKStatusOK})
}

func (a *API) middlewarePreflightRequests(ctx *gin.Context) {
	if ctx.Request.Method == http.MethodOptions &&
		ctx.Request.Header.Get("Access-Control-Request-Method") != "" {
		ctx.Header("Access-Control-Allow-Methods", "OPTIONS, GET, POST, PATCH, DELETE")
		ctx.Header("Access-Control-Allow-Headers", "Authorization, Content-Type")
		ctx.AbortWithStatus(http.StatusNoContent)
		return
	}
}

// preAuthBypassPaths lists request paths that must reach their handler
// without going through the auth manager — pre-pairing auth slice
// 2026-05-06.
//
//   - SPA static assets (`/`, `/assets/*`, `/logo.png`): the login screen
//     itself must render before the operator has a token. The static
//     surface carries no privileged data.
//   - POST /v1/recorder/login: the operator can't authenticate to
//     authenticate. Per AGENTS.md §10 ("New endpoints must default to
//     authenticated access. Anonymous access is opt-in per path") the
//     login endpoint is the deliberate opt-in.
//   - GET /v1/info: already declared anonymous in the route table
//     (operator-UI liveness probe pre-login). Listed here for clarity.
//
// Anything else falls through to authentication. The list is path-
// prefix matched; route-shape changes must update this list explicitly.
func isPreAuthBypassPath(method, path string) bool {
	if method == http.MethodPost && (path == "/v1/recorder/login" || path == "/v1/auth/login") {
		return true
	}
	// The cloud exchange authenticates by the token in its body, and
	// answers only requests that arrived over the remote access tunnel.
	if method == http.MethodPost && path == cloudExchangePath {
		return true
	}
	if method != http.MethodGet {
		return false
	}
	// SPA static surface.
	if path == "/" || path == "/index.html" || path == "/logo.png" || path == "/favicon.ico" {
		return true
	}
	if len(path) >= len("/assets/") && path[:len("/assets/")] == "/assets/" {
		return true
	}
	// Anonymous /v1/info, /v1/system/setup-status, /v1/system/info — the
	// operator-UI liveness/setup probes used pre-login per Phase 5.
	// SP4 signed media URLs authenticate via HMAC signature, not JWT
	// (img tags / webhook consumers can't send headers).
	if strings.HasPrefix(path, "/v1/media/") {
		return true
	}
	if path == "/v1/info" || path == "/v1/system/setup-status" || path == "/v1/system/info" {
		return true
	}
	return false
}

func (a *API) middlewareAuth(ctx *gin.Context) {
	if isPreAuthBypassPath(ctx.Request.Method, ctx.Request.URL.Path) {
		// Pre-auth bypass: stash the unauthenticated principal so
		// downstream handlers (the login endpoint) get a defined
		// principal value rather than panicking.
		setPrincipalOnContext(ctx, unauthenticatedPrincipal())
		ctx.Next()
		return
	}

	// Phase A B1: EventSource cannot send Authorization headers, so
	// the SSE route — and ONLY that route — accepts the bearer token
	// as ?access_token=. Promote it into the header before the normal
	// credential extraction; all other routes stay header/cookie-only.
	// A browser WebSocket has the same limitation, so a camera's talk
	// stream takes the token the same way.
	if (ctx.Request.URL.Path == "/v1/events/stream" || isTalkStreamPath(ctx.Request.URL.Path)) &&
		ctx.Request.Header.Get("Authorization") == "" {
		if qt := ctx.Query("access_token"); qt != "" {
			ctx.Request.Header.Set("Authorization", "Bearer "+qt)
		}
	}

	// Media proxy paths: native <video> elements can't set an
	// Authorization header. hls.js sets one per-request (preferred,
	// always-fresh token); the <video src> paths fall back to
	// ?access_token= or the login session cookie. Promote whichever is
	// present for these routes only.
	if isMediaProxyPath(ctx.Request.URL.Path) &&
		ctx.Request.Header.Get("Authorization") == "" {
		if qt := ctx.Query("access_token"); qt != "" {
			ctx.Request.Header.Set("Authorization", "Bearer "+qt)
		} else if ck, err := ctx.Request.Cookie(sessionCookieName); err == nil && ck.Value != "" {
			ctx.Request.Header.Set("Authorization", "Bearer "+ck.Value)
		}
	}

	// A case ZIP is fetched by a plain link so the browser can save a
	// file of any size straight to disk; a link cannot send a header.
	// The download is a read, so the login session cookie is enough.
	if ctx.Request.Method == http.MethodGet && isCaseExportDownloadPath(ctx.Request.URL.Path) &&
		ctx.Request.Header.Get("Authorization") == "" {
		if ck, err := ctx.Request.Cookie(sessionCookieName); err == nil && ck.Value != "" {
			ctx.Request.Header.Set("Authorization", "Bearer "+ck.Value)
		}
	}

	req := &auth.Request{
		Action:      conf.AuthActionAPI,
		Query:       ctx.Request.URL.RawQuery,
		Credentials: httpp.Credentials(ctx.Request),
		IP:          net.ParseIP(ctx.ClientIP()),
	}

	_, claims, err := a.AuthManager.AuthenticateWithClaims(req)
	if err != nil {
		if err.AskCredentials {
			ctx.Header("WWW-Authenticate", `Basic realm="mediamtx"`)
			a.writeErrorNoLog(ctx, http.StatusUnauthorized, fmt.Errorf("authentication error"))
			return
		}

		a.Log(logger.Info, "connection %v failed to authenticate: %v", httpp.RemoteAddr(ctx), err.Wrapped)

		// Publish an auth.failed_login Event alongside the existing log
		// line. Source IP is the only attribute we surface; user
		// identifier is intentionally omitted (a failed-login event
		// must never carry the attempted credential's user field, per
		// data-classification.md / AGENTS.md §9 "never log credentials").
		a.publishEvent(defs.EventInput{
			Kind:        "auth.failed_login",
			Severity:    defs.EventSeverityWarning,
			SubjectKind: defs.EventSubjectKindSession,
			Message:     "API authentication failed",
			Attributes: map[string]string{
				"remote_addr": httpp.RemoteAddr(ctx),
			},
		})
		// Audit chain entry per ADR 0006 D1: every authentication
		// attempt is audited, success and failure both. This is
		// security-focused and lives alongside (not in place of) the
		// auth.failed_login Event. ActorID is omitted: a failed-login
		// audit entry must never carry the attempted credential's user
		// field per data-classification.md cross-cutting rule 8.
		a.emitAuthDecision(
			defs.AuditOutcomeFailure,
			defs.AuditActorKindUnauthenticated,
			"",
			httpp.RemoteAddr(ctx),
			"",
			map[string]string{"reason": "authentication failed"},
		)

		// On the failure path no Principal is set; downstream code is
		// aborted via writeErrorNoLog so it should never read it, but
		// principalFromContext returns the unauthenticated principal
		// defensively if it does.

		// wait some seconds to delay brute force attacks
		<-time.After(auth.PauseAfterError)

		a.writeErrorNoLog(ctx, http.StatusUnauthorized, fmt.Errorf("authentication error"))
		return
	}

	// Build the per-request Principal from the parsed auth claims and
	// stash it on the gin.Context for downstream handlers per ADR
	// 0011's recorder-side validation contract. The pre-OQ10
	// internal/HTTP auth paths produce a zero-value Claims (with
	// Method set) which maps to a service-account principal with
	// empty Scope; the JWT path produces a real ADR 0011 D2 principal.
	principal := principalFromAuthClaims(claims, a.globalPIIReadGrant())

	// Phase A B2: when the auth manager authenticates but projects no
	// JWT claims (legacy internal auth, harnesses), and the request
	// carries a recorder-local bearer, adopt the token's own verified
	// claims — sub + scope — so role-based enforcement is exact
	// instead of the legacy synthetic-admin service account.
	if principal.Sub == "" && a.LocalAuth != nil {
		if raw := strings.TrimPrefix(ctx.GetHeader("Authorization"), "Bearer "); raw != "" && raw != ctx.GetHeader("Authorization") {
			if mc, verr := a.LocalAuth.VerifyToken(raw); verr == nil {
				sub, _ := mc["sub"].(string)
				if sub != "" {
					var scope []string
					if rawScope, ok := mc["scope"].([]any); ok {
						for _, s := range rawScope {
							if str, ok := s.(string); ok {
								scope = append(scope, str)
							}
						}
					}
					tenant, _ := mc["tenant_id"].(string)
					principal = &Principal{
						Sub:           sub,
						TenantID:      tenant,
						PrincipalKind: defs.AuditActorKindLocalUser,
						Scope:         scope,
					}
				}
			}
		}
	}

	// ADR 0010 D6 amendment scope_kind validation: when the JWT
	// presents a scope_kind + scope_target_id, validate against the
	// recorder's tier identity. tenant must match Conf.TenantID;
	// recording_server must match the recorder's own UUIDv7;
	// site logs+accepts pre-pairing-aware site_id (recorder doesn't
	// persist a site_id today); organization is not enforced at the
	// recorder. On mismatch / unknown kind: replace the principal with
	// the unauthenticated principal, emit an auth.permission_denied
	// audit, and return 401.
	if principal.ScopeKind != "" {
		outcome, diag := validateScopeKind(
			principal.ScopeKind,
			principal.ScopeTargetID,
			a.tenantID(),
			a.recorderSiteID(),
			a.recorderID(),
		)
		switch outcome {
		case scopeKindOutcomeMismatch, scopeKindOutcomeUnknownKind:
			a.Log(logger.Info, "scope_kind validation failed: %s", diag)
			a.emitAudit(defs.AuditLogEntryInput{
				ActorKind:    principal.PrincipalKind,
				ActorID:      principal.Sub,
				Action:       "auth.permission_denied",
				Outcome:      defs.AuditOutcomeDenied,
				ResourceKind: "session",
				Attributes: map[string]string{
					"reason":          string(outcome),
					"diagnostic":      diag,
					"scope_kind":      principal.ScopeKind,
					"scope_target_id": principal.ScopeTargetID,
					"severity":        string(defs.EventSeverityInfo),
				},
			})
			a.writeErrorNoLog(ctx, http.StatusForbidden,
				fmt.Errorf("scope_kind validation failed"))
			return
		case scopeKindOutcomeSiteUnknownAccepted:
			a.Log(logger.Warn, "scope_kind=site accepted with unknown recorder site_id; tighten when site_id awareness lands")
		}
	}

	setPrincipalOnContext(ctx, principal)
	// Phase 5 wiring: also stash the rbac.Claims projection so the new
	// rbac.RequirePerm middleware can consume it directly. Roles are
	// derived from the principal's Scope per claimsFromPrincipal; bootstrap
	// admins read RoleAdmin, MediaMTX internal/HTTP auth callers read
	// RoleAdmin (legacy compat), everything else falls back to Viewer.
	ctx.Set(rbac.ClaimsContextKey, claimsFromPrincipal(principal))

	// Successful authentication: emit an audit entry per ADR 0006 D1.
	// Now that ADR 0011 is Accepted, the resolved Principal carries
	// PrincipalKind and (for JWT-authed requests) the user UUID. The
	// pre-OQ10 internal/HTTP auth path produces PrincipalKind =
	// service_account with an empty Sub, preserving the prior
	// behavior; JWT requests now produce the real cloud_user /
	// local_user / service_account actor kind from the token's
	// principal_kind claim. No per-request auth.session_started Event
	// (semantic mismatch — see note below); the audit entry is the
	// security-focused record.
	auditActorKind := principal.PrincipalKind
	if auditActorKind == defs.AuditActorKindUnauthenticated {
		// Defensive: if the auth manager accepted the request but
		// the token's principal_kind was missing or unrecognized,
		// fall back to service_account so the audit entry doesn't
		// claim the request was unauthenticated when it wasn't.
		auditActorKind = defs.AuditActorKindServiceAccount
	}
	a.emitAuthDecision(
		defs.AuditOutcomeSuccess,
		auditActorKind,
		principal.Sub,
		httpp.RemoteAddr(ctx),
		"",
		nil,
	)

	// auth.session_started Event per ADR 0011 §"Consequences": same-jti
	// requests deduplicate to the same logical session, so we emit once
	// on first-seen and skip on subsequent requests bearing the same
	// jti. Pre-ADR-0011 internal/HTTP auth paths produce an empty jti
	// (RawJTI == "") and don't carry session lifecycle — Touch returns
	// false for empty jti so they never emit. See session_tracker.go.
	if jtiSessions.Touch(principal.RawJTI, time.Now()) {
		a.publishEvent(defs.EventInput{
			Kind:        "auth.session_started",
			Severity:    defs.EventSeverityInfo,
			SubjectKind: defs.EventSubjectKindUser,
			SubjectID:   principal.Sub,
			Message:     "authentication session started",
			Attributes: map[string]string{
				"principal_kind":     string(principal.PrincipalKind),
				"jti":                principal.RawJTI,
				"client_fingerprint": principal.ClientFingerprint,
			},
		})
	}
}

func (a *API) onInfo(ctx *gin.Context) {
	ctx.JSON(http.StatusOK, &defs.APIInfo{
		TenantID: a.tenantID(),
		Version:  a.Version,
		Started:  a.Started,
	})
}

// onV1AuthRefreshIssuerMaterial handles POST /v1/auth/refresh-issuer-material.
// Consumer NVR no longer pulls remote JWKS; the endpoint is preserved as a
// no-op so existing clients can call it without 404'ing.
func (a *API) onV1AuthRefreshIssuerMaterial(ctx *gin.Context) {
	a.writeOK(ctx)
}

// ReloadConf is called by core.
func (a *API) ReloadConf(conf *conf.Conf) {
	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.Conf = conf
}
