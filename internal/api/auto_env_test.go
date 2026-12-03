// The test bench of auto investigations: the case test environment
// with a clock and a ticker the test drives, a model that answers
// from a script (through the newAIProvider seam, never a real
// provider), a real events service and a real notification
// dispatcher over the in-memory store.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"image"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/frames"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
)

// autoClock is the pipeline's clock in tests.
type autoClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *autoClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *autoClock) Advance(d time.Duration) time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
	return c.t
}

// autoModel stands in for the assistant's model. A conversation that
// asks for structured output is triage; one with tools is an
// investigation.
type autoModel struct {
	mu sync.Mutex
	// triage answers a triage call; n counts them from 0.
	triage func(n int, text string) ai.Turn
	// investigate answers an investigation; inv counts investigations
	// from 0 and step the model's replies within one.
	investigate func(inv, step int, results []ai.ToolResult) ai.Turn
	// hold, when set, makes every investigation wait at its first
	// reply until the channel is closed (or the call is cancelled).
	hold chan struct{}
	// triageHold does the same for triage calls.
	triageHold chan struct{}
	// fail, when set, is asked before every reply of an investigation;
	// an error it returns is what the provider answers instead. calls
	// counts the replies asked for, failed ones too.
	fail  func(ctx context.Context, inv, step int) error
	calls int
	// continued are the conversations that were built from a stored
	// history and went on from it, by their investigation number: an
	// investigation continued after a stop or a failure. They count as
	// investigations and have an empty brief.
	continued []int

	triageTexts   []string
	triageImages  [][][]byte
	triageSystems []string
	triageConfigs []ai.ConversationConfig
	briefs        []string
	invConfigs    []ai.ConversationConfig
	invResults    [][][]ai.ToolResult

	running, maxRunning int
}

func (m *autoModel) ListModels(context.Context) ([]ai.ModelInfo, error) {
	return []ai.ModelInfo{{ID: "claude-opus-5-5"}}, nil
}

func (m *autoModel) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	return &autoConv{m: m, cfg: cfg, inv: -1}
}

type autoConv struct {
	m    *autoModel
	cfg  ai.ConversationConfig
	inv  int
	step int
}

func (c *autoConv) first(ctx context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	m := c.m
	if c.cfg.Output != nil {
		m.mu.Lock()
		n := len(m.triageTexts)
		m.triageTexts = append(m.triageTexts, text)
		m.triageImages = append(m.triageImages, images)
		m.triageSystems = append(m.triageSystems, c.cfg.System)
		m.triageConfigs = append(m.triageConfigs, c.cfg)
		hold, script := m.triageHold, m.triage
		m.mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		t := script(n, text)
		if t.Model == "" {
			t.Model = c.cfg.Model
		}
		if t.Stop == "" {
			t.Stop = ai.StopEnd
		}
		return &t, nil
	}
	m.mu.Lock()
	c.inv = len(m.briefs)
	m.briefs = append(m.briefs, text)
	m.invConfigs = append(m.invConfigs, c.cfg)
	m.invResults = append(m.invResults, nil)
	m.running++
	m.maxRunning = max(m.maxRunning, m.running)
	hold := m.hold
	m.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			m.mu.Lock()
			m.running--
			m.mu.Unlock()
			return nil, ctx.Err()
		}
	}
	return c.reply(ctx, nil, onText)
}

func (c *autoConv) reply(ctx context.Context, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	m := c.m
	m.mu.Lock()
	if c.inv < 0 {
		// Built from a stored history: an investigation that goes on.
		c.inv = len(m.briefs)
		m.briefs = append(m.briefs, "")
		m.invConfigs = append(m.invConfigs, c.cfg)
		m.invResults = append(m.invResults, nil)
		m.continued = append(m.continued, c.inv)
		m.running++
		m.maxRunning = max(m.maxRunning, m.running)
	}
	script, fail := m.investigate, m.fail
	m.calls++
	if results != nil {
		m.invResults[c.inv] = append(m.invResults[c.inv], results)
	}
	m.mu.Unlock()
	if fail != nil {
		if err := fail(ctx, c.inv, c.step); err != nil {
			m.mu.Lock()
			m.running--
			m.mu.Unlock()
			return nil, err
		}
	}
	t := script(c.inv, c.step, results)
	c.step++
	if t.Model == "" {
		t.Model = c.cfg.Model
	}
	if t.Stop == "" {
		t.Stop = ai.StopEnd
	}
	if t.Text != "" && onText != nil {
		onText(t.Text)
	}
	if t.Stop != ai.StopToolUse {
		m.mu.Lock()
		m.running--
		m.mu.Unlock()
	}
	return &t, nil
}

