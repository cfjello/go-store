package database

import (
	"errors"
	"syscall"
)

// processAlive returns false only when the process has definitely exited.
func processAlive(pid int) bool {
	const (
		queryLimitedInformation = 0x1000
		invalidParameter        = syscall.Errno(87) // no process has this ID
		stillActive             = 259
	)
	handle, err := syscall.OpenProcess(queryLimitedInformation, false, uint32(pid))
	if err != nil {
		return !errors.Is(err, invalidParameter)
	}
	defer syscall.CloseHandle(handle)
	var code uint32
	if err := syscall.GetExitCodeProcess(handle, &code); err != nil {
		return true
	}
	return code == stillActive
}
