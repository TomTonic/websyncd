package app

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"github.com/TomTonic/websyncd/internal/config"
)

// endpoint is an HTTP server whose listener is bound synchronously at
// startup, so that bind errors abort the daemon instead of being logged from
// a goroutine while the daemon keeps running without the endpoint.
type endpoint struct {
	name string
	ln   net.Listener
	srv  *http.Server
}

// bindEndpoint binds addr and prepares a server for h; nothing is served
// until serve is called.
func bindEndpoint(name, addr string, h http.Handler) (*endpoint, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot listen on %s: %w", name, addr, err)
	}
	return &endpoint{
		name: name,
		ln:   ln,
		srv: &http.Server{
			Handler:           h,
			ReadHeaderTimeout: 5 * time.Second,
			ReadTimeout:       10 * time.Second,
			WriteTimeout:      5 * time.Second,
		},
	}, nil
}

// bindEndpoints binds the webhook and heartbeat endpoints that cfg enables.
// If one fails, the ones already bound are closed again.
func bindEndpoints(cfg *config.Config, trigger func(string), health *healthState, logger *log.Logger) ([]*endpoint, error) {
	type spec struct {
		name, addr string
		handler    http.Handler
	}
	specs := []spec{
		{"webhook server", cfg.WebhookAddr, webhookHandler(trigger, logger)},
		{"heartbeat endpoint", cfg.HeartbeatAddr, heartbeatHandler(health)},
	}
	var bound []*endpoint
	for _, sp := range specs {
		if sp.addr == "" {
			continue
		}
		ep, err := bindEndpoint(sp.name, sp.addr, sp.handler)
		if err != nil {
			for _, b := range bound {
				_ = b.ln.Close()
			}
			return nil, err
		}
		bound = append(bound, ep)
	}
	return bound, nil
}

// serve serves on the bound listener until ctx is cancelled, then shuts the
// server down gracefully.
func (e *endpoint) serve(ctx context.Context, logger *log.Logger) {
	go func() { //nolint:gosec // G118: shutdown timeout must be independent of the cancelled parent context
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_ = e.srv.Shutdown(shutdownCtx)
	}()
	logger.Printf("%s listening on %s", e.name, e.ln.Addr())
	if err := e.srv.Serve(e.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Printf("%s error: %v", e.name, err)
	}
}

// webhookHandler accepts POST / and queues a "webhook" sync trigger.
func webhookHandler(trigger func(string), logger *log.Logger) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		logger.Printf("webhook trigger received from %s", r.RemoteAddr)
		trigger("webhook")
		w.WriteHeader(http.StatusAccepted)
	})
	return mux
}
