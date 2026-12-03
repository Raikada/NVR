package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/frames/framestest"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/store"
)

// footageDescribeEnv is a recorder with one camera, one real recorded
// segment of five seconds, and a describer whose waits can be told
// apart without sleeping.
type footageDescribeEnv struct {
	*footageSearchEnv
	d     *footageDescriber
	cam   string
	start time.Time
	path  string

	mu   sync.Mutex
	logs []string
}

const (
	footageTestIdle    = 11 * time.Millisecond
	footageTestPause   = 22 * time.Millisecond
	footageTestBackoff = 33 * time.Millisecond
)

func newFootageDescribeEnv(t *testing.T) *footageDescribeEnv {
	t.Helper()
	env := &footageDescribeEnv{footageSearchEnv: newFootageSearchEnv(t)}
	env.api.Parent = &testParent{log: func(level logger.Level, format string, args ...any) {
		env.mu.Lock()
		defer env.mu.Unlock()
		env.logs = append(env.logs, fmt.Sprintf("%d ", level)+fmt.Sprintf(format, args...))
	}}
	env.cam = cameraIDFromPathName("cam1")
	env.start = time.Date(2026, 12, 1, 14, 0, 0, 0, time.Local)
	env.path = filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000000.mp4")
	require.NoError(t, os.MkdirAll(filepath.Dir(env.path), 0o755))
	framestest.WriteSegment(t, env.path, 50, true)
	require.NoError(t, env.api.Store.Cameras.Insert(context.Background(), &store.Camera{
		ID: env.cam, Name: "cam1", DisplayName: "Front door", SourceType: "rtsp",
		SourceURL: "rtsp://example.invalid/s", Enabled: true,
	}))
	env.d = env.api.newFootageDescriber()
	env.d.waits = footageDescribeWaits{Idle: footageTestIdle, Pause: footageTestPause, Backoff: footageTestBackoff}
	return env
}

// assistantOn connects a provider and switches the assistant on, the
// way the Extensions page does.
func (e *footageDescribeEnv) assistantOn(t *testing.T) {
	t.Helper()
	res, body := e.do(t, http.MethodPost, "/v1/ai/connections", defs.AIConnectionCreate{
		Provider: "anthropic", APIKey: e.provider.goodKey,
	})
	require.Equal(t, http.StatusCreated, res.StatusCode, string(body))
	on := true
	res, body = e.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &on})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
}

func (e *footageDescribeEnv) at(seconds float64) time.Time {
	return e.start.Add(time.Duration(seconds * float64(time.Second)))
}

// waiting writes the record of the test segment, waiting for a
// description, with eight moments so the six-frame limit shows.
func (e *footageDescribeEnv) waiting(t *testing.T) *store.FootageSegment {
	t.Helper()
	seg := store.FootageSegment{
		CameraID: e.cam, Path: e.path, StartedAt: e.start, EndedAt: e.at(5), Final: true,
		WatchedPct: 100, MotionPct: 12, ActiveMinutes: 1,
		Objects: []store.FootageCount{{Label: "person", Kind: "person", Count: 2}, {Label: "car", Kind: "vehicle", Count: 1}},
		Events:  []store.FootageCount{{Label: "doorbell", Count: 1}},
		Kinds:   []string{"doorbell", "person", "vehicle"},
		Class:   store.FootageInteresting, DescState: store.FootageDescWanted,
	}
	for i := 0; i < 8; i++ {
		what := "person"
		if i == 7 {
			what = "doorbell"
		}
		seg.Moments = append(seg.Moments, store.FootageMoment{At: e.at(0.5 + 0.5*float64(i)), What: what})
	}
	return footageSeed(t, e.api.Store, seg, "")
}

// event stores an event at the test camera, made by source.
func (e *footageDescribeEnv) event(t *testing.T, typeID, source string, at time.Time) {
	t.Helper()
	require.NoError(t, e.api.Store.Events.Insert(context.Background(), &store.Event{
		ID: fmt.Sprintf("ev-%s-%s-%d", typeID, source, at.UnixNano()), CameraID: e.cam, TypeID: typeID,
		Source: source, OccurredAt: at, ExpiresAt: at.Add(30 * 24 * time.Hour),
	}))
}

// requireNothingSent checks that no provider was asked, no picture was
// handed over and nothing is in the viewing log or the audit log in
// the assistant's name.
func (e *footageDescribeEnv) requireNothingSent(t *testing.T) {
	t.Helper()
	require.Zero(t, e.provider.steps, "the provider was called")
	require.Empty(t, e.provider.images, "pictures were handed to the provider")
	require.Empty(t, e.provider.users)
	acts := auditActions(t)
	for _, entry := range acts[auditActionAISessionStarted] {
		require.NotEqual(t, aiTaskFootage, entry.Attributes["task"], "a description was started")
	}
	for _, entry := range acts[auditActionFramesAccessed] {
		require.NotEqual(t, defs.AuditActorKindAI, entry.ActorKind, "frames were logged as viewed")
	}
}

