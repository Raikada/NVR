package listen

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/opus"

	"github.com/bluenviron/mediamtx/internal/defs"
	"github.com/bluenviron/mediamtx/internal/logger"
	"github.com/bluenviron/mediamtx/internal/stream"
	"github.com/bluenviron/mediamtx/internal/unit"
	"github.com/bluenviron/mediamtx/internal/voice"
)

// Paths is the path manager: it lets a camera's stream be read as one more reader.
type Paths interface {
	AddReader(req defs.PathAddReaderReq) (*defs.PathAddReaderRes, error)
}

// ErrNoAudio is returned by OpenMic for a stream without sound.
var ErrNoAudio = errors.New("this camera sends no sound")

// errNotRunning is returned by OpenMic when the stream cannot be read.
var errNotRunning = errors.New("This camera's stream is not running.") //nolint:revive,staticcheck

// opusRate is the rate Opus is carried and decoded at.
const opusRate = 48000

// splitter hands the frames of one unit of the stream to emit, each
// with how long after the unit's own time it was captured. A frame is
// valid during the call.
type splitter func(p unit.Payload, emit func(frame []byte, after time.Duration))

// pickAudio chooses the microphone track of a stream: the first of
// G.711, MPEG-4 audio with its configuration, Opus and 16-bit LPCM.
// Tracks that carry sound to the camera (back channels) are not
// microphones. With no sound at all it returns ErrNoAudio; with sound
// only in formats the recorder cannot listen to, a sentence that names
// the first of them.
func pickAudio(desc *description.Session) (*description.Media, format.Format, voice.AudioFormat, splitter, error) {
	none := voice.AudioFormat{}
	if desc == nil {
		return nil, nil, none, nil, ErrNoAudio
	}
	var mics []*description.Media
	for _, m := range desc.Medias {
		if m.Type == description.MediaTypeAudio && !m.IsBackChannel && len(m.Formats) > 0 {
			mics = append(mics, m)
		}
	}
	if len(mics) == 0 {
		return nil, nil, none, nil, ErrNoAudio
	}

	whole := func(frame []byte, emit func([]byte, time.Duration)) {
		if len(frame) > 0 {
			emit(frame, 0)
		}
	}
	for _, m := range mics {
		for _, f := range m.Formats {
			if g, ok := f.(*format.G711); ok {
				codec := voice.CodecPCMA
				if g.MULaw {
					codec = voice.CodecPCMU
				}
				af := voice.AudioFormat{Codec: codec, SampleRate: g.SampleRate, Channels: g.ChannelCount}
				return m, f, af, func(p unit.Payload, emit func([]byte, time.Duration)) {
					if b, ok := p.(unit.PayloadG711); ok {
						whole(b, emit)
					}
				}, nil
			}
		}
	}
	for _, m := range mics {
		for _, f := range m.Formats {
			a, ok := f.(*format.MPEG4Audio)
			if !ok || a.Config == nil {
				continue
			}
			config, err := a.Config.Marshal()
			if err != nil || len(config) == 0 {
				continue
			}
			// One access unit holds 1024 samples, or 960.
			samples := 1024
			if a.Config.FrameLengthFlag {
				samples = 960
			}
			var each time.Duration
			if a.Config.SampleRate > 0 {
				each = time.Second * time.Duration(samples) / time.Duration(a.Config.SampleRate)
			}
			af := voice.AudioFormat{
				Codec: voice.CodecAAC, SampleRate: a.Config.SampleRate,
				Channels: int(a.Config.ChannelConfig), Config: config,
			}
			if a.Config.ChannelConfig == 7 {
				af.Channels = 8
			}
			return m, f, af, func(p unit.Payload, emit func([]byte, time.Duration)) {
				aus, _ := p.(unit.PayloadMPEG4Audio)
				for i, au := range aus {
					if len(au) > 0 {
						emit(au, time.Duration(i)*each)
					}
				}
			}, nil
		}
	}
	for _, m := range mics {
		for _, f := range m.Formats {
			if o, ok := f.(*format.Opus); ok {
				af := voice.AudioFormat{Codec: voice.CodecOpus, SampleRate: opusRate, Channels: o.ChannelCount}
				return m, f, af, func(p unit.Payload, emit func([]byte, time.Duration)) {
					packets, _ := p.(unit.PayloadOpus)
					var after time.Duration
					for _, pkt := range packets {
						if len(pkt) == 0 {
							continue
						}
						emit(pkt, after)
						after += time.Duration(opus.PacketDuration2(pkt)) * time.Second / opusRate
					}
				}, nil
			}
		}
	}
	for _, m := range mics {
		for _, f := range m.Formats {
			if p, ok := f.(*format.LPCM); ok && p.BitDepth == 16 {
				af := voice.AudioFormat{Codec: voice.CodecLPCM, SampleRate: p.SampleRate, Channels: p.ChannelCount}
				return m, f, af, func(p unit.Payload, emit func([]byte, time.Duration)) {
					if b, ok := p.(unit.PayloadLPCM); ok {
						whole(b, emit)
					}
				}, nil
			}
		}
	}
	return nil, nil, none, nil, unsupported(mics[0].Formats[0].Codec())
}

