// Package server exposes Nereus's HTTP surface: health checks now, the
// operator web UI in later tasks.
package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// shutdownTimeout bounds graceful shutdown: in-flight requests get this long
// to finish before the process gives up on them.
const shutdownTimeout = 10 * time.Second

// NewMux builds the route table.
func NewMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	return mux
}

// handleHealthz reports liveness: 200 ok means the process is up and serving.
func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, "ok\n")
}

// Run listens on addr and serves until ctx is done, then shuts down
// gracefully. A failed listen or shutdown returns a readable error.
func Run(ctx context.Context, addr string, handler http.Handler) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	slog.Info("listening", "addr", ln.Addr().String())
	return serve(ctx, ln, handler)
}

// serve runs the HTTP server on an already-bound listener until ctx is done.
func serve(ctx context.Context, ln net.Listener, handler http.Handler) error {
	srv := &http.Server{
		Handler: handler,
		// No WriteTimeout on purpose: SSE streams (design D5) are
		// long-lived responses; the read side stays bounded.
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("serve: %w", err)
			return
		}
		errCh <- nil
	}()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		slog.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			// Shutdown gave up on in-flight connections; close the rest so
			// no socket outlives the process.
			_ = srv.Close()
			return fmt.Errorf("shutdown: %w", err)
		}
		return <-errCh
	}
}