func (e *footageDescribeEnv) record(t *testing.T) *store.FootageSegment {
	t.Helper()
	got, err := e.api.Store.Footage.GetByPath(context.Background(), e.path)
	require.NoError(t, err)
	return got
}

func (e *footageDescribeEnv) reply(turn ai.Turn) {
	e.provider.script = func(int, []ai.ToolResult) ai.Turn { return turn }
}

func (e *footageDescribeEnv) logged() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.logs...)
}

// requireNoKey checks that the API key is in no log line and no audit
// entry.
func (e *footageDescribeEnv) requireNoKey(t *testing.T) {
	t.Helper()
	for _, line := range e.logged() {
		require.NotContains(t, line, e.provider.goodKey)
		require.NotContains(t, line, "sk-test")
	}
	for _, list := range auditActions(t) {
		for _, entry := range list {
			text := fmt.Sprint(entry)
			require.NotContains(t, text, e.provider.goodKey)
			require.NotContains(t, text, "sk-test")
		}
	}
}

func footageReply(description string, nothing bool) ai.Turn {
	return ai.Turn{
		Text:  toJSONText(map[string]any{"description": description, "nothing_seen": nothing}),
		Stop:  ai.StopEnd,
		Usage: ai.Usage{InputTokens: 4000, OutputTokens: 80},
	}
}

func TestFootageDescriptionIsWrittenAndFound(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	seg := env.waiting(t)
	segmentID := recordingSegmentIDFor(env.cam, env.path)
	env.reply(footageReply("  A woman in a yellow raincoat rings the bell at 14:00 and leaves a parcel.  ", false))

	require.Equal(t, footageTestPause, env.d.step(ctx))

	got := env.record(t)
	require.Equal(t, store.FootageDescDone, got.DescState)
	require.Equal(t, "A woman in a yellow raincoat rings the bell at 14:00 and leaves a parcel.", got.Description)
	require.Equal(t, "claude-opus-5-5", got.DescModel)
	require.False(t, got.DescribedAt.IsZero())
	require.Equal(t, seg.ID, got.ID)

	// It is found by a word of the description.
	found := env.search(t, url.Values{"q": {"raincoat"}})
	require.Len(t, found.Items, 1)
	require.Equal(t, segmentID, found.Items[0].SegmentID)
	require.Equal(t, "done", found.Items[0].DescriptionState)

	// What the provider was given: six frames at most, the fixed
	// prompt, low effort, the schema, and what the recorder noted.
	require.Equal(t, 1, env.provider.steps)
	require.Len(t, env.provider.images, 1)
	require.Len(t, env.provider.images[0], footageDescribeFrames)
	require.Equal(t, footageDescribeSystemPrompt, env.provider.cfg.System)
	require.Equal(t, footageDescribeEffort, env.provider.cfg.Effort)
	require.Equal(t, "claude-opus-5-5", env.provider.cfg.Model)
	require.NotNil(t, env.provider.cfg.Output)
	require.Equal(t, []string{"description", "nothing_seen"}, env.provider.cfg.Output.Required)
	require.Empty(t, env.provider.cfg.Tools)
	text := env.provider.users[0]
	require.True(t, strings.HasPrefix(text, "Camera: Front door\nStretch: Tue 1 Dec 2026, 14:00–14:00\n"), text)
	require.Contains(t, text, "Detection saw: person ×2, car ×1\n")
	require.Contains(t, text, "Events: doorbell ×1\n")
	require.Contains(t, text, "Movement in 12% of the time.\n")
	require.Contains(t, text, "Frames:\n1. 14:00:00 (person)\n")
	require.Contains(t, text, "\n6. 14:00:04 (doorbell)\n")
	require.NotContains(t, text, "\n7. ")
	require.NotContains(t, text, env.path)

	// The call and the frames are in the audit log under the job's name.
	acts := auditActions(t)
	var started, ended, viewed []defs.AuditLogEntry
	for _, e := range acts[auditActionAISessionStarted] {
		if e.Attributes["task"] == aiTaskFootage {
			started = append(started, e)
		}
	}
	for _, e := range acts[auditActionAISessionEnded] {
		if e.CorrelationID == segmentID {
			ended = append(ended, e)
		}
	}
	for _, e := range acts[auditActionFramesAccessed] {
		if e.ActorKind == defs.AuditActorKindAI {
			viewed = append(viewed, e)
		}
	}
	require.Len(t, started, 1)
	require.Equal(t, defs.AuditActorKindAI, started[0].ActorKind)
	require.Equal(t, "footage:claude-opus-5-5", started[0].ActorID)
	require.Equal(t, segmentID, started[0].CorrelationID)
	require.Equal(t, autoOnBehalfOf, started[0].Attributes["on_behalf_of"])
	require.Equal(t, env.cam, started[0].Attributes["camera"])
	require.NotEmpty(t, started[0].Attributes["from"])
	require.NotEmpty(t, started[0].Attributes["to"])
	require.Len(t, ended, 1)
	require.Equal(t, "done", ended[0].Attributes["reason"])
	require.NotContains(t, ended[0].Attributes, "cost_usd")
	require.Len(t, viewed, 1)
	require.Equal(t, "footage:claude-opus-5-5", viewed[0].ActorID)
	require.Equal(t, segmentID, viewed[0].CorrelationID)
	require.Equal(t, autoOnBehalfOf, viewed[0].Attributes["on_behalf_of"])
	require.Contains(t, fmt.Sprint(viewed[0]), footageFramesSource)

	// Nothing else is waiting.
	require.Equal(t, footageTestIdle, env.d.step(ctx))
	require.Equal(t, 1, env.provider.steps)
	env.requireNoKey(t)
}

