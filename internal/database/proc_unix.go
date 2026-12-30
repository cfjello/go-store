//go:build !windows

package database

import (
	"errors"
	"syscall"
)

// processAlive returns false only when the process has definitely exited.
func processAlive(pid int) bool {
	return !errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
