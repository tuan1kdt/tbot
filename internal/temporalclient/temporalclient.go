// Package temporalclient centralizes the client-connection details tbot's
// three commands (cmd/worker, cmd/starter, cmd/signal) share when dialing
// the Temporal server. It exists so a future connection option (TLS,
// namespace, auth) has exactly one place to land instead of risking landing
// in only one or two of the three copies that used to exist.
package temporalclient

import "os"

// Address returns the Temporal server address to dial: $TEMPORAL_ADDRESS if
// set, otherwise "localhost:7233".
func Address() string {
	if addr := os.Getenv("TEMPORAL_ADDRESS"); addr != "" {
		return addr
	}
	return "localhost:7233"
}
