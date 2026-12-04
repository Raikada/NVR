// Package api: spoken conversations at a camera.
//
// When a doorbell is pressed the assistant greets the visitor through
// the camera's loudspeaker, listens through its microphone and answers,
// for a short conversation. The assistant can start one itself with
// talk_with, and a person can start one from the client.
//
// This file holds what the rest of the recorder calls: whether a
// conversation can be held, starting one, ending one, and the loop that
// lives as long as the recorder. The conversation itself is in
// voice_conv.go, speaking in voice_say.go, what the model is told in
// voice_prompt.go and its tools in voice_tools.go.
//
// Sound is never written to disk here. Only the words go to the owner's
// AI connection. When the owner has connected an ElevenLabs key, the
// assistant's words are sent there to be spoken and the microphone's
// sound is sent there to be turned into words, while the conversation
// listens; without a key no sound leaves the recorder.
package api //nolint:revive

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/listen"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/tts"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// The fixed constants of a conversation. None of them is a setting.
const (
	// voiceMaxLength is the longest a conversation lasts.
	voiceMaxLength = 3 * time.Minute
	// voiceSilenceEnds: nobody spoke for this long after the assistant
	// finished, so the conversation ends.
	voiceSilenceEnds = 20 * time.Second
	// voiceSpeechHold is the longest the silence clock is held after
	// someone started to speak and before what they said arrives.
	voiceSpeechHold = 25 * time.Second
	// voiceMaxTurns is how many things a visitor says are answered.
	voiceMaxTurns = 12
	// voiceTurnTimeout bounds one model turn, tools included.
	voiceTurnTimeout = 30 * time.Second
	// voiceMaxRounds is how many tool rounds one turn may take.
	voiceMaxRounds = 4
	// voiceReplySentences is how many sentences of a reply are spoken;
	// the rest is dropped.
	voiceReplySentences = 3
	// voiceSentenceChars is the longest one sentence may be.
	voiceSentenceChars = guardSpeakMaxChars
	// voiceEchoGuard is the pause after the loudspeaker stops and before
	// the microphone is listened to again.
	voiceEchoGuard = 400 * time.Millisecond
	// voiceRecogniseWait is the longest the greeting waits for the first
	// look for faces.
	voiceRecogniseWait = 3 * time.Second
	// voiceStartTimeout is the longest voiceDoorbell takes to decide.
	voiceStartTimeout = 5 * time.Second
	// voiceEndWait is how long voiceEnd waits for the loudspeaker.
	voiceEndWait = 3 * time.Second
	// voiceUnheardMin: speech at least this long that no words were made
	// out of is told to the assistant; anything shorter is a noise.
	voiceUnheardMin = 300 * time.Millisecond
	// voiceUnheardMax is how often in a row the assistant is told that
	// someone spoke and was not understood.
	voiceUnheardMax = 2
	// voiceResumeMessage is what the assistant is asked with when the
	// visitor began to speak again while it was thinking and no more
	// words came of it.
	voiceResumeMessage = "The visitor made a sound and no more words were made out. Answer what they said before."
	// voiceWentOnNote goes in front of what a visitor said after they
	// spoke on while the assistant was thinking.
	voiceWentOnNote = "[The visitor went on speaking before you had answered, so nothing of your answer was said. Answer everything they have said.]\n\n"
	// voiceUnheardMessage is what the assistant is told when someone
	// spoke and was not understood.
	voiceUnheardMessage = "The visitor said something, but the microphone did not catch the words."
	// voiceTellOwnerMax is how often tell_owner sends in one conversation.
	voiceTellOwnerMax = 3
	// voiceHeardMaxChars is the most that is kept of one thing a visitor said.
	voiceHeardMaxChars = 500
	// voiceOpeningMaxChars is the longest opening a conversation is started with.
	voiceOpeningMaxChars = 300
	// voiceGoodbye is said when the recorder ends a conversation for
	// time or turns.
	voiceGoodbye = "I have to go now. Goodbye."
	// voiceSorry is said when the provider refuses or fails.
	voiceSorry = "Sorry, I can't help with that. Goodbye."
	// voiceDefaultOpening is said first when a person starts a
	// conversation without words of their own.
	voiceDefaultOpening = "Hello. How can I help you?"
	// voiceEndMark is what the assistant ends a reply with to close the
	// conversation. It is never spoken and never stored.
	voiceEndMark = "[[end]]"

	// aiTaskVoice is the task name of a conversation's session.
	aiTaskVoice = "voice"

	auditActionAIConversationStarted = "ai.conversation.started"
	auditActionAIConversationEnded   = "ai.conversation.ended"
	auditActionAIOwnerTold           = "ai.owner.told"
)

