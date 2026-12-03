// Package api: the assistant's speak tool.
//
// speak says a short sentence through a camera's loudspeaker. The
// recorder turns the text into speech itself, with a voice from the
// model library run as a child process (internal/tts), and sends it
// over the same talk path a person's voice takes. What was said is in
// the audit log and on a `talk` event, like a person's talk.
//
// Nothing here pretends: a camera without a loudspeaker, a voice that
// is still downloading and a loudspeaker someone else is using each
// give a plain sentence that says nothing was said.
package api //nolint:revive

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"time"

	"github.com/bluenviron/mediamtx/internal/ai"
	"github.com/bluenviron/mediamtx/internal/camvendor"
	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/events"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/rbac"
	"github.com/bluenviron/mediamtx/internal/store"
	"github.com/bluenviron/mediamtx/internal/tts"
)

// Fixed limits of speak. They are not settings.
const (
	// guardSpeakMaxChars is the longest text one call says; longer text
	// is cut at a word.
	guardSpeakMaxChars = 300
	// guardSpeakMaxSeconds is the longest one call sounds.
	guardSpeakMaxSeconds = 30
	// guardSpeakSetupWait is how long a call waits for the voice to be
	// downloaded before it says that it is still downloading.
	guardSpeakSetupWait = 60 * time.Second
	// guardSpeakSetupMargin is how much of a turn's time the wait for
	// the voice leaves, so the assistant still reads that the voice is
	// downloading and can do something else. guardSpeakSetupMinWait is
	// the shortest the wait is cut to.
	guardSpeakSetupMargin  = 15 * time.Second
	guardSpeakSetupMinWait = 2 * time.Second
	// guardSpeakFinishMargin is how long past its audio a sentence that
	// outlives its turn may take before it is given up.
	guardSpeakFinishMargin = 5 * time.Second
	// guardSpeakSynthTimeout bounds turning the text into speech.
	guardSpeakSynthTimeout = 30 * time.Second
	// Silence sent before and after the speech, so a loudspeaker that
	// takes a moment to open does not swallow the first word and one
	// that closes early does not cut the last.
	guardSpeakLeadIn = 200 * time.Millisecond
	guardSpeakTail   = 300 * time.Millisecond
	// guardSpeakPiece is how much audio one write carries. Audio is
	// played as it arrives, so the pieces are sent in real time.
	guardSpeakPiece = 20 * time.Millisecond
	// guardSpeakDefaultRate is used when a camera names no rate; it is
	// the rate of G.711, which every back channel here carries.
	guardSpeakDefaultRate = 8000

	auditActionAICameraSpoke = "ai.camera.spoke"
)

// speakTool is the fifth guard tool.
var speakTool = aiTool{
	def: ai.ToolDef{
		Name: "speak",
		Description: "Say a short sentence through a camera's loudspeaker (list_cameras shows \"speak\" for a camera that has one). " +
			"The recorder turns the text into speech itself, in English. " +
			"People near the camera hear it, so say only what you would say to a stranger at the door: short, calm and plain. " +
			"A camera with no loudspeaker is left alone and the result says so.",
		Properties: map[string]any{
			"camera": prop("string", descCamera),
			"text":   prop("string", "What to say, in English, at most 300 characters."),
		},
		Required: []string{"camera", "text"},
	},
	perm:         rbac.PermCameraTalk,
	run:          toolSpeak,
	acts:         true,
	afterRestart: speakAfterRestart,
}

// speakAfterRestart is the rule for a speak call that had started and
// has no result: nobody knows how much of the sentence was heard, and
// it is never said again because of a cut. Nothing is sent to a
// loudspeaker here.
func speakAfterRestart(ctx context.Context, t *aiToolbox, c *store.AIToolCall) aiSettled {
	var args struct{ Camera, Text string }
	name := "a camera"
	if decodeToolInput(json.RawMessage(c.InputJSON), &args) == nil {
		name, _ = t.guardCutCamera(ctx, args.Camera)
	}
	return aiSettled{
		Text: "This was being said through " + name + " when the assistant's turn was cut off. " +
			"It may have been heard in full, in part, or not at all. Do not say it again because of the cut. " +
			"If something still needs saying, look first.",
		Outcome: store.AICallUnknown,
	}
}

