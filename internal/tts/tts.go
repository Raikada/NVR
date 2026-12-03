// Package tts turns text into speech with an installed speech engine
// and voice (sherpa-onnx's command-line program and a Piper voice, both
// from the model library).
//
// The engine runs as a child process, once per sentence, and writes a
// WAV file. Nothing of it is linked into the recorder, so a crash in it
// cannot hurt the recorder.
package tts

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
)

const (
	// engineThreads is how many threads the engine may use.
	engineThreads = 2
	// stderrKept is how much of the end of the engine's error output is
	// kept for the error message.
	stderrKept = 2048
	// killGrace is how long the engine's pipes are waited for after it
	// was killed.
	killGrace = 2 * time.Second
	// resampleZeros is the half width of the resampling filter, in zero
	// crossings of its sinc.
	resampleZeros = 16
	// resampleCutoff is where the filter starts to cut, as a part of
	// the lower of the two Nyquist frequencies.
	resampleCutoff = 0.92
)

// Voice is an installed speech engine and voice.
type Voice struct {
	// Bin is the engine's program and LibDir the folder of the
	// libraries it loads.
	Bin, LibDir string
	// Model, Tokens and DataDir are the voice's files.
	Model, Tokens, DataDir string
	// Name is what the voice is called, for the audit log.
	Name string
}

// Clean makes text safe and sayable: control characters and line
// breaks become spaces, runs of spaces collapse, leading characters are
// dropped until a letter or digit (so it can never be read as an
// option), and it is cut at a word boundary to at most max runes. Empty
// is an error.
func Clean(text string, max int) (string, error) {
	var b strings.Builder
	space := false
	for _, r := range text {
		if r == unicode.ReplacementChar || unicode.IsControl(r) || unicode.IsSpace(r) ||
			unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) {
			space = true
			continue
		}
		if b.Len() == 0 {
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
				continue
			}
		} else if space {
			b.WriteByte(' ')
		}
		space = false
		b.WriteRune(r)
	}
	runes := []rune(b.String())
	if max > 0 && len(runes) > max {
		cut := max
		if runes[max] != ' ' {
			// In the middle of a word: go back to the space before it.
			for cut > 0 && runes[cut-1] != ' ' {
				cut--
			}
			if cut == 0 {
				// One word longer than the limit.
				cut = max
			}
		}
		runes = []rune(strings.TrimRight(string(runes[:cut]), " "))
	}
	if len(runes) == 0 {
		return "", errors.New("there is nothing to say")
	}
	return string(runes), nil
}

// tail keeps the last stderrKept bytes written to it.
type tail struct{ buf []byte }