func (c *autoConv) SendUser(ctx context.Context, text string, onText func(string)) (*ai.Turn, error) {
	return c.first(ctx, text, nil, onText)
}

func (c *autoConv) SendUserImages(ctx context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	return c.first(ctx, text, images, onText)
}

func (c *autoConv) SendToolResults(ctx context.Context, _ []ai.ToolCall, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	if results == nil {
		results = []ai.ToolResult{}
	}
	return c.reply(ctx, results, onText)
}

func (c *autoConv) Continue(ctx context.Context, onText func(string)) (*ai.Turn, error) {
	return c.reply(ctx, nil, onText)
}

// triageReply is a well-formed triage answer.
func triageReply(score int, category, reason string) ai.Turn {
	b, _ := json.Marshal(map[string]any{"score": score, "category": category, "reason": reason})
	return ai.Turn{Text: string(b), Stop: ai.StopEnd, Usage: ai.Usage{InputTokens: 1500, OutputTokens: 50}}
}

func (m *autoModel) counts() (triaged, investigated, running, maxRunning int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.triageTexts), len(m.briefs), m.running, m.maxRunning
}

type autoEnv struct {
	*caseTestEnv
	ext   *AutoInvestigationsExtension
	p     *autoPipeline
	clock *autoClock
	ticks chan time.Time
	model *autoModel
	svc   *events.Service
	cam3  string
	// target is the one enabled notification target.
	target string
	// published counts the events sent through the bus to pubRun, the
	// run of the worker that was current then.
	published int64
	pubRun    *autoRun
}

const autoWait = 5 * time.Second

// freshAuditLog empties the audit log now and when the test ends. The
// log is one per process and outlives a test; the audit check reads
// all of it, so sign-ins another test wrote would become incidents
// here, and the ones written here anomalies there. Call it before
// anything that registers a cleanup which still writes to the log.
func freshAuditLog(t *testing.T) {
	t.Helper()
	FlushViewAudit()
	defaultAuditBuffer().Clear()
	t.Cleanup(func() {
		FlushViewAudit()
		defaultAuditBuffer().Clear()
		defaultAuditChain().resetForTests()
	})
}

// newAutoEnv builds the bench with the assistant on, three cameras
// and one notification target, and auto investigations registered but
// off. Triage answers 10 ("nothing") and an investigation answers at
// once, unless the test says otherwise.
func newAutoEnv(t *testing.T) *autoEnv {
	t.Helper()
	freshAuditLog(t)
	env := &autoEnv{caseTestEnv: newCaseChatEnv(t), clock: &autoClock{t: time.Now().Truncate(time.Second)}, ticks: make(chan time.Time)}
	ctx := context.Background()
	a := env.api
	insertCameras(t, env.caseTestEnv)
	env.cam3 = cameraIDFromPathName("cam3")
	require.NoError(t, a.Store.Cameras.Insert(ctx, &store.Camera{
		ID: env.cam3, Name: "Garage", DisplayName: "Garage", SourceType: "rtsp", SourceURL: "rtsp://example.invalid/s", Enabled: true,
	}))

	env.model = &autoModel{
		triage: func(int, string) ai.Turn { return triageReply(10, "other", "Nothing of interest.") },
		investigate: func(int, int, []ai.ToolResult) ai.Turn {
			return ai.Turn{Text: "Looked; nothing to add.", Stop: ai.StopEnd}
		},
	}
	useProvider(t, env.model)

	env.svc = events.NewService(a.Store.Events, a.Store.EventRetention, nil, events.NewBus())
	a.EventsService = env.svc
	a.NotifDispatcher = notifications.NewDispatcher(a.Store, a.Vault, env.svc,
		notifications.SitePayload{ID: "site-1", Name: "Home"}, func(string, string) string { return "" }, a)
	env.target = uuid.NewString()
	require.NoError(t, a.Store.NotificationTargets.Insert(ctx, &store.NotificationTarget{
		Kind: "webhook", ID: env.target, Name: "Hook", WebhookURL: "http://127.0.0.1:1/hook", Enabled: true,
	}))

	env.ext = NewAutoInvestigationsExtension(a)
	env.p = env.ext.pipeline
	env.p.now = env.clock.Now
	env.p.newTicker = func() (<-chan time.Time, func()) { return env.ticks, func() {} }
	env.p.snapshotWait = 0
	require.NoError(t, a.Extensions.Register(env.ext))
	t.Cleanup(func() {
		// Before the store closes: nothing of the worker may outlive
		// the test and write to the next one's audit log.
		env.p.stop()
		env.waitStopped(t)
	})
	return env
}