// speechVoice turns text into 16-bit mono samples; tts.Voice behind
// installedVoice is the real one.
type speechVoice interface {
	Synthesize(ctx context.Context, text string) (pcm []int16, rate int, err error)
	// Name is what the audit log calls the voice.
	Name() string
}

type installedVoice struct{ voice tts.Voice }

func (v installedVoice) Synthesize(ctx context.Context, text string) ([]int16, int, error) {
	return v.voice.Synthesize(ctx, text)
}

func (v installedVoice) Name() string { return v.voice.Name }

// speechSettingUp is returned by newSpeechVoice when the voice is still
// being downloaded after the wait. It is not a failure: the download
// goes on, and a later call finds the voice installed.
type speechSettingUp struct {
	// done and total are the bytes of the downloads still running.
	done, total int64
}

func (e *speechSettingUp) Error() string {
	progress := ""
	if e.total > 0 {
		progress = fmt.Sprintf(" (%d of %d MB)", megabytes(e.done), megabytes(e.total))
	}
	return "The recorder is downloading its voice for the first time" + progress +
		". Nothing was said. Try again in about a minute."
}

func megabytes(n int64) int64 { return int64(math.Round(float64(n) / 1e6)) }

// newSpeechVoice gives the voice speak uses. Tests replace it. An
// error is a sentence for the model, or *speechSettingUp.
var newSpeechVoice = installedSpeechVoice

// installedSpeechVoice is the voice from the model library. The first
// time, it installs the speech engine and the voice, and waits for
// them for guardSpeakSetupWait, or less when the turn it is called in
// ends sooner: a call never waits out the turn, so the assistant is
// told that the voice is downloading while it can still act on that.
func installedSpeechVoice(ctx context.Context, a *API, by modellib.Actor) (speechVoice, error) {
	lib := a.Models
	if lib == nil {
		return nil, errors.New("Speech is not set up and cannot be: the recorder has no data directory.") //nolint:revive,staticcheck
	}
	noBuild := fmt.Errorf("Speech is not set up and cannot be: this recorder's processor (%s) has no speech engine.", modellib.Platform()) //nolint:revive,staticcheck
	if !modellib.Supported() {
		return nil, noBuild
	}

	ids := []string{modellib.IDSpeechEngine, modellib.IDVoice}
	type ensured struct {
		id, dir string
		err     error
	}
	// The wait ends with wctx; the installs themselves go on.
	wctx, stopWaiting := context.WithCancel(ctx)
	defer stopWaiting()
	results := make(chan ensured, len(ids))
	for _, id := range ids {
		go func(id string) {
			dir, err := lib.Ensure(wctx, id, by)
			results <- ensured{id: id, dir: dir, err: err}
		}(id)
	}

	g := a.guard()
	g.mu.Lock()
	after := g.after
	g.mu.Unlock()
	wait := guardSpeakSetupWait
	if deadline, ok := ctx.Deadline(); ok {
		if left := time.Until(deadline) - guardSpeakSetupMargin; left < wait {
			wait = max(left, guardSpeakSetupMinWait)
		}
	}
	waited := after(wait)
	// downloading is what is still being downloaded, nil when nothing is.
	downloading := func() *speechSettingUp {
		var busy *speechSettingUp
		for _, id := range ids {
			if done, total, installing := lib.Progress(id); installing {
				if busy == nil {
					busy = &speechSettingUp{}
				}
				busy.done += done
				busy.total += total
			}
		}
		return busy
	}
	// ended is the answer when the turn is over before the voice is
	// there: the download goes on, and that is what is said.
	ended := func() error {
		if busy := downloading(); busy != nil {
			return busy
		}
		return ctx.Err()
	}
	dirs := map[string]string{}
	for len(dirs) < len(ids) {
		select {
		case r := <-results:
			switch {
			case errors.Is(r.err, modellib.ErrUnsupported):
				return nil, noBuild
			case r.err != nil && ctx.Err() != nil:
				return nil, ended()
			case r.err != nil:
				return nil, fmt.Errorf("Speech is not set up and could not be: %s.", r.err.Error()) //nolint:revive,staticcheck
			}
			dirs[r.id] = r.dir
		case <-waited:
			// Stop looking at the clock: a nil channel never fires.
			waited = nil
			if busy := downloading(); busy != nil {
				return nil, busy
			}
			// Nothing is downloading, so both answers are about to come.
		case <-ctx.Done():
			return nil, ended()
		}
	}

	bin, libDir, err := modellib.SpeechEngine(dirs[modellib.IDSpeechEngine])
	if err != nil {
		return nil, fmt.Errorf("Speech is not set up and could not be: %s.", err.Error()) //nolint:revive,staticcheck
	}
	model, tokens, dataDir, err := modellib.VoiceFiles(dirs[modellib.IDVoice])
	if err != nil {
		return nil, fmt.Errorf("Speech is not set up and could not be: %s.", err.Error()) //nolint:revive,staticcheck
	}
	return installedVoice{voice: tts.Voice{
		Bin: bin, LibDir: libDir, Model: model, Tokens: tokens, DataDir: dataDir, Name: modellib.IDVoice,
	}}, nil
}