func (t *tail) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if len(t.buf) > stderrKept {
		t.buf = append(t.buf[:0], t.buf[len(t.buf)-stderrKept:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	return strings.Join(strings.Fields(strings.ToValidUTF8(string(t.buf), "")), " ")
}

// args are the engine's arguments for one sentence. The lone "--" ends
// the options, so the text is never read as one whatever it holds.
func (v Voice) args(out, text string) []string {
	return []string{
		"--vits-model=" + v.Model,
		"--vits-tokens=" + v.Tokens,
		"--vits-data-dir=" + v.DataDir,
		fmt.Sprintf("--num-threads=%d", engineThreads),
		"--output-filename=" + out,
		"--",
		text,
	}
}

// Synthesize runs the engine and returns 16-bit mono samples and their
// rate. It ends with ctx: the engine is killed.
func (v Voice) Synthesize(ctx context.Context, text string) (pcm []int16, rate int, err error) {
	if strings.TrimSpace(text) == "" {
		return nil, 0, errors.New("there is nothing to say")
	}
	if v.Bin == "" {
		return nil, 0, errors.New("the speech engine could not be started: it is not installed")
	}
	dir, err := os.MkdirTemp("", "raikada-tts-")
	if err != nil {
		return nil, 0, fmt.Errorf("the speech engine could not be started: %w", err)
	}
	defer os.RemoveAll(dir) //nolint:errcheck
	out := filepath.Join(dir, "out.wav")

	cmd := exec.CommandContext(ctx, v.Bin, v.args(out, text)...) //nolint:gosec
	cmd.Dir = dir
	cmd.Env = withLibDir(os.Environ(), v.LibDir)
	cmd.Stdin = nil
	cmd.Stdout = nil
	stderr := &tail{}
	cmd.Stderr = stderr
	// A killed engine may leave a child holding its pipes open.
	cmd.WaitDelay = killGrace

	if err = cmd.Start(); err != nil {
		return nil, 0, fmt.Errorf("the speech engine could not be started: %w", startCause(err))
	}
	err = cmd.Wait()
	if ctx.Err() != nil {
		return nil, 0, fmt.Errorf("the speech engine was stopped before it finished: %w", ctx.Err())
	}
	if err != nil {
		said := stderr.String()
		if said == "" {
			said = err.Error()
		}
		return nil, 0, fmt.Errorf("the speech engine failed: %s", said)
	}
	body, err := os.ReadFile(out)
	if err != nil {
		return nil, 0, errors.New("the speech engine produced no audio")
	}
	pcm, rate, err = readWAV(body)
	if err != nil {
		return nil, 0, err
	}
	if len(pcm) == 0 {
		return nil, 0, errors.New("the speech engine produced no audio")
	}
	return pcm, rate, nil
}

// startCause is the system's reason a program could not be started,
// without the program's path twice.
func startCause(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return fmt.Errorf("%s: %w", pe.Path, pe.Err)
	}
	var ee *exec.Error
	if errors.As(err, &ee) {
		return fmt.Errorf("%s: %w", ee.Name, ee.Err)
	}
	return err
}

// withLibDir puts dir in front of LD_LIBRARY_PATH in env.
func withLibDir(env []string, dir string) []string {
	if dir == "" {
		return env
	}
	const key = "LD_LIBRARY_PATH="
	out := make([]string, 0, len(env)+1)
	value := dir
	for _, kv := range env {
		if strings.HasPrefix(kv, key) {
			if rest := strings.TrimPrefix(kv, key); rest != "" {
				value = dir + string(os.PathListSeparator) + rest
			}
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+value)
}

// readWAV reads a WAV file by its chunks: 16-bit PCM, one channel, any
// rate.
func readWAV(b []byte) ([]int16, int, error) {
	bad := errors.New("the speech engine wrote audio the recorder cannot read")
	if len(b) < 12 || !bytes.Equal(b[0:4], []byte("RIFF")) || !bytes.Equal(b[8:12], []byte("WAVE")) {
		return nil, 0, bad
	}
	var (
		rate    int
		haveFmt bool
	)
	for at := 12; at+8 <= len(b); {
		id := string(b[at : at+4])
		size := int(binary.LittleEndian.Uint32(b[at+4:]))
		at += 8
		if size < 0 || size > len(b)-at {
			// A writer that could not go back to fill in the size: the
			// chunk runs to the end of the file.
			size = len(b) - at
		}
		body := b[at : at+size]
		switch id {
		case "fmt ":
			if len(body) < 16 {
				return nil, 0, bad
			}
			format := binary.LittleEndian.Uint16(body[0:])
			channels := binary.LittleEndian.Uint16(body[2:])
			rate = int(binary.LittleEndian.Uint32(body[4:]))
			bits := binary.LittleEndian.Uint16(body[14:])
			if format == 0xFFFE && len(body) >= 26 {
				// The extensible format names the real one further in.
				format = binary.LittleEndian.Uint16(body[24:])
			}
			if format != 1 || channels != 1 || bits != 16 || rate <= 0 {
				return nil, 0, fmt.Errorf("%w (format %d, %d channels, %d bits, %d Hz)", bad, format, channels, bits, rate)
			}
			haveFmt = true
		case "data":
			if !haveFmt {
				return nil, 0, bad
			}
			pcm := make([]int16, len(body)/2)
			for i := range pcm {
				pcm[i] = int16(binary.LittleEndian.Uint16(body[2*i:]))
			}
			return pcm, rate, nil
		}
		// Chunks are padded to an even length.
		at += size + size&1
	}
	return nil, 0, bad
}

// Resample changes the rate, low-pass filtering first when going down.
// It is a windowed-sinc filter read at the new rate, so the filter and
// the change of rate are one step.
func Resample(pcm []int16, from, to int) []int16 {
	if len(pcm) == 0 || from <= 0 || to <= 0 {
		return nil
	}
	if from == to {
		return append([]int16(nil), pcm...)
	}
	n := int((int64(len(pcm))*int64(to) + int64(from)/2) / int64(from))
	if n < 1 {
		n = 1
	}
	// fc is the cut, as a part of the input's Nyquist frequency.
	fc := 1.0
	if to < from {
		fc = float64(to) / float64(from)
	}
	fc *= resampleCutoff
	half := resampleZeros / fc
	step := float64(from) / float64(to)
	out := make([]int16, n)
	for i := range out {
		center := float64(i) * step
		lo := int(math.Ceil(center - half))
		hi := int(math.Floor(center + half))
		if lo < 0 {
			lo = 0
		}
		if hi > len(pcm)-1 {
			hi = len(pcm) - 1
		}
		var sum, weight float64
		for j := lo; j <= hi; j++ {
			x := float64(j) - center
			w := sinc(fc*x) * (0.5 + 0.5*math.Cos(math.Pi*x/half))
			sum += w * float64(pcm[j])
			weight += w
		}
		if weight != 0 {
			sum /= weight
		}
		out[i] = clip16(sum)
	}
	return out
}

func sinc(x float64) float64 {
	if x == 0 {
		return 1
	}
	return math.Sin(math.Pi*x) / (math.Pi * x)
}

func clip16(v float64) int16 {
	v = math.Round(v)
	if v > math.MaxInt16 {
		return math.MaxInt16
	}
	if v < math.MinInt16 {
		return math.MinInt16
	}
	return int16(v)
}
