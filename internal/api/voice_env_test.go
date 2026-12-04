// The bench for spoken conversations. Nothing real is behind it: the
// provider is a script, the hearing and the microphone are stand-ins
// behind the seams, the loudspeaker is the fake vendor camera's, and
// the long waits of a conversation pass only when a test says so.
package api //nolint:revive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/notifications"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// ---- the provider -----------------------------------------------------------------

// voiceAsk is one request the provider was sent.
type voiceAsk struct {
	// n is which message of the conversation it answers, from 0; step
	// counts the replies to that message (tool rounds).
	n, step int
	text    string
	images  int
	results []ai.ToolResult
	cfg     ai.ConversationConfig
}

// voiceAnswer is what the script answers with.
type voiceAnswer struct {
	// deltas are the pieces the text arrives in.
	deltas []string
	calls  []ai.ToolCall
	stop   ai.StopReason
	err    error
	// beforeLast runs before the last piece is sent.
	beforeLast func()
	// stuck: the provider does not answer until the turn is given up.
	stuck bool
}

func voiceText(deltas ...string) voiceAnswer { return voiceAnswer{deltas: deltas} }

func voiceCalls(calls ...ai.ToolCall) voiceAnswer { return voiceAnswer{calls: calls} }

func voiceCall(id, name string, in map[string]any) ai.ToolCall {
	return ai.ToolCall{ID: id, Name: name, Input: toolInput(in)}
}

type voiceModel struct {
	mu     sync.Mutex
	script func(ask voiceAsk) voiceAnswer
	asks   []voiceAsk
}

func (m *voiceModel) ListModels(context.Context) ([]ai.ModelInfo, error) {
	return []ai.ModelInfo{{ID: "claude-opus-5-5"}}, nil
}

func (m *voiceModel) NewConversation(cfg ai.ConversationConfig) ai.Conversation {
	return &voiceModelConv{m: m, cfg: cfg}
}

// seen are the requests of spoken conversations, in order. The time
// line the recorder puts in front of every message is taken off.
func (m *voiceModel) seen() []voiceAsk {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []voiceAsk
	for _, ask := range m.asks {
		if ask.cfg.System != aiVoicePrompt {
			continue
		}
		if rest, ok := strings.CutPrefix(ask.text, "[Current time: "); ok {
			_, ask.text, _ = strings.Cut(rest, "]\n\n")
		}
		out = append(out, ask)
	}
	return out
}

// others counts the requests that were not a spoken conversation's:
// the turns the recorder runs beside one.
func (m *voiceModel) others() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := 0
	for _, ask := range m.asks {
		if ask.cfg.System != aiVoicePrompt {
			n++
		}
	}
	return n
}

// everything is every piece of text the provider was given: the system
// text, the messages and the tool results.
func (m *voiceModel) everything() string {
	var b strings.Builder
	for _, ask := range m.seen() {
		b.WriteString(ask.cfg.System + "\n" + ask.text + "\n")
		for _, r := range ask.results {
			b.WriteString(r.Text + "\n")
		}
	}
	return b.String()
}

type voiceModelConv struct {
	m       *voiceModel
	cfg     ai.ConversationConfig
	n, step int
}

