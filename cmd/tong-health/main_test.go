package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestHealthListenAddressIsFixedLoopbackAndDistinctFromTongd(t *testing.T) {
	address, err := netip.ParseAddrPort(healthListenAddress)
	if err != nil || !address.Addr().Is4() || !address.Addr().IsLoopback() || address.Port() == 0 {
		t.Fatalf("health listen address %q is not a fixed IPv4 loopback address", healthListenAddress)
	}
	if healthListenAddress == "127.0.0.1:8090" {
		t.Fatal("health prototype must use a port distinct from tongd")
	}
}

func TestHealthPrototypeLoopbackOnlyRoutesAndShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	listenerReady := make(chan net.Listener, 1)
	requestedNetwork := ""
	requestedAddress := ""
	listen := func(network, address string) (net.Listener, error) {
		requestedNetwork, requestedAddress = network, address
		listener, err := net.Listen("tcp4", "127.0.0.1:0")
		if err == nil {
			listenerReady <- listener
		}
		return listener, err
	}

	done := make(chan error, 1)
	go func() { done <- run(ctx, listen, log.New(io.Discard, "", 0)) }()

	var listener net.Listener
	select {
	case listener = <-listenerReady:
	case <-time.After(3 * time.Second):
		t.Fatal("health prototype did not request a listener")
	}
	t.Cleanup(func() { _ = listener.Close() })
	if requestedNetwork != "tcp4" || requestedAddress != healthListenAddress {
		t.Fatalf("listener request = (%q, %q), want (tcp4, %q)", requestedNetwork, requestedAddress, healthListenAddress)
	}
	if !isIPv4Loopback(listener.Addr()) {
		t.Fatalf("test listener is not IPv4 loopback: %v", listener.Addr())
	}

	client := &http.Client{Timeout: time.Second}
	baseURL := "http://" + listener.Addr().String()
	var response *http.Response
	var err error
	deadline := time.Now().Add(3 * time.Second)
	for {
		response, err = client.Get(baseURL + "/healthz")
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("health prototype did not start serving: %v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	if got := response.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q", got)
	}
	var body map[string]string
	if err := json.NewDecoder(response.Body).Decode(&body); err != nil {
		response.Body.Close()
		t.Fatal(err)
	}
	response.Body.Close()
	if len(body) != 1 || body["status"] != "ok" {
		t.Fatalf("health body = %#v, want only status=ok", body)
	}

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead} {
		req, err := http.NewRequest(method, baseURL+"/healthz", nil)
		if err != nil {
			t.Fatal(err)
		}
		got, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if got.StatusCode != http.StatusMethodNotAllowed || got.Header.Get("Allow") != "GET" {
			got.Body.Close()
			t.Fatalf("%s /healthz = (%d, Allow %q), want (405, GET)", method, got.StatusCode, got.Header.Get("Allow"))
		}
		got.Body.Close()
	}

	for _, path := range []string{"/", "/healthz/", "/api/", "/api/v1/version", "/api/v1/sites", "/metrics", "/debug/pprof/", "/host-canary/user-canary/path-canary/token-canary/database-canary"} {
		got, err := client.Get(baseURL + path)
		if err != nil {
			t.Fatal(err)
		}
		if got.StatusCode != http.StatusNotFound {
			got.Body.Close()
			t.Fatalf("GET %s = %d, want 404", path, got.StatusCode)
		}
		responseBody, readErr := io.ReadAll(got.Body)
		got.Body.Close()
		if readErr != nil {
			t.Fatal(readErr)
		}
		for _, value := range []string{"host-canary", "user-canary", "path-canary", "token-canary", "database-canary"} {
			if strings.Contains(string(responseBody), value) {
				t.Fatalf("GET %s error response leaked %q", path, value)
			}
		}
	}
	client.CloseIdleConnections()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("graceful shutdown returned: %v", err)
		}
	case <-time.After(shutdownTimeout + serveJoinTimeout + time.Second):
		t.Fatal("health prototype shutdown exceeded its bound")
	}
	connection, err := net.DialTimeout("tcp4", listener.Addr().String(), 100*time.Millisecond)
	if err == nil {
		connection.Close()
		t.Fatal("health prototype accepted a connection after shutdown")
	}
}

