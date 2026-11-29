package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type catalogObservationLog struct {
	mu sync.Mutex
	bytes.Buffer
}

func (b *catalogObservationLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.Buffer.Write(p)
}

func captureCatalogObservations(t *testing.T) *catalogObservationLog {
	t.Helper()
	previous := slog.Default()
	logs := &catalogObservationLog{}
	slog.SetDefault(slog.New(slog.NewJSONHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

func (b *catalogObservationLog) events(t *testing.T) []map[string]any {
	t.Helper()
	b.mu.Lock()
	defer b.mu.Unlock()
	var result []map[string]any
	for _, line := range strings.Split(b.String(), "\n") {
		if line == "" {
			continue
		}
		var event map[string]any
		if err := json.Unmarshal([]byte(line), &event); err != nil {
			t.Fatal(err)
		}
		if event["msg"] == "catalog-observation-v1" {
			result = append(result, event)
		}
	}
	return result
}

// Even rejected writes must invalidate a natural-daily observation window.
// Recording only authenticated handlers would hide attempts at other ingress.
func TestCatalogObservationRecordsRejectedSchedulingWritesWithoutRequestData(t *testing.T) {
	f := newCatalogSyncFixture(t, newCatalogSyncTestTree())
	logs := captureCatalogObservations(t)
	for _, target := range []struct{ method, path, template string }{
		{"POST", "/api/remote-sources/synthetic-secret/catalog/index", "/api/remote-sources/{id}/catalog/index"},
		{"POST", "/api/settings/translation/prefill", "/api/settings/translation/prefill"},
		{"PATCH", "/api/file-sources/synthetic-secret", "/api/file-sources/{id}"},
		{"POST", "/api/workflow-runs/synthetic-secret/retry", "/api/workflow-runs/{id}/retry"},
		{"DELETE", "/api/workflow-triggers/synthetic-secret", "/api/workflow-triggers/{id}"},
		{"POST", "/api/catalog/maintenance", "/api/catalog/maintenance"},
		{"POST", "/api/source-catalog/synthetic-secret/refresh", "/api/source-catalog/{id}/refresh"},
		{"PATCH", "/api/settings", "/api/settings"},
		{"POST", "/api/workflow-presets/synthetic-secret/runs", "/api/workflow-presets/{code}/runs"},
		{"CUSTOM", "/api/remote-sources/synthetic-secret/catalog/index", "/api/scheduling/{unmatched}"},
	} {
		r := httptest.NewRequest(target.method, target.path+"?private=synthetic-secret", strings.NewReader(`{"private":"synthetic-secret"}`))
		r.Header.Set("Authorization", "Bearer synthetic-secret")
		w := httptest.NewRecorder()
		f.handler.ServeHTTP(w, r)
		if w.Code < 400 {
			t.Fatalf("unauthenticated scheduling request accepted: %d", w.Code)
		}
		events := logs.events(t)
		if len(events) < 2 {
			t.Fatalf("scheduling ingress and completion were not observed: %v", events)
		}
		begin, end := events[len(events)-2], events[len(events)-1]
		method := target.method
		if method == "CUSTOM" {
			method = "OTHER"
		}
		if begin["kind"] != "http" || begin["phase"] != "begin" || begin["method"] != method || begin["path"] != target.template || begin["activeMutations"] != float64(1) {
			t.Fatalf("wrong ingress evidence: %v", begin)
		}
		if end["phase"] != "end" || end["activeMutations"] != float64(0) {
			t.Fatalf("write did not leave the observed active set: %v", end)
		}
	}
	if strings.Contains(logs.String(), "synthetic-secret") {
		t.Fatal("observation leaked request data")
	}
	before := len(logs.events(t))
	f.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/api/remote-sources/1/catalog/index", nil))
	if len(logs.events(t)) != before {
		t.Fatal("read-only polling produced a mutation event")
	}
	for _, target := range []struct{ method, path string }{
		{http.MethodPost, "/api/source-catalog/1/playback"},
		{http.MethodPatch, "/api/source-catalog/1/user-state"},
	} {
		f.handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(target.method, target.path, nil))
	}
	if len(logs.events(t)) != before {
		t.Fatal("playback or personal writes entered the scheduling observation scope")
	}
}

// A heartbeat must not advertise an idle window while an earlier request is
// still executing. Both paths share the same sequence and process identity.
func TestCatalogObservationHeartbeatIncludesInflightWrites(t *testing.T) {
	logs := captureCatalogObservations(t)
	entered, release := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/settings/translation/prefill", func(http.ResponseWriter, *http.Request) {
		close(entered)
		<-release
	})
	done := make(chan struct{})
	go func() {
		defer close(done)
		observeCatalogSchedulingRequests(mux, mux).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/settings/translation/prefill", nil))
	}()
	<-entered
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runCatalogObservationHeartbeat(ctx)
	close(release)
	<-done
	events := logs.events(t)
	if len(events) != 4 || events[1]["kind"] != "heartbeat" || events[1]["activeMutations"] != float64(1) || events[3]["activeMutations"] != float64(0) {
		t.Fatalf("in-flight write hidden from heartbeat: %v", events)
	}
	for i, event := range events {
		if event["instance"] == "" || event["instance"] != events[0]["instance"] || event["sequence"] != events[0]["sequence"].(float64)+float64(i) {
			t.Fatalf("observation continuity broken: %v", events)
		}
	}
}

