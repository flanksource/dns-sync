package sync

import (
	"context"
	"encoding/json"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/pkg/errors"
)

// health reports whether the sync loop is running. A failed sync does not make it
// unhealthy: restarting dns-sync would not fix a conflict or an unreachable provider.
type health struct {
	mu          sync.Mutex
	lastSync    time.Time
	failedZones []string
	staleAfter  time.Duration
}

func (h *health) record(failedZones []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lastSync = time.Now()
	h.failedZones = failedZones
}

func (h *health) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	status, code := "ok", http.StatusOK
	if time.Since(h.lastSync) > h.staleAfter {
		status, code = "stalled", http.StatusServiceUnavailable
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(map[string]any{
		"status": status, "last_sync": h.lastSync, "failed_zones": append([]string{}, h.failedZones...),
	}); err != nil {
		log.Printf("Failed to write health response: %v", err)
	}
}

// serve listens on address until ctx is done.
func (h *health) serve(ctx context.Context, address string) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", address)
	if err != nil {
		return errors.Wrap(err, "failed to serve /health")
	}
	mux := http.NewServeMux()
	mux.Handle("/health", h)
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		_ = server.Close()
	}()
	go func() {
		if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			log.Printf("Health server stopped: %v", err)
		}
	}()
	return nil
}