func (c *voiceModelConv) answer(ctx context.Context, ask voiceAsk, onText func(string)) (*ai.Turn, error) {
	ask.cfg = c.cfg
	c.m.mu.Lock()
	c.m.asks = append(c.m.asks, ask)
	script := c.m.script
	c.m.mu.Unlock()
	if c.cfg.System != aiVoicePrompt {
		// Another job of the recorder's (an instruction's own turn, say):
		// the script is only for conversations.
		return finishTurn(&ai.Turn{Text: "Nothing to do."}, c.cfg.Model), nil
	}
	ans := script(ask)
	if ans.stuck {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if ans.err != nil {
		return nil, ans.err
	}
	for i, d := range ans.deltas {
		if i == len(ans.deltas)-1 && ans.beforeLast != nil {
			ans.beforeLast()
		}
		if onText != nil {
			onText(d)
		}
	}
	turn := &ai.Turn{Text: strings.Join(ans.deltas, ""), ToolCalls: ans.calls, Stop: ans.stop}
	if len(ans.calls) > 0 && turn.Stop == "" {
		turn.Stop = ai.StopToolUse
	}
	return finishTurn(turn, c.cfg.Model), nil
}

func (c *voiceModelConv) user(ctx context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	ask := voiceAsk{n: c.n, text: text, images: len(images)}
	c.n++
	c.step = 1
	return c.answer(ctx, ask, onText)
}

func (c *voiceModelConv) SendUser(ctx context.Context, text string, onText func(string)) (*ai.Turn, error) {
	return c.user(ctx, text, nil, onText)
}

func (c *voiceModelConv) SendUserImages(ctx context.Context, text string, images [][]byte, onText func(string)) (*ai.Turn, error) {
	return c.user(ctx, text, images, onText)
}

func (c *voiceModelConv) SendToolResults(ctx context.Context, _ []ai.ToolCall, results []ai.ToolResult, onText func(string)) (*ai.Turn, error) {
	ask := voiceAsk{n: c.n - 1, step: c.step, results: results}
	c.step++
	return c.answer(ctx, ask, onText)
}

func (c *voiceModelConv) Continue(ctx context.Context, onText func(string)) (*ai.Turn, error) {
	ask := voiceAsk{n: c.n - 1, step: c.step}
	c.step++
	return c.answer(ctx, ask, onText)
}

// ---- the hearing and the microphone ------------------------------------------------

type voiceHearing struct {
	mu     sync.Mutex
	heard  chan voice.Heard
	muted  bool
	mutes  []bool
	frames int
	closed bool
}

func (h *voiceHearing) Write([]byte, time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("the hearing is over")
	}
	h.frames++
	return nil
}

func (h *voiceHearing) Mute(on bool) {
	h.mu.Lock()
	h.muted = on
	h.mutes = append(h.mutes, on)
	h.mu.Unlock()
}

func (h *voiceHearing) Heard() <-chan voice.Heard { return h.heard }

func (h *voiceHearing) Close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.closed = true
		close(h.heard)
	}
}

func (h *voiceHearing) send(kind voice.HeardKind, text string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		h.heard <- voice.Heard{Kind: kind, Text: text}
	}
}

// mumble is speech of the given length that no words were made out of.
func (h *voiceHearing) mumble(d time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.closed {
		at := time.Unix(1000, 0)
		h.heard <- voice.Heard{Kind: voice.HeardFinal, Started: at, Ended: at.Add(d)}
	}
}

func (h *voiceHearing) state() (muted bool, mutes int, closed bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.muted, len(h.mutes), h.closed
}

type voiceListener struct {
	mu      sync.Mutex
	err     error
	noReady bool
	// before runs when a hearing is asked for, before it is made.
	before   func()
	hearings []*voiceHearing
	formats  []voice.AudioFormat
}

func (l *voiceListener) Name() string { return "test-hearing" }

func (l *voiceListener) Listen(ctx context.Context, f voice.AudioFormat) (voice.Hearing, error) {
	l.mu.Lock()
	before := l.before
	l.mu.Unlock()
	if before != nil {
		before()
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err != nil {
		return nil, l.err
	}
	// As the real hearing: one that was ended is not started.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	h := &voiceHearing{heard: make(chan voice.Heard, 32), muted: true}
	if !l.noReady {
		h.heard <- voice.Heard{Kind: voice.HeardReady}
	}
	l.hearings = append(l.hearings, h)
	l.formats = append(l.formats, f)
	return h, nil
}

func (l *voiceListener) last() *voiceHearing {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.hearings) == 0 {
		return nil
	}
	return l.hearings[len(l.hearings)-1]
}

// voiceMic is a microphone that sends a frame every moment until it is
// closed, or nothing at all when it is silent.
type voiceMic struct {
	format voice.AudioFormat
	silent bool
	mu     sync.Mutex
	stop   chan struct{}
	done   chan struct{}
	closed bool
}

func (m *voiceMic) Format() voice.AudioFormat { return m.format }

func (m *voiceMic) Start(onFrame func(frame []byte, at time.Time)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.stop != nil || m.silent {
		return
	}
	m.stop, m.done = make(chan struct{}), make(chan struct{})
	go func(stop, done chan struct{}) {
		defer close(done)
		tick := time.NewTicker(200 * time.Microsecond)
		defer tick.Stop()
		for {
			select {
			case <-stop:
				return
			case at := <-tick.C:
				onFrame([]byte{0xd5, 0xd5}, at)
			}
		}
	}(m.stop, m.done)
}

