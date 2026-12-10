package debug

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"

	"github.com/deckhouse/deckhouse/pkg/log"
	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"gopkg.in/yaml.v3"

	pkg "github.com/flant/shell-operator/pkg"
	"github.com/flant/shell-operator/pkg/api"
	utils "github.com/flant/shell-operator/pkg/utils/file"
	json "github.com/flant/shell-operator/pkg/utils/json"
	structuredLogger "github.com/flant/shell-operator/pkg/utils/structured-logger"
)

type Server struct {
	Prefix     string
	SocketPath string
	HttpAddr   string

	Router chi.Router

	mu         sync.Mutex
	unixSrv    *http.Server
	unixDone   chan struct{}
	httpSrv    *http.Server
	httpDone   chan struct{}
	socketPath string // captured at Init time so Shutdown can remove it

	logger *log.Logger
}

func NewServer(prefix, socketPath, httpAddr string, logger *log.Logger) *Server {
	router := chi.NewRouter()

	router.Use(structuredLogger.NewStructuredLogger(logger.Named("debugEndpoint"), "debugEndpoint"))
	router.Use(middleware.Recoverer)

	return &Server{
		Prefix:     prefix,
		SocketPath: socketPath,
		HttpAddr:   httpAddr,
		Router:     router,
		logger:     logger,
	}
}

// Init starts the Unix socket and, when configured, the plain HTTP debug server.
func (s *Server) Init() error {
	httpSrv := &http.Server{Addr: s.HttpAddr, Handler: s.Router}
	return s.init(httpSrv, httpSrv.ListenAndServe)
}

// InitProtected starts the Unix socket and protects the TCP debug server with HTTPS and debug access.
func (s *Server) InitProtected(protection *api.Protection) error {
	httpSrv := &http.Server{Addr: s.HttpAddr}
	if err := protection.ConfigureTLS(httpSrv); err != nil {
		return err
	}
	requireDebugMiddleware := protection.Require(api.AccessDebug)
	httpSrv.Handler = requireDebugMiddleware(s.Router)
	return s.init(httpSrv, func() error { return httpSrv.ListenAndServeTLS("", "") })
}

func (s *Server) init(httpSrv *http.Server, serveTCP func() error) error {
	address := s.SocketPath

	if err := os.MkdirAll(path.Dir(address), 0o700); err != nil {
		return fmt.Errorf("Debug HTTP server fail to create socket '%s': %w", address, err)
	}

	exists, err := utils.FileExists(address)
	if err != nil {
		return fmt.Errorf("Debug HTTP server fail to check socket '%s': %w", address, err)
	}

	if exists {
		if err := os.Remove(address); err != nil {
			return fmt.Errorf("Debug HTTP server fail to check socket '%s': %w", address, err)
		}
	}

	listener, err := net.Listen("unix", address)
	if err != nil {
		return fmt.Errorf("Debug HTTP server fail to listen on '%s': %w", address, err)
	}

	s.logger.Info("Debug endpoint listen on address", slog.String(pkg.LogKeyAddress, address))

	unixSrv := &http.Server{Handler: s.Router}
	unixDone := make(chan struct{})

	s.mu.Lock()
	s.unixSrv = unixSrv
	s.unixDone = unixDone
	s.socketPath = address
	s.mu.Unlock()

	go func() {
		defer close(unixDone)
		if err := unixSrv.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
			s.logger.Error("Debug unix socket server stopped with error", log.Err(err))
		}
	}()

	if s.HttpAddr != "" {
		httpDone := make(chan struct{})

		s.mu.Lock()
		s.httpSrv = httpSrv
		s.httpDone = httpDone
		s.mu.Unlock()

		go func() {
			defer close(httpDone)
			if err := serveTCP(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				s.logger.Error("Debug HTTP server stopped with error", log.Err(err))
			}
		}()
	}

	return nil
}

