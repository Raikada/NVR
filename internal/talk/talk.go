// Package talk sends an operator's voice to a camera's loudspeaker.
//
// It uses the ONVIF audio back channel: an RTSP session opened with
// "Require: www.onvif.org/ver20/backchannel", in which the camera
// offers a media the client sends to instead of receiving. The
// session here is separate from the one that ingests the camera's
// video. It sets up the back channel only and exists only while
// someone is talking, because some cameras (video doorbells among
// them) behave differently while a back channel is held open.
//
// Only G.711 (A-law or mu-law), mono, is supported: it is what ONVIF
// requires cameras to accept.
package talk

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/gortsplib/v5/pkg/format/rtplpcm"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/g711"
)

// ErrNoBackChannel means the camera answered but offers no audio
// back channel this package can use.
var ErrNoBackChannel = errors.New("camera offers no G.711 audio back channel")

const ioTimeout = 10 * time.Second

// Info describes the audio a camera's back channel accepts.
type Info struct {
	// Codec is "PCMA" (A-law) or "PCMU" (mu-law).
	Codec string
	// SampleRate is the rate, in Hz, of the PCM that Write expects.
	SampleRate int
	// Note is something a person should know about talking to this
	// camera (a setting on it that may keep it silent), or empty.
	Note string
}

// candidates lists the URLs to ask for a back channel, in order.
// Dahua-family cameras (Amcrest included) only offer one on their
// "realmonitor" URL when it carries proto=Onvif.
func candidates(rawURL string) []string {
	out := []string{rawURL}
	u, err := url.Parse(rawURL)
	if err != nil || !strings.Contains(u.Path, "/cam/realmonitor") || u.Query().Has("proto") {
		return out
	}
	if u.RawQuery == "" {
		u.RawQuery = "proto=Onvif"
	} else {
		u.RawQuery += "&proto=Onvif"
	}
	return append(out, u.String())
}

func findBackChannel(desc *description.Session) (*description.Media, *format.G711) {
	var medi *description.Media
	var best *format.G711
	for _, m := range desc.Medias {
		if !m.IsBackChannel {
			continue
		}
		for _, f := range m.Formats {
			g, ok := f.(*format.G711)
			if !ok || g.ChannelCount != 1 {
				continue
			}
			// Telephone rate is the one every camera implements.
			if best == nil || (g.SampleRate == 8000 && best.SampleRate != 8000) {
				medi, best = m, g
			}
		}
	}
	return medi, best
}

// connect describes the camera until a URL yields a back channel. The
// returned client is connected and must be closed by the caller.
func connect(ctx context.Context, rawURL string) (*gortsplib.Client, *description.Session, *description.Media, *format.G711, error) {
	var lastErr error
	var tried []string
	for _, cand := range candidates(rawURL) {
		if err := ctx.Err(); err != nil {
			return nil, nil, nil, nil, err
		}
		u, err := base.ParseURL(cand)
		if err != nil {
			return nil, nil, nil, nil, errors.New("camera source is not a valid RTSP URL")
		}
		// Interleaved in the RTSP connection: nothing but this one
		// connection has to reach the camera.
		proto := gortsplib.ProtocolTCP
		c := &gortsplib.Client{
			Scheme:              u.Scheme,
			Host:                u.Host,
			RequestBackChannels: true,
			Protocol:            &proto,
			ReadTimeout:         ioTimeout,
			WriteTimeout:        ioTimeout,
			OnResponse: func(res *base.Response) {
				if ct := res.Header["Content-Type"]; len(ct) == 1 && strings.HasPrefix(ct[0], "application/sdp") {
					res.Body = backChannelOnly(res.Body)
				}
			},
		}
		if err = c.Start(); err != nil {
			lastErr = err
			tried = append(tried, err.Error())
			continue
		}
		desc, _, err := c.Describe(u)
		if err != nil {
			c.Close()
			lastErr = err
			tried = append(tried, err.Error())
			continue
		}
		if medi, forma := findBackChannel(desc); medi != nil {
			return c, desc, medi, forma, nil
		}
		c.Close()
		lastErr = ErrNoBackChannel
		tried = append(tried, ErrNoBackChannel.Error())
	}
	if len(tried) > 1 && !errors.Is(lastErr, ErrNoBackChannel) {
		// Say what each address answered, not only the last.
		lastErr = errors.New(strings.Join(tried, "; then with proto=Onvif: "))
	}
	return nil, nil, nil, nil, lastErr
}

func infoOf(f *format.G711) Info {
	codec := "PCMA"
	if f.MULaw {
		codec = "PCMU"
	}
	return Info{Codec: codec, SampleRate: f.SampleRate}
}

// Probe reports whether the camera at rawURL (credentials included)
// offers a usable back channel. It describes the stream and leaves
// without setting anything up.
func Probe(ctx context.Context, rawURL string) (Info, error) {
	c, _, _, forma, err := connect(ctx, rawURL)
	if err != nil {
		return Info{}, err
	}
	c.Close()
	return infoOf(forma), nil
}

// Session is an open back channel to one camera.
type Session struct {
	info Info

	mu      sync.Mutex
	c       *gortsplib.Client
	medi    *description.Media
	mulaw   bool
	enc     *rtplpcm.Encoder
	samples uint32 // RTP timestamp of the next sample
	closed  bool
}

// Open connects to the camera and starts a back-channel-only session.
func Open(ctx context.Context, rawURL string) (*Session, error) {
	c, desc, medi, forma, err := connect(ctx, rawURL)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Session, error) {
		c.Close()
		return nil, err
	}
	if _, err = c.Setup(desc.BaseURL, medi, 0, 0); err != nil {
		return fail(fmt.Errorf("set up back channel: %w", err))
	}
	if _, err = c.Play(nil); err != nil {
		return fail(fmt.Errorf("start back channel: %w", err))
	}
	enc, err := forma.CreateEncoder()
	if err != nil {
		return fail(err)
	}
	var seed [4]byte
	if _, err = rand.Read(seed[:]); err != nil {
		return fail(err)
	}
	return &Session{
		info:    infoOf(forma),
		c:       c,
		medi:    medi,
		mulaw:   forma.MULaw,
		enc:     enc,
		samples: binary.BigEndian.Uint32(seed[:]),
	}, nil
}

// Info describes the audio Write expects.
func (s *Session) Info() Info { return s.info }

// Write sends audio to the camera. pcm is signed 16-bit little-endian
// mono at Info().SampleRate; a trailing odd byte is ignored. Audio is
// played as it arrives, so the caller sends it in real time.
func (s *Session) Write(pcm []byte) error {
	n := len(pcm) / 2
	if n == 0 {
		return nil
	}
	// The G.711 encoder takes big-endian samples.
	be := make([]byte, n*2)
	for i := 0; i < n; i++ {
		be[2*i], be[2*i+1] = pcm[2*i+1], pcm[2*i]
	}
	var encoded []byte
	var err error
	if s.mulaw {
		encoded, err = g711.Mulaw(be).Marshal()
	} else {
		encoded, err = g711.Alaw(be).Marshal()
	}
	if err != nil {
		return err
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("talk session is closed")
	}
	pkts, err := s.enc.Encode(encoded)
	if err != nil {
		return err
	}
	for _, pkt := range pkts {
		// The encoder numbers samples from the start of this call.
		pkt.Timestamp += s.samples
		if err = s.c.WritePacketRTP(s.medi, pkt); err != nil {
			return err
		}
	}
	s.samples += uint32(len(encoded))
	return nil
}

// Close ends the session and releases the camera's back channel.
func (s *Session) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.closed = true
	s.c.Close()
}
