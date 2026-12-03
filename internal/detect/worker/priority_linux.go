package worker

import (
	"os"
	"runtime"
	"strconv"
	"syscall"
)

// workerNice is the nice value the worker runs at.
const workerNice = 10

// envNiced marks a worker that has already lowered its priority and
// started itself again.
const envNiced = "RAIKADA_DETECT_WORKER_NICED"

// LowerPriority makes the whole worker process yield the processor to
// the recorder: nice 10 on every thread. It is called first thing in
// the worker's process, before Main.
//
// On Linux the nice value belongs to a thread, not to the process, and
// setting it changes only the calling thread. The Go runtime has
// already started other threads by the time any Go code runs, so the
// calling thread is lowered and the program then starts itself again
// in place: the new program begins with that one thread, and every
// thread made after it inherits the value. The process keeps its
// number, its pipes and its tie to the recorder's life.
//
// A failure is not worth stopping for: if the program cannot start
// itself again, the threads that exist are lowered one by one instead.
func LowerPriority() {
	if os.Getenv(envNiced) == "1" {
		return
	}
	// The thread that calls exec is the one that lives on, so the
	// lowered thread must be the one that calls it.
	runtime.LockOSThread()
	_ = syscall.Setpriority(syscall.PRIO_PROCESS, 0, workerNice)
	_ = syscall.Exec("/proc/self/exe", os.Args, append(os.Environ(), envNiced+"=1"))
	runtime.UnlockOSThread()
	lowerThreads()
}

// lowerThreads sets the nice value on every thread the process has
// now. It goes round again until a round finds nothing new, because a
// thread not yet lowered may make another in the meantime.
func lowerThreads() {
	done := map[int]bool{}
	for round := 0; round < 10; round++ {
		entries, err := os.ReadDir("/proc/self/task")
		if err != nil {
			return
		}
		fresh := false
		for _, e := range entries {
			tid, err := strconv.Atoi(e.Name())
			if err != nil || done[tid] {
				continue
			}
			_ = syscall.Setpriority(syscall.PRIO_PROCESS, tid, workerNice)
			done[tid] = true
			fresh = true
		}
		if !fresh {
			return
		}
	}
}