// newVoiceListener gives the hearing: the local one, built from the
// installed files. Tests replace it. Its error is one plain sentence.
var newVoiceListener = installedVoiceListener

func installedVoiceListener(a *API) (voice.Listener, error) {
	lib := a.Models
	if lib == nil {
		return nil, errors.New(voiceNotInstalled)
	}
	return listen.New(listen.Options{
		Files: func() (listen.Files, error) {
			speechDir, ok := lib.Path(modellib.IDSpeech)
			if !ok {
				return listen.Files{}, errors.New(voiceNotInstalled)
			}
			runtimeDir, ok := lib.Path(modellib.IDOnnxRuntime)
			if !ok {
				return listen.Files{}, errors.New("The speech runtime is not installed (Extensions, Models).") //nolint:revive,staticcheck
			}
			encoder, decoder, tokens, vad, err := modellib.SpeechFiles(speechDir)
			if err != nil {
				return listen.Files{}, errors.New("The speech model's files are not complete. Remove it and install it again (Extensions, Models).") //nolint:revive,staticcheck
			}
			return listen.Files{
				RuntimeLib: modellib.RuntimeLib(runtimeDir),
				Encoder:    encoder, Decoder: decoder, Tokens: tokens, VAD: vad,
			}, nil
		},
		Log: func(level logger.Level, format string, args ...any) {
			a.Log(level, "conversation: "+format, args...)
		},
	}), nil
}

// cameraMic is a camera's microphone as the loop uses it; *listen.Mic
// is one.
type cameraMic interface {
	Format() voice.AudioFormat
	Start(onFrame func(frame []byte, at time.Time))
	Close()
}

// openCameraMic opens a camera's microphone: the main stream (the path
// named after the camera) first, the sub stream (name + "_sub") when
// the main one has no sound. Tests replace it.
var openCameraMic = streamCameraMic

func streamCameraMic(a *API, cam *store.Camera) (cameraMic, error) {
	if a.MicPaths == nil {
		return nil, errors.New("This camera's stream is not running.") //nolint:revive,staticcheck
	}
	mic, err := listen.OpenMic(a.MicPaths, cam.Name, a)
	if err == nil {
		return mic, nil
	}
	if !errors.Is(err, listen.ErrNoAudio) {
		return nil, err
	}
	sub, serr := listen.OpenMic(a.MicPaths, cam.Name+"_sub", a)
	if serr != nil {
		// What the main stream said is the answer: it is the camera's
		// own, and a camera need not have a sub stream at all.
		return nil, err
	}
	return sub, nil
}

// voiceState is what the API keeps about conversations.
type voiceState struct {
	mu sync.Mutex
	// ctx is RunVoice's context: every conversation lives under it. It
	// is nil until RunVoice has started and after it has stopped.
	ctx context.Context
	// convs are the conversations going on, by camera.
	convs map[string]*voiceConv
	// started are the events a conversation was started for, so an
	// upgrade of such an event is not taken for a new press.
	started map[string]time.Time
	// said is the last reason each camera was refused for, so the log
	// says it once.
	said map[string]string
	wg   sync.WaitGroup
}

// voiceStartedKept is how long an event is remembered as having had a
// conversation started for it.
const voiceStartedKept = time.Hour

// voiceRefusal says why a conversation cannot be held.
type voiceRefusal struct {
	// code is a short word for audit entries and tool results.
	code string
	// sentence is one plain sentence for a person or the model.
	sentence string
}

const voiceNotInstalled = "Conversations are off: the speech model is not installed (Extensions, Models)."

func voiceRefuse(code, sentence string) *voiceRefusal {
	return &voiceRefusal{code: code, sentence: sentence}
}

// voiceActor is who started a conversation, for the audit log.
type voiceActor struct {
	kind     defs.AuditActorKind
	id       string
	sourceIP string
}

