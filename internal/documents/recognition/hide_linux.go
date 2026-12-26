package recognition

import "golang.org/x/sys/unix"

// HideWorker keeps the programs, which run as the user of the worker, from reading its environment, memory and open files
// through /proc, and from tracing it. A worker that runs as root with all its rights cannot hide. It leaves no core dump
// after that, and only root can attach a debugger.
func HideWorker() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }
