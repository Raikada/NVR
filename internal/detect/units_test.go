package detect

import (
	"bytes"
	"testing"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/description"
	"github.com/bluenviron/gortsplib/v5/pkg/format"

	"github.com/bluenviron/mediamtx/internal/detect/proto"
	"github.com/bluenviron/mediamtx/internal/unit"
)

func join(nalus ...[]byte) []byte {
	var out []byte
	for _, n := range nalus {
		out = append(out, 0, 0, 0, 1)
		out = append(out, n...)
	}
	return out
}

func TestH264Units(t *testing.T) {
	sps, pps := []byte{0x67, 1, 2}, []byte{0x68, 3}
	idr, slice, aud := []byte{0x65, 9, 9}, []byte{0x41, 8}, []byte{0x09, 0xf0}
	f := &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps}

	for _, tc := range []struct {
		name string
		f    *format.H264
		au   [][]byte
		want []byte
		key  bool
	}{
		{"a keyframe gets the parameter sets", f, [][]byte{aud, idr}, join(sps, pps, aud, idr), true},
		{"a keyframe that has them is left alone", f, [][]byte{sps, pps, idr}, join(sps, pps, idr), true},
		{"a keyframe with only one of them gets both", f, [][]byte{sps, idr}, join(sps, pps, sps, idr), true},
		{"another picture is only converted", f, [][]byte{slice}, join(slice), false},
		{"empty units are left out", f, [][]byte{{}, slice}, join(slice), false},
		{"without known parameter sets a keyframe is no start", &format.H264{PayloadTyp: 96}, [][]byte{idr}, join(idr), false},
		{"nothing", f, nil, nil, false},
	} {
		got, key := h264Unit(tc.f, tc.au)
		if !bytes.Equal(got, tc.want) || key != tc.key {
			t.Errorf("%s: got key %v % x, want key %v % x", tc.name, key, got, tc.key, tc.want)
		}
	}
}

func TestH265Units(t *testing.T) {
	vps, sps, pps := []byte{32 << 1, 1, 1}, []byte{33 << 1, 1, 2}, []byte{34 << 1, 1, 3}
	idr, cra, trail := []byte{19 << 1, 1, 9}, []byte{21 << 1, 1, 9}, []byte{1 << 1, 1, 8}
	f := &format.H265{PayloadTyp: 96, VPS: vps, SPS: sps, PPS: pps}

	for _, tc := range []struct {
		name string
		f    *format.H265
		au   [][]byte
		want []byte
		key  bool
	}{
		{"an IDR picture gets the parameter sets", f, [][]byte{idr}, join(vps, sps, pps, idr), true},
		{"so does a CRA picture", f, [][]byte{cra}, join(vps, sps, pps, cra), true},
		{"a keyframe that has them is left alone", f, [][]byte{vps, sps, pps, idr}, join(vps, sps, pps, idr), true},
		{"another picture is only converted", f, [][]byte{trail}, join(trail), false},
		{"without known parameter sets a keyframe is no start", &format.H265{PayloadTyp: 96}, [][]byte{idr}, join(idr), false},
	} {
		got, key := h265Unit(tc.f, tc.au)
		if !bytes.Equal(got, tc.want) || key != tc.key {
			t.Errorf("%s: got key %v % x, want key %v % x", tc.name, key, got, tc.key, tc.want)
		}
	}
}

func TestMPEG4Units(t *testing.T) {
	withConfig := append(append([]byte(nil), mpeg4Config...), mpeg4Key...)
	for _, tc := range []struct {
		name   string
		config []byte
		frame  []byte
		want   []byte
		key    bool
	}{
		{"a keyframe gets the configuration", mpeg4Config, mpeg4Key, withConfig, true},
		{"a keyframe that has it is left alone", mpeg4Config, withConfig, withConfig, true},
		{"another picture is passed on", mpeg4Config, mpeg4Delta, mpeg4Delta, false},
		{"without a known configuration a keyframe is no start", nil, mpeg4Key, mpeg4Key, false},
		{"nothing", mpeg4Config, nil, nil, false},
		{"no picture in it", mpeg4Config, []byte{1, 2, 3, 4, 5}, []byte{1, 2, 3, 4, 5}, false},
	} {
		got, key := mpeg4Unit(tc.config, tc.frame)
		if !bytes.Equal(got, tc.want) || key != tc.key {
			t.Errorf("%s: got key %v % x, want key %v % x", tc.name, key, got, tc.key, tc.want)
		}
	}
	// The result never shares memory with the stream's unit.
	frame := append([]byte(nil), mpeg4Delta...)
	got, _ := mpeg4Unit(mpeg4Config, frame)
	frame[5] = 0xff
	if got[5] == 0xff {
		t.Errorf("the converted unit shares memory with the stream's")
	}
}

