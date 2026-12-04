// Package endpoint configures HTTP servers exposed over TCP.
package endpoint

import (
	"crypto/tls"
	"net/http"
	"time"
)

// TCPConfig configures a TCP listener. Its zero value serves plain HTTP.
type TCPConfig struct {
	TLSConfig  *tls.Config
	Middleware func(http.Handler) http.Handler
}

// ListenAndServe applies the middleware and starts the configured listener.
func (c TCPConfig) ListenAndServe(srv *http.Server) error {
	if c.Middleware != nil {
		srv.Handler = c.Middleware(srv.Handler)
	}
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
