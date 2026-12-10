// Copyright 2025 Flant JSC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package shell_operator

import (
	"context"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	auth "github.com/deckhouse/deckhouse/pkg/kube-rbac-auth"
	"github.com/deckhouse/deckhouse/pkg/log"
	metricsstorage "github.com/deckhouse/deckhouse/pkg/metrics-storage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/goleak"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/flant/shell-operator/pkg/api"
)

// pickFreePort returns an OS-assigned free TCP port as a string. The listener
// is closed before the port is returned, so a brief race with another process
// is possible — acceptable for in-process restart tests.
func pickFreePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer l.Close()
	_, portStr, err := net.SplitHostPort(l.Addr().String())
	require.NoError(t, err)
	if _, err := strconv.Atoi(portStr); err != nil {
		t.Fatalf("unexpected port %q: %v", portStr, err)
	}
	return portStr
}

// buildMinimalOperator builds a ShellOperator with just the APIServer wired up.
// All other components (HookManager, ManagerEventsHandler, KubeEventsManager,
// ScheduleManager, webhook managers, debug server) stay nil so we can exercise
// the lifecycle without a real Kubernetes cluster.
func buildMinimalOperator(t *testing.T, addr, port string) *ShellOperator {
	t.Helper()
	op := NewBareShellOperator(context.Background(), WithLogger(log.NewNop()))
	op.SetupAPIServer(addr, port)
	op.APIServer.RegisterRoute(http.MethodGet, "/healthz",
		func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	return op
}

// waitForServer polls /healthz until the server answers or the deadline elapses.
func waitForServer(t *testing.T, port string, deadline time.Duration) {
	t.Helper()
	client := &http.Client{Timeout: 200 * time.Millisecond}
	url := fmt.Sprintf("http://127.0.0.1:%s/healthz", port)
	end := time.Now().Add(deadline)
	for time.Now().Before(end) {
		resp, err := client.Get(url)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("server on port %s never became ready", port)
}

// TestShutdownStopsAllGoroutines verifies that Start spawns a known set of
// goroutines and Shutdown reliably joins them all. We snapshot goroutines
// before Start and ask goleak to verify the same baseline after Shutdown.
func TestShutdownStopsAllGoroutines(t *testing.T) {
	defer goleak.VerifyNone(t,
		// metric storage registers a prometheus collector that may keep an
		// internal goroutine alive between tests; ignore the well-known
		// background routines that are not owned by ShellOperator.
		goleak.IgnoreTopFunction("k8s.io/klog/v2.(*loggingT).flushDaemon"),
	)

	op := buildMinimalOperator(t, "127.0.0.1", pickFreePort(t))

	require.NoError(t, op.Start(context.Background()))
	waitForServer(t, op.APIServer.port, 2*time.Second)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, op.Shutdown(ctx))
}

// TestRestartInSameProcess starts op1, shuts it down, and then starts op2 on
// the same port. The second Start must succeed — proof that the first
// instance released its listener cleanly.
func TestRestartInSameProcess(t *testing.T) {
	port := pickFreePort(t)

	op1 := buildMinimalOperator(t, "127.0.0.1", port)
	require.NoError(t, op1.Start(context.Background()))
	waitForServer(t, port, 2*time.Second)

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, op1.Shutdown(shutdownCtx))

	op2 := buildMinimalOperator(t, "127.0.0.1", port)
	require.NoError(t, op2.Start(context.Background()))
	waitForServer(t, port, 2*time.Second)

	shutdownCtx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	require.NoError(t, op2.Shutdown(shutdownCtx2))
}

// TestShutdownIdempotent verifies that calling Shutdown twice is safe and
// the second call is a no-op that returns the original error (nil here).
func TestShutdownIdempotent(t *testing.T) {
	op := buildMinimalOperator(t, "127.0.0.1", pickFreePort(t))
	require.NoError(t, op.Start(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, op.Shutdown(ctx))

	// Second call: shutdownOnce should suppress all the underlying work and
	// just return the cached error.
	require.NoError(t, op.Shutdown(ctx))

	// And once shutdownOnce has fired, a third call from another goroutine
	// must also be safe.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = op.Shutdown(ctx)
		}()
	}
	wg.Wait()
}

// blockingShutdowner pretends to be a debug server whose Shutdown never
// returns. It lets us prove that ShellOperator.Shutdown honors ctx deadlines
// instead of blocking forever on a misbehaving dependency.
type blockingShutdowner struct{}

func (blockingShutdowner) Shutdown(ctx context.Context) error {
	<-ctx.Done()
	return ctx.Err()
}