// The first of H.265, H.264 and MPEG-4 video is taken, whatever the
// order in the stream; other video is not.
func TestPickVideo(t *testing.T) {
	h264 := &format.H264{PayloadTyp: 96, PacketizationMode: 1}
	h265 := &format.H265{PayloadTyp: 97}
	mp4v := &format.MPEG4Video{PayloadTyp: 98}
	media := func(f format.Format) *description.Media {
		return &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{f}}
	}
	for _, tc := range []struct {
		formats []format.Format
		codec   string
	}{
		{[]format.Format{h264, h265, mp4v}, "h265"},
		{[]format.Format{mp4v, h264}, "h264"},
		{[]format.Format{&format.G711{PayloadTyp: 0, MULaw: true, SampleRate: 8000, ChannelCount: 1}, mp4v}, "mpeg4"},
		{[]format.Format{&format.VP8{PayloadTyp: 96}}, ""},
		{nil, ""},
	} {
		desc := &description.Session{}
		for _, f := range tc.formats {
			desc.Medias = append(desc.Medias, media(f))
		}
		medi, forma, codec, conv, ok := pickVideo(desc)
		if codec != tc.codec || ok != (tc.codec != "") {
			t.Errorf("%v: codec %q ok %v, want %q", tc.formats, codec, ok, tc.codec)
			continue
		}
		if ok && (medi == nil || forma == nil || conv == nil || medi.Formats[0] != forma) {
			t.Errorf("%v: media %v format %v", tc.formats, medi, forma)
		}
	}
	if _, _, _, _, ok := pickVideo(nil); ok {
		t.Errorf("a stream without a description has video")
	}
	// A unit of another kind gives nothing.
	_, _, _, conv, _ := pickVideo(&description.Session{Medias: []*description.Media{media(h264)}})
	if data, key := conv(unit.PayloadMPEG4Video(mpeg4Key), false); data != nil || key {
		t.Errorf("an MPEG-4 unit on an H.264 stream gave % x", data)
	}
}

// When only keyframes are wanted, another picture is not built at all:
// the converter runs for every unit of a camera inside the recorder.
func TestConverterKeysOnlyCopiesNothingElse(t *testing.T) {
	sps, pps := []byte{0x67, 1, 2}, []byte{0x68, 3}
	idr, slice := []byte{0x65, 9, 9}, []byte{0x41, 8}
	vps5, sps5, pps5 := []byte{32 << 1, 1, 1}, []byte{33 << 1, 1, 2}, []byte{34 << 1, 1, 3}
	idr5, trail5 := []byte{19 << 1, 1, 9}, []byte{1 << 1, 1, 8}
	media := func(f format.Format) *description.Media {
		return &description.Media{Type: description.MediaTypeVideo, Formats: []format.Format{f}}
	}

	for _, tc := range []struct {
		name       string
		f          format.Format
		key, other unit.Payload
		wantKey    []byte
		wantOther  []byte
		// bare is the same stream with its parameter sets not known
		// yet: the worker cannot start from its keyframes.
		bare format.Format
	}{
		{
			"h264", &format.H264{PayloadTyp: 96, PacketizationMode: 1, SPS: sps, PPS: pps},
			unit.PayloadH264{idr}, unit.PayloadH264{slice}, join(sps, pps, idr), join(slice),
			&format.H264{PayloadTyp: 96, PacketizationMode: 1},
		},
		{
			"h265", &format.H265{PayloadTyp: 96, VPS: vps5, SPS: sps5, PPS: pps5},
			unit.PayloadH265{idr5}, unit.PayloadH265{trail5}, join(vps5, sps5, pps5, idr5), join(trail5),
			&format.H265{PayloadTyp: 96},
		},
		{
			"mpeg4", &format.MPEG4Video{PayloadTyp: 96, ProfileLevelID: 1, Config: mpeg4Config},
			unit.PayloadMPEG4Video(mpeg4Key), unit.PayloadMPEG4Video(mpeg4Delta),
			append(append([]byte(nil), mpeg4Config...), mpeg4Key...), mpeg4Delta,
			&format.MPEG4Video{PayloadTyp: 96, ProfileLevelID: 1},
		},
	} {
		_, _, _, conv, ok := pickVideo(&description.Session{Medias: []*description.Media{media(tc.f)}})
		if !ok {
			t.Fatalf("%s: no video", tc.name)
		}
		for _, keysOnly := range []bool{false, true} {
			if data, key := conv(tc.key, keysOnly); !key || !bytes.Equal(data, tc.wantKey) {
				t.Errorf("%s, keys only %v: a keyframe gave key %v % x", tc.name, keysOnly, key, data)
			}
		}
		if data, key := conv(tc.other, false); key || !bytes.Equal(data, tc.wantOther) {
			t.Errorf("%s: another picture gave key %v % x", tc.name, key, data)
		}
		if data, key := conv(tc.other, true); key || data != nil {
			t.Errorf("%s, keys only: another picture gave key %v % x", tc.name, key, data)
		}
		other := tc.other
		if n := testing.AllocsPerRun(100, func() { _, _ = conv(other, true) }); n != 0 {
			t.Errorf("%s, keys only: another picture cost %v allocations, want none", tc.name, n)
		}

		_, _, _, bare, _ := pickVideo(&description.Session{Medias: []*description.Media{media(tc.bare)}})
		if data, key := bare(tc.key, true); key || data != nil {
			t.Errorf("%s, keys only: a keyframe without parameter sets gave key %v % x", tc.name, key, data)
		}
		if data, key := bare(tc.key, false); key || len(data) == 0 {
			t.Errorf("%s: a keyframe without parameter sets gave key %v % x", tc.name, key, data)
		}
	}
}

