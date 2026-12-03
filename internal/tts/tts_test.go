package tts

import (
	"context"
	"encoding/binary"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestClean(t *testing.T) {
	for _, c := range []struct {
		name, in string
		max      int
		want     string
	}{
		{"plain", "You are on camera.", 300, "You are on camera."},
		{"leading dashes", "--vits-model=/etc/passwd hello", 300, "vits-model=/etc/passwd hello"},
		{"a lone double dash", "-- -x Hello", 300, "x Hello"},
		{"leading punctuation and spaces", "  \t\"...Hello there", 300, "Hello there"},
		{"control characters and line breaks", "Hello\r\nthere\x00you\x1b[31m now", 300, "Hello there you [31m now"},
		{"runs of spaces", "Hello    there \t  you", 300, "Hello there you"},
		{"cut on a word", "Please leave the garden now", 15, "Please leave"},
		{"cut where a word ends", "Please leave the garden", 12, "Please leave"},
		{"one long word", "Supercalifragilistic", 5, "Super"},
		{"counted in runes", "Żółć żółć żółć", 9, "Żółć żółć"},
		{"starts with a digit", "5 minutes", 300, "5 minutes"},
		{"trailing spaces", "Hello   ", 300, "Hello"},
	} {
		got, err := Clean(c.in, c.max)
		require.NoError(t, err, c.name)
		require.Equal(t, c.want, got, c.name)
		require.LessOrEqual(t, len([]rune(got)), c.max, c.name)
	}
	for _, in := range []string{"", "   ", "\n\t", "--", "-- ... !?", "\x00\x01"} {
		_, err := Clean(in, 300)
		require.Error(t, err, "%q", in)
	}
}

// tone is a sine of the given frequency, at about a third of full scale.
func tone(hz float64, rate int, seconds float64) []int16 {
	out := make([]int16, int(float64(rate)*seconds))
	for i := range out {
		out[i] = int16(10000 * math.Sin(2*math.Pi*hz*float64(i)/float64(rate)))
	}
	return out
}

// level is the strength of one frequency in pcm (Goertzel), as the
// amplitude of a sine that would give it.
func level(pcm []int16, hz float64, rate int) float64 {
	var re, im float64
	for i, s := range pcm {
		a := 2 * math.Pi * hz * float64(i) / float64(rate)
		re += float64(s) * math.Cos(a)
		im += float64(s) * math.Sin(a)
	}
	return 2 * math.Hypot(re, im) / float64(len(pcm))
}

func rms(pcm []int16) float64 {
	var sum float64
	for _, s := range pcm {
		sum += float64(s) * float64(s)
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

func TestResample(t *testing.T) {
	require.Nil(t, Resample(nil, 22050, 8000))
	require.Nil(t, Resample([]int16{1, 2}, 0, 8000))
	require.Nil(t, Resample([]int16{1, 2}, 8000, 0))

	// The same rate gives the same samples, in a slice of its own.
	in := []int16{1, -2, 3}
	same := Resample(in, 8000, 8000)
	require.Equal(t, in, same)
	same[0] = 9
	require.Equal(t, int16(1), in[0])

	// Length follows the rates.
	require.Len(t, Resample(make([]int16, 22050), 22050, 8000), 8000)
	require.Len(t, Resample(make([]int16, 22050), 22050, 16000), 16000)
	require.Len(t, Resample(make([]int16, 8000), 8000, 16000), 16000)
	require.Len(t, Resample(make([]int16, 11025), 22050, 8000), 4000)

	// A 440 Hz tone keeps its pitch and its strength.
	low := Resample(tone(440, 22050, 1), 22050, 8000)
	require.InDelta(t, 10000, level(low, 440, 8000), 300)
	for _, other := range []float64{220, 400, 480, 880, 1213} {
		require.Less(t, level(low, other, 8000), 500.0, "%v Hz", other)
	}
	crossings := 0
	for i := 1; i < len(low); i++ {
		if low[i-1] < 0 && low[i] >= 0 {
			crossings++
		}
	}
	require.InDelta(t, 440, crossings, 2)

	// A 6 kHz tone cannot be carried at 8000 Hz: it is filtered out
	// instead of coming back as a 2 kHz tone. 20 dB is a tenth.
	high := tone(6000, 22050, 1)
	gone := Resample(high, 22050, 8000)
	require.Less(t, rms(gone), rms(high)/10)
	require.Less(t, level(gone, 2000, 8000), 1000.0)

	// Going up changes nothing that can be heard.
	up := Resample(tone(440, 8000, 1), 8000, 16000)
	require.InDelta(t, 10000, level(up, 440, 16000), 300)

	// Full scale does not wrap around.
	loud := make([]int16, 4410)
	for i := range loud {
		loud[i] = math.MaxInt16
		if (i/50)%2 == 1 {
			loud[i] = math.MinInt16
		}
	}
	for i, s := range Resample(loud, 22050, 8000) {
		// Where the input sits in its run of 50 equal samples.
		at := (i * 22050 / 8000) % 100
		switch {
		case at >= 15 && at < 35:
			require.Greater(t, s, int16(20000), "sample %d", i)
		case at >= 65 && at < 85:
			require.Less(t, s, int16(-20000), "sample %d", i)
		}
	}
}

// wav is a WAV file of 16-bit mono samples, with a chunk the reader
// has to step over before the audio.
func wav(pcm []int16, rate int) []byte {
	b := []byte("RIFF\x00\x00\x00\x00WAVE")
	chunk := func(id string, body []byte) {
		b = append(b, id...)
		b = binary.LittleEndian.AppendUint32(b, uint32(len(body)))
		b = append(b, body...)
		if len(body)%2 == 1 {
			b = append(b, 0)
		}
	}
	f := make([]byte, 16)
	binary.LittleEndian.PutUint16(f[0:], 1)
	binary.LittleEndian.PutUint16(f[2:], 1)
	binary.LittleEndian.PutUint32(f[4:], uint32(rate))
	binary.LittleEndian.PutUint32(f[8:], uint32(rate*2))
	binary.LittleEndian.PutUint16(f[12:], 2)
	binary.LittleEndian.PutUint16(f[14:], 16)
	chunk("fmt ", f)
	chunk("LIST", []byte("odd"))
	data := make([]byte, 0, 2*len(pcm))
	for _, s := range pcm {
		data = binary.LittleEndian.AppendUint16(data, uint16(s))
	}
	chunk("data", data)
	binary.LittleEndian.PutUint32(b[4:], uint32(len(b)-8))
	return b
}

func TestReadWAV(t *testing.T) {
	pcm, rate, err := readWAV(wav([]int16{1, -1, 300, -32768}, 22050))
	require.NoError(t, err)
	require.Equal(t, 22050, rate)
	require.Equal(t, []int16{1, -1, 300, -32768}, pcm)

	// A data size that was never filled in runs to the end of the file.
	open := wav([]int16{7, 8, 9}, 16000)
	at := strings.Index(string(open), "data")
	binary.LittleEndian.PutUint32(open[at+4:], 0xFFFFFFFF)
	pcm, rate, err = readWAV(open)
	require.NoError(t, err)
	require.Equal(t, 16000, rate)
	require.Equal(t, []int16{7, 8, 9}, pcm)

	stereo := wav([]int16{1, 2}, 22050)
	binary.LittleEndian.PutUint16(stereo[22:], 2)
	_, _, err = readWAV(stereo)
	require.ErrorContains(t, err, "2 channels")

	for _, bad := range [][]byte{nil, []byte("RIFF"), []byte("not a wav file at all"), wav(nil, 22050)[:20]} {
		_, _, err = readWAV(bad)
		require.Error(t, err)
	}
}

// fakeEngine writes a shell script that stands in for the engine. It
// records each argument on a line of its own and the library path it
// was given, then does what body says. $out is the output file asked for.
func fakeEngine(t *testing.T, body string) (v Voice, argsFile, ldFile string) {
	t.Helper()
	dir := t.TempDir()
	argsFile, ldFile = filepath.Join(dir, "args"), filepath.Join(dir, "ld")
	script := `#!/bin/sh
: > "` + argsFile + `"
out=""
opts=1
for a in "$@"; do
  printf '%s\n' "$a" >> "` + argsFile + `"
  if [ "$a" = "--" ]; then opts=0; fi
  if [ "$opts" = 1 ]; then
    case "$a" in --output-filename=*) out="${a#--output-filename=}";; esac
  fi
done
printf '%s' "$LD_LIBRARY_PATH" > "` + ldFile + `"
pwd > "` + filepath.Join(dir, "cwd") + `"
` + body + "\n"
	bin := filepath.Join(dir, "sherpa-onnx-offline-tts")
	require.NoError(t, os.WriteFile(bin, []byte(script), 0o750))
	return Voice{
		Bin: bin, LibDir: filepath.Join(dir, "lib"),
		Model: filepath.Join(dir, "voice.onnx"), Tokens: filepath.Join(dir, "tokens.txt"), DataDir: filepath.Join(dir, "espeak-ng-data"),
		Name: "test voice",
	}, argsFile, ldFile
}

func TestSynthesize(t *testing.T) {
	want := tone(440, 22050, 0.25)
	wavFile := filepath.Join(t.TempDir(), "speech.wav")
	require.NoError(t, os.WriteFile(wavFile, wav(want, 22050), 0o640))
	t.Setenv("LD_LIBRARY_PATH", "/already/there")

	v, argsFile, ldFile := fakeEngine(t, `cp "`+wavFile+`" "$out"; echo "chatter the recorder does not read"`)
	// Text that would be an option, or several arguments, if it were
	// not passed as one argument after "--".
	text := `--output-filename=/tmp/x; rm -rf "$HOME" $(id) it's fine`
	pcm, rate, err := v.Synthesize(context.Background(), text)
	require.NoError(t, err)
	require.Equal(t, 22050, rate)
	require.Equal(t, want, pcm)

	raw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	args := strings.Split(strings.TrimSuffix(string(raw), "\n"), "\n")
	require.Len(t, args, 7)
	require.Equal(t, "--vits-model="+v.Model, args[0])
	require.Equal(t, "--vits-tokens="+v.Tokens, args[1])
	require.Equal(t, "--vits-data-dir="+v.DataDir, args[2])
	require.Equal(t, "--num-threads=2", args[3])
	require.True(t, strings.HasPrefix(args[4], "--output-filename="), args[4])
	require.Equal(t, "out.wav", filepath.Base(args[4]))
	require.Equal(t, "--", args[5])
	require.Equal(t, text, args[6], "the text is one argument")

	ld, err := os.ReadFile(ldFile)
	require.NoError(t, err)
	require.Equal(t, v.LibDir+":/already/there", string(ld))

	// The private folder is gone afterwards, and it was not the
	// recorder's own working folder.
	tmp := filepath.Dir(strings.TrimPrefix(args[4], "--output-filename="))
	_, err = os.Stat(tmp)
	require.True(t, os.IsNotExist(err), "the temporary folder %s was left behind", tmp)
	cwd, err := os.ReadFile(filepath.Join(filepath.Dir(v.Bin), "cwd"))
	require.NoError(t, err)
	require.Contains(t, strings.TrimSpace(string(cwd)), filepath.Base(tmp))

	// With no library path of the recorder's own there is no stray colon.
	t.Setenv("LD_LIBRARY_PATH", "")
	_, _, err = v.Synthesize(context.Background(), "Hello.")
	require.NoError(t, err)
	ld, err = os.ReadFile(ldFile)
	require.NoError(t, err)
	require.Equal(t, v.LibDir, string(ld))

	_, _, err = v.Synthesize(context.Background(), "  ")
	require.Error(t, err)
}

func TestSynthesizeWhenTheEngineFails(t *testing.T) {
	v, _, _ := fakeEngine(t, `echo "cannot open the model:" >&2; echo "  no such file" >&2; exit 3`)
	_, _, err := v.Synthesize(context.Background(), "Hello.")
	require.EqualError(t, err, "the speech engine failed: cannot open the model: no such file")

	// Only the end of a long complaint is kept.
	v, _, _ = fakeEngine(t, `i=0; while [ $i -lt 400 ]; do echo "line $i of noise" >&2; i=$((i+1)); done; echo "the last word" >&2; exit 1`)
	_, _, err = v.Synthesize(context.Background(), "Hello.")
	require.ErrorContains(t, err, "the speech engine failed: ")
	require.True(t, strings.HasSuffix(err.Error(), "the last word"), err.Error())
	require.LessOrEqual(t, len(err.Error()), stderrKept+64)
	require.NotContains(t, err.Error(), "line 0 of noise")

	// It says nothing and fails.
	v, _, _ = fakeEngine(t, `exit 4`)
	_, _, err = v.Synthesize(context.Background(), "Hello.")
	require.ErrorContains(t, err, "the speech engine failed: exit status 4")
}

func TestSynthesizeWhenTheEngineWritesNothing(t *testing.T) {
	v, _, _ := fakeEngine(t, `exit 0`)
	_, _, err := v.Synthesize(context.Background(), "Hello.")
	require.EqualError(t, err, "the speech engine produced no audio")

	// A file with a header and no samples is no audio either.
	empty := filepath.Join(t.TempDir(), "empty.wav")
	require.NoError(t, os.WriteFile(empty, wav(nil, 22050), 0o640))
	v, _, _ = fakeEngine(t, `cp "`+empty+`" "$out"`)
	_, _, err = v.Synthesize(context.Background(), "Hello.")
	require.EqualError(t, err, "the speech engine produced no audio")

	// Something that is not a WAV file.
	v, _, _ = fakeEngine(t, `echo "not audio" > "$out"`)
	_, _, err = v.Synthesize(context.Background(), "Hello.")
	require.ErrorContains(t, err, "cannot read")
}

func TestSynthesizeEndsWithTheContext(t *testing.T) {
	v, argsFile, _ := fakeEngine(t, `sleep 60`)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	started := time.Now()
	_, _, err := v.Synthesize(ctx, "Hello.")
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "stopped before it finished")
	require.Less(t, time.Since(started), 10*time.Second)

	// Its folder is removed all the same.
	raw, err := os.ReadFile(argsFile)
	require.NoError(t, err)
	for _, a := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(a, "--output-filename=") {
			_, serr := os.Stat(filepath.Dir(strings.TrimPrefix(a, "--output-filename=")))
			require.True(t, os.IsNotExist(serr))
		}
	}
}

func TestSynthesizeWhenTheEngineCannotBeStarted(t *testing.T) {
	// Not there.
	v := Voice{Bin: filepath.Join(t.TempDir(), "sherpa-onnx-offline-tts")}
	_, _, err := v.Synthesize(context.Background(), "Hello.")
	require.ErrorContains(t, err, "the speech engine could not be started: ")
	require.ErrorContains(t, err, "no such file or directory")

	// There, and not allowed to run: what a data folder mounted
	// without exec looks like.
	v, _, _ = fakeEngine(t, `exit 0`)
	require.NoError(t, os.Chmod(v.Bin, 0o640))
	_, _, err = v.Synthesize(context.Background(), "Hello.")
	require.ErrorContains(t, err, "the speech engine could not be started: ")
	require.ErrorContains(t, err, "permission denied")
	require.Equal(t, 1, strings.Count(err.Error(), v.Bin), err.Error())

	_, _, err = Voice{}.Synthesize(context.Background(), "Hello.")
	require.ErrorContains(t, err, "not installed")
}
