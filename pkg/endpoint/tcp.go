// Package endpoint configures HTTP servers exposed over TCP.
package endpoint

import (
	"crypto/tls"
	"net/http"
	"time"
)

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

// TCPConfig configures a TCP listener. Its zero value serves plain HTTP and protects no route.
type TCPConfig struct {
	TLSConfig *tls.Config
	// Authorizer checks the access that a route requires. Without it every route is open.
	Authorizer Authorizer
}

// Require protects a route with the access; without an Authorizer the route is served as is.
func (c TCPConfig) Require(access Access) func(http.Handler) http.Handler {
	if c.Authorizer == nil {
		return func(next http.Handler) http.Handler { return next }
	}

	return c.Authorizer.Require(access)
}

// ListenAndServe starts the configured listener.
func (c TCPConfig) ListenAndServe(srv *http.Server) error {
	if c.TLSConfig != nil {
		srv.ReadHeaderTimeout = tlsTimeout(srv.ReadHeaderTimeout, srv.ReadTimeout, 10*time.Second)
		srv.IdleTimeout = tlsTimeout(srv.IdleTimeout, srv.ReadTimeout, 2*time.Minute)
		srv.TLSConfig = c.TLSConfig.Clone()
		return srv.ListenAndServeTLS("", "")
	}
	return srv.ListenAndServe()
}

// An unset HTTP timeout inherits ReadTimeout. Keep the tighter positive limit.
func tlsTimeout(configured, readTimeout, limit time.Duration) time.Duration {
	if configured != 0 {
		return configured
	}
	if readTimeout > 0 {
		return min(readTimeout, limit)
	}
	return limit
}
