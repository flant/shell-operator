// Package api holds the contract of the HTTP listeners:
// the accesses that routes require and the serving of TCP listeners.
package api

// Access is what a route requires from its caller.
type Access string

const (
	// AccessDebug covers introspection: runtime profiles, route listings, queues, hooks and status.
	AccessDebug Access = "debug"
	// AccessMetrics covers Prometheus metrics.
	AccessMetrics Access = "metrics"
)