func TestCatalogObservationDoesNotReportRolledBackDispatch(t *testing.T) {
	f := newCatalogSyncFixture(t, newCatalogSyncTestTree())
	logs := captureCatalogObservations(t)
	tx, err := f.server.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err = f.server.commitCatalogSyncDispatch(context.Background(), tx, 1, f.sourceID(t), "daily-due"); err == nil {
		t.Fatal("rolled-back transaction accepted")
	}
	if events := logs.events(t); len(events) != 0 {
		t.Fatalf("uncommitted dispatch emitted evidence: %v", events)
	}
}

// force=false also describes manually requested and weekly recovery syncs.
// Only the uncontaminated daily branch may report daily-due for its real row.
func TestCatalogObservationAttributesActualCommittedSync(t *testing.T) {
	for _, test := range []struct {
		name, reason  string
		daily, weekly time.Duration
		manual        bool
	}{
		{"daily", "daily-due", 0, 48 * time.Hour, false},
		{"manual", "manual-pending", time.Hour, 48 * time.Hour, true},
		{"manual-at-daily", "manual-pending", 0, 48 * time.Hour, true},
		{"weekly-pending", "weekly-recovery", -48 * time.Hour, -24 * time.Hour, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			tree := newCatalogSyncTestTree()
			tree.set("/", catalogSyncTestEntry{Name: "Example Work", IsDir: true})
			tree.set("/Example Work", catalogSyncTestEntry{Name: "01.mp3", Size: 100})
			f := newCatalogSyncFixture(t, tree)
			now := shanghaiTestTime(2030, time.January, 2, 3, 0)
			f.server.catalogNow = func() time.Time { return now }
			if p := f.runFullScan(t, ""); p["status"] != "complete" {
				t.Fatalf("initial scan did not complete: %v", p)
			}
			setCatalogScheduleTestState(t, f, catalogScheduleState{Daily: now.Add(test.daily).Unix(), Weekly: now.Add(test.weekly).Unix(), ManualPending: test.manual})
			logs := captureCatalogObservations(t)
			dispatchCatalog(t, f)
			waitCatalogSyncSettled(t, f)
			var runID int64
			if err := f.server.db.QueryRow(`SELECT id FROM source_catalog_sync_run WHERE file_source_id=?`, f.sourceID(t)).Scan(&runID); err != nil {
				t.Fatal(err)
			}
			events := logs.events(t)
			if len(events) != 1 || events[0]["kind"] != "scheduler-dispatch" || events[0]["runId"] != float64(runID) || events[0]["sourceId"] != float64(f.sourceID(t)) || events[0]["reason"] != test.reason {
				t.Fatalf("actual dispatch attribution missing or wrong: %v", events)
			}
		})
	}
}
