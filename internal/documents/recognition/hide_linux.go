package recognition

import "golang.org/x/sys/unix"

// HideProcess keeps the programs from reading the environment, memory and open files of this process through /proc, and
// from tracing it. They run as the user of the worker, and the web application of a native installation has the same. A
// process that runs as root with all its rights cannot hide. It leaves no core dump after that, and only root can attach a
// debugger.
func HideProcess() error { return unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0) }
