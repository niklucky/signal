package server

// SafeNext exposes safeNext to tests.
func SafeNext(raw string) string { return safeNext(raw) }
