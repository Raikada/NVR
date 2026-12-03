package detect

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"sync"
)

// stderrKept is how much of the end of the worker's standard error is
// kept for the log.
const stderrKept = 4 << 10

// Process is a running worker.
type Process struct {
	In  io.WriteCloser // its standard input
	Out io.Reader      // its standard output
	// Wait blocks until the worker has ended and returns how. It is
	// called once.
	Wait func() error
	// Kill ends the worker at once. It may be called more than once.
	Kill func()
	// Stderr returns the end of what the worker wrote for people.
	Stderr func() string
}

// Spawner starts a worker.
type Spawner func() (*Process, error)

// tail keeps the last stderrKept bytes written to it.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	t.buf = append(t.buf, p...)
	if len(t.buf) > stderrKept {
		t.buf = append([]byte(nil), t.buf[len(t.buf)-stderrKept:]...)
	}
	t.mu.Unlock()
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.buf)
}

// Command starts a program as the worker: pipes on its standard input
// and output, the recorder's environment plus env, the end of its
// standard error kept, and (on Linux) killed when the recorder dies.
func Command(path string, args []string, env []string) (*Process, error) {
	cmd := exec.Command(path, args...)
	cmd.Env = append(os.Environ(), env...)
	dieWithParent(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return nil, err
	}
	kept := &tail{}
	cmd.Stderr = kept
	if err := cmd.Start(); err != nil {
		in.Close()
		return nil, err
	}
	return &Process{
		In:  in,
		Out: out,
		Wait: func() error {
			return cmd.Wait()
		},
		Kill: func() {
			_ = cmd.Process.Kill()
		},
		Stderr: kept.String,
	}, nil
}

// spawnSelf starts this binary as `raikada worker detect`.
func spawnSelf() (*Process, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, errors.New("the recorder cannot find its own program file: " + err.Error())
	}
	return Command(exe, []string{"worker", "detect"}, nil)
}
