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
		read, header, idle, wantHeader, wantIdle time.Duration
	}{
		{name: "debug TLS", wantHeader: 10 * time.Second, wantIdle: 2 * time.Minute},
		{name: "API TLS", read: 90 * time.Second, wantHeader: 10 * time.Second, wantIdle: 90 * time.Second},
		{name: "short read timeout", read: time.Second, wantHeader: time.Second, wantIdle: time.Second},
		{name: "explicit timeouts", header: -1, idle: 5 * time.Minute, wantHeader: -1, wantIdle: 5 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := &http.Server{ReadTimeout: tc.read, ReadHeaderTimeout: tc.header, IdleTimeout: tc.idle}
			protection := &Protection{tlsConfig: &tls.Config{}}
			if err := protection.ConfigureTLS(srv); err != nil {
				t.Fatal(err)
			}
			if srv.ReadHeaderTimeout != tc.wantHeader || srv.IdleTimeout != tc.wantIdle {
				t.Errorf("header/idle timeouts = %v/%v, want %v/%v", srv.ReadHeaderTimeout, srv.IdleTimeout, tc.wantHeader, tc.wantIdle)
			}
		})
	}
}
