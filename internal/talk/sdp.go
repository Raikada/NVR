package talk

import (
	"bytes"
	"strings"
)

// backChannelOnly reduces a camera's stream description to what a talk
// uses: its back channels, offering G.711 alone. The RTSP library
// rejects a whole description over one codec it cannot read, and
// cameras describe codecs a talk never touches in ways it refuses (an
// Amcrest AD410 lists AAC with no configuration).
//
// The camera's other medias are never set up by a talk, but the
// library only believes in a back channel that sits beside ordinary
// medias. Each is therefore kept as a plain stand-in with its own
// address, which cannot fail to parse. A description with no back
// channel is returned as it is.
func backChannelOnly(sdp []byte) []byte {
	lines := bytes.SplitAfter(sdp, []byte("\n"))
	var out [][]byte
	found := false
	for start := 0; start < len(lines); {
		end := start + 1
		for end < len(lines) && !bytes.HasPrefix(lines[end], []byte("m=")) {
			end++
		}
		block := lines[start:end]
		switch {
		case !bytes.HasPrefix(block[0], []byte("m=")):
			out = append(out, block...) // what describes the session
		case isSendOnly(block):
			found = true
			out = append(out, trimBackChannel(block)...)
		default:
			out = append(out, standIn(block)...)
		}
		start = end
	}
	if !found {
		return sdp
	}
	return bytes.Join(out, nil)
}

// standIn replaces a media the talk does not use with one the library
// is sure to accept: G.711 by its fixed payload number, at the media's
// own address and under its own id.
func standIn(block [][]byte) [][]byte {
	ending := "\n"
	if bytes.HasSuffix(block[0], []byte("\r\n")) {
		ending = "\r\n"
	}
	out := [][]byte{[]byte("m=audio 0 RTP/AVP 0" + ending)}
	for _, raw := range block[1:] {
		if bytes.HasPrefix(raw, []byte("a=control:")) || bytes.HasPrefix(raw, []byte("a=mid:")) {
			out = append(out, raw)
		}
	}
	return out
}

func isSendOnly(block [][]byte) bool {
	for _, raw := range block[1:] {
		if strings.TrimSpace(string(raw)) == "a=sendonly" {
			return true
		}
	}
	return false
}

// payloadOf returns the payload type an "a=rtpmap:N ..." or
// "a=fmtp:N ..." line is about.
func payloadOf(line string) (string, bool) {
	for _, prefix := range []string{"a=rtpmap:", "a=fmtp:"} {
		if rest, ok := strings.CutPrefix(line, prefix); ok {
			pt, _, _ := strings.Cut(strings.TrimSpace(rest), " ")
			return pt, true
		}
	}
	return "", false
}

func trimBackChannel(block [][]byte) [][]byte {
	// Payload types 0 and 8 are G.711 by definition.
	keep := map[string]bool{"0": true, "8": true}
	for _, raw := range block[1:] {
		line := strings.TrimSpace(string(raw))
		if rest, ok := strings.CutPrefix(line, "a=rtpmap:"); ok {
			pt, codec, _ := strings.Cut(rest, " ")
			codec = strings.ToUpper(codec)
			if strings.HasPrefix(codec, "PCMA/") || strings.HasPrefix(codec, "PCMU/") {
				keep[pt] = true
			}
		}
	}
	// m=<media> <port> <proto> <payload types...>
	fields := strings.Fields(string(block[0]))
	if len(fields) < 4 {
		return block
	}
	kept := fields[:3:3]
	for _, pt := range fields[3:] {
		if keep[pt] {
			kept = append(kept, pt)
		}
	}
	if len(kept) == 3 || len(kept) == len(fields) {
		// No G.711 to keep, or nothing to drop.
		return block
	}
	ending := "\n"
	if bytes.HasSuffix(block[0], []byte("\r\n")) {
		ending = "\r\n"
	}
	out := [][]byte{[]byte(strings.Join(kept, " ") + ending)}
	for _, raw := range block[1:] {
		if pt, ok := payloadOf(strings.TrimSpace(string(raw))); ok && !keep[pt] {
			continue
		}
		out = append(out, raw)
	}
	return out
}
