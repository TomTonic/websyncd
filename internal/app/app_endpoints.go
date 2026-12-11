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
	name string // the configuring variable, e.g. "WEBHOOK_ADDR"
	// listening describes the endpoint once it serves, e.g. "Health probes
	// listening on %s: ..."; %s is the bound address.
	listening string
	ln        net.Listener
	srv       *http.Server
}

// bindEndpoint binds addr and prepares a server for h; nothing is served
// until serve is called.
func bindEndpoint(name, listening, addr string, h http.Handler) (*endpoint, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("%s: cannot listen on %s: %w", name, addr, err)
	}
	return &endpoint{
		name:      name,
		listening: listening,
		ln:        ln,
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
// The webhook logs each received request to debug.
func bindEndpoints(cfg *config.Config, trigger func(string), health *healthState, debug *log.Logger) ([]*endpoint, error) {
	type spec struct {
		name, listening, addr string
		handler               http.Handler
	}
	specs := []spec{
		{"WEBHOOK_ADDR", "Webhook listening on %s: POST / requests a check.", cfg.WebhookAddr, webhookHandler(trigger, debug)},
		{"HEARTBEAT_ADDR", "Health probes listening on %s: GET /healthz (liveness), GET /readyz (readiness).", cfg.HeartbeatAddr, heartbeatHandler(health)},
	}
	var bound []*endpoint
	for _, sp := range specs {
		if sp.addr == "" {
			continue
		}
		ep, err := bindEndpoint(sp.name, sp.listening, sp.addr, sp.handler)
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
	logger.Printf(e.listening, e.ln.Addr())
	if err := e.srv.Serve(e.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		logger.Printf("Server for %s stopped with an error: %v.", e.name, err)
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
