package detecttest

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/bluenviron/mediamtx/internal/modellib"
)

const (
	// EnvRuntimeLib names an ONNX Runtime library to test with.
	EnvRuntimeLib = "RAIKADA_ORT_LIB"
	// envAssets names the shared test cache (see modellibtest).
	envAssets = "RAIKADA_AI_TEST_ASSETS"

	ortModule = "github.com/yalue/onnxruntime_go"
)

// RuntimeLibrary finds an ONNX Runtime 1.31 library for this machine:
// $RAIKADA_ORT_LIB, else the one in the shared test cache, else the
// copy the onnxruntime_go module carries for linux/arm64
// (test_data/onnxruntime_arm64.so, found with `go list -m -f {{.Dir}}`).
// With none it skips the test, except on linux/arm64, where the
// module's copy must be there: the test then fails.
func RuntimeLibrary(t testing.TB) string {
	t.Helper()
	if p := os.Getenv(EnvRuntimeLib); p != "" {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("detecttest: %s names a file that is not there: %v", EnvRuntimeLib, err)
		}
		return p
	}
	if p := cachedRuntime(); p != "" {
		return p
	}

	must := runtime.GOOS == "linux" && runtime.GOARCH == "arm64"
	if !must {
		t.Skipf("no ONNX Runtime library for this machine (%s/%s); set %s to one",
			runtime.GOOS, runtime.GOARCH, EnvRuntimeLib)
	}
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", ortModule).Output()
	if err != nil {
		t.Fatalf("detecttest: finding the %s module: %v", ortModule, err)
	}
	p := filepath.Join(strings.TrimSpace(string(out)), "test_data", "onnxruntime_arm64.so")
	if _, err := os.Stat(p); err != nil {
		t.Fatalf("detecttest: the %s module has no library for linux/arm64: %v", ortModule, err)
	}
	return p
}

// cachedRuntime returns the library of the model library's ONNX
// Runtime entry when the shared test cache holds it. It only looks:
// nothing is created or downloaded.
func cachedRuntime() string {
	cache := os.Getenv(envAssets)
	if cache == "" {
		root := moduleRoot()
		if root == "" {
			return ""
		}
		cache = filepath.Join(root, ".cache", "ai-test-assets")
	}
	for _, e := range modellib.Builtin() {
		if e.ID != modellib.IDOnnxRuntime {
			continue
		}
		// Installed means what it means to the library: a manifest
		// with the checksum of this machine's build.
		file, ok := e.Files[modellib.Platform()]
		if !ok {
			return ""
		}
		dir := filepath.Join(cache, e.ID, e.Version)
		raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
		if err != nil {
			return ""
		}
		var manifest struct {
			SHA256 string `json:"sha256"`
		}
		if json.Unmarshal(raw, &manifest) != nil || manifest.SHA256 != file.SHA256 {
			return ""
		}
		lib := modellib.RuntimeLib(dir)
		if _, err := os.Stat(lib); err != nil {
			return ""
		}
		return lib
	}
	return ""
}

// moduleRoot returns the folder with go.mod above the test's folder.
func moduleRoot() string {
	dir, err := os.Getwd()
	if err != nil {
		return ""
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}