func TestRunRejectsNonLoopbackListener(t *testing.T) {
	listener := &fakeListener{address: &net.TCPAddr{IP: net.IPv4zero, Port: 8091}}
	err := run(context.Background(), func(network, address string) (net.Listener, error) {
		if network != "tcp4" || address != healthListenAddress {
			t.Fatalf("listener request = (%q, %q)", network, address)
		}
		return listener, nil
	}, nil)
	if err != errHealthListener {
		t.Fatalf("run error = %v, want generic listener error", err)
	}
	if !listener.closed {
		t.Fatal("non-loopback listener was not closed")
	}
}

func TestHealthServerHasBoundedTimeouts(t *testing.T) {
	server := newHealthServer()
	if server.ReadHeaderTimeout != readHeaderTimeout || server.ReadTimeout != readTimeout ||
		server.WriteTimeout != writeTimeout || server.IdleTimeout != idleTimeout {
		t.Fatalf("server timeouts = (%s, %s, %s, %s)", server.ReadHeaderTimeout, server.ReadTimeout, server.WriteTimeout, server.IdleTimeout)
	}
	if server.Handler == nil {
		t.Fatal("health-only handler is nil")
	}
}

func TestHealthServerClosesConnectionWithIncompleteHeader(t *testing.T) {
	const (
		shortReadHeaderTimeout = 200 * time.Millisecond
		connectionCloseBound   = 3 * time.Second
	)

	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if !isIPv4Loopback(listener.Addr()) {
		listener.Close()
		t.Fatalf("test listener is not IPv4 loopback: %v", listener.Addr())
	}

	server := newHealthServer()
	server.ReadHeaderTimeout = shortReadHeaderTimeout
	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(ctx); err != nil {
			_ = server.Close()
			t.Errorf("health test server shutdown failed: %v", err)
		}
		select {
		case err := <-serveDone:
			if !errors.Is(err, http.ErrServerClosed) {
				t.Errorf("health test server returned: %v", err)
			}
		case <-ctx.Done():
			t.Error("health test server did not stop within its shutdown bound")
		}
	})

	connection, err := net.DialTimeout("tcp4", listener.Addr().String(), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = connection.Close() })
	requestStartedAt := time.Now()
	if _, err := io.WriteString(connection, "GET /healthz HTTP/1.1\r\nHost: 127.0.0.1\r\nX-Incomplete:"); err != nil {
		t.Fatalf("sending incomplete request header: %v", err)
	}
	deadline := requestStartedAt.Add(connectionCloseBound)
	if err := connection.SetReadDeadline(deadline); err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, connection)
	var networkError net.Error
	if errors.As(err, &networkError) && networkError.Timeout() {
		t.Fatalf("server did not close incomplete-header connection within %s", connectionCloseBound)
	}
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, syscall.ECONNRESET) {
		t.Fatalf("reading timed-out incomplete-header connection: %v", err)
	}
	closedAfter := time.Since(requestStartedAt)
	if closedAfter < shortReadHeaderTimeout*3/4 {
		t.Fatalf("incomplete-header connection closed too early after %s", closedAfter)
	}
	if closedAfter > connectionCloseBound || time.Now().After(deadline) {
		t.Fatalf("server timed out incomplete-header connection after %s", connectionCloseBound)
	}
}

func TestStartupErrorsAreSanitized(t *testing.T) {
	const privateDetails = "host=tenant-host user=alice path=C:\\private\\db token=secret-canary database=panel"
	var logs bytes.Buffer
	err := run(context.Background(), func(string, string) (net.Listener, error) {
		return nil, errors.New(privateDetails)
	}, log.New(&logs, "", 0))
	if err != errHealthListener {
		t.Fatalf("run error = %v, want generic listener error", err)
	}
	if strings.Contains(err.Error(), privateDetails) || strings.Contains(logs.String(), privateDetails) {
		t.Fatalf("startup failure leaked private details: error=%q logs=%q", err, logs.String())
	}
	if err.Error() != "health prototype listener unavailable" {
		t.Fatalf("startup error = %q", err)
	}
}

type fakeListener struct {
	address net.Addr
	closed  bool
}

func (l *fakeListener) Accept() (net.Conn, error) { return nil, errors.New("unexpected accept") }
func (l *fakeListener) Close() error              { l.closed = true; return nil }
func (l *fakeListener) Addr() net.Addr            { return l.address }
