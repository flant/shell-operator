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

// ProtectionConfig configures protected TCP listeners.
type ProtectionConfig struct {
	// CertFile and KeyFile hold the serving certificate. They are reread when they change.
	CertFile string
	KeyFile  string
	// ClientCAFile holds the CAs of the accepted client certificates. Without it a caller presents a bearer token.
	ClientCAFile string
	// Debug and Metrics name the Kubernetes resource that grants each access.
	Debug   auth.ResourceAttributes
	Metrics auth.ResourceAttributes
}

// Protection holds the TLS configuration and RBAC middleware shared by protected servers.
type Protection struct {
	tlsConfig  *tls.Config
	middleware *auth.Middleware
	debug      auth.ResourceAttributes
	metrics    auth.ResourceAttributes
}

// NewProtection needs a client that may create tokenreviews and subjectaccessreviews.
func NewProtection(cfg ProtectionConfig, client auth.Client, metrics metricsstorage.Storage, logger *log.Logger) (*Protection, error) {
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

	return &Protection{
		tlsConfig:  tlsConfig,
		middleware: middleware,
		debug:      cfg.Debug,
		metrics:    cfg.Metrics,
	}, nil
}

// Require protects a route with the access. An access other than metrics requires debug.
func (p *Protection) Require(access Access) func(http.Handler) http.Handler {
	if access == AccessMetrics {
		return p.middleware.Require(p.metrics)
	}

	return p.middleware.Require(p.debug)
}

// ConfigureTLS prepares srv for ListenAndServeTLS. Protection must come from NewProtection.
func (p *Protection) ConfigureTLS(srv *http.Server) error {
	if p == nil || p.tlsConfig == nil {
		return errors.New("protected server requires TLS and RBAC configuration")
	}

	srv.ReadHeaderTimeout = tlsTimeout(srv.ReadHeaderTimeout, srv.ReadTimeout, 10*time.Second)
	srv.IdleTimeout = tlsTimeout(srv.IdleTimeout, srv.ReadTimeout, 2*time.Minute)
	srv.TLSConfig = p.tlsConfig.Clone()

	return nil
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
