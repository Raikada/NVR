package api //nolint:revive

import (
	"context"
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

	// An empty description is the same.
	other := filepath.Join(env.dir, "cam1", "2026-12-01_14-00-00-000001.mp4")
	second := store.FootageSegment{
		CameraID: env.cam, Path: other, StartedAt: env.at(1), EndedAt: env.at(4), Final: true,
		Kinds: []string{"motion"}, Moments: []store.FootageMoment{{At: env.at(2), What: "motion"}},
		Class: store.FootageMotion, DescState: store.FootageDescWanted,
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
	footageSeed(t, env.api.Store, store.FootageSegment{
		CameraID: env.cam, Path: other, StartedAt: env.at(1), EndedAt: env.at(4), Final: true,
		Kinds: []string{"motion"}, Moments: []store.FootageMoment{{At: env.at(2), What: "motion"}},
		Class: store.FootageMotion, DescState: store.FootageDescWanted,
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
	useConnectionWithoutModel(t, env.api, "")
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
		Kinds: []string{"person"}, Moments: []store.FootageMoment{{At: env.at(-3000), What: "person"}},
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
			Kinds: []string{"person"}, Class: store.FootageInteresting, DescState: store.FootageDescWanted,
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

	// More than six: the first, the last and four between them.
	for i := 4; i < 21; i++ {
		seg.Moments = append(seg.Moments, store.FootageMoment{At: start.Add(time.Duration(i) * time.Minute), What: "motion"})
	}
	picked := footageFrameTimes(seg)
	require.Len(t, picked, footageDescribeFrames)
	for i, at := range picked {
		require.Equal(t, start.Add(time.Duration(i*4)*time.Minute), at)
	}
	require.Equal(t, "person", footageMomentNear(seg, start.Add(90*time.Second)))
	require.Equal(t, "motion", footageMomentNear(seg, start.Add(30*time.Minute)))
}
