package httpapi

import (
	"context"
	"crypto/rand"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// One process-wide lock orders all ingress, dispatch and heartbeat records.
// A dropped record is detectable from the next sequence; a new process has a
// different instance. This stream is observation only, never scheduling state.
var catalogObservations = catalogObservation{instance: rand.Text(), started: time.Now()}

type catalogObservation struct {
	mu              sync.Mutex
	instance        string
	started         time.Time
	sequence        uint64
	activeMutations int
}

func (o *catalogObservation) record(kind string, mutationDelta int, attrs ...any) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.activeMutations += mutationDelta
	o.sequence++
	now := time.Now()
	fields := []any{"instance", o.instance, "sequence", o.sequence, "kind", kind,
		"at", now.UTC().Format(time.RFC3339Nano), "monotonicNs", now.Sub(o.started).Nanoseconds(),
		"activeMutations", o.activeMutations}
	slog.Info("catalog-observation-v1", append(fields, attrs...)...)
}

func runCatalogObservationHeartbeat(ctx context.Context) {
	ticker := time.NewTicker(30 * time.Second)
	defer ticker.Stop()
	catalogObservations.record("heartbeat", 0)
	for {
		select {
		case <-ctx.Done():
			catalogObservations.record("observer-stop", 0)
			return
		case <-ticker.C:
			catalogObservations.record("heartbeat", 0)
		}
	}
}

// The outer Routes wrapper runs before authentication, redirects and body
// decoding. Only fixed route templates and method labels enter the log; source
// ids, paths, query strings, headers and request bodies never do.
func observeCatalogSchedulingRequests(next http.Handler, mux *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
			next.ServeHTTP(w, r)
			return
		}
		_, pattern := mux.Handler(r)
		_, template, _ := strings.Cut(pattern, " ")
		if !catalogSchedulingPath(template) && pattern != "POST /api/source-catalog/{id}/refresh" {
			// Unknown routes/methods can only be rejected or redirected by mux.
			// Keep attempts within these scopes visible without logging the input.
			if !catalogSchedulingPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			template = "/api/scheduling/{unmatched}"
		}
		method := r.Method
		switch method {
		case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodConnect, http.MethodTrace:
		default:
			method = "OTHER"
		}
		catalogObservations.record("http", 1, "phase", "begin", "method", method, "path", template)
		defer catalogObservations.record("http", -1, "phase", "end", "method", method, "path", template)
		next.ServeHTTP(w, r)
	})
}

func catalogSchedulingPath(path string) bool {
	for _, root := range []string{"/api/remote-sources", "/api/file-sources", "/api/settings",
		"/api/catalog/maintenance", "/api/workflow-runs", "/api/workflow-triggers",
		"/api/workflow-presets", "/api/workflow-candidates", "/api/library/migration"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}
