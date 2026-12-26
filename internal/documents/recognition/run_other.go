//go:build !linux

package recognition

import (
	"errors"
	"os/exec"
	"time"
)

// Elsewhere there is no way here to limit a program, so none is run.
const supported = false

type limits struct {
	memory uint64
	cpu    time.Duration
}

// HideProcess has nothing to do where no program runs.
func HideProcess() error { return nil }

func runWithin(*exec.Cmd, limits) error { return errors.ErrUnsupported }
