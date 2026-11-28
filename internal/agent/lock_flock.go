//go:build linux || darwin || freebsd || openbsd || netbsd || dragonfly

package agent

import (
	"os"
	"syscall"
)

// tryLock takes a non-blocking exclusive lock; it is released automatically
// if the process dies, so a crash never leaves a stale lock.
func tryLock(f *os.File) error {
	return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
}

func releaseLock(f *os.File) { syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }
