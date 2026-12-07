package api

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"time"

	auth "github.com/deckhouse/deckhouse/pkg/kube-rbac-auth"
	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
)

// TCPConfig configures protected TCP listeners.
type TCPConfig struct {
	// CertFile and KeyFile hold the serving certificate. They are reread when they change.
	CertFile string
	KeyFile  string
	// ClientCAFile holds the CAs of the accepted client certificates. Without it a caller presents a bearer token.
	ClientCAFile string
	// Debug and Metrics name the Kubernetes resource that grants each access.
	Debug   auth.ResourceAttributes
	Metrics auth.ResourceAttributes
}

// TCPListeners serves the TCP listeners of an operator over HTTPS and checks the callers
// of protected routes against Kubernetes RBAC. A nil TCPListeners serves plain HTTP and protects no route.
type TCPListeners struct {
	tlsConfig  *tls.Config
	middleware *auth.Middleware
	debug      auth.ResourceAttributes
	metrics    auth.ResourceAttributes
}

// NewTCPListeners needs a client that may create tokenreviews and subjectaccessreviews.
func NewTCPListeners(cfg TCPConfig, client auth.Client, metrics metricsstorage.Storage, logger *log.Logger) (*TCPListeners, error) {
	if cfg.CertFile == "" || cfg.KeyFile == "" {
		return nil, errors.New("serving certificate and key are required")
	}
	if cfg.Debug.Resource == "" || cfg.Metrics.Resource == "" {
		return nil, errors.New("resources of the debug and metrics accesses are required")
	}

	middleware, err := auth.New(client, auth.Config{
		ClientCAFile:  cfg.ClientCAFile,
		MetricStorage: metrics,
		Logger:        logger,
	})
	if err != nil {
		return nil, fmt.Errorf("create rbac middleware: %w", err)
	}

	tlsConfig, err := auth.NewTLSConfig(auth.ServerConfig{
		CertFile:  cfg.CertFile,
		KeyFile:   cfg.KeyFile,
		ClientCAs: middleware.ClientCAs,
		Logger:    logger,
	})
	if err != nil {
		return nil, fmt.Errorf("load serving certificate: %w", err)
	}

	return &TCPListeners{
		tlsConfig:  tlsConfig,
		middleware: middleware,
		debug:      cfg.Debug,
		metrics:    cfg.Metrics,
	}, nil
}

// TLS reports whether the listeners serve HTTPS.
func (l *TCPListeners) TLS() bool {
	return l != nil
}

// Require protects a route with the access. An access other than metrics requires debug.
func (l *TCPListeners) Require(access Access) func(http.Handler) http.Handler {
	if l == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	if access == AccessMetrics {
		return l.middleware.Require(l.metrics)
	}

	return l.middleware.Require(l.debug)
}

// ListenAndServe starts a listener.
func (l *TCPListeners) ListenAndServe(srv *http.Server) error {
	if l == nil {
		return srv.ListenAndServe()
	}

	srv.ReadHeaderTimeout = tlsTimeout(srv.ReadHeaderTimeout, srv.ReadTimeout, 10*time.Second)
	srv.IdleTimeout = tlsTimeout(srv.IdleTimeout, srv.ReadTimeout, 2*time.Minute)
	srv.TLSConfig = l.tlsConfig.Clone()

	return srv.ListenAndServeTLS("", "")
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
