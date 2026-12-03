package modellib_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/bluenviron/mediamtx/internal/modellib"
	"github.com/bluenviron/mediamtx/internal/modellib/modellibtest"
)

// TestRealCatalog downloads all six entries of the built-in catalog
// for this machine into the shared test cache and checks that what the
// catalog says about them is true: the addresses answer, the sizes and
// checksums match, the archives unpack, and the files the features look
// for are where the helpers find them.
//
// It reaches the internet, so it runs only with RAIKADA_TEST_DOWNLOAD=1.
func TestRealCatalog(t *testing.T) {
	if os.Getenv(modellibtest.EnvDownload) != "1" {
		t.Skipf("downloads about 280 MB; run with %s=1", modellibtest.EnvDownload)
	}
	dirs := modellibtest.Need(t,
		modellib.IDOnnxRuntime, modellib.IDDetector, modellib.IDSpeechEngine, modellib.IDVoice, modellib.IDFace,
		modellib.IDSpeech)

	lib := modellibtest.Library(t)
	for _, m := range lib.List() {
		require.Equal(t, "installed", string(m.State), m.ID)
		require.NotNil(t, m.InstalledAt, m.ID)
	}

	plainFile := func(path string, minBytes int64) os.FileInfo {
		t.Helper()
		st, err := os.Stat(path)
		require.NoError(t, err)
		require.True(t, st.Mode().IsRegular(), path)
		require.GreaterOrEqual(t, st.Size(), minBytes, path)
		return st
	}

	plainFile(modellib.RuntimeLib(dirs[0]), 10<<20)

	entry, ok := lib.Entry(modellib.IDDetector)
	require.True(t, ok)
	st := plainFile(modellib.DetectorModel(dirs[1]), 1<<20)
	require.Equal(t, entry.Files[modellib.PlatformAny].Size, st.Size())

	bin, libDir, err := modellib.SpeechEngine(dirs[2])
	require.NoError(t, err)
	st = plainFile(bin, 1<<10)
	require.NotZero(t, st.Mode().Perm()&0o100, "the speech program is executable")
	libs, err := filepath.Glob(filepath.Join(libDir, "*.so*"))
	require.NoError(t, err)
	require.NotEmpty(t, libs, "the speech engine's lib folder holds shared libraries")

	model, tokens, dataDir, err := modellib.VoiceFiles(dirs[3])
	require.NoError(t, err)
	plainFile(model, 10<<20)
	plainFile(tokens, 1)
	require.Equal(t, "espeak-ng-data", filepath.Base(dataDir))
	entries, err := os.ReadDir(dataDir)
	require.NoError(t, err)
	require.NotEmpty(t, entries, "the voice's espeak-ng-data folder is not empty")

	face, ok := lib.Entry(modellib.IDFace)
	require.True(t, ok)
	finder := face.Files[modellib.PlatformAny]
	st = plainFile(modellib.FaceFinderModel(dirs[4]), 100<<10)
	require.Equal(t, finder.Size, st.Size())
	st = plainFile(modellib.FaceEmbedderModel(dirs[4]), 10<<20)
	require.Equal(t, finder.With[0].Size, st.Size())

	speech, ok := lib.Entry(modellib.IDSpeech)
	require.True(t, ok)
	encoder, decoder, speechTokens, vad, err := modellib.SpeechFiles(dirs[5])
	require.NoError(t, err)
	plainFile(encoder, 1<<20)
	plainFile(decoder, 1<<20)
	plainFile(speechTokens, 1<<10)
	st = plainFile(vad, 1<<20)
	require.Equal(t, speech.Files[modellib.PlatformAny].With[0].Size, st.Size())
}
