package server

import "time"

// SetRetryDelays replaces the delivery retry schedule for a test.
func SetRetryDelays(d []time.Duration) (restore func()) {
	old := retryDelays
	retryDelays = d
	return func() { retryDelays = old }
}