// voiceStart is a request for a conversation.
type voiceStart struct {
	camera    *store.Camera
	startedBy string // a defs.ConversationBy* value
	// event is the doorbell event when a press started it; nil otherwise.
	event *events.Event
	// opening is what is said first when it was not a press. It is
	// already cleaned.
	opening string
	actor   voiceActor
}

// voiceMeans is everything a conversation at one camera needs.
type voiceMeans struct {
	// assistant is the assistant's card; settings is what a voice
	// session is opened with.
	assistant, settings aiSettings
	cam                 camvendor.Camera
	talker              camvendor.Talker
	via                 string
	speaker             speechVoice
	listener            voice.Listener
	mic                 cameraMic
}

// voiceEntries are the model library entries a conversation needs
// besides the speech model itself.
var voiceEntries = []string{modellib.IDOnnxRuntime, modellib.IDSpeechEngine, modellib.IDVoice}

// voiceInstalled says whether everything a conversation needs from the
// model library is there. When the speech model is and something else
// is not, a start (start true) begins the installs of what is missing,
// so that the next one works; a question about whether one can be held
// (start false) downloads nothing and only says what is missing.
func (a *API) voiceInstalled(start bool) *voiceRefusal {
	lib := a.Models
	if lib == nil {
		return voiceRefuse("not_installed", voiceNotInstalled)
	}
	if _, ok := lib.Path(modellib.IDSpeech); !ok {
		if _, _, installing := lib.Progress(modellib.IDSpeech); installing {
			return voiceRefuse("downloading", "The speech model is still downloading.")
		}
		return voiceRefuse("not_installed", voiceNotInstalled)
	}
	var missing string
	downloading := true
	for _, id := range voiceEntries {
		if _, ok := lib.Path(id); ok {
			continue
		}
		if missing == "" {
			missing = id
		}
		if _, _, installing := lib.Progress(id); !installing {
			downloading = false
		}
	}
	if missing == "" {
		return nil
	}
	if !modellib.Supported() {
		return voiceRefuse("unsupported",
			"Conversations cannot run here: this recorder's processor ("+modellib.Platform()+") has no speech engine.")
	}
	what := "voice"
	if missing == modellib.IDOnnxRuntime {
		what = "speech runtime"
	}
	if start {
		a.voiceSpeechInstalled(modellib.Actor{Kind: defs.AuditActorKindSystem, ID: "recorder"})
	} else if !downloading {
		return voiceRefuse("not_installed",
			"The "+what+" is not installed. It is downloaded when a conversation is next started, or install it in Extensions, Models.")
	}
	return voiceRefuse("downloading", "The "+what+" is still downloading.")
}

// voiceSpeechInstalled is called when someone asks for the speech entry
// to be installed: it starts, in the background, the installs of the
// other things a conversation needs.
func (a *API) voiceSpeechInstalled(by modellib.Actor) {
	lib := a.Models
	if lib == nil || !modellib.Supported() {
		return
	}
	by.For = defs.ModelUserConversation
	for _, id := range voiceEntries {
		if _, ok := lib.Path(id); ok {
			continue
		}
		if _, _, installing := lib.Progress(id); installing {
			continue
		}
		// Install starts the download and returns; nobody waits for it.
		if _, err := lib.Install(id, by); err != nil {
			a.Log(logger.Warn, "conversation: %s could not be installed: %v", id, err)
		}
	}
}

