package main

import (
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthAddr(t *testing.T) {
	for listen, want := range map[string]string{
		":8420":             "127.0.0.1:8420",
		"0.0.0.0:8420":      "127.0.0.1:8420",
		"[::]:8420":         "127.0.0.1:8420",
		"127.0.0.1:9000":    "127.0.0.1:9000",
		"192.168.1.10:8420": "192.168.1.10:8420",
		"[fd00::10]:8420":   "[fd00::10]:8420",
		"localhost:8420":    "localhost:8420",
	} {
		if got, err := healthAddr(listen); err != nil || got != want {
			t.Errorf("%s: %q %v, want %q", listen, got, err, want)
		}
	}
	if _, err := healthAddr("8420"); err == nil {
		t.Error("an address without a port passed")
	}
}

// A server bound to one address doesn't answer on 127.0.0.1. The check has
// to ask where it listens, or the container never turns healthy and every
// self-update rolls back.
func TestHealthcheckAsksTheBoundAddress(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.2:0")
	if err != nil {
		t.Skip("no second loopback address here:", err)
	}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
		}
	}))
	srv.Listener.Close()
	srv.Listener = l
	srv.Start()
	defer srv.Close()
	t.Setenv("FLEETLING_TLS", "off")
	t.Setenv("FLEETLING_ADDR", l.Addr().String())
	if healthcheck() != 0 {
		t.Error("healthcheck failed against a running server")
	}
}
