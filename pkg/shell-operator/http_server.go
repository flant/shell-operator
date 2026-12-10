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

type apiRoute struct {
	method, pattern string
	handler         http.Handler
	access          *api.Access
}

type baseHTTPServer struct {
	routes []apiRoute

	address string
	port    string

	mu     sync.Mutex
	srv    *http.Server
	doneCh chan struct{}
	logger *log.Logger
}

// Start serves the API over plain HTTP. Shutdown stops the background server.
func (bhs *baseHTTPServer) Start(_ context.Context) {
	srv := bhs.newHTTPServer()
	srv.Handler = bhs.router(nil)
	bhs.start(srv, srv.ListenAndServe)
}

// StartProtected serves the API over HTTPS and checks the access declared by each protected route.
func (bhs *baseHTTPServer) StartProtected(_ context.Context, protection *api.Protection) error {
	srv := bhs.newHTTPServer()
	if err := protection.ConfigureTLS(srv); err != nil {
		return err
	}
	srv.Handler = bhs.router(protection)
	bhs.start(srv, func() error { return srv.ListenAndServeTLS("", "") })
	return nil
}

func (bhs *baseHTTPServer) newHTTPServer() *http.Server {
	return &http.Server{
		Addr:         net.JoinHostPort(strings.TrimSuffix(strings.TrimPrefix(bhs.address, "["), "]"), bhs.port),
		ReadTimeout:  90 * time.Second,
		WriteTimeout: 90 * time.Second,
	}
}

func (bhs *baseHTTPServer) start(srv *http.Server, serve func() error) {
	doneCh := make(chan struct{})

	bhs.mu.Lock()
	bhs.srv = srv
	bhs.doneCh = doneCh
	bhs.mu.Unlock()

	logger := bhs.serverLogger()

	go func() {
		defer close(doneCh)
		if err := serve(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("base http server stopped with error", log.Err(err))
		}
	}()

	logger.Info("base http server started",
		slog.String(pkg.LogKeyAddress, bhs.address),
		slog.String(pkg.LogKeyPort, bhs.port))
}

// Shutdown gracefully stops the HTTP server. It is safe to call before Start or more than once.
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

// RegisterRoute adds a public route before starting the API server.
func (bhs *baseHTTPServer) RegisterRoute(method, pattern string, h http.HandlerFunc) {
	bhs.routes = append(bhs.routes, apiRoute{method: method, pattern: pattern, handler: h})
}

// RegisterProtectedRoute adds a route before startup. HTTPS callers need the specified access.
func (bhs *baseHTTPServer) RegisterProtectedRoute(access api.Access, method, pattern string, h http.HandlerFunc) {
	bhs.routes = append(bhs.routes, apiRoute{method: method, pattern: pattern, handler: h, access: &access})
}

func newBaseHTTPServer(address, port string, logger *log.Logger) *baseHTTPServer {
	return &baseHTTPServer{address: address, port: port, logger: logger}
}

func (bhs *baseHTTPServer) router(protection *api.Protection) chi.Router {
	router := chi.NewRouter()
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
	for _, route := range bhs.routes {
		switch route.method {
		case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
			handler := route.handler
			if protection != nil && route.access != nil {
				handler = protection.Require(*route.access)(handler)
			}
			router.Method(route.method, route.pattern, handler)
		}
	}
	return router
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