// Shutdown gracefully stops both the unix-socket server and the optional HTTP
// server. The unix socket file is removed on the way out. Safe to call when
// Init was never run or after a previous Shutdown.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	unixSrv := s.unixSrv
	unixDone := s.unixDone
	httpSrv := s.httpSrv
	httpDone := s.httpDone
	socketPath := s.socketPath
	s.unixSrv = nil
	s.httpSrv = nil
	s.mu.Unlock()

	var errs []error

	if unixSrv != nil {
		if err := unixSrv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("debug unix server shutdown: %w", err))
		}
		if unixDone != nil {
			select {
			case <-unixDone:
			case <-ctx.Done():
				errs = append(errs, ctx.Err())
			}
		}
	}

	if httpSrv != nil {
		if err := httpSrv.Shutdown(ctx); err != nil {
			errs = append(errs, fmt.Errorf("debug http server shutdown: %w", err))
		}
		if httpDone != nil {
			select {
			case <-httpDone:
			case <-ctx.Done():
				errs = append(errs, ctx.Err())
			}
		}
	}

	if socketPath != "" {
		if err := os.Remove(socketPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, fmt.Errorf("remove debug socket %q: %w", socketPath, err))
		}
	}

	return errors.Join(errs...)
}

// RegisterHandler registers http handler for unix/http debug server
func (s *Server) RegisterHandler(method, pattern string, handler func(request *http.Request) (interface{}, error)) {
	if method == "" {
		return
	}
	if pattern == "" {
		return
	}
	if handler == nil {
		return
	}

	switch method {
	case http.MethodGet:
		s.Router.Get(pattern, func(writer http.ResponseWriter, request *http.Request) {
			handleFormattedOutput(writer, request, handler)
		})

	case http.MethodPost:
		s.Router.Post(pattern, func(writer http.ResponseWriter, request *http.Request) {
			handleFormattedOutput(writer, request, handler)
		})
	}
}

func handleFormattedOutput(writer http.ResponseWriter, request *http.Request, handler func(request *http.Request) (interface{}, error)) {
	out, err := handler(request)
	if err != nil {
		switch err.(type) {
		case *BadRequestError:
			http.Error(writer, err.Error(), http.StatusBadRequest)
		case *NotFoundError:
			http.Error(writer, err.Error(), http.StatusNotFound)
		default:
			http.Error(writer, err.Error(), http.StatusInternalServerError)
		}

		return
	}
	if out == nil {
		writer.WriteHeader(http.StatusOK)
		return
	}

	// Trying to get format from chi
	format := chi.URLParam(request, "format")
	if format == "" { // If failed, trying to parse uri
		uri := request.URL.Path
		uriFragments := strings.Split(uri, "/")
		uriLastFragment := uriFragments[len(uriFragments)-1] // string after last "/" to ignore garbage
		format = filepath.Ext(uriLastFragment)               // Extracts extension of path (like .yaml), may return empty string
		format = strings.TrimPrefix(format, ".")
	}

	structuredLogger.GetLogEntry(request).Debug("used format", slog.String(pkg.LogKeyFormat, format))

	switch format {
	case "text":
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	case "json":
		writer.Header().Set("Content-Type", "application/json")
	case "yaml":
		writer.Header().Set("Content-Type", "application/yaml")
	// support for old behavior. If the extension is not indicated, we use text by default
	case "":
		format = "text"
		writer.Header().Set("Content-Type", "text/plain; charset=utf-8")
	}
	writer.WriteHeader(http.StatusOK)

	err = transformUsingFormat(writer, out, format)
	if err != nil {
		http.Error(writer, fmt.Sprintf("Error '%s' transform: %s", format, err), http.StatusInternalServerError)
	}
}

func transformUsingFormat(w io.Writer, val interface{}, format string) error {
	var err error

	switch format {
	case "yaml":
		enc := yaml.NewEncoder(w)
		enc.SetIndent(2)
		err = enc.Encode(val)
	case "text":
		switch v := val.(type) {
		case string:
			_, err = w.Write([]byte(v))
		case fmt.Stringer:
			_, err = w.Write([]byte(v.String()))
		case []byte:
			_, err = w.Write(v)
		default:
			err = json.NewEncoder(w).Encode(val)
		}
		if err == nil {
			break
		}
		fallthrough
	case "json":
		fallthrough
	default:
		err = json.NewEncoder(w).Encode(val)
	}

	return err
}

func FormatFromRequest(request *http.Request) string {
	format := chi.URLParam(request, "format")
	if format == "" {
		format = "text"
	}
	return format
}

type BadRequestError struct {
	Msg string
}

func (be *BadRequestError) Error() string {
	return be.Msg
}

type NotFoundError struct {
	Msg string
}

func (nf *NotFoundError) Error() string {
	return nf.Msg
}