// enable switches auto investigations on through the registry, with
// the given settings over the defaults.
func (e *autoEnv) enable(t *testing.T, settings map[string]any) {
	t.Helper()
	on := true
	_, _, err := e.api.Extensions.Update(context.Background(), autoExtensionID, defs.ExtensionUpdate{Enabled: &on, Settings: settings})
	require.NoError(t, err)
}

func (e *autoEnv) waitStopped(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), autoWait)
	defer cancel()
	require.NoError(t, e.p.wait(ctx), "the worker did not stop")
}

func (e *autoEnv) run(t *testing.T) *autoRun {
	t.Helper()
	e.p.mu.Lock()
	run := e.p.run
	e.p.mu.Unlock()
	require.NotNil(t, run, "auto investigations are not running")
	select {
	case <-run.started:
	case <-time.After(autoWait):
		require.FailNow(t, "auto investigations did not start")
	}
	return run
}

// tick wakes the worker and returns once it has dealt with the tick.
// The grouper has when it takes a second one. The housekeeper has
// when it has finished a pass made at the clock's present time.
func (e *autoEnv) tick(t *testing.T) {
	t.Helper()
	run := e.run(t)
	for i := 0; i < 2; i++ {
		select {
		case e.ticks <- e.clock.Now():
		case <-time.After(autoWait):
			require.FailNow(t, "the worker is not taking ticks")
		}
	}
	now := e.clock.Now().UnixNano()
	require.True(t, waitFor(func() bool { return run.housekeptAt.Load() == now }), "the housekeeper did not run")
}

// event stores a camera event at the clock's time and publishes it,
// and returns once the worker's pump has it.
func (e *autoEnv) event(t *testing.T, camera, typ string) string {
	t.Helper()
	return e.eventFrom(t, camera, typ, "onvif")
}

// eventFrom is event with the event's source given.
func (e *autoEnv) eventFrom(t *testing.T, camera, typ, source string) string {
	t.Helper()
	at := e.clock.Now().UTC()
	ev := &events.Event{CameraID: camera, TypeID: typ, Source: source, OccurredAt: at, ReceivedAt: at, Severity: "info", PayloadJSON: json.RawMessage(`{}`)}
	// The run first: it has to be listening before the event goes out.
	run := e.run(t)
	require.NoError(t, e.svc.Insert(context.Background(), ev))
	if run != e.pubRun {
		e.pubRun, e.published = run, 0
	}
	e.published++
	if !waitFor(func() bool { return run.receivedEvents.Load() >= e.published }) {
		require.FailNow(t, "the event did not reach the worker", "published %d, received %d, dropped %d, stopped %v",
			e.published, run.receivedEvents.Load(), run.droppedEvents.Load(), run.ctx.Err() != nil)
	}
	return ev.ID
}

// closeWindow moves the clock past the incident window and ticks.
func (e *autoEnv) closeWindow(t *testing.T) {
	t.Helper()
	e.clock.Advance(autoIncidentWindow + time.Second)
	e.tick(t)
}