// speakBytes lays out what is sent to the loudspeaker: silence, the
// speech, silence, as 16-bit little-endian samples.
func speakBytes(speech []int16, rate int) []byte {
	lead := int(int64(rate) * int64(guardSpeakLeadIn) / int64(time.Second))
	tail := int(int64(rate) * int64(guardSpeakTail) / int64(time.Second))
	out := make([]byte, 2*(lead+len(speech)+tail))
	for i, s := range speech {
		binary.LittleEndian.PutUint16(out[2*(lead+i):], uint16(s))
	}
	return out
}

func pcmDuration(bytes, rate int) time.Duration {
	if rate <= 0 {
		return 0
	}
	return time.Duration(bytes/2) * time.Second / time.Duration(rate)
}

func fmtSeconds(d time.Duration) string {
	return strconv.FormatFloat(math.Round(d.Seconds()*10)/10, 'f', -1, 64)
}

// speakSend writes audio to an open loudspeaker in pieces of
// guardSpeakPiece, each sent when the one before has had time to play.
// It returns how many bytes the camera took.
func (a *API) speakSend(ctx context.Context, sess camvendor.TalkSession, audio []byte, rate int) (int, error) {
	g := a.guard()
	g.mu.Lock()
	after := g.after
	g.mu.Unlock()
	piece := 2 * int(int64(rate)*int64(guardSpeakPiece)/int64(time.Second))
	if piece < 2 {
		piece = 2
	}
	started := g.clock()
	sent := 0
	for sent < len(audio) {
		end := sent + piece
		if end > len(audio) {
			end = len(audio)
		}
		if err := sess.Write(audio[sent:end]); err != nil {
			return sent, err
		}
		sent = end
		// Timed against the start, so slow writes do not add up.
		if wait := started.Add(pcmDuration(sent, rate)).Sub(g.clock()); wait > 0 {
			select {
			case <-after(wait):
			case <-ctx.Done():
				return sent, ctx.Err()
			}
		}
	}
	return sent, nil
}

