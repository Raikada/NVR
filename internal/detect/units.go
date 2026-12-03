package detect

import (
	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h264"
	"github.com/bluenviron/mediacommon/v2/pkg/codecs/h265"

	"github.com/bluenviron/mediamtx/internal/unit"
)

// The codec names of proto.Open.
const (
	codecH264  = "h264"
	codecH265  = "h265"
	codecMPEG4 = "mpeg4"
)

// converter turns one unit of a stream into what the worker's decoder
// takes: Annex B for H.264 and H.265, the plain frame for MPEG-4, with
// the parameter sets in front of every unit that can be decoded on its
// own. It returns nil for a unit that holds no video, and key false
// for a keyframe whose parameter sets are not known yet, because the
// worker could not start decoding from it. With keysOnly, a unit that
// is not such a keyframe is not wanted: the converter then returns nil
// for it without copying anything, because this runs for every unit of
// the camera inside the recorder.
type converter func(p unit.Payload, keysOnly bool) (data []byte, key bool)

// pickVideo returns the video the worker can decode in a stream: the
// first of H.265, H.264 and MPEG-4 video. ok is false when there is
// none.
func pickVideo(desc *description.Session) (medi *description.Media, forma format.Format, codec string, conv converter, ok bool) {
	if desc == nil {
		return nil, nil, "", nil, false
	}
	var f265 *format.H265
	if m := desc.FindFormat(&f265); m != nil {
		return m, f265, codecH265, func(p unit.Payload, keysOnly bool) ([]byte, bool) {
			au, isAU := p.(unit.PayloadH265)
			if !isAU {
				return nil, false
			}
			key, sets := h265Start(f265, au)
			if (keysOnly && !key) || len(au) == 0 {
				return nil, false
			}
			return annexB(sets, au), key
		}, true
	}
	var f264 *format.H264
	if m := desc.FindFormat(&f264); m != nil {
		return m, f264, codecH264, func(p unit.Payload, keysOnly bool) ([]byte, bool) {
			au, isAU := p.(unit.PayloadH264)
			if !isAU {
				return nil, false
			}
			key, sets := h264Start(f264, au)
			if (keysOnly && !key) || len(au) == 0 {
				return nil, false
			}
			return annexB(sets, au), key
		}, true
	}
	var fm4 *format.MPEG4Video
	if m := desc.FindFormat(&fm4); m != nil {
		return m, fm4, codecMPEG4, func(p unit.Payload, keysOnly bool) ([]byte, bool) {
			frame, isFrame := p.(unit.PayloadMPEG4Video)
			if !isFrame {
				return nil, false
			}
			config := fm4.SafeParams()
			key, addConfig := mpeg4Start(config, frame)
			if keysOnly && !key {
				return nil, false
			}
			return mpeg4Build(config, frame, key, addConfig)
		}, true
	}
	return nil, nil, "", nil, false
}

// annexB writes NAL units one after another, each behind a 4-byte
// start code. Empty ones are left out.
func annexB(sets [][]byte, au [][]byte) []byte {
	n := 0
	for _, nalu := range sets {
		n += 4 + len(nalu)
	}
	for _, nalu := range au {
		n += 4 + len(nalu)
	}
	out := make([]byte, 0, n)
	for _, list := range [2][][]byte{sets, au} {
		for _, nalu := range list {
			if len(nalu) == 0 {
				continue
			}
			out = append(out, 0, 0, 0, 1)
			out = append(out, nalu...)
		}
	}
	return out
}

func h264Unit(f *format.H264, au [][]byte) ([]byte, bool) {
	if len(au) == 0 {
		return nil, false
	}
	key, sets := h264Start(f, au)
	return annexB(sets, au), key
}