// voiceCheck goes through what a conversation at a camera needs, in
// order, and returns the first thing that is missing. It does not look
// at whether a conversation is already going on. With keep it hands
// back the means, the open microphone among them, which the caller
// must close; without, nothing is left open. keep is also what tells a
// start from a question: only a start downloads what is missing from
// the model library.
func (a *API) voiceCheck(ctx context.Context, row *store.Camera, keep bool) (*voiceMeans, *voiceRefusal) {
	a.voiceSt.mu.Lock()
	running := a.voiceSt.ctx != nil
	a.voiceSt.mu.Unlock()
	if !running || a.Store == nil || a.EventsService == nil {
		return nil, voiceRefuse("not_running", "Conversations are not running on this recorder right now.")
	}
	enabled, assistant, err := a.aiAssistantSettings(ctx)
	if err != nil || !enabled {
		return nil, voiceRefuse("assistant_off", "The assistant is switched off.")
	}
	if model, _ := aiModelFor(aiPurposeVoice, assistant); model == "" {
		return nil, voiceRefuse("no_model", "The assistant has no model chosen (Extensions, AI assistant).")
	}
	if no := a.voiceInstalled(keep); no != nil {
		return nil, no
	}
	m := &voiceMeans{assistant: assistant, settings: aiSettingsFor(aiPurposeVoice, assistant)}

	// The loudspeaker. The camera is asked now, as speak does.
	m.cam = a.guardVendorCamera(ctx, row)
	found := a.talkResolve(ctx, m.cam)
	m.talker, _ = a.vendors().ByID(found.via).(camvendor.Talker)
	if !found.ok || m.talker == nil {
		return nil, voiceRefuse("no_loudspeaker", "This camera has no loudspeaker the recorder can reach.")
	}
	m.via = found.via

	// The voice. Its files are installed, so this does not wait.
	m.speaker, err = a.speechVoiceNow(ctx, modellib.Actor{
		Kind: defs.AuditActorKindSystem, ID: "recorder", For: defs.ModelUserConversation,
	})
	var settingUp *speechSettingUp
	switch {
	case errors.As(err, &settingUp):
		return nil, voiceRefuse("downloading", "The voice is still downloading.")
	case err != nil:
		return nil, voiceRefuse("no_voice", err.Error())
	}

	// The hearing and the microphone.
	m.listener, err = a.voiceListenerNow(ctx)
	if err != nil {
		return nil, voiceRefuse("no_hearing", err.Error())
	}
	mic, err := openCameraMic(a, row)
	switch {
	case errors.Is(err, listen.ErrNoAudio):
		return nil, voiceRefuse("no_sound", "This camera sends no sound, so the recorder cannot hear a visitor.")
	case err != nil:
		return nil, voiceRefuse("no_microphone", err.Error())
	}
	if err := listen.Supports(mic.Format()); err != nil {
		mic.Close()
		return nil, voiceRefuse("no_microphone", err.Error())
	}
	if !keep {
		mic.Close()
		return nil, nil
	}
	m.mic = mic
	return m, nil
}

// voiceSayOnce writes a refusal to the log, once per camera per reason.
func (a *API) voiceSayOnce(cameraID string, no *voiceRefusal) {
	v := &a.voiceSt
	v.mu.Lock()
	if v.said == nil {
		v.said = map[string]string{}
	}
	again := v.said[cameraID] == no.sentence
	v.said[cameraID] = no.sentence
	v.mu.Unlock()
	if !again {
		a.Log(logger.Info, "conversation: none was started at camera %s: %s", cameraID, no.sentence)
	}
}

// voiceBeginFn is voiceBegin, reached through a variable by talk_with:
// naming it from the tool's initializer would make the tool lists
// depend on themselves.
var voiceBeginFn func(a *API, ctx context.Context, s voiceStart) (*voiceConv, *voiceRefusal)

func init() { voiceBeginFn = (*API).voiceBegin }