func toolSpeak(ctx context.Context, t *aiToolbox, in json.RawMessage) (ai.ToolResult, map[string]string, error) {
	var args struct{ Camera, Text string }
	if err := decodeToolInput(in, &args); err != nil {
		return ai.ToolResult{}, nil, err
	}
	attrs := map[string]string{"camera": args.Camera}
	row, name, err := t.guardCameraRow(ctx, args.Camera)
	if err != nil {
		return guardFailed(attrs, err)
	}
	text, err := tts.Clean(args.Text, guardSpeakMaxChars)
	if err != nil {
		return guardFailed(attrs, errors.New("give the words to say"))
	}
	attrs["chars"] = strconv.Itoa(len([]rune(text)))
	a := t.api
	nothing := func(result, sentence, summary string) (ai.ToolResult, map[string]string, error) {
		attrs["result"] = result
		return ai.ToolResult{Text: sentence, Summary: summary}, attrs, nil
	}

	// The loudspeaker. The camera is asked now, whatever list_cameras said.
	cam := a.guardVendorCamera(ctx, row)
	found := a.talkResolve(ctx, cam)
	talker, _ := a.vendors().ByID(found.via).(camvendor.Talker)
	if !found.ok || talker == nil {
		return guardUnsupported(attrs, name+" has no loudspeaker the recorder can reach. Nothing was said.", name+" has no loudspeaker")
	}

	// The voice.
	voice, err := newSpeechVoice(ctx, a, modellib.Actor{
		Kind: defs.AuditActorKindAI, ID: t.actorID, For: defs.ModelUserSpeak, SourceIP: t.sourceIP, CorrelationID: t.correlationID,
	})
	var settingUp *speechSettingUp
	switch {
	case errors.As(err, &settingUp):
		return nothing("setting_up", settingUp.Error(), "The voice is still downloading")
	case err != nil:
		return guardFailed(attrs, err)
	}

	// The speech, at the rate the loudspeaker takes.
	sctx, cancel := context.WithTimeout(ctx, guardSpeakSynthTimeout)
	speech, speechRate, err := voice.Synthesize(sctx, text)
	cancel()
	if err == nil && (len(speech) == 0 || speechRate <= 0) {
		err = errors.New("the speech engine produced no audio")
	}
	if err != nil {
		a.Log(logger.Warn, "speak: the text could not be turned into speech: %v", err)
		return guardFailed(attrs, fmt.Errorf("The recorder could not turn the words into speech: %s.", err.Error())) //nolint:revive,staticcheck
	}
	if most := speechRate * guardSpeakMaxSeconds; len(speech) > most {
		speech = speech[:most]
	}
	rateOf := func(info int) int {
		if info <= 0 {
			return guardSpeakDefaultRate
		}
		return info
	}
	rate := rateOf(found.info.SampleRate)
	audio := speakBytes(tts.Resample(speech, speechRate, rate), rate)

	// The camera and its loudspeaker. The camera is held only while the
	// loudspeaker is taken and opened, not while the sentence plays: a
	// siren or a light that is due to switch off must not wait for it.
	// The loudspeaker itself stays claimed until the sentence is over.
	unlock := a.guard().lock(args.Camera)
	if !a.talk.claim(args.Camera) {
		unlock()
		return nothing("busy", "Someone is talking through "+name+" right now. Nothing was said.", name+"'s loudspeaker is in use")
	}
	defer a.talk.release(args.Camera)
	octx, ocancel := context.WithTimeout(ctx, talkOpenTimeout)
	sess, err := talker.OpenTalk(octx, cam)
	ocancel()
	unlock()
	if err != nil {
		// Whatever was believed about this camera was wrong: ask again.
		a.talk.forget(args.Camera)
		// Talker errors are safe to log by contract.
		a.Log(logger.Warn, "speak through camera %s (%s) could not start: %v", args.Camera, found.via, err)
		return guardFailed(attrs, errors.New("Could not reach the camera's loudspeaker.")) //nolint:revive,staticcheck
	}
	info := sess.Info()
	if r := rateOf(info.SampleRate); r != rate {
		// The camera opened at another rate than it said when asked.
		rate = r
		audio = speakBytes(tts.Resample(speech, speechRate, rate), rate)
	}
	info.SampleRate = rate

	// Whether to keep the audio is decided before the first word.
	keep := a.talkKeepsAudio(ctx)
	// A sentence that has started is finished even when the turn's time
	// runs out meanwhile: half a sentence helps nobody at the door. A
	// turn that is stopped (by a person, or with the recorder) stops
	// the sentence too.
	sendCtx, stopSending := context.WithTimeout(context.WithoutCancel(ctx), pcmDuration(len(audio), rate)+guardSpeakFinishMargin)
	unhook := context.AfterFunc(ctx, func() {
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			stopSending()
		}
	})
	started := a.guard().clock()
	sent, sendErr := a.speakSend(sendCtx, sess, audio, rate)
	stopped := sendCtx.Err()
	unhook()
	stopSending()
	sess.Close()

	rec := talkRecord{cameraID: args.Camera, cameraName: row.Name, started: started, info: info, via: found.via, bytes: sent}
	if keep {
		rec.pcm = audio[:sent]
	}
	said := rec.spoken()
	audit := map[string]string{
		"text":        text,
		"chars":       attrs["chars"],
		"duration_ms": strconv.FormatInt(said.Milliseconds(), 10),
		"via":         found.via,
		"voice":       voice.Name(),
	}
	t.speakRecorded(&rec, text, audit)
	short := []rune(text)
	if len(short) > 60 {
		short = short[:60]
	}

	if sendErr != nil {
		fail := fmt.Errorf("The camera closed the audio channel after %s s.", fmtSeconds(said)) //nolint:revive,staticcheck
		how := "then the camera closed the audio channel"
		if stopped != nil {
			fail = fmt.Errorf("Speaking through %s was stopped after %s s.", name, fmtSeconds(said)) //nolint:revive,staticcheck
			how = "then was stopped"
			audit["error"] = "stopped: " + stopped.Error()
		} else {
			// Talker errors are safe to log and to show by contract.
			audit["error"] = sendErr.Error()
			a.Log(logger.Warn, "speak through camera %s stopped: the camera closed the audio channel", args.Camera)
		}
		a.guardAudit(t.guardDetail(), t.sourceIP, auditActionAICameraSpoke, args.Camera, defs.AuditOutcomeFailure, audit)
		if said <= guardSpeakLeadIn {
			// Only the silence before the words went out.
			return guardFailed(attrs, fail)
		}
		// People heard part of the sentence. The call still failed,
		// and its summary says what part was said, so that it is
		// listed with what the assistant did.
		attrs["result"] = "failed"
		return ai.ToolResult{
			IsError: true,
			Text:    fail.Error(),
			Summary: fmt.Sprintf("Said the first %s s of %q through %s, %s", fmtSeconds(said), string(short), name, how),
		}, attrs, nil
	}
	a.guardAudit(t.guardDetail(), t.sourceIP, auditActionAICameraSpoke, args.Camera, defs.AuditOutcomeSuccess, audit)
	attrs["result"] = "ok"
	return ai.ToolResult{
		Text: toJSONText(map[string]any{
			"camera": args.Camera, "said": text, "seconds": math.Round(said.Seconds()*10) / 10,
		}),
		Summary: fmt.Sprintf("Said %q through %s", string(short), name),
	}, attrs, nil
}