// drop stops the sound without closing the microphone, as a camera's
// stream does when it breaks off.
func (m *voiceMic) drop() {
	m.mu.Lock()
	stop, done := m.stop, m.done
	m.stop, m.done = nil, nil
	m.silent = true
	m.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

func (m *voiceMic) Close() {
	m.mu.Lock()
	stop, done := m.stop, m.done
	was := m.closed
	m.closed = true
	m.mu.Unlock()
	if was || stop == nil {
		return
	}
	close(stop)
	<-done
}

func (m *voiceMic) isClosed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.closed
}

// ---- the bench ---------------------------------------------------------------------

type voiceEnv struct {
	*watchEnv
	talk     *voiceModel
	listener *voiceListener
	target   string

	vmu sync.Mutex
	// mics are the microphones that were opened, by camera.
	mics map[string][]*voiceMic
	// micErr is what opening a camera's microphone answers; micFormat
	// what its sound is; micSilent: it sends nothing.
	micErr    error
	micFormat voice.AudioFormat
	micSilent bool
	// waiting are the long waits nobody ended yet; elapsed the lengths
	// that are over as soon as they are asked for.
	waiting map[time.Duration][]chan time.Time
	elapsed map[time.Duration]bool
	// loud: the loudspeaker was sent sound while the microphone was
	// listened to.
	loud bool

	stopRun func()
}

// newVoiceEnv is the watch bench with everything a conversation needs:
// the assistant on with a chosen model on an Anthropic connection, the
// four model library entries installed, a hearing, a microphone and a
// loudspeaker at the door camera, one notification target, and
// RunVoice running.
func newVoiceEnv(t *testing.T) *voiceEnv {
	t.Helper()
	env := &voiceEnv{
		watchEnv: newWatchEnv(t), listener: &voiceListener{},
		mics:      map[string][]*voiceMic{},
		micFormat: voice.AudioFormat{Codec: voice.CodecPCMA, SampleRate: 8000, Channels: 1},
		waiting:   map[time.Duration][]chan time.Time{}, elapsed: map[time.Duration]bool{},
	}
	a := env.api
	ctx := context.Background()

	_, _, err := a.Extensions.Update(ctx, aiExtensionID,
		defs.ExtensionUpdate{Settings: map[string]any{"model": "chosen-model", "effort": "medium"}})
	require.NoError(t, err)

	env.talk = &voiceModel{script: func(ask voiceAsk) voiceAnswer {
		if ask.n == 0 {
			return voiceText("Hello", ". How can", " I help?")
		}
		return voiceText("Okay.")
	}}
	useProvider(t, env.talk)

	oldListener, oldMic := newVoiceListener, openCameraMic
	newVoiceListener = func(*API) (voice.Listener, error) { return env.listener, nil }
	openCameraMic = func(_ *API, cam *store.Camera) (cameraMic, error) {
		env.vmu.Lock()
		defer env.vmu.Unlock()
		if env.micErr != nil {
			return nil, env.micErr
		}
		mic := &voiceMic{format: env.micFormat, silent: env.micSilent}
		env.mics[cam.ID] = append(env.mics[cam.ID], mic)
		return mic, nil
	}
	t.Cleanup(func() { newVoiceListener, openCameraMic = oldListener, oldMic })

	// The loudspeaker notes whether the microphone was listened to
	// while it played.
	env.session.onWrite = func(int) {
		if h := env.listener.last(); h != nil {
			if muted, _, _ := h.state(); !muted {
				env.vmu.Lock()
				env.loud = true
				env.vmu.Unlock()
			}
		}
	}

	// Short waits (pacing the sound, the echo guard) pass at once and
	// move the clock; long ones wait for the test.
	g := a.guard()
	g.mu.Lock()
	g.after = func(d time.Duration) <-chan time.Time {
		ch := make(chan time.Time, 1)
		env.vmu.Lock()
		defer env.vmu.Unlock()
		if d <= time.Second || env.elapsed[d] {
			ch <- env.clock.Advance(d)
			return ch
		}
		env.waiting[d] = append(env.waiting[d], ch)
		return ch
	}
	g.mu.Unlock()

	a.NotifDispatcher = notifications.NewDispatcher(a.Store, a.Vault, a.EventsService,
		notifications.SitePayload{ID: "site-1", Name: "Home"}, func(string, string) string { return "" }, a)
	env.target = env.addTarget(t, "Hook")

	voiceLibrary(t, a, modellib.IDSpeech, modellib.IDOnnxRuntime, modellib.IDSpeechEngine, modellib.IDVoice)

	env.run(t)
	t.Cleanup(func() { env.stopRun() })
	return env
}

