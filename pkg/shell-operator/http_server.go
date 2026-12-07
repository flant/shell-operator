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
	router chi.Router

	tcp     *api.TCPListeners
	address string
	port    string

	mu     sync.Mutex
	srv    *http.Server
	doneCh chan struct{}
	logger *log.Logger
}

// SetTCPListeners configures the API listener before Start.
func (bhs *baseHTTPServer) SetTCPListeners(listeners *api.TCPListeners) {
	bhs.tcp = listeners
}

// Start runs the http server in a background goroutine. It returns
// immediately. Lifecycle errors (failure to listen, etc.) are reported
// asynchronously via the server logger; for graceful stop callers must use
// Shutdown(ctx). The ctx argument is retained for backwards compatibility but
// is not used for shutdown anymore — see Shutdown.
func (bhs *baseHTTPServer) Start(_ context.Context) {
	srv := &http.Server{
		Addr:         net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(bhs.address, "["), "]"), bhs.port),
		Handler:      bhs.router,
		ReadTimeout:  90 * time.Second,
		WriteTimeout: 90 * time.Second,
	}
	doneCh := make(chan struct{})

	bhs.mu.Lock()
	bhs.srv = srv
	bhs.doneCh = doneCh
	bhs.mu.Unlock()

	logger := bhs.serverLogger()

	go func() {
		defer close(doneCh)
		if err := bhs.tcp.ListenAndServe(srv); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("base http server stopped with error", log.Err(err))
		}
	}()

	logger.Info("base http server started",
		slog.String(pkg.LogKeyAddress, bhs.address),
		slog.String(pkg.LogKeyPort, bhs.port))
}

// Shutdown gracefully stops the http server. It is safe to call multiple times
// and when Start was never invoked — both return nil.
func (bhs *baseHTTPServer) Shutdown(ctx context.Context) error {
	bhs.mu.Lock()
	srv := bhs.srv
	doneCh := bhs.doneCh
	bhs.srv = nil
	bhs.mu.Unlock()

	if srv == nil {
		return nil
	}

	if err := srv.Shutdown(ctx); err != nil {
		return fmt.Errorf("base http server shutdown: %w", err)
	}
	if doneCh != nil {
		select {
		case <-doneCh:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	bhs.serverLogger().Info("base http server stopped")
	return nil
}

// serverLogger returns the per-instance logger if set, falling back to the
// package default so older constructors keep working.
func (bhs *baseHTTPServer) serverLogger() *log.Logger {
	bhs.mu.Lock()
	l := bhs.logger
	bhs.mu.Unlock()
	if l != nil {
		return l
	}
	return log.NewLogger()
}

// require protects a route with the access.
// Routes are registered before SetTCPListeners, so the listeners are read when a request arrives.
func (bhs *baseHTTPServer) require(access api.Access) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requireAccess := bhs.tcp.Require(access)
			protected := requireAccess(next)
			protected.ServeHTTP(w, r)
		})
	}
}

// RegisterRoute registers a route that is open to any caller.
func (bhs *baseHTTPServer) RegisterRoute(method, pattern string, h http.HandlerFunc) {
	registerRoute(bhs.router, method, pattern, h)
}

// RegisterProtectedRoute registers a route that requires the access from its caller.
func (bhs *baseHTTPServer) RegisterProtectedRoute(access api.Access, method, pattern string, h http.HandlerFunc) {
	registerRoute(bhs.router.With(bhs.require(access)), method, pattern, h)
}

func registerRoute(router chi.Router, method, pattern string, h http.HandlerFunc) {
	switch method {
	case http.MethodGet:
		router.Get(pattern, h)
	case http.MethodPost:
		router.Post(pattern, h)
	case http.MethodPut:
		router.Put(pattern, h)
	case http.MethodDelete:
		router.Delete(pattern, h)
	}
}

func newBaseHTTPServer(address, port string, logger *log.Logger) *baseHTTPServer {
	srv := &baseHTTPServer{
		router:  chi.NewRouter(),
		address: address,
		port:    port,
		logger:  logger,
	}

	srv.router.Group(func(r chi.Router) {
		r.Use(srv.require(api.AccessDebug))

		r.Mount("/debug", middleware.Profiler())
		r.Get("/debug", redirectToProfilerIndex("debug/pprof/"))
		r.Get("/debug/", redirectToProfilerIndex("pprof/"))
		r.Get("/debug/pprof", redirectToProfilerIndex("pprof/"))

		r.Get("/discovery", srv.listRoutes)
	})

	return srv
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
func (bhs *baseHTTPServer) listRoutes(writer http.ResponseWriter, _ *http.Request) {
	buf := bytes.NewBuffer(nil)
	walkFn := func(method string, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		if route == "/debug" || strings.HasPrefix(route, "/debug/") {
			return nil
		}
		_, _ = fmt.Fprintf(buf, "%s %s\n", method, route)
		return nil
	}

	err := chi.Walk(bhs.router, walkFn)
	if err != nil {
		writer.WriteHeader(http.StatusInternalServerError)
		return
	}

	buf.WriteString("GET /debug/pprof/*\n")

	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write(buf.Bytes())
}

func registerRootRoute(op *ShellOperator) {
	port := op.APIServer.port
	op.APIServer.RegisterProtectedRoute(api.AccessDebug, http.MethodGet, "/", func(writer http.ResponseWriter, _ *http.Request) {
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
</html>`, port)
	})
}
