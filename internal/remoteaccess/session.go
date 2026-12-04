package remoteaccess

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/ice/v4"
	"github.com/pion/webrtc/v4"

	"github.com/bluenviron/mediamtx/internal/logger"
)

// connectTimeout is how long a session may take to connect before the
// recorder gives its slot up.
const connectTimeout = 30 * time.Second

// fingerprintContext prefixes what the recorder signs to vouch for its
// DTLS fingerprint in an answer.
const fingerprintContext = "raikada-fingerprint/1"

// session is one viewer's peer connection.
type session struct {
	agent   *Agent
	info    *TunnelInfo
	pc      *webrtc.PeerConnection
	started time.Time

	ctx    context.Context //nolint:containedctx
	cancel context.CancelFunc
	once   sync.Once
	// answered is set once an answer went out: only then did the
	// session start as far as anyone watching is concerned.
	answered atomic.Bool
}

func newSession(a *Agent, info *TunnelInfo, iceServers []webrtc.ICEServer) (*session, error) {
	se := webrtc.SettingEngine{}
	se.DetachDataChannels()
	// Browsers hide their LAN addresses behind .local names; resolving
	// them is what lets a viewer at home connect directly.
	se.SetICEMulticastDNSMode(ice.MulticastDNSModeQueryOnly)
	if a.cfg.includeLoopback {
		se.SetIncludeLoopbackCandidate(true)
	}

	pc, err := webrtc.NewAPI(webrtc.WithSettingEngine(se)).
		NewPeerConnection(webrtc.Configuration{ICEServers: iceServers})
	if err != nil {
		return nil, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	s := &session{agent: a, info: info, pc: pc, started: time.Now(), ctx: ctx, cancel: cancel}

	pc.OnICECandidate(func(c *webrtc.ICECandidate) {
		m := &message{Type: "candidate", SID: info.SessionID}
		if c == nil {
			m.Done = true
		} else {
			init := c.ToJSON()
			m.Candidate = &init
		}
		a.send(m) //nolint:errcheck
	})

	connected := make(chan struct{})
	var connectedOnce sync.Once
	pc.OnConnectionStateChange(func(st webrtc.PeerConnectionState) {
		switch st {
		case webrtc.PeerConnectionStateConnected:
			connectedOnce.Do(func() { close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			s.close(true)
		}
	})
	go func() {
		select {
		case <-connected:
		case <-ctx.Done():
		case <-time.After(connectTimeout):
			a.log(logger.Info, "session %s: never connected", info.SessionID)
			s.close(true)
		}
	}()

	pc.OnDataChannel(func(dc *webrtc.DataChannel) {
		dc.OnOpen(func() {
			ch, err := newDCChannel(dc)
			if err != nil {
				dc.Close()
				return
			}
			switch dc.Label() {
			case "ctl":
				go s.serveControl(ch)
			case "req":
				go serveRequest(ctx, ch, a.cfg.Handler, info, a.cfg.Log)
			default:
				ch.Close()
			}
		})
	})

	return s, nil
}

// answer applies an offer and sends the answer, with the recorder's
// signature over its DTLS fingerprint.
func (s *session) answer(offerSDP string) error {
	if err := s.pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offerSDP}); err != nil {
		return err
	}
	ans, err := s.pc.CreateAnswer(nil)
	if err != nil {
		return err
	}
	if err := s.pc.SetLocalDescription(ans); err != nil {
		return err
	}
	fp := sdpFingerprint(ans.SDP)
	if fp == "" {
		return errors.New("answer has no DTLS fingerprint")
	}
	sig, err := sign(s.agent.cfg.Key, fingerprintContext+"|"+s.info.SessionID+"|"+fp)
	if err != nil {
		return err
	}
	s.answered.Store(true)
	return s.agent.send(&message{
		Type:           "answer",
		SID:            s.info.SessionID,
		SDP:            ans.SDP,
		Protocols:      []string{TunnelProtocol},
		FingerprintSig: sig,
	})
}

// sdpFingerprint returns the value of the first a=fingerprint line,
// e.g. "sha-256 AB:CD:...".
func sdpFingerprint(sdp string) string {
	for line := range strings.SplitSeq(sdp, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "a=fingerprint:"); ok {
			return v
		}
	}
	return ""
}

// serveControl answers the session's ctl channel. The session lasts as
// long as that channel does.
func (s *session) serveControl(ch Channel) {
	defer s.close(true)
	defer ch.Close()
	for {
		data, text, err := ch.ReadMessage()
		if err != nil {
			return
		}
		if !text {
			continue
		}
		var m struct {
			T string          `json:"t"`
			N json.RawMessage `json:"n,omitempty"`
		}
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.T {
		case "ping":
			m.T = "pong"
			if writeJSON(ch, &m) != nil {
				return
			}
		case "bye":
			return
		}
	}
}

// path reports how the session is connected and the viewer's address.
func (s *session) path() (kind, peerAddr string) {
	sctp := s.pc.SCTP()
	if sctp == nil || sctp.Transport() == nil || sctp.Transport().ICETransport() == nil {
		return "", ""
	}
	pair, err := sctp.Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil || pair.Local == nil || pair.Remote == nil {
		return "", ""
	}
	// A viewer on the same network can show up as a host candidate or,
	// when its check arrives before its candidate does, as a
	// peer-reflexive one. Its address tells the two cases from a
	// connection across the internet.
	ip := net.ParseIP(pair.Remote.Address)
	switch {
	case pair.Local.Typ == webrtc.ICECandidateTypeRelay || pair.Remote.Typ == webrtc.ICECandidateTypeRelay:
		kind = "relay"
	case ip == nil && pair.Remote.Typ == webrtc.ICECandidateTypeHost,
		ip != nil && (ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast()):
		kind = "direct"
	default:
		kind = "p2p"
	}
	return kind, pair.Remote.Address
}

func (s *session) describe() SessionInfo {
	path, addr := s.path()
	return SessionInfo{
		ID:        s.info.SessionID,
		AccountID: s.info.Claims.AccountID,
		Email:     s.info.Claims.Email,
		Name:      s.info.Claims.Name,
		Role:      string(s.info.Claims.Role),
		StartedAt: s.started,
		Path:      path,
		PeerAddr:  addr,
	}
}

// close ends the session. tellHub is false when the hub asked for it.
func (s *session) close(tellHub bool) {
	s.once.Do(func() {
		// Read how the session was connected before tearing it down.
		ended := s.describe()
		if s.agent.cfg.OnSessionEnd != nil && s.answered.Load() {
			defer s.agent.cfg.OnSessionEnd(ended)
		}
		s.cancel()
		s.agent.mu.Lock()
		if s.agent.sessions[s.info.SessionID] == s {
			delete(s.agent.sessions, s.info.SessionID)
		}
		s.agent.mu.Unlock()
		// Close off the callback goroutine pion may be calling from.
		go s.pc.Close() //nolint:errcheck
		if tellHub {
			s.agent.send(&message{Type: "close", SID: s.info.SessionID}) //nolint:errcheck
		}
		s.agent.log(logger.Info, "session %s: closed", s.info.SessionID)
	})
}