// unsupported is the sentence for sound in a format that cannot be
// listened to.
func unsupported(codec string) error {
	if codec == "" {
		codec = "unknown"
	}
	return fmt.Errorf("This camera's sound is in a format the recorder cannot listen to (%s).", codec) //nolint:revive,staticcheck
}

// micReader is the microphone as a reader of the camera's path.
type micReader struct{}

// Close implements defs.Reader. The path calls it when the stream
// ends; frames then simply stop coming.
func (*micReader) Close() {}

// APIReaderDescribe implements defs.Reader. Listening is not a viewer,
// so it is not listed among a path's readers.
func (*micReader) APIReaderDescribe() *defs.APIPathReader {
	return &defs.APIPathReader{Type: defs.APIPathReaderTypeHidden, ID: ""}
}

// Mic is a camera's microphone, read from the camera's stream. Only the
// sound is taken: no video is decoded and nothing is written anywhere.
type Mic struct {
	author *micReader
	path   defs.Path
	strm   *stream.Stream
	parent logger.Writer
	medi   *description.Media
	forma  format.Format
	af     voice.AudioFormat
	split  splitter

	mu     sync.Mutex
	rdr    *stream.Reader // set by Start
	closed bool
}

// OpenMic joins the stream called pathName as one more reader and finds
// its microphone track. ErrNoAudio when the stream has none; another
// plain error when the stream is not running or the sound is in a
// format Supports refuses.
func OpenMic(paths Paths, pathName string, parent logger.Writer) (*Mic, error) {
	author := &micReader{}
	res, err := paths.AddReader(defs.PathAddReaderReq{
		Author:        author,
		AccessRequest: defs.PathAccessRequest{Name: pathName, SkipAuth: true},
	})
	if err != nil || res == nil || res.Stream == nil {
		if err == nil && res != nil && res.Path != nil {
			res.Path.RemoveReader(defs.PathRemoveReaderReq{Author: author})
		}
		return nil, errNotRunning
	}
	medi, forma, af, split, err := pickAudio(res.Stream.Desc)
	if err == nil {
		err = Supports(af)
	}
	if err != nil {
		res.Path.RemoveReader(defs.PathRemoveReaderReq{Author: author})
		return nil, err
	}
	return &Mic{
		author: author, path: res.Path, strm: res.Stream, parent: parent,
		medi: medi, forma: forma, af: af, split: split,
	}, nil
}

// Format says how the microphone's sound is coded.
func (m *Mic) Format() voice.AudioFormat { return m.af }

// Start begins handing over frames (one access unit, packet or payload
// each) with their capture time. onFrame must not block, and the frame
// it is given is valid only during the call. Call it once.
func (m *Mic) Start(onFrame func(frame []byte, at time.Time)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || m.rdr != nil {
		return
	}
	split := m.split
	rdr := &stream.Reader{Parent: m.parent}
	rdr.OnData(m.medi, m.forma, func(u *unit.Unit) error {
		if u.NilPayload() {
			return nil
		}
		// The time the camera's sound was captured, when the stream
		// says; the recorder's clock otherwise.
		at := u.NTP
		if at.IsZero() {
			at = time.Now()
		}
		split(u.Payload, func(frame []byte, after time.Duration) {
			onFrame(frame, at.Add(after))
		})
		return nil
	})
	m.strm.AddReader(rdr)
	m.rdr = rdr
}

// Close leaves the stream. Safe to call twice.
func (m *Mic) Close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	rdr := m.rdr
	m.mu.Unlock()
	if rdr != nil {
		m.strm.RemoveReader(rdr)
	}
	m.path.RemoveReader(defs.PathRemoveReaderReq{Author: m.author})
}