func TestFootageDescriptionNothingSeenAndLongText(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.waiting(t)

	// nothing_seen wins over whatever text came with it.
	env.reply(footageReply("An empty drive.", true))
	require.Equal(t, footageTestPause, env.d.step(ctx))
	got := env.record(t)
	require.Equal(t, store.FootageDescDone, got.DescState)
	require.Empty(t, got.Description)
	require.Empty(t, env.search(t, url.Values{"q": {"drive"}}).Items)

	// An empty description is the same. This record is elevated by a
	// person event in the events table, not by anything detection saw.
	env.event(t, "person", "camera", env.at(2))
	other := filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000001.mp4")
	second := store.FootageSegment{
		CameraID: env.cam, Path: other, StartedAt: env.at(1), EndedAt: env.at(4), Final: true,
		Kinds: []string{"motion"}, Moments: []store.FootageMoment{{At: env.at(2), What: "motion"}},
		Class: store.FootageInteresting, DescState: store.FootageDescWanted,
	}
	footageSeed(t, env.api.Store, second, "")
	env.reply(footageReply("   ", false))
	require.Equal(t, footageTestPause, env.d.step(ctx))
	rec, err := env.api.Store.Footage.GetByPath(ctx, other)
	require.NoError(t, err)
	require.Equal(t, store.FootageDescDone, rec.DescState)
	require.Empty(t, rec.Description)
	// Not watched: the movement line is left out, and so are the lists
	// with nothing in them.
	text := env.provider.users[len(env.provider.users)-1]
	require.NotContains(t, text, "Movement in")
	require.NotContains(t, text, "Detection saw")
	require.NotContains(t, text, "Events:")
	require.Contains(t, text, "(motion)")

	// A description longer than 600 characters is cut, between
	// characters and not inside one.
	third := second
	third.Path = filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000002.mp4")
	footageSeed(t, env.api.Store, third, "")
	env.reply(footageReply(strings.Repeat("é", 700), false))
	require.Equal(t, footageTestPause, env.d.step(ctx))
	rec, err = env.api.Store.Footage.GetByPath(ctx, third.Path)
	require.NoError(t, err)
	require.Equal(t, strings.Repeat("é", footageDescriptionMax), rec.Description)
	env.requireNoKey(t)
}

// footageFailingProvider fails every reply, as a provider that is
// down does, and counts how often it was asked.
type footageFailingProvider struct {
	*fakeProvider
	calls *int
}

func (p footageFailingProvider) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	p.fakeProvider.cfg = cfg
	return footageFailingConversation(p)
}

type footageFailingConversation footageFailingProvider

func (c footageFailingConversation) SendUser(context.Context, string, func(string)) (*ai.Turn, error) {
	*c.calls++
	return nil, errors.New("the provider could not be reached")
}

func (c footageFailingConversation) SendUserImages(context.Context, string, [][]byte, func(string)) (*ai.Turn, error) {
	*c.calls++
	return nil, errors.New("the provider could not be reached")
}

func TestFootageDescriptionGivesUpAfterThreeFailures(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.waiting(t)
	calls := 0
	useProvider(t, footageFailingProvider{fakeProvider: env.provider, calls: &calls})

	for try := 1; try <= footageDescribeAttempts; try++ {
		require.Equal(t, footageTestBackoff, env.d.step(ctx), "try %d", try)
		got := env.record(t)
		require.Equal(t, try, got.DescAttempts)
		if try < footageDescribeAttempts {
			require.Equal(t, store.FootageDescWanted, got.DescState)
		} else {
			require.Equal(t, store.FootageDescFailed, got.DescState)
		}
	}
	require.Equal(t, footageDescribeAttempts, calls)
	// It is not tried again, and the search says so.
	require.Equal(t, footageTestIdle, env.d.step(ctx))
	require.Equal(t, footageDescribeAttempts, calls)
	require.Equal(t, "failed", env.search(t, url.Values{}).Items[0].DescriptionState)

	// A reply that is not the object asked for counts as a failure too.
	useProvider(t, env.provider)
	other := filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000001.mp4")
	env.event(t, "line_cross", "camera", env.at(2))
	footageSeed(t, env.api.Store, store.FootageSegment{
		CameraID: env.cam, Path: other, StartedAt: env.at(1), EndedAt: env.at(4), Final: true,
		Events: []store.FootageCount{{Label: "line_cross", Count: 1}},
		Kinds:  []string{"line_cross"}, Moments: []store.FootageMoment{{At: env.at(2), What: "line_cross"}},
		Class: store.FootageInteresting, DescState: store.FootageDescWanted,
	}, "")
	env.reply(ai.Turn{Text: "A person walks by.", Stop: ai.StopEnd})
	require.Equal(t, footageTestBackoff, env.d.step(ctx))
	rec, err := env.api.Store.Footage.GetByPath(ctx, other)
	require.NoError(t, err)
	require.Equal(t, store.FootageDescWanted, rec.DescState)
	require.Equal(t, 1, rec.DescAttempts)
	require.Empty(t, rec.Description)
	env.requireNoKey(t)
}