// run starts RunVoice and waits until conversations may start.
func (e *voiceEnv) run(t *testing.T) {
	t.Helper()
	a := e.api
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		a.RunVoice(ctx)
	}()
	var once sync.Once
	e.stopRun = func() {
		once.Do(func() {
			cancel()
			select {
			case <-stopped:
			case <-time.After(10 * time.Second):
				t.Error("RunVoice did not return: a conversation was left running")
			}
		})
	}
	require.True(t, waitFor(func() bool {
		a.voiceSt.mu.Lock()
		defer a.voiceSt.mu.Unlock()
		return a.voiceSt.ctx != nil
	}), "RunVoice did not start")
}

func (e *voiceEnv) addTarget(t *testing.T, name string) string {
	t.Helper()
	a := e.api
	ctx := context.Background()
	ct, nonce, err := a.Vault.Encrypt([]byte("hook-secret"))
	require.NoError(t, err)
	id := uuid.NewString()
	// Nothing is delivered in these tests: the dispatcher is not running.
	require.NoError(t, a.Store.NotificationTargets.Insert(ctx, &store.NotificationTarget{
		Kind: "webhook", ID: id, Name: name, WebhookURL: "http://192.0.2.9/hook",
		WebhookSecretCiphertext: ct, WebhookSecretNonce: nonce, Enabled: true,
	}))
	require.NoError(t, a.Store.NotificationSubscriptions.Insert(ctx, &store.NotificationSubscription{
		ID: uuid.NewString(), TargetID: id, QuietHoursStartMinute: -1, QuietHoursEndMinute: -1,
	}))
	return id
}

// voiceLibrary gives the API a model library that knows the four
// entries a conversation needs, served from a local test server, and
// installs the ones named.
func voiceLibrary(t *testing.T, a *API, install ...string) *modellib.Library {
	t.Helper()
	body := []byte("not a real model")
	sum := sha256.Sum256(body)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	t.Cleanup(srv.Close)
	var catalog []modellib.Entry
	for id, kind := range map[string]defs.ModelKind{
		modellib.IDSpeech: defs.ModelKindSpeech, modellib.IDOnnxRuntime: defs.ModelKindRuntime,
		modellib.IDSpeechEngine: defs.ModelKindRuntime, modellib.IDVoice: defs.ModelKindVoice,
	} {
		catalog = append(catalog, modellib.Entry{
			ID: id, Name: id, Version: "1", Kind: kind,
			Files: map[string]modellib.File{"any": {
				URL: srv.URL + "/" + id, SHA256: hex.EncodeToString(sum[:]), Size: int64(len(body)), As: "file.bin",
			}},
		})
	}
	lib, err := modellib.New(modellib.Options{Dir: filepath.Join(t.TempDir(), "models"), Catalog: catalog, Log: t.Logf})
	require.NoError(t, err)
	t.Cleanup(lib.Close)
	for _, id := range install {
		_, err := lib.Ensure(context.Background(), id, modellib.Actor{Kind: defs.AuditActorKindSystem, ID: "test"})
		require.NoError(t, err, id)
	}
	a.Models = lib
	return lib
}

// elapse says that waits of this length are over: the ones going on
// and the ones still to come.
func (e *voiceEnv) elapse(d time.Duration) {
	e.vmu.Lock()
	defer e.vmu.Unlock()
	e.elapsed[d] = true
	for _, ch := range e.waiting[d] {
		select {
		case ch <- e.clock.Advance(d):
		default:
		}
	}
	e.waiting[d] = nil
}

func (e *voiceEnv) pending(d time.Duration) int {
	e.vmu.Lock()
	defer e.vmu.Unlock()
	return len(e.waiting[d])
}