// The stream callback asks what a queue takes before it copies a unit.
func TestOutboxWants(t *testing.T) {
	o := newOutbox()
	q := o.open(1)
	if closed, keysOnly := o.wants(q); closed || !keysOnly {
		t.Errorf("a new queue: closed %v, keys only %v; want it to wait for a keyframe", closed, keysOnly)
	}
	o.push(q, proto.Unit{Cam: 1, Key: true, Data: []byte{1}})
	if closed, keysOnly := o.wants(q); closed || keysOnly {
		t.Errorf("after a keyframe: closed %v, keys only %v; want everything", closed, keysOnly)
	}
	for n := 0; n < queueSize; n++ {
		o.push(q, proto.Unit{Cam: 1, Data: []byte{1}})
	}
	if closed, keysOnly := o.wants(q); closed || !keysOnly {
		t.Errorf("a full queue: closed %v, keys only %v; want it to wait for a keyframe", closed, keysOnly)
	}
	o.remove(q)
	if closed, _ := o.wants(q); !closed {
		t.Errorf("a removed queue still takes units")
	}
	if closed, _ := o.wants(newClosedQueue(o)); !closed {
		t.Errorf("a queue opened on a closed outbox takes units")
	}
}

func newClosedQueue(o *outbox) *camQueue {
	o.close()
	return o.open(2)
}

// Messages go out before units, and cameras take turns.
func TestOutboxOrder(t *testing.T) {
	o := newOutbox()
	a, b := o.open(1), o.open(2)
	for n := 0; n < 3; n++ {
		o.push(a, proto.Unit{Cam: 1, Key: true, Data: []byte{byte(n)}})
	}
	o.push(b, proto.Unit{Cam: 2, Key: true, Data: []byte{9}})
	o.send(proto.MsgOpen, proto.Open{Cam: 1})

	var order []string
	for {
		c, u, kind := o.take()
		if kind == takeNothing {
			break
		}
		if kind == takeControl {
			order = append(order, "open")
			_ = c
			continue
		}
		order = append(order, string(rune('a'+u.Cam-1))+string(rune('0'+u.Data[0])))
	}
	want := "open a0 b9 a1 a2"
	if got := joinWords(order); got != want {
		t.Errorf("order = %s, want %s", got, want)
	}

	// A removed camera's units are gone, and pushes to it do nothing.
	o.push(a, proto.Unit{Cam: 1, Key: true})
	o.remove(a)
	o.push(a, proto.Unit{Cam: 1, Key: true})
	if _, _, kind := o.take(); kind != takeNothing {
		t.Errorf("a removed camera still has units")
	}
	// A unit the protocol cannot carry is dropped like one that does
	// not fit.
	o.push(b, proto.Unit{Cam: 2, Key: true, Data: make([]byte, maxUnit+1)})
	if _, _, kind := o.take(); kind != takeNothing || o.dropped.Load() != 1 {
		t.Errorf("an oversized unit was queued")
	}
	// After close nothing is taken.
	o.close()
	o.send(proto.MsgClose, proto.Close{Cam: 2})
	o.push(b, proto.Unit{Cam: 2, Key: true})
	if _, _, kind := o.take(); kind != takeNothing {
		t.Errorf("a closed outbox still has something")
	}
	if q := o.open(3); !q.closed {
		t.Errorf("a camera opened on a closed outbox takes units")
	}
	if o.stalled(time.Millisecond) {
		t.Errorf("an idle outbox counts as stalled")
	}
}

func joinWords(w []string) string {
	out := ""
	for i, s := range w {
		if i > 0 {
			out += " "
		}
		out += s
	}
	return out
}