// voiceBegin starts a conversation: it checks that one can be held,
// registers it for the camera, takes the loudspeaker for its whole
// length, finds or makes the event its transcript goes on and writes
// the empty conversation onto it. The conversation then runs on its
// own, under RunVoice's context; ctx only bounds the start.
func (a *API) voiceBegin(ctx context.Context, s voiceStart) (*voiceConv, *voiceRefusal) {
	ctx, stop := context.WithTimeout(ctx, voiceStartTimeout)
	defer stop()
	cameraID := s.camera.ID
	refuse := func(no *voiceRefusal) (*voiceConv, *voiceRefusal) {
		a.voiceSayOnce(cameraID, no)
		return nil, no
	}
	goingOn := voiceRefuse("going_on", "A conversation is already going on at this camera.")
	if a.voiceLive(cameraID) {
		return refuse(goingOn)
	}
	means, no := a.voiceCheck(ctx, s.camera, true)
	if no != nil {
		return refuse(no)
	}
	name := cameraRowName(s.camera)

	v := &a.voiceSt
	v.mu.Lock()
	switch {
	case v.ctx == nil || v.ctx.Err() != nil:
		no = voiceRefuse("not_running", "Conversations are not running on this recorder right now.")
	case v.convs[cameraID] != nil:
		no = goingOn
	case !a.talk.claim(cameraID):
		no = voiceRefuse("busy", "Someone is talking through "+name+" right now.")
	}
	if no != nil {
		v.mu.Unlock()
		means.mic.Close()
		return refuse(no)
	}
	cctx, cancel := context.WithCancel(v.ctx)
	c := &voiceConv{
		a: a, ctx: cctx, cancel: cancel, done: make(chan struct{}),
		cameraID: cameraID, cameraName: name,
		startedBy: s.startedBy, opening: s.opening, event: s.event, actor: s.actor,
		means: means,
	}
	if v.convs == nil {
		v.convs = map[string]*voiceConv{}
	}
	v.convs[cameraID] = c
	delete(v.said, cameraID)
	v.wg.Add(1)
	v.mu.Unlock()

	if err := c.record(ctx); err != nil {
		a.Log(logger.Warn, "conversation: the one at camera %s could not be recorded and was not started: %v", cameraID, err)
		c.abandon()
		return nil, voiceRefuse("failed", "The conversation could not be recorded, so it was not started.")
	}
	v.mu.Lock()
	if v.started == nil {
		v.started = map[string]time.Time{}
	}
	now := time.Now()
	for id, at := range v.started {
		if now.Sub(at) > voiceStartedKept {
			delete(v.started, id)
		}
	}
	v.started[c.eventID] = now
	v.mu.Unlock()

	model, _ := aiModelFor(aiPurposeVoice, means.assistant)
	a.emitAudit(defs.AuditLogEntryInput{
		ActorKind:     s.actor.kind,
		ActorID:       s.actor.id,
		Action:        auditActionAIConversationStarted,
		Outcome:       defs.AuditOutcomeSuccess,
		ResourceKind:  "camera",
		ResourceID:    cameraID,
		CorrelationID: c.eventID,
		SourceIP:      s.actor.sourceIP,
		Attributes: map[string]string{
			"camera": cameraID, "event": c.eventID, "started_by": s.startedBy, "model": model,
			"listener": means.listener.Name(), "voice": means.speaker.Name(),
		},
	})
	go c.run()
	return c, nil
}

// record finds the event the transcript goes on (the doorbell event, or
// a new `talk` event) and writes the conversation onto it, with no
// lines of its own yet. The lines of an earlier conversation on the
// same event stay in front.
func (c *voiceConv) record(ctx context.Context) error {
	a := c.a
	started := a.guard().clock().UTC()
	conv := defs.EventConversation{
		State: defs.ConversationActive, StartedBy: c.startedBy, StartedAt: started,
		Lines: []defs.EventConversationLine{},
	}
	conv.Model, _ = aiModelFor(aiPurposeVoice, c.means.assistant)
	if c.event != nil {
		c.eventID = c.event.ID
		if stored, err := a.EventsService.Get(ctx, c.eventID); err == nil && stored != nil && stored.Conversation != nil {
			conv.Lines = append(conv.Lines, stored.Conversation.Lines...)
		}
	} else {
		// One `talk` event for the whole conversation, as speak leaves
		// one for a sentence. It has no audio.
		payload, _ := json.Marshal(map[string]any{
			"by":           c.startedBy,
			"actor":        c.actor.id,
			"text":         c.opening,
			"duration_ms":  0,
			"audio":        false,
			"conversation": true,
		})
		ev := &events.Event{
			CameraID: c.cameraID, TypeID: talkEventType, Source: "ai",
			OccurredAt: started, Severity: "info", PayloadJSON: payload,
		}
		// The event and its conversation are written in one step: a start
		// that fails here leaves no `talk` event for words never said.
		if err := a.EventsService.InsertConversing(ctx, ev, conv); err != nil {
			return err
		}
		c.eventID = ev.ID
		c.conv = conv
		return nil
	}
	c.prior = len(conv.Lines)
	c.conv = conv
	_, err := a.EventsService.Converse(ctx, c.eventID, conv)
	return err
}

// abandon undoes the registration of a conversation that never ran.
func (c *voiceConv) abandon() {
	c.cancel()
	c.means.mic.Close()
	c.a.talk.release(c.cameraID)
	c.unregister()
}

func (c *voiceConv) unregister() {
	v := &c.a.voiceSt
	v.mu.Lock()
	if v.convs[c.cameraID] == c {
		delete(v.convs, c.cameraID)
	}
	v.mu.Unlock()
	close(c.done)
	v.wg.Done()
}

