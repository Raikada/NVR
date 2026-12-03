// main executable.
package main

import (
	"os"

	"github.com/bluenviron/mediamtx/internal/core"
	"github.com/bluenviron/mediamtx/internal/detect/worker"
	listenworker "github.com/bluenviron/mediamtx/internal/listen/worker"
)

func main() {
	// `raikada worker detect` is the detection worker: the recorder
	// starts its own binary this way, with pipes on standard input
	// and output. It never becomes a recorder.
	if len(os.Args) >= 3 && os.Args[1] == "worker" && os.Args[2] == "detect" {
		worker.LowerPriority()
		os.Exit(worker.Main(os.Stdin, os.Stdout, os.Stderr))
	}
	// `raikada worker listen` is the speech worker: it hears one
	// doorbell conversation. It runs at normal priority, because
	// someone is waiting for an answer.
	if len(os.Args) >= 3 && os.Args[1] == "worker" && os.Args[2] == "listen" {
		os.Exit(listenworker.Main(os.Stdin, os.Stdout, os.Stderr))
	}

	s, ok := core.New(os.Args[1:])
	if !ok {
		os.Exit(1)
	}
	s.Wait()
}
