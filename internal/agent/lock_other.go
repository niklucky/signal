//go:build !unix

package agent

import "os"

// Enrollment targets Linux; elsewhere locking is a no-op.
func tryLock(*os.File) error { return nil }
func releaseLock(*os.File)   {}