func TestFootageDescriptionRefusedFailsAtOnce(t *testing.T) {
	env := newFootageDescribeEnv(t)
	env.assistantOn(t)
	env.waiting(t)
	env.reply(ai.Turn{Stop: ai.StopRefusal})

	require.Equal(t, footageTestPause, env.d.step(context.Background()))
	got := env.record(t)
	require.Equal(t, store.FootageDescFailed, got.DescState)
	require.Zero(t, got.DescAttempts)
	require.Equal(t, 1, env.provider.steps)
	ended := auditActions(t)[auditActionAISessionEnded]
	require.Equal(t, "refused", ended[len(ended)-1].Attributes["reason"])
	env.requireNoKey(t)
}

func TestFootageDescriptionWaitsWhileTheAssistantIsOff(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.waiting(t)
	env.reply(footageReply("Should never be asked.", false))

	// Off, with no connection.
	require.Equal(t, footageTestBackoff, env.d.step(ctx))
	// Connected and then switched off again.
	env.assistantOn(t)
	off := false
	res, body := env.do(t, http.MethodPatch, "/v1/extensions/"+aiExtensionID, defs.ExtensionUpdate{Enabled: &off})
	require.Equal(t, http.StatusOK, res.StatusCode, string(body))
	require.Equal(t, footageTestBackoff, env.d.step(ctx))

	got := env.record(t)
	require.Equal(t, store.FootageDescWanted, got.DescState)
	require.Zero(t, got.DescAttempts)
	require.Zero(t, env.provider.steps, "the provider was called while the assistant is off")
	require.Empty(t, env.provider.images)
	acts := auditActions(t)
	require.Empty(t, acts[auditActionAISessionStarted])
	for _, e := range acts[auditActionFramesAccessed] {
		require.NotEqual(t, defs.AuditActorKindAI, e.ActorKind, "frames were logged as viewed for a call that was never made")
	}
}

func TestFootageDescriptionWaitsWithoutAModel(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	useConnectionWithoutModel(t, env.api)
	env.waiting(t)
	env.reply(footageReply("Should never be asked.", false))

	require.Equal(t, footageTestBackoff, env.d.step(ctx))
	got := env.record(t)
	require.Equal(t, store.FootageDescWanted, got.DescState)
	require.Zero(t, got.DescAttempts)
	require.Zero(t, env.provider.steps, "the provider was called with no model chosen")
	for _, e := range auditActions(t)[auditActionFramesAccessed] {
		require.NotEqual(t, defs.AuditActorKindAI, e.ActorKind)
	}
}

func TestFootageDescriptionSkipsFootageThatIsGone(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.waiting(t)
	env.reply(footageReply("Should never be asked.", false))

	// The file was removed after its record was written.
	require.NoError(t, os.Remove(env.path))
	env.api.recordingRegistry().reset()
	require.Equal(t, time.Duration(0), env.d.step(ctx))
	require.Equal(t, store.FootageDescSkipped, env.record(t).DescState)

	// A camera that no longer exists is the same.
	gone := store.FootageSegment{
		CameraID: "no-such-camera", Path: "/recordings/gone/2026-12-01_09-00-00-000000.mp4",
		StartedAt: env.at(-3600), EndedAt: env.at(-1800), Final: true,
		Objects: []store.FootageCount{{Label: "person", Kind: "person", Count: 1}},
		Kinds:   []string{"person"}, Moments: []store.FootageMoment{{At: env.at(-3000), What: "person"}},
		Class: store.FootageInteresting, DescState: store.FootageDescWanted,
	}
	footageSeed(t, env.api.Store, gone, "")
	require.Equal(t, time.Duration(0), env.d.step(ctx))
	rec, err := env.api.Store.Footage.GetByPath(ctx, gone.Path)
	require.NoError(t, err)
	require.Equal(t, store.FootageDescSkipped, rec.DescState)

	require.Zero(t, env.provider.steps)
	require.Equal(t, "none", env.search(t, url.Values{"camera_id": {env.cam}}).Items[0].DescriptionState)
	require.Equal(t, footageTestIdle, env.d.step(ctx))
}