// h264Start says whether the worker can start decoding at a unit, and
// which parameter sets must be put in front of it for that. It only
// looks at the first byte of each NAL unit and copies nothing.
func h264Start(f *format.H264, au [][]byte) (key bool, sets [][]byte) {
	// The unit can be decoded on its own when it holds an IDR
	// picture. (Units may hold empty NAL units, so this does not use
	// the library's check, which does not expect them.)
	hasSPS, hasPPS := false, false
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		switch h264.NALUType(nalu[0] & 0x1f) {
		case h264.NALUTypeIDR:
			key = true
		case h264.NALUTypeSPS:
			hasSPS = true
		case h264.NALUTypePPS:
			hasPPS = true
		}
	}
	if key {
		if !hasSPS || !hasPPS {
			sps, pps := f.SafeParams()
			if len(sps) == 0 || len(pps) == 0 {
				key = false
			} else {
				sets = [][]byte{sps, pps}
			}
		}
	}
	return key, sets
}

func h265Unit(f *format.H265, au [][]byte) ([]byte, bool) {
	if len(au) == 0 {
		return nil, false
	}
	key, sets := h265Start(f, au)
	return annexB(sets, au), key
}

// h265Start is h264Start for H.265.
func h265Start(f *format.H265, au [][]byte) (key bool, sets [][]byte) {
	// The unit can be decoded on its own when it holds an IDR or a CRA
	// picture.
	hasVPS, hasSPS, hasPPS := false, false, false
	for _, nalu := range au {
		if len(nalu) == 0 {
			continue
		}
		switch h265.NALUType((nalu[0] >> 1) & 0x3f) {
		case h265.NALUType_IDR_W_RADL, h265.NALUType_IDR_N_LP, h265.NALUType_CRA_NUT:
			key = true
		case h265.NALUType_VPS_NUT:
			hasVPS = true
		case h265.NALUType_SPS_NUT:
			hasSPS = true
		case h265.NALUType_PPS_NUT:
			hasPPS = true
		}
	}
	if key {
		if !hasVPS || !hasSPS || !hasPPS {
			vps, sps, pps := f.SafeParams()
			if len(vps) == 0 || len(sps) == 0 || len(pps) == 0 {
				key = false
			} else {
				sets = [][]byte{vps, sps, pps}
			}
		}
	}
	return key, sets
}

// MPEG-4 Visual start codes (the byte after 00 00 01).
const (
	mpeg4VOLFirst = 0x20 // video object layer: 0x20 to 0x2f
	mpeg4VOLLast  = 0x2f
	mpeg4VOP      = 0xb6 // one coded picture
)

// mpeg4Unit returns the frame, with the configuration in front of a
// keyframe that does not carry it.
func mpeg4Unit(config, frame []byte) ([]byte, bool) {
	key, addConfig := mpeg4Start(config, frame)
	return mpeg4Build(config, frame, key, addConfig)
}

// mpeg4Start says whether the worker can start decoding at a frame, and
// whether the configuration must be put in front of it for that. It
// reads the frame's start codes and copies nothing.
func mpeg4Start(config, frame []byte) (key, addConfig bool) {
	hasConfig := false
	for i := 0; i+3 < len(frame); i++ {
		if frame[i] != 0 || frame[i+1] != 0 || frame[i+2] != 1 {
			continue
		}
		code := frame[i+3]
		if code >= mpeg4VOLFirst && code <= mpeg4VOLLast {
			hasConfig = true
		}
		if code == mpeg4VOP {
			// The two bits after the start code say how the picture
			// is coded; 0 is a picture that needs no other.
			key = i+4 < len(frame) && frame[i+4]>>6 == 0
			break
		}
		i += 3
	}
	if !key || hasConfig {
		return key, false
	}
	if len(config) == 0 {
		return false, false
	}
	return true, true
}

// mpeg4Build copies the frame for the worker.
func mpeg4Build(config, frame []byte, key, addConfig bool) ([]byte, bool) {
	if len(frame) == 0 {
		return nil, false
	}
	if !addConfig {
		return append([]byte(nil), frame...), key
	}
	out := make([]byte, 0, len(config)+len(frame))
	out = append(out, config...)
	out = append(out, frame...)
	return out, true
}