func (e *voiceEnv) wasLoud() bool {
	e.vmu.Lock()
	defer e.vmu.Unlock()
	return e.loud
}

func (e *voiceEnv) mic(camera string) *voiceMic {
	e.vmu.Lock()
	defer e.vmu.Unlock()
	list := e.mics[camera]
	if len(list) == 0 {
		return nil
	}
	return list[len(list)-1]
}

// press stores a doorbell event at a camera, as the bus would carry it.
func (e *voiceEnv) press(t *testing.T, camera string) events.Event {
	t.Helper()
	ev := e.event(t, camera, eventTypeDoorbell)
	ev.Change = events.Created
	return ev
}

// ring presses the doorbell at the door and starts the conversation.
func (e *voiceEnv) ring(t *testing.T) events.Event {
	t.Helper()
	ev := e.press(t, e.door)
	require.True(t, e.api.voiceDoorbell(context.Background(), &ev), "no conversation was started")
	return ev
}

// listening waits until the conversation at a camera listens to the
// microphone and sound is arriving.
func (e *voiceEnv) listening(t *testing.T, camera string) {
	t.Helper()
	require.True(t, waitFor(func() bool {
		c := e.api.voiceAt(camera)
		h := e.listener.last()
		if c == nil || h == nil {
			return false
		}
		muted, _, _ := h.state()
		return !muted && (e.micSilent || c.frames.Load() > 0)
	}), "the conversation at %s did not come to listen", camera)
}

// says has the visitor say something once the conversation listens,
// and waits until it was taken up.
func (e *voiceEnv) says(t *testing.T, camera, text string) {
	t.Helper()
	e.listening(t, camera)
	h := e.listener.last()
	_, before, _ := h.state()
	h.send(voice.HeardFinal, text)
	// Answered: the microphone closes when the assistant begins to
	// speak, not before.
	require.True(t, waitFor(func() bool {
		_, now, _ := h.state()
		return now > before
	}), "what the visitor said was not answered")
}

// tells has the visitor say something and waits only until the
// assistant was asked: for an assistant that then does not answer.
func (e *voiceEnv) tells(t *testing.T, camera, text string) {
	t.Helper()
	e.listening(t, camera)
	asked := len(e.talk.seen())
	e.listener.last().send(voice.HeardFinal, text)
	require.True(t, waitFor(func() bool { return len(e.talk.seen()) > asked }), "the assistant was not asked")
}

// over waits until the conversation at a camera is over and returns
// the conversation stored on the event.
func (e *voiceEnv) over(t *testing.T, camera, eventID string) *defs.EventConversation {
	t.Helper()
	require.True(t, waitFor(func() bool { return !e.api.voiceLive(camera) }), "the conversation at %s did not end", camera)
	conv := e.stored(t, eventID).Conversation
	require.NotNil(t, conv, "the event carries no conversation")
	require.Equal(t, defs.ConversationEnded, conv.State)
	require.NotNil(t, conv.EndedAt)
	require.True(t, e.free(camera), "the loudspeaker is still taken")
	return conv
}

// lines are a conversation's lines as "by: text".
func voiceLines(conv *defs.EventConversation) []string {
	out := []string{}
	for _, l := range conv.Lines {
		out = append(out, l.By+": "+l.Text)
	}
	return out
}

func (e *voiceEnv) voiceRows(t *testing.T) []*store.AIConversation {
	t.Helper()
	all, err := e.api.Store.AIConversations.List(context.Background())
	require.NoError(t, err)
	var out []*store.AIConversation
	for _, c := range all {
		if c.Kind == store.AIConvVoice {
			out = append(out, c)
		}
	}
	return out
}

func (e *voiceEnv) outbox(t *testing.T) []*store.NotificationOutboxRow {
	t.Helper()
	rows, err := e.api.Store.NotificationOutbox.ListRecent(context.Background(), 100)
	require.NoError(t, err)
	return rows
}

func (e *voiceEnv) eventsOf(t *testing.T, camera string) []*store.Event {
	t.Helper()
	evs, _, err := e.api.Store.Events.List(context.Background(), store.ListEventsFilter{CameraIDs: []string{camera}, Limit: 50})
	require.NoError(t, err)
	return evs
}