func TestFootageDescriptionBacklogIsBounded(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	const total = footageDescribeQueue + 5
	paths := make([]string, 0, total)
	for i := 0; i < total; i++ {
		start := env.start.Add(time.Duration(i) * time.Hour)
		p := fmt.Sprintf("/recordings/cam1/%04d.mp4", i)
		paths = append(paths, p)
		footageSeed(t, env.api.Store, store.FootageSegment{
			CameraID: env.cam, Path: p, StartedAt: start, EndedAt: start.Add(time.Hour), Final: true,
			Objects: []store.FootageCount{{Label: "person", Kind: "person", Count: 1}},
			Kinds:   []string{"person"}, Class: store.FootageInteresting, DescState: store.FootageDescWanted,
		}, "")
	}

	// The assistant is off: the backlog is trimmed all the same.
	require.Equal(t, footageTestBackoff, env.d.step(ctx))
	require.Equal(t, footageTestBackoff, env.d.step(ctx))

	states := map[string]int{}
	for i, p := range paths {
		rec, err := env.api.Store.Footage.GetByPath(ctx, p)
		require.NoError(t, err)
		states[rec.DescState]++
		if i < 5 {
			require.Equal(t, store.FootageDescSkipped, rec.DescState, "the oldest are the ones dropped")
		}
	}
	require.Equal(t, map[string]int{store.FootageDescSkipped: 5, store.FootageDescWanted: footageDescribeQueue}, states)

	var warned []string
	for _, line := range env.logged() {
		if strings.Contains(line, "[footage]") {
			warned = append(warned, line)
		}
	}
	require.Len(t, warned, 1, "one line, and none on the second pass")
	require.Equal(t, fmt.Sprintf("%d ", logger.Warn)+
		"[API] [footage] 5 stretches of footage will not be described: more than 200 were waiting and the oldest were dropped",
		warned[0])
	require.Zero(t, env.provider.steps)
}

// The loop ends when its context does, and leaves a record it had not
// finished waiting.
func TestRunFootageDescriptionsStopsWithItsContext(t *testing.T) {
	env := newFootageDescribeEnv(t)
	env.assistantOn(t)
	env.waiting(t)
	useProvider(t, stuckProvider{env.provider})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		env.api.RunFootageDescriptions(ctx)
	}()
	time.AfterFunc(300*time.Millisecond, cancel)
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the loop did not stop when its context ended")
	}
	got := env.record(t)
	require.Equal(t, store.FootageDescWanted, got.DescState)
	require.Zero(t, got.DescAttempts)

	// With no database it only waits for the end.
	env.api.Store = nil
	ctx, cancel = context.WithCancel(context.Background())
	cancel()
	env.api.RunFootageDescriptions(ctx)
}

// Stopping the loop waits for it, mid-description too, so the loop of
// a rebuilt API never runs beside the old one.
func TestStartFootageDescriptionsStopWaitsForTheLoop(t *testing.T) {
	env := newFootageDescribeEnv(t)
	env.assistantOn(t)
	env.waiting(t)
	useProvider(t, stuckProvider{env.provider})

	stop := env.api.StartFootageDescriptions()
	// Long enough for the loop to be inside the provider call.
	time.Sleep(300 * time.Millisecond)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		stop()
	}()
	select {
	case <-stopped:
	case <-time.After(20 * time.Second):
		t.Fatal("stop did not return")
	}
	// The loop has ended: the record it was on stays waiting, and a
	// second loop is alone with it.
	got := env.record(t)
	require.Equal(t, store.FootageDescWanted, got.DescState)
	require.Zero(t, got.DescAttempts)
	stop()

	next := env.api.StartFootageDescriptions()
	next()
}

// notElevated are records as v1.17.2 queued them and as nothing queues
// them any more: each is of the real recorded segment, so a description
// of it would work if it were tried.
func (e *footageDescribeEnv) notElevated() map[string]store.FootageSegment {
	base := store.FootageSegment{
		CameraID: e.cam, Path: e.path, StartedAt: e.start, EndedAt: e.at(5), Final: true,
		DescState: store.FootageDescWanted,
	}
	motion := base
	motion.WatchedPct, motion.MotionPct, motion.ActiveMinutes = 100, 40, 1
	motion.Events = []store.FootageCount{{Label: "motion", Count: 3}}
	motion.Kinds = []string{"motion"}
	motion.Moments = []store.FootageMoment{{At: e.at(1), What: "motion"}, {At: e.at(3), What: "motion"}}
	motion.Class = store.FootageMotion

	// Too little of it was watched to say; detection did see a person.
	unknown := motion
	unknown.WatchedPct = 50
	unknown.Objects = []store.FootageCount{{Label: "person", Kind: "person", Count: 1}}
	unknown.Class = store.FootageUnknown

	quiet := base
	quiet.WatchedPct = 100
	quiet.Class = store.FootageQuiet

	// Interesting for retention, with nothing in the events table that
	// is more than motion.
	bare := base
	bare.WatchedPct = 100
	bare.Events = []store.FootageCount{{Label: "talk", Count: 1}}
	bare.Kinds = []string{"talk"}
	bare.Moments = []store.FootageMoment{{At: e.at(2), What: "talk"}}
	bare.Class = store.FootageInteresting
	// The same, in which a chair was also moved: a thing local
	// detection only notes is on the record and is no reason to send it.
	noted := bare
	noted.Objects = []store.FootageCount{{Label: "chair", Kind: "object", Count: 1}}
	noted.Kinds = []string{"object", "talk"}
	return map[string]store.FootageSegment{
		"motion": motion, "unknown": unknown, "quiet": quiet, "interesting without cause": bare,
		"interesting with only a noted thing": noted,
	}
}