// TestShutdownHonorsContextDeadline plugs in a DebugServer that blocks on
// ctx.Done and asserts that Shutdown still returns within the deadline,
// reporting the wrapped timeout error.
func TestShutdownHonorsContextDeadline(t *testing.T) {
	op := buildMinimalOperator(t, "127.0.0.1", pickFreePort(t))
	op.DebugServer = blockingShutdowner{}

	require.NoError(t, op.Start(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := op.Shutdown(ctx)
	elapsed := time.Since(start)

	require.Error(t, err, "expected a timeout error")
	assert.Contains(t, strings.ToLower(err.Error()), "debug server")
	// We don't pin the bound tight because CI machines vary, but the call
	// must not block for an order of magnitude beyond the deadline.
	assert.Less(t, elapsed, 2*time.Second, "shutdown took too long: %s", elapsed)
}

// TestStartIsIdempotent ensures Start can be called multiple times without
// double-binding the listener or spawning extra goroutines. The first call
// wins; subsequent calls return the cached error (nil here).
func TestStartIsIdempotent(t *testing.T) {
	op := buildMinimalOperator(t, "127.0.0.1", pickFreePort(t))
	require.NoError(t, op.Start(context.Background()))
	require.NoError(t, op.Start(context.Background()))
	require.NoError(t, op.Start(context.Background()))

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	require.NoError(t, op.Shutdown(ctx))
}

// rbacClient authenticates a token that names an access and grants it the resource of that access.
func rbacClient(resources map[api.Access]auth.ResourceAttributes) *fake.Clientset {
	client := fake.NewClientset()
	client.PrependReactor("create", "tokenreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authenticationv1.TokenReview).DeepCopy()
		_, known := resources[api.Access(review.Spec.Token)]
		review.Status.Authenticated = known
		review.Status.User.Username = review.Spec.Token

		return true, review, nil
	})
	client.PrependReactor("create", "subjectaccessreviews", func(action k8stesting.Action) (bool, runtime.Object, error) {
		review := action.(k8stesting.CreateAction).GetObject().(*authorizationv1.SubjectAccessReview).DeepCopy()
		granted := resources[api.Access(review.Spec.User)]
		review.Status.Allowed = review.Spec.ResourceAttributes.Subresource == granted.Subresource

		return true, review, nil
	})

	return client
}

func TestProtectedTCPListeners(t *testing.T) {
	// The fixture lends its certificate to the listeners and its trust to the client.
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	// Unix socket paths have a platform-specific length limit.
	dir, err := os.MkdirTemp("/tmp", "so-")
	require.NoError(t, err)
	defer os.RemoveAll(dir)

	certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
	cert := fixture.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600))
	require.NoError(t, os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key}), 0o600))

	resources := map[api.Access]auth.ResourceAttributes{
		api.AccessDebug:   {Namespace: "operator", Resource: "deployments", Subresource: "debug"},
		api.AccessMetrics: {Namespace: "operator", Resource: "deployments", Subresource: "metrics"},
	}
	protection, err := api.NewProtection(
		api.ProtectionConfig{
			CertFile: certFile,
			KeyFile:  keyFile,
			Debug:    resources[api.AccessDebug],
			Metrics:  resources[api.AccessMetrics],
		},
		rbacClient(resources),
		metricsstorage.NewMetricStorage(metricsstorage.WithNewRegistry()),
		log.NewNop(),
	)
	require.NoError(t, err)

	socket := filepath.Join(dir, "debug.sock")
	debugAddr := net.JoinHostPort("127.0.0.1", pickFreePort(t))
	dbg, err := RunProtectedDebugServer(socket, debugAddr, log.NewNop(), protection)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, dbg.Shutdown(context.Background())) })

	ok := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }
	apiAddr := net.JoinHostPort("127.0.0.1", pickFreePort(t))
	_, apiPort, err := net.SplitHostPort(apiAddr)
	require.NoError(t, err)
	op := NewBareShellOperator(t.Context(), WithLogger(log.NewNop()))
	require.NoError(t, op.SetupProtectedAPIServer("127.0.0.1", apiPort, protection))
	apiServer := op.APIServer
	apiServer.RegisterRoute(http.MethodGet, "/healthz", ok)
	apiServer.Router.With(protection.Require(api.AccessDebug)).Get("/status/converge", ok)
	apiServer.Start(t.Context())
	t.Cleanup(func() { assert.NoError(t, apiServer.Shutdown(context.Background())) })

	client := fixture.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// The bearer token of a request names the access that its caller holds.
	get := func(scheme, address, access string) *http.Response {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, scheme+"://"+address, nil)
		require.NoError(t, err)
		if access != "" {
			req.Header.Set("Authorization", "Bearer "+access)
		}
		resp, err := client.Do(req)
		require.NoError(t, err)
		// A drained connection is reused, so no unused connection delays the shutdown.
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		return resp
	}
	for _, address := range []string{debugAddr, apiAddr} {
		require.Eventually(t, func() bool {
			conn, err := net.Dial("tcp", address)
			if err != nil {
				return false
			}
			return conn.Close() == nil
		}, 3*time.Second, 10*time.Millisecond)
		assert.Equal(t, http.StatusBadRequest, get("http", address+"/", "").StatusCode, "plain HTTP on a TLS listener")
	}

	for _, route := range []struct {
		address string
		// access is empty for a route that is open to any caller.
		access api.Access
		status int
	}{
		{address: apiAddr + "/healthz", status: http.StatusOK},
		{address: apiAddr + "/metrics", access: api.AccessMetrics, status: http.StatusOK},
		{address: apiAddr + "/metrics/hooks", access: api.AccessMetrics, status: http.StatusOK},
		{address: apiAddr + "/discovery", access: api.AccessDebug, status: http.StatusOK},
		{address: apiAddr + "/status/converge", access: api.AccessDebug, status: http.StatusOK},
		{address: apiAddr + "/debug", access: api.AccessDebug, status: http.StatusMovedPermanently},
		{address: apiAddr + "/debug/", access: api.AccessDebug, status: http.StatusMovedPermanently},
		{address: apiAddr + "/debug/vars", access: api.AccessDebug, status: http.StatusOK},
		{address: apiAddr + "/debug/pprof/", access: api.AccessDebug, status: http.StatusOK},
		{address: apiAddr + "/debug/pprof?debug=1", access: api.AccessDebug, status: http.StatusMovedPermanently},
		{address: debugAddr + "/", access: api.AccessDebug, status: http.StatusOK},
	} {
		for _, access := range []api.Access{"", api.AccessDebug, api.AccessMetrics} {
			want := http.StatusForbidden
			switch {
			case route.access == "" || route.access == access:
				want = route.status
			case access == "":
				want = http.StatusUnauthorized
			}
			assert.Equalf(t, want, get("https", route.address, string(access)).StatusCode, "GET %s with access %q", route.address, access)
		}
	}
	redirect := get("https", apiAddr+"/debug/pprof?debug=1", string(api.AccessDebug))
	assert.Equal(t, "pprof/?debug=1", redirect.Header.Get("Location"))

	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	defer transport.CloseIdleConnections()
	resp, err := (&http.Client{Transport: transport}).Get("http://unix/")
	require.NoError(t, err)
	resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode, "the Unix socket is not protected")

	require.NoError(t, apiServer.Shutdown(t.Context()))
	require.NoError(t, dbg.Shutdown(t.Context()))
	require.NoFileExists(t, socket)
	for _, addr := range []string{debugAddr, apiAddr} {
		listener, err := net.Listen("tcp", addr)
		require.NoError(t, err)
		require.NoError(t, listener.Close())
	}
}

