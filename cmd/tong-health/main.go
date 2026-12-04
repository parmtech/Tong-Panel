// tong-health is an experimental, local-only liveness prototype.
// It serves no API or UI routes and performs no host or data-store operations.
package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/parmtech/tong-panel/internal/health"
)

const healthListenAddress = "127.0.0.1:8091"

const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 10 * time.Second
	idleTimeout       = 30 * time.Second
	shutdownTimeout   = 5 * time.Second
	serveJoinTimeout  = time.Second
)

var (
	errHealthConfiguration = errors.New("invalid health prototype configuration")
	errHealthListener      = errors.New("health prototype listener unavailable")
	errHealthServe         = errors.New("health prototype server failed")
	errHealthShutdown      = errors.New("health prototype shutdown failed")
)

type listenFunc func(network, address string) (net.Listener, error)

func main() {
	logger := log.New(os.Stderr, "tong-health: ", log.LstdFlags)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, net.Listen, logger); err != nil {
		// run returns fixed, generic errors; never print an underlying OS error.
		logger.Print(err)
		os.Exit(1)
	}
}

func newHealthServer() *http.Server {
	return &http.Server{
		Handler:           health.Handler(),
		ReadHeaderTimeout: readHeaderTimeout,
		ReadTimeout:       readTimeout,
		WriteTimeout:      writeTimeout,
		IdleTimeout:       idleTimeout,
	}
}

func run(ctx context.Context, listen listenFunc, logger *log.Logger) error {
	if ctx == nil || listen == nil {
		return errHealthConfiguration
	}
	if ctx.Err() != nil {
		return nil
	}
	if !isFixedIPv4LoopbackAddress(healthListenAddress) {
		return errHealthConfiguration
	}

	listener, err := listen("tcp4", healthListenAddress)
	if err != nil || listener == nil {
		if listener != nil {
			_ = listener.Close()
		}
		return errHealthListener
	}
	if !isIPv4Loopback(listener.Addr()) {
		_ = listener.Close()
		return errHealthListener
	}

	server := newHealthServer()
	if logger != nil {
		logger.Print("experimental local health-only prototype listening on IPv4 loopback")
	}

	serveDone := make(chan error, 1)
	go func() { serveDone <- server.Serve(listener) }()

	var result error
	serveReceived := false
	select {
	case <-ctx.Done():
	case serveErr := <-serveDone:
		serveReceived = true
		if ctx.Err() == nil && !errors.Is(serveErr, http.ErrServerClosed) {
			result = errHealthServe
		}
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), shutdownTimeout)
	shutdownErr := server.Shutdown(shutdownCtx)
	cancelShutdown()
	if shutdownErr != nil {
		_ = server.Close()
		result = errHealthShutdown
	}

	if !serveReceived {
		select {
		case serveErr := <-serveDone:
			if ctx.Err() == nil && !errors.Is(serveErr, http.ErrServerClosed) && result == nil {
				result = errHealthServe
			}
		case <-time.After(serveJoinTimeout):
			_ = server.Close()
			result = errHealthShutdown
		}
	}
	return result
}

func isIPv4Loopback(address net.Addr) bool {
	tcpAddress, ok := address.(*net.TCPAddr)
	if !ok {
		return false
	}
	parsed, ok := netip.AddrFromSlice(tcpAddress.IP)
	return ok && parsed.Is4() && parsed.IsLoopback()
}

func isFixedIPv4LoopbackAddress(address string) bool {
	parsed, err := netip.ParseAddrPort(address)
	return err == nil && parsed.Addr().Is4() && parsed.Addr().IsLoopback() && parsed.Port() != 0
}