// A thing that is only noted does not stand in the way either: when a
// camera reported more than motion in the same stretch, the footage is
// described, whatever else is on its record.
func TestFootageNotedThingDoesNotHideAnElevatedEvent(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.event(t, "doorbell", "camera", env.at(2))
	seg := env.notElevated()["interesting with only a noted thing"]
	footageSeed(t, env.api.Store, seg, "")
	env.reply(footageReply("Someone rings the bell at 14:00 and moves a chair aside.", false))

	require.Equal(t, footageTestPause, env.d.step(ctx))
	got := env.record(t)
	require.Equal(t, store.FootageDescDone, got.DescState)
	require.Equal(t, "Someone rings the bell at 14:00 and moves a chair aside.", got.Description)
	require.Equal(t, 1, env.provider.steps)

	// A bag is a thing an event is raised for: it passes by itself.
	env2 := newFootageDescribeEnv(t)
	env2.assistantOn(t)
	bag := env2.notElevated()["interesting with only a noted thing"]
	bag.Objects = append(bag.Objects, store.FootageCount{Label: "backpack", Kind: "object", Count: 1})
	footageSeed(t, env2.api.Store, bag, "")
	env2.reply(footageReply("A backpack is left by the door at 14:00.", false))
	require.Equal(t, footageTestPause, env2.d.step(ctx))
	require.Equal(t, store.FootageDescDone, env2.record(t).DescState)
}

// A record that is not more than motion never reaches the provider: it
// is taken out of the queue before a frame is read. That is also what
// clears the records an earlier version queued.
func TestFootageNotElevatedIsNeverSent(t *testing.T) {
	for _, assistant := range []bool{true, false} {
		for name, seg := range newFootageDescribeEnv(t).notElevated() {
			title := name + ", assistant on"
			if !assistant {
				title = name + ", assistant off"
			}
			t.Run(title, func(t *testing.T) {
				env := newFootageDescribeEnv(t)
				ctx := context.Background()
				if assistant {
					env.assistantOn(t)
				}
				seg.CameraID, seg.Path, seg.StartedAt, seg.EndedAt = env.cam, env.path, env.start, env.at(5)
				// Motion and a camera dropping out are in the events
				// table too; they elevate nothing.
				env.event(t, "motion", "camera", env.at(1))
				env.event(t, "camera_offline", "recorder", env.at(2))
				env.event(t, "camera_online", "recorder", env.at(3))
				footageSeed(t, env.api.Store, seg, "")
				env.reply(footageReply("Should never be asked.", false))

				require.Equal(t, time.Duration(0), env.d.step(ctx), "it goes on at once")
				got := env.record(t)
				require.Equal(t, store.FootageDescSkipped, got.DescState)
				require.Zero(t, got.DescAttempts)
				require.Empty(t, got.Description)
				require.Equal(t, seg.Class, got.Class, "the class is retention's and is not touched")
				env.requireNothingSent(t)
				// Where a search shows the footage at all (a quiet stretch
				// it does not), it is not shown as waiting.
				for _, item := range env.search(t, url.Values{"camera_id": {env.cam}}).Items {
					require.Equal(t, "none", item.DescriptionState)
				}

				// Nothing is left waiting.
				next := footageTestIdle
				if !assistant {
					next = footageTestBackoff
				}
				require.Equal(t, next, env.d.step(ctx))
				env.requireNothingSent(t)
			})
		}
	}
}

// What the assistant said through a camera is an event of its own
// making. It keeps the footage for retention and is no reason to send
// the footage back to the assistant.
func TestFootageAssistantTalkAloneIsNotDescribed(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.event(t, "talk", store.EventSourceAI, env.at(2))
	env.event(t, "motion", "camera", env.at(3))
	seg := env.notElevated()["interesting without cause"]
	footageSeed(t, env.api.Store, seg, "")
	env.reply(footageReply("Should never be asked.", false))

	require.Equal(t, time.Duration(0), env.d.step(ctx))
	require.Equal(t, store.FootageDescSkipped, env.record(t).DescState)
	env.requireNothingSent(t)

	// The same words said by a person through the client are a person's
	// act: that footage is described.
	env.event(t, "talk", "user", env.at(4))
	seg.Path = filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000001.mp4")
	footageSeed(t, env.api.Store, seg, "")
	env.reply(footageReply("A man at the door looks up at the camera.", false))
	require.Equal(t, footageTestPause, env.d.step(ctx))
	rec, err := env.api.Store.Footage.GetByPath(ctx, seg.Path)
	require.NoError(t, err)
	require.Equal(t, store.FootageDescDone, rec.DescState)
	require.Equal(t, 1, env.provider.steps)
}