// voiceDoorbell starts a conversation for a doorbell press when one can
// be held. It returns once the conversation is registered (or refused),
// within voiceStartTimeout; the conversation then runs on its own.
// true: started. It is given every Created, Upgraded and Repeated
// doorbell message and decides itself: an Upgraded message for an event
// it already started a conversation for is refused (that is not a new
// press); Created and Repeated are presses.
func (a *API) voiceDoorbell(ctx context.Context, ev *events.Event) bool {
	if ev == nil || ev.ID == "" || ev.CameraID == "" || ev.TypeID != eventTypeDoorbell || a.Store == nil {
		return false
	}
	switch ev.Change {
	case events.Created, events.Repeated:
	case events.Upgraded:
		a.voiceSt.mu.Lock()
		_, had := a.voiceSt.started[ev.ID]
		a.voiceSt.mu.Unlock()
		if had {
			return false
		}
	default:
		return false
	}
	a.voiceSt.mu.Lock()
	running := a.voiceSt.ctx != nil
	a.voiceSt.mu.Unlock()
	if !running {
		return false
	}
	row, err := a.Store.Cameras.GetByID(ctx, ev.CameraID)
	if err != nil || row == nil {
		return false
	}
	press := *ev
	c, _ := a.voiceBegin(ctx, voiceStart{
		camera: row, startedBy: defs.ConversationByDoorbell, event: &press,
		actor: voiceActor{kind: defs.AuditActorKindSystem, id: "recorder"},
	})
	return c != nil
}

// voiceOnEvent reports whether a conversation is going on now for this event.
func (a *API) voiceOnEvent(eventID string) bool {
	if eventID == "" {
		return false
	}
	a.voiceSt.mu.Lock()
	defer a.voiceSt.mu.Unlock()
	for _, c := range a.voiceSt.convs {
		if c.eventID == eventID {
			return true
		}
	}
	return false
}

// voiceLive reports whether a conversation is going on at this camera.
func (a *API) voiceLive(cameraID string) bool {
	return a.voiceAt(cameraID) != nil
}

func (a *API) voiceAt(cameraID string) *voiceConv {
	a.voiceSt.mu.Lock()
	defer a.voiceSt.mu.Unlock()
	return a.voiceSt.convs[cameraID]
}

// voiceEnd asks the camera's conversation to end for the given reason
// (a defs.ConversationEnded* value) and waits up to voiceEndWait for the
// loudspeaker to be free. false when none was going on.
func (a *API) voiceEnd(cameraID, why string) bool {
	c := a.voiceAt(cameraID)
	if c == nil {
		return false
	}
	c.end(why)
	t := time.NewTimer(voiceEndWait)
	defer t.Stop()
	select {
	case <-c.done:
	case <-t.C:
	}
	return true
}

// RunVoice is the conversations' loop for the recorder's lifetime. It
// first closes the conversations the last run left marked as going on;
// from then on conversations may start, all under ctx. When ctx ends
// every conversation is ended as "restart", with nothing more said, and
// RunVoice waits for them.
func (a *API) RunVoice(ctx context.Context) {
	v := &a.voiceSt
	if a.EventsService != nil {
		closed, err := a.EventsService.CloseConversations(ctx, defs.ConversationEndedRestart)
		if err != nil {
			a.Log(logger.Warn, "conversation: the ones a stop cut off could not all be closed: %v", err)
		}
		if closed > 0 {
			a.Log(logger.Info, "conversation: closed %d that a stop of the recorder cut off", closed)
		}
	}
	v.mu.Lock()
	v.ctx = ctx
	v.mu.Unlock()
	<-ctx.Done()
	v.mu.Lock()
	v.ctx = nil
	v.mu.Unlock()
	v.wg.Wait()
}

// voiceOpening makes the first thing to say sayable. Empty gives the
// default; ok is false when it is too long.
func voiceOpening(text string) (opening string, ok bool) {
	if len([]rune(text)) > voiceOpeningMaxChars {
		return "", false
	}
	clean, err := tts.Clean(text, voiceOpeningMaxChars)
	if err != nil {
		return voiceDefaultOpening, true
	}
	return clean, true
}
