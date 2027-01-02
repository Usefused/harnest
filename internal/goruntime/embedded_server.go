// Owns the optional HTTP listener and direct turn streams for embedded agents.
package goruntime

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"time"

	"harnest.dev/harnest/internal/goruntime/contract"
	"harnest.dev/harnest/internal/goruntime/httpserver"
)

// ListenOptions requires explicit opt-in to expose an embedded app beyond loopback.
type ListenOptions struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	AllowRemote bool   `json:"allow_remote"`
}

type embeddedListener struct {
	mu     sync.Mutex
	server *http.Server
	closed bool
}

// available verifies single ownership while the listener lock is held.
func (l *embeddedListener) available(h http.Handler) bool {
	return !l.closed && l.server == nil && h != nil
}

// Serve mounts the runtime's own handler until Close, honoring the application's TLS policy.
func (w *WiredRuntime) Serve(opts ListenOptions, handler http.Handler) (string, error) {
	l := &w.listener
	l.mu.Lock()
	defer l.mu.Unlock()
	// A single listener owns this runtime's routes and shutdown sequence.
	if !l.available(handler) {
		return "", fmt.Errorf("embedded listener unavailable or already started")
	}
	// A literal address avoids relying on DNS for loopback enforcement.
	if opts.Host == "" {
		opts.Host = "127.0.0.1"
	}
	// Normalize the conventional loopback hostname without DNS resolution.
	if opts.Host == "localhost" {
		opts.Host = "127.0.0.1"
	}
	// Implicit binds must never expose the host to a non-local peer.
	if !opts.AllowRemote && !net.ParseIP(opts.Host).IsLoopback() {
		return "", fmt.Errorf("non-loopback host requires allow_remote")
	}
	cfg, err := httpserver.BuildTLSConfig(w.Document.Runtime.Server.TLS)
	// Invalid TLS settings cannot silently fall back to plaintext.
	if err != nil {
		return "", err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(opts.Host, strconv.Itoa(opts.Port)))
	// Report address conflicts synchronously to the embedding host.
	if err != nil {
		return "", err
	}
	scheme := "http"
	if cfg != nil {
		scheme = "https"
		ln = tls.NewListener(ln, cfg)
	}
	l.server = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 90 * time.Second}
	go l.server.Serve(ln)
	return scheme + "://" + ln.Addr().String(), nil
}

// close drains requests before the callbacks and stores they use are torn down.
func (l *embeddedListener) close() error {
	l.mu.Lock()
	l.closed = true
	srv := l.server
	l.mu.Unlock()
	// Direct-only runtimes never open a socket.
	if srv == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Bound the shutdown time for open streams.
	if err := srv.Shutdown(ctx); err != nil {
		return srv.Close()
	}
	return nil
}

// WithTurnEvents attaches the UI event stream to a direct run or continuation.
func WithTurnEvents(ctx context.Context, emit contract.EmitFunc) context.Context {
	// Keep any host-installed sink when streaming is disabled.
	if emit == nil {
		return ctx
	}
	return WithUIEventSink(ctx, func(_ context.Context, data map[string]any) error {
		emit(contract.StreamEvent{Type: "ui.event", Data: data})
		return nil
	})
}