// An event that is more than motion elevates footage in which
// detection followed nothing.
func TestFootageWithAnElevatedEventIsDescribed(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.event(t, "person", "camera", env.at(2))
	footageSeed(t, env.api.Store, store.FootageSegment{
		CameraID: env.cam, Path: env.path, StartedAt: env.start, EndedAt: env.at(5), Final: true,
		Events: []store.FootageCount{{Label: "motion", Count: 2}, {Label: "person", Count: 1}},
		Kinds:  []string{"motion", "person"},
		Moments: []store.FootageMoment{
			{At: env.at(1), What: "motion"}, {At: env.at(2), What: "person"}, {At: env.at(4), What: "motion"},
		},
		Class: store.FootageInteresting, DescState: store.FootageDescWanted,
	}, "")
	env.reply(footageReply("A man in a dark coat walks up the path at 14:00.", false))

	require.Equal(t, footageTestPause, env.d.step(ctx))
	got := env.record(t)
	require.Equal(t, store.FootageDescDone, got.DescState)
	require.Equal(t, "A man in a dark coat walks up the path at 14:00.", got.Description)
	require.Equal(t, 1, env.provider.steps)
	// The one frame is the person's moment, not the movement around it.
	require.Len(t, env.provider.images, 1)
	require.Len(t, env.provider.images[0], 1)
	text := env.provider.users[0]
	require.Contains(t, text, "Frames:\n1. 14:00:02 (person)\n")
	require.NotContains(t, text, "\n2. ")
	require.Contains(t, text, "Events: motion ×2, person ×1\n")
}

// When the events cannot be counted the recorder does not know whether
// the footage may be sent, so it sends nothing and asks again later.
func TestFootageEventCountFailureLeavesTheRecordWaiting(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.event(t, "person", "camera", env.at(2))
	footageSeed(t, env.api.Store, store.FootageSegment{
		CameraID: env.cam, Path: env.path, StartedAt: env.start, EndedAt: env.at(5), Final: true,
		Events: []store.FootageCount{{Label: "person", Count: 1}}, Kinds: []string{"person"},
		Moments: []store.FootageMoment{{At: env.at(2), What: "person"}},
		Class:   store.FootageInteresting, DescState: store.FootageDescWanted,
	}, "")
	env.reply(footageReply("A man walks up the path.", false))

	_, err := env.api.Store.DB.ExecContext(ctx, `ALTER TABLE events RENAME TO events_away`)
	require.NoError(t, err)
	require.Equal(t, footageTestBackoff, env.d.step(ctx))
	require.Equal(t, footageTestBackoff, env.d.step(ctx))
	got := env.record(t)
	require.Equal(t, store.FootageDescWanted, got.DescState)
	require.Zero(t, got.DescAttempts, "it is not the record's fault")
	env.requireNothingSent(t)

	// Once the events can be read again it is described.
	_, err = env.api.Store.DB.ExecContext(ctx, `ALTER TABLE events_away RENAME TO events`)
	require.NoError(t, err)
	require.Equal(t, footageTestPause, env.d.step(ctx))
	require.Equal(t, store.FootageDescDone, env.record(t).DescState)
	require.Equal(t, 1, env.provider.steps)
}

// A queue of footage that is not more than motion, as an upgrade
// leaves it, with one elevated record behind it: one call in all.
func TestFootageBacklogOfMotionCostsNoCalls(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	old := env.notElevated()
	var stale []string
	i := 0
	for _, name := range []string{"motion", "unknown", "quiet", "interesting without cause", "motion", "motion"} {
		i++
		seg := old[name]
		// Earlier than the real segment, so they are tried first.
		seg.StartedAt = env.start.Add(-time.Duration(10-i) * time.Hour)
		seg.EndedAt = seg.StartedAt.Add(time.Hour)
		seg.Path = fmt.Sprintf("/recordings/cam1/stale-%d.mp4", i)
		seg.Moments = nil
		footageSeed(t, env.api.Store, seg, "")
		stale = append(stale, seg.Path)
	}
	env.waiting(t)
	env.reply(footageReply("A woman rings the bell.", false))

	steps := 0
	for {
		wait := env.d.step(ctx)
		steps++
		require.Less(t, steps, 20, "the queue never emptied")
		if wait == footageTestIdle {
			break
		}
		require.NotEqual(t, footageTestBackoff, wait)
	}
	require.Equal(t, len(stale)+2, steps, "one step for each record and one that finds nothing")
	for _, p := range stale {
		rec, err := env.api.Store.Footage.GetByPath(ctx, p)
		require.NoError(t, err)
		require.Equal(t, store.FootageDescSkipped, rec.DescState, p)
	}
	require.Equal(t, store.FootageDescDone, env.record(t).DescState)
	require.Equal(t, 1, env.provider.steps, "exactly one provider call")
	require.Len(t, env.provider.images, 1)
	var viewed int
	for _, e := range auditActions(t)[auditActionFramesAccessed] {
		if e.ActorKind == defs.AuditActorKindAI {
			viewed++
		}
	}
	require.Equal(t, 1, viewed, "one viewing-log entry, for the record that was described")
	env.requireNoKey(t)
}

