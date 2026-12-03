// main executable.
package main

import (
	"os"

	"github.com/bluenviron/mediamtx/internal/core"
	"github.com/bluenviron/mediamtx/internal/detect/worker"
)

func main() {
	// `raikada worker detect` is the detection worker: the recorder
	// starts its own binary this way, with pipes on standard input
	// and output. It never becomes a recorder.
	if len(os.Args) >= 3 && os.Args[1] == "worker" && os.Args[2] == "detect" {
		worker.LowerPriority()
		os.Exit(worker.Main(os.Stdin, os.Stdout, os.Stderr))
	}

	s, ok := core.New(os.Args[1:])
	if !ok {
		os.Exit(1)
	}
	s.Wait()
}
