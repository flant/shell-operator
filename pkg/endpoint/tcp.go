// Package endpoint configures HTTP servers exposed over TCP.
package endpoint

import (
	"crypto/tls"
	"net/http"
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
		srv.TLSConfig = c.TLSConfig.Clone()
		return srv.ListenAndServeTLS("", "")
	}
	return srv.ListenAndServe()
}