// The card on the Extensions page says what is sent and what is not.
func TestAIAssistantSummarySaysWhatFootageIsSent(t *testing.T) {
	summary := (&AIAssistantExtension{}).Info().Summary
	require.True(t, strings.HasSuffix(summary, "While it is on, the recorder also has it write a short description of recorded "+
		"footage in which a person, a vehicle or an animal, or a bag, a knife or a bat was seen, or a camera reported more than motion (a doorbell press, "+
		"a line crossing, tampering), so footage can be searched by words; the frames it looks at for that are sent to the "+
		"provider you connect. Footage in which something only moved, or nothing happened, is never sent."), summary)
	require.NotContains(t, summary, "had activity")
}

func TestFootageFrameTimes(t *testing.T) {
	start := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	seg := &store.FootageSegment{StartedAt: start, EndedAt: start.Add(time.Hour)}

	// No moment: six times spread over the stretch, all inside it.
	spread := footageFrameTimes(seg)
	require.Len(t, spread, footageDescribeFrames)
	require.Equal(t, start.Add(5*time.Minute), spread[0])
	require.Equal(t, start.Add(55*time.Minute), spread[5])

	for i := 0; i < 4; i++ {
		seg.Moments = append(seg.Moments, store.FootageMoment{At: start.Add(time.Duration(i) * time.Minute), What: "person"})
	}
	require.Len(t, footageFrameTimes(seg), 4)

	// Moments that only say something moved are left out while the
	// record has any other: the frames go to the people.
	for i := 4; i < 21; i++ {
		seg.Moments = append(seg.Moments, store.FootageMoment{At: start.Add(time.Duration(i) * time.Minute), What: "motion"})
	}
	picked := footageFrameTimes(seg)
	require.Len(t, picked, 4)
	for i, at := range picked {
		require.Equal(t, start.Add(time.Duration(i)*time.Minute), at)
	}

	// More than six that are not motion: the first, the last and four
	// between them.
	many := &store.FootageSegment{StartedAt: start, EndedAt: start.Add(time.Hour)}
	for i := 0; i < 42; i++ {
		what := "vehicle"
		if i%2 == 1 {
			what = "motion"
		}
		many.Moments = append(many.Moments, store.FootageMoment{At: start.Add(time.Duration(i) * time.Minute), What: what})
	}
	picked = footageFrameTimes(many)
	require.Len(t, picked, footageDescribeFrames)
	for i, at := range picked {
		require.Equal(t, start.Add(time.Duration(i*8)*time.Minute), at)
	}

	// Only motion moments: they still give the times.
	moved := &store.FootageSegment{StartedAt: start, EndedAt: start.Add(time.Hour)}
	for i := 0; i < 21; i++ {
		moved.Moments = append(moved.Moments, store.FootageMoment{At: start.Add(time.Duration(i) * time.Minute), What: "motion"})
	}
	picked = footageFrameTimes(moved)
	require.Len(t, picked, footageDescribeFrames)
	for i, at := range picked {
		require.Equal(t, start.Add(time.Duration(i*4)*time.Minute), at)
	}
	require.Len(t, footageFrameTimes(&store.FootageSegment{
		StartedAt: start, EndedAt: start.Add(time.Hour),
		Moments: []store.FootageMoment{{At: start.Add(time.Minute), What: "motion"}},
	}), 1)

	require.Equal(t, "person", footageMomentNear(seg, start.Add(90*time.Second)))
	require.Equal(t, "motion", footageMomentNear(seg, start.Add(30*time.Minute)))
}

// A description may carry one question for the owner. It goes to the
// inbox, about the camera, and the description is written as ever.
func TestFootageQuestionReachesTheInbox(t *testing.T) {
	env := newFootageDescribeEnv(t)
	ctx := context.Background()
	env.assistantOn(t)
	env.waiting(t)
	segmentID := recordingSegmentIDFor(env.cam, env.path)
	env.reply(ai.Turn{
		Text: toJSONText(map[string]any{
			"description": "A white van waits by the gate.", "nothing_seen": false,
			"ask": "  Is the white van that waits by the gate expected?  ",
		}),
		Stop: ai.StopEnd,
	})

	require.Equal(t, footageTestPause, env.d.step(ctx))

	require.Equal(t, "A white van waits by the gate.", env.record(t).Description)
	open, err := env.api.Store.AIQuestions.Open(ctx)
	require.NoError(t, err)
	require.Len(t, open, 1)
	require.Equal(t, "Is the white van that waits by the gate expected?", open[0].Text)
	require.Equal(t, defs.AIAboutCamera, open[0].AboutKind)
	require.Equal(t, env.cam, open[0].AboutID)
	require.Equal(t, "footage:claude-opus-5-5", open[0].AskedBy)
	require.Equal(t, segmentID, open[0].CorrelationID)
	inbox, err := env.api.Store.AIConversations.Inbox(ctx)
	require.NoError(t, err)
	require.Equal(t, store.AIConvInbox, inbox.Kind)

	// The reply may leave the question out: it is not required.
	require.Contains(t, env.provider.cfg.Output.Properties, "ask")
	require.Equal(t, []string{"description", "nothing_seen"}, env.provider.cfg.Output.Required)
	require.Empty(t, parseFootageAsk(json.RawMessage(footageReply("Nothing.", true).Text)))
	require.Empty(t, parseFootageAsk(json.RawMessage(`not json`)))
	env.requireNoKey(t)
}
