package api

import (
	"crypto/tls"
	"net/http"
	"testing"
	"time"
)

func TestListenerTimeouts(t *testing.T) {
	for _, tc := range []struct {
		name                                     string
		tls                                      bool
		read, header, idle, wantHeader, wantIdle time.Duration
	}{
		{name: "debug TLS", tls: true, wantHeader: 10 * time.Second, wantIdle: 2 * time.Minute},
		{name: "API TLS", tls: true, read: 90 * time.Second, wantHeader: 10 * time.Second, wantIdle: 90 * time.Second},
		{name: "short read timeout", tls: true, read: time.Second, wantHeader: time.Second, wantIdle: time.Second},
		{name: "explicit timeouts", tls: true, header: -1, idle: 5 * time.Minute, wantHeader: -1, wantIdle: 5 * time.Minute},
		{name: "plain HTTP", read: 90 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &http.Server{ReadTimeout: tc.read, ReadHeaderTimeout: tc.header, IdleTimeout: tc.idle}
			var listeners *TCPListeners
			if tc.tls {
				listeners = &TCPListeners{tlsConfig: &tls.Config{}}
			}
			// A stopped server returns immediately without binding a port.
			if err := srv.Close(); err != nil {
				t.Fatal(err)
			}
			if err := listeners.ListenAndServe(srv); err != http.ErrServerClosed {
				t.Fatal(err)
			}
			if srv.ReadHeaderTimeout != tc.wantHeader || srv.IdleTimeout != tc.wantIdle {
				t.Errorf("header/idle timeouts = %v/%v, want %v/%v", srv.ReadHeaderTimeout, srv.IdleTimeout, tc.wantHeader, tc.wantIdle)
			}
		})
	}
}
