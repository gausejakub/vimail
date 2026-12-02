//go:build !windows

package cache

import (
	"errors"
	"syscall"
)

// processAlive reports whether a process with this pid exists. A process we
// may not signal (EPERM) still exists.
func processAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}
