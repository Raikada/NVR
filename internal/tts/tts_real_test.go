package tts

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/modellib/modellibtest"
)

// TestRealVoice runs the real speech engine with the real voice from
// the shared test cache. It is skipped, saying why, when the cache
// does not hold them (see modellibtest).
func TestRealVoice(t *testing.T) {
	dirs := modellibtest.Need(t, modellib.IDSpeechEngine, modellib.IDVoice)
	bin, libDir, err := modellib.SpeechEngine(dirs[0])
	require.NoError(t, err)
	model, tokens, dataDir, err := modellib.VoiceFiles(dirs[1])
	require.NoError(t, err)
	v := Voice{Bin: bin, LibDir: libDir, Model: model, Tokens: tokens, DataDir: dataDir, Name: modellib.IDVoice}

	text, err := Clean("Hello. This is a test.", 300)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	pcm, rate, err := v.Synthesize(ctx, text)
	require.NoError(t, err)
	require.Equal(t, 22050, rate)
	seconds := float64(len(pcm)) / float64(rate)
	require.Greater(t, seconds, 0.8)
	require.Less(t, seconds, 5.0)
	require.Greater(t, rms(pcm), 200.0, "the audio is silence")

	// At the rate a camera's back channel takes it is as long and
	// still not silence.
	low := Resample(pcm, rate, 8000)
	require.InDelta(t, seconds, float64(len(low))/8000, 0.01)
	require.Greater(t, rms(low), 150.0)
}