func TestProtectedSetupRequiresProtection(t *testing.T) {
	op := NewBareShellOperator(t.Context(), WithLogger(log.NewNop()))
	op.SetupAPIServer("127.0.0.1", "0")
	plain := op.APIServer
	for _, protection := range []*api.Protection{nil, {}} {
		require.Error(t, op.SetupProtectedAPIServer("127.0.0.1", "0", protection))
		require.Same(t, plain, op.APIServer)

		socket := filepath.Join(t.TempDir(), "debug.sock")
		_, err := RunProtectedDebugServer(socket, "127.0.0.1:0", log.NewNop(), protection)
		require.ErrorContains(t, err, "TLS and RBAC")
		require.NoFileExists(t, socket)
	}
}

func TestPlainAPIAllowsProtectedRoutes(t *testing.T) {
	port := pickFreePort(t)
	op := buildMinimalOperator(t, "127.0.0.1", port)
	op.APIServer.RegisterRoute(http.MethodGet, "/metrics/hooks", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	op.APIServer.Start(t.Context())
	t.Cleanup(func() { assert.NoError(t, op.APIServer.Shutdown(context.Background())) })
	waitForServer(t, port, 2*time.Second)
	base := "http://127.0.0.1:" + port
	for path, status := range map[string]int{"/metrics": http.StatusOK, "/metrics/hooks": http.StatusNoContent} {
		resp, err := http.Get(base + path)
		require.NoError(t, err)
		resp.Body.Close()
		require.Equal(t, status, resp.StatusCode)
	}
	resp, err := http.Get(base + "/discovery")
	require.NoError(t, err)
	defer resp.Body.Close()
	listing, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Contains(t, string(listing), "GET /healthz\n")
	require.Equal(t, 1, strings.Count(string(listing), "GET /metrics/hooks\n"))
}