// speakRecorded leaves what a person's talk leaves: a `talk` event on
// the camera, with the audio beside it when it is being kept. It adds
// the event's id and whether the audio was kept to the audit entry.
// The turn's context may be over by now, so it uses its own.
func (t *aiToolbox) speakRecorded(rec *talkRecord, text string, audit map[string]string) {
	a := t.api
	audit["audio_kept"] = "false"
	spoken := rec.spoken()
	if spoken < talkMinDuration || a.EventsService == nil || a.Store == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	payload, _ := json.Marshal(map[string]any{
		"by":          "assistant",
		"actor":       t.actorID,
		"text":        text,
		"duration_ms": spoken.Milliseconds(),
		"audio":       len(rec.pcm) > 0,
	})
	ev := &events.Event{
		CameraID:    rec.cameraID,
		TypeID:      talkEventType,
		Source:      "ai",
		OccurredAt:  rec.started.UTC(),
		Severity:    "info",
		PayloadJSON: payload,
	}
	if err := a.EventsService.Insert(ctx, ev); err != nil {
		a.Log(logger.Warn, "what the assistant said through camera %s was not recorded as an event: %v", rec.cameraID, err)
		return
	}
	audit["event_id"] = ev.ID
	if len(rec.pcm) == 0 || a.EventMediaRoot == nil {
		return
	}
	path, size, err := writeTalkAudio(a.EventMediaRoot(), rec, ev.ID)
	if err != nil {
		a.Log(logger.Warn, "audio of what the assistant said through camera %s was not kept: %v", rec.cameraID, err)
		return
	}
	err = a.Store.EventSnapshots.Insert(ctx, &store.EventSnapshot{
		EventID: ev.ID, Kind: talkAudioKind, Path: path, SizeBytes: size,
	})
	if err != nil {
		os.Remove(path) //nolint:errcheck
		a.Log(logger.Warn, "audio of what the assistant said through camera %s was not kept: %v", rec.cameraID, err)
		return
	}
	audit["audio_kept"] = "true"
}
