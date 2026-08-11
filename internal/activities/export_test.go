package activities

import "time"

// SetHeartbeatInterval shortens (or restores) the RunAgent heartbeat ticker
// so a test can observe a heartbeat without waiting the production 30s. It
// returns a func that restores the previous value.
//
// It lives in an _test.go file so it is compiled only into this package's
// test binary — including the external activities_test package, which is
// where the RunAgent tests live. It is NOT safe for parallel tests: it
// writes a package-level var, so callers must not t.Parallel.
func SetHeartbeatInterval(d time.Duration) (restore func()) {
	prev := heartbeatInterval
	heartbeatInterval = d
	return func() { heartbeatInterval = prev }
}
