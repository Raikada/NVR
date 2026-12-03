package worker

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/bluenviron/mediamtx/internal/detect/detecttest"
	"github.com/bluenviron/mediamtx/internal/detect/proto"
)

// envAsWorker makes the test binary run as the worker, the way
// `raikada worker detect` does, so that the worker is tested as a
// real process with real pipes.
const envAsWorker = "RAIKADA_TEST_AS_DETECT_WORKER"

func TestMain(m *testing.M) {
	if os.Getenv(envAsWorker) == "1" {
		LowerPriority()
		os.Exit(Main(os.Stdin, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// process is the worker running as a child process.
type process struct {
	cmd    *exec.Cmd
	in     io.WriteCloser
	w      *proto.Writer
	out    *proto.Reader
	stderr *bytes.Buffer
}

func startProcess(t *testing.T) *process {
	t.Helper()
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), envAsWorker+"=1")
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	p := &process{cmd: cmd, in: in, w: proto.NewWriter(in), out: proto.NewReader(bufio.NewReader(out)), stderr: &bytes.Buffer{}}
	cmd.Stderr = p.stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		in.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	})
	return p
}

// status waits for the process and returns its exit status.
func (p *process) status(t *testing.T) int {
	t.Helper()
	err := p.cmd.Wait()
	var ee *exec.ExitError
	switch {
	case err == nil:
		return 0
	case errors.As(err, &ee):
		return ee.ExitCode()
	}
	t.Fatal(err)
	return -1
}

// niceOf reads the nice value of a process's first thread from /proc.
func niceOf(pid int) (string, error) {
	return niceOfStat(fmt.Sprintf("/proc/%d/stat", pid))
}

// threadNices reads the nice value of every thread of a process.
func threadNices(pid int) (map[string]string, error) {
	dir := fmt.Sprintf("/proc/%d/task", pid)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, e := range entries {
		nice, err := niceOfStat(dir + "/" + e.Name() + "/stat")
		if errors.Is(err, os.ErrNotExist) {
			continue // the thread ended meanwhile
		}
		if err != nil {
			return nil, err
		}
		out[e.Name()] = nice
	}
	return out, nil
}

func niceOfStat(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	// The fields after the program's name, which is in brackets and
	// may hold spaces. Nice is the 19th field, state the 3rd.
	s := string(raw)
	fields := strings.Fields(s[strings.LastIndex(s, ")")+1:])
	if len(fields) < 17 {
		return "", fmt.Errorf("unexpected /proc stat line %q", s)
	}
	return fields[16], nil
}

// The worker as a real process: nothing but protocol messages on its
// standard output, low priority, exit status 0 when its input ends.
func TestProcess(t *testing.T) {
	cfg := testConfig(t)
	p := startProcess(t)
	if err := p.w.JSON(proto.MsgConfig, cfg); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := p.out.Next()
	if err != nil || typ != proto.MsgReady {
		t.Fatalf("first message: type %d, %v; the worker said: %s", typ, err, p.stderr.String())
	}
	var rd proto.Ready
	if err := json.Unmarshal(payload, &rd); err != nil || rd.Input != [2]int{320, 320} || rd.Layout != "rows6" {
		t.Fatalf("ready: %s, %v", payload, err)
	}

	whileWorking := func() {}
	if runtime.GOOS == "linux" {
		own, err := niceOf(os.Getpid())
		if err != nil {
			t.Fatal(err)
		}
		ownNice, err := strconv.Atoi(own)
		if err != nil {
			t.Fatal(err)
		}
		ownLower := ownNice > 10
		// Every thread, not only the first: the nice value belongs to
		// a thread, and the detector and the decoders run on any of
		// them. Nice 10, or what the test itself runs at when that is
		// lower in priority still.
		checkNices := func(when string) {
			t.Helper()
			nices, err := threadNices(p.cmd.Process.Pid)
			if err != nil {
				t.Fatal(err)
			}
			if len(nices) < 2 {
				t.Fatalf("%s the worker has %d threads, want several", when, len(nices))
			}
			for tid, nice := range nices {
				if nice != "10" && !(ownLower && nice == own) {
					t.Fatalf("%s thread %s of %d of the worker runs at nice %s, want 10", when, tid, len(nices), nice)
				}
			}
		}
		checkNices("once ready,")
		whileWorking = func() { checkNices("with video to work on,") }
	}

	if err := p.w.JSON(proto.MsgOpen, proto.Open{Cam: 1, Codec: "mpeg4"}); err != nil {
		t.Fatal(err)
	}
	units := detecttest.Video(t, 1, t0, 6, 10, "red")
	units[9].Data = corrupt(units[9].Data) // libav has something to complain about
	for _, u := range units {
		if err := p.w.Unit(u); err != nil {
			t.Fatal(err)
		}
	}
	// The threads made for decoding and detecting are low too.
	whileWorking()
	p.in.Close()

	// Every byte of standard output is part of a message.
	results, people, camErrors := 0, 0, 0
	for {
		typ, payload, err := p.out.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("standard output is not only protocol messages: %v; the worker said: %s", err, p.stderr.String())
		}
		switch typ {
		case proto.MsgResult:
			res, _, err := proto.DecodeResult(payload)
			if err != nil {
				t.Fatal(err)
			}
			results++
			if _, ok := find(res.Detections, "person"); ok {
				people++
			}
		case proto.MsgCamError:
			camErrors++
		default:
			t.Fatalf("unexpected message of type %d: %s", typ, payload)
		}
	}
	if code := p.status(t); code != 0 {
		t.Fatalf("exit status %d, want 0; the worker said: %s", code, p.stderr.String())
	}
	if results == 0 || people == 0 || camErrors != 1 {
		t.Fatalf("%d results, %d with a person, %d camera errors; want some, some and 1", results, people, camErrors)
	}
}

// A fatal error in a real process: the sentence on standard output as
// a message and on standard error for the log, exit status 2.
func TestProcessFatal(t *testing.T) {
	cfg := testConfig(t)
	cfg.Model = cfg.Model + ".missing"
	p := startProcess(t)
	if err := p.w.JSON(proto.MsgConfig, cfg); err != nil {
		t.Fatal(err)
	}
	typ, payload, err := p.out.Next()
	var f proto.Fatal
	if err != nil || typ != proto.MsgFatal || json.Unmarshal(payload, &f) != nil {
		t.Fatalf("first message: type %d, %v", typ, err)
	}
	if !strings.HasPrefix(f.Error, "The detection model is missing (") {
		t.Fatalf("sentence %q", f.Error)
	}
	if _, _, err := p.out.Next(); err != io.EOF {
		t.Fatalf("after the fatal message: %v, want the end of output", err)
	}
	if code := p.status(t); code != 2 {
		t.Fatalf("exit status %d, want 2", code)
	}
	if !strings.Contains(p.stderr.String(), f.Error) {
		t.Fatalf("standard error: %q", p.stderr.String())
	}
}
