package shell_operator

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"

	pkg "github.com/flant/shell-operator/pkg"
	"github.com/flant/shell-operator/pkg/api"
)

type baseHTTPServer struct {
	Router chi.Router

	address string
	port    string
	logger  *log.Logger
	srv     *http.Server
	serve   func() error

	mu     sync.Mutex
	doneCh chan struct{}
}

// Start opens the configured listener in the background.
func (bhs *baseHTTPServer) Start(_ context.Context) {
	bhs.mu.Lock()
	if bhs.doneCh != nil {
		bhs.mu.Unlock()
		return
	}
	doneCh := make(chan struct{})
	bhs.doneCh = doneCh
	bhs.mu.Unlock()

	go func() {
		defer close(doneCh)
		if err := bhs.serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			bhs.logger.Error("base http server stopped with error", log.Err(err))
		}
	}()

	bhs.logger.Info("base http server started",
		slog.String(pkg.LogKeyAddress, bhs.address),
		slog.String(pkg.LogKeyPort, bhs.port))
}

// Shutdown gracefully stops the HTTP server. It is safe to call before Start or more than once.
func (bhs *baseHTTPServer) Shutdown(ctx context.Context) error {
	bhs.mu.Lock()
	doneCh := bhs.doneCh
	bhs.mu.Unlock()

	if doneCh == nil {
		return nil
	}

	if err := bhs.srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("base http server shutdown: %w", err)
	}
	select {
	case <-doneCh:
	case <-ctx.Done():
		return ctx.Err()
	}
	bhs.logger.Info("base http server stopped")
	return nil
}

// RegisterRoute adds a public route before starting the API server.
func (bhs *baseHTTPServer) RegisterRoute(method, pattern string, h http.HandlerFunc) {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
		bhs.Router.Method(method, pattern, h)
	}
}

// SetupAPIServer prepares the common operator endpoints for HTTP.
func (op *ShellOperator) SetupAPIServer(address, port string) {
	server := newBaseHTTPServer(address, port, op.logger.Named("api-server"))
	op.registerCommonAPIRoutes(server.Router, nil)
	server.serve = server.srv.ListenAndServe
	op.APIServer = server
}

// SetupProtectedAPIServer prepares the common operator endpoints for HTTPS with RBAC.
func (op *ShellOperator) SetupProtectedAPIServer(address, port string, protection *api.Protection) error {
	server := newBaseHTTPServer(address, port, op.logger.Named("api-server"))
	if err := protection.ConfigureTLS(server.srv); err != nil {
		return err
	}
	op.registerCommonAPIRoutes(server.Router, protection)
	server.serve = func() error { return server.srv.ListenAndServeTLS("", "") }
	op.APIServer = server
	return nil
}

func newBaseHTTPServer(address, port string, logger *log.Logger) *baseHTTPServer {
	router := chi.NewRouter()
	return &baseHTTPServer{
		Router:  router,
		address: address,
		port:    port,
		logger:  logger,
		srv: &http.Server{
			Handler:      router,
			Addr:         net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(address, "["), "]"), port),
			ReadTimeout:  90 * time.Second,
			WriteTimeout: 90 * time.Second,
		},
	}
}

func (op *ShellOperator) registerCommonAPIRoutes(router chi.Router, protection *api.Protection) {
	router.Group(func(r chi.Router) {
		if protection != nil {
			r.Use(protection.Require(api.AccessDebug))
		}
		r.Mount("/debug", middleware.Profiler())
		r.Get("/debug", redirectToProfilerIndex("debug/pprof/"))
		r.Get("/debug/", redirectToProfilerIndex("pprof/"))
		r.Get("/debug/pprof", redirectToProfilerIndex("pprof/"))
		r.Get("/discovery", func(w http.ResponseWriter, _ *http.Request) { listRoutes(w, router) })
	})

	op.registerMetricRoutes(router, protection)
}

// Relative Location preserves the query and the URL prefix of a reverse proxy.
func redirectToProfilerIndex(relativePath string) http.HandlerFunc {
	return func(writer http.ResponseWriter, request *http.Request) {
		location := url.URL{Path: relativePath, RawQuery: request.URL.RawQuery}
		writer.Header().Set("Location", location.String())
		writer.WriteHeader(http.StatusMovedPermanently)
	}
}

// listRoutes lists every route of the API listener as plain text.
// Profiler entry points and profiles are collapsed into a single line.
func listRoutes(writer http.ResponseWriter, router chi.Router) {
	buf := bytes.NewBuffer(nil)
	walkFn := func(method string, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if route == "/debug" || strings.HasPrefix(route, "/debug/") {
			return nil
		}
		_, _ = fmt.Fprintf(buf, "%s %s\n", method, route)
		return nil
	}

	err := chi.Walk(router, walkFn)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)
		return
	}

	buf.WriteString("GET /debug/pprof/*\n")

	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(buf.Bytes())
}

func (bhs *baseHTTPServer) handleRootPage(writer http.ResponseWriter, _ *http.Request) {
	_, _ = fmt.Fprintf(writer, `<html>
  <head><title>Shell operator</title></head>
  <body>
    <h1>Shell operator</h1>
    <dl>
      <dt>Show all possible routes</dt>
      <dd>- curl http://SHELL_OPERATOR_IP:%[1]s/discovery</dd>
      <br>
      <dt>Run golang profiling</dt>
      <dd>- go tool pprof http://SHELL_OPERATOR_IP:%[1]s/debug/pprof/profile</dd>
    </dl>
  </body>
</html>`, bhs.port)
}
