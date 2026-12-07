// Package api holds the contract of the HTTP listeners:
// the accesses that routes require and the settings of a TCP listener.
package api

import "net/http"

// Access is what a route requires from its caller.
type Access string

const (
	// AccessDebug covers introspection: runtime profiles, route listings, queues, hooks and status.
	AccessDebug Access = "debug"
	// AccessMetrics covers Prometheus metrics.
	AccessMetrics Access = "metrics"
)

// Authorizer admits only the requests that hold an access.
type Authorizer interface {
	Require(access Access) func(http.Handler) http.Handler
}
