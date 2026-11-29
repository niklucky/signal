//go:build !(linux || darwin || freebsd || openbsd || netbsd || dragonfly)

package agent

import "os"

// Platforms without flock: locking is a no-op (enrollment targets Linux).
func tryLock(*os.File) error { return nil }
func releaseLock(*os.File)   {}
