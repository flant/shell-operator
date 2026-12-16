// Package api configures TLS and per-route access checks for operator HTTP servers.
package api

// Access is what a route requires from its caller.
type Access string

const (
	// AccessDebug covers introspection: runtime profiles, route listings, queues, hooks and status.
	AccessDebug Access = "debug"
	// AccessMetrics covers Prometheus metrics.
	AccessMetrics Access = "metrics"
)
