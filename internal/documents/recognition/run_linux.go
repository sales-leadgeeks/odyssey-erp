package recognition

import (
	"errors"
	"os/exec"
	"runtime"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const supported = true

type limits struct {
	memory uint64
	cpu    time.Duration
}

// runWithin runs a program with limits, and ends it with everything that it has started when the context of cmd does, or
// the worker.
func runWithin(cmd *exec.Cmd, l limits) error {
	// The program ends with the thread that started it, so that has to stay until the program is done.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return err
	}
	// They count from here on, a moment after the program has begun: before it has read much of the file.
	var failure error
	for resource, limit := range map[int]uint64{
		unix.RLIMIT_AS:     l.memory,
		unix.RLIMIT_CPU:    uint64(l.cpu/time.Second) + 1, // #nosec G115 -- checked with the configuration
		unix.RLIMIT_FSIZE:  256 << 20,
		unix.RLIMIT_NOFILE: 64,
		unix.RLIMIT_CORE:   0, // a core dump would keep the document
	} {
		if err := unix.Prlimit(cmd.Process.Pid, resource, &unix.Rlimit{Cur: limit, Max: limit}, nil); err != nil && !errors.Is(err, unix.ESRCH) {
			failure = err
		}
	}
	if failure != nil { // without limits nothing is read
		_ = cmd.Cancel()
		_ = cmd.Wait()
		return failure
	}
	return cmd.Wait()
}