// snapshotRow writes a small picture to disk and returns the row that
// makes it an event's snapshot, not yet stored.
func (e *autoEnv) snapshotRow(t *testing.T, eventID string) *store.EventSnapshot {
	t.Helper()
	jpg, err := frames.JPEG(image.NewRGBA(image.Rect(0, 0, 64, 36)), 0)
	require.NoError(t, err)
	pic := filepath.Join(t.TempDir(), eventID+".jpg")
	require.NoError(t, os.WriteFile(pic, jpg, 0o600))
	return &store.EventSnapshot{EventID: eventID, Kind: "full", Width: 64, Height: 36, Path: pic, SizeBytes: int64(len(jpg))}
}

// snapshot stores a small picture as the event's snapshot.
func (e *autoEnv) snapshot(t *testing.T, eventID string) {
	t.Helper()
	require.NoError(t, e.api.Store.EventSnapshots.Insert(context.Background(), e.snapshotRow(t, eventID)))
}

// incidents returns the stored incidents, oldest first.
func (e *autoEnv) incidents(t *testing.T) []*store.AIIncident {
	t.Helper()
	list, err := e.api.Store.AIIncidents.List(context.Background(), store.AIIncidentFilter{})
	require.NoError(t, err)
	for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
		list[i], list[j] = list[j], list[i]
	}
	return list
}

// settled waits until there are n incidents and none of them is still
// waiting or under investigation, and returns them oldest first.
func (e *autoEnv) settled(t *testing.T, n int) []*store.AIIncident {
	t.Helper()
	var list []*store.AIIncident
	ok := func() bool {
		list = e.incidents(t)
		if len(list) != n {
			return false
		}
		for _, in := range list {
			if in.State == store.AIIncidentPending || in.State == store.AIIncidentInvestigating {
				return false
			}
		}
		return true
	}
	if !waitFor(ok) {
		states := []string{}
		for _, in := range list {
			states = append(states, in.State+": "+in.Outcome)
		}
		require.FailNow(t, "the incidents did not settle", "want %d, have %v", n, states)
	}
	return list
}

func waitFor(cond func() bool) bool {
	deadline := time.Now().Add(autoWait)
	for time.Now().Before(deadline) {
		if cond() {
			return true
		}
		time.Sleep(2 * time.Millisecond)
	}
	return cond()
}

// incidentWith opens and closes one incident of one event and returns
// the event's id.
func (e *autoEnv) incidentWith(t *testing.T, camera, typ string) string {
	t.Helper()
	id := e.event(t, camera, typ)
	e.closeWindow(t)
	return id
}

func (e *autoEnv) autoCases(t *testing.T) []*store.Case {
	t.Helper()
	all, err := e.api.Store.Cases.List(context.Background(), "")
	require.NoError(t, err)
	var out []*store.Case
	for _, c := range all {
		if c.Origin == store.CaseOriginAuto {
			out = append(out, c)
		}
	}
	return out
}

// outbox returns the queued case notifications, oldest first.
func (e *autoEnv) outbox(t *testing.T) []notifications.CasePayload {
	t.Helper()
	rows, err := e.api.Store.NotificationOutbox.ListRecent(context.Background(), 100)
	require.NoError(t, err)
	var out []notifications.CasePayload
	for i := len(rows) - 1; i >= 0; i-- {
		require.Equal(t, store.NotificationKindCase, rows[i].Kind)
		require.Equal(t, e.target, rows[i].TargetID)
		var p notifications.CasePayload
		require.NoError(t, json.Unmarshal([]byte(rows[i].PayloadJSON), &p))
		require.Equal(t, rows[i].CaseID, p.Case.ID)
		out = append(out, p)
	}
	return out
}

// incidentAudit returns the audit entries of one incident (they share
// its id as correlation id), by action.
func incidentAudit(t *testing.T, incidentID string) map[string][]defs.AuditLogEntry {
	t.Helper()
	return taskAudit(t, incidentID)
}

func statusMetric(s defs.ExtensionStatus, label string) string {
	for _, m := range s.Metrics {
		if m.Label == label {
			return m.Value
		}
	}
	return ""
}
