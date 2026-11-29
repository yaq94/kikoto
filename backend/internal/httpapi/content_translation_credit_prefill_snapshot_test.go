package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The shared prefill capture must retain equivalent evidence and reject a
// binding that changes Names while its model calls are in flight.
func TestTranslationPrefillSharedEvidenceRevalidatesChanges(t *testing.T) {
	for _, change := range []string{"sidecar_timestamp", "work_binding"} {
		t.Run(change, func(t *testing.T) {
			const title = "示例声优甲のおやすみ"
			started, released := make(chan struct{}, 2), make(chan struct{})
			var releaseOnce sync.Once
			releaseModel := func() { releaseOnce.Do(func() { close(released) }) }
			var calls atomic.Int32
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var payload struct {
					Messages []struct{ Content string } `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
					t.Error("invalid model payload")
					return
				}
				if calls.Add(1) <= 2 {
					started <- struct{}{}
					select {
					case <-released:
					case <-r.Context().Done():
						return
					}
				}
				_, text, _ := strings.Cut(payload.Messages[0].Content, "\n\n")
				text = strings.NewReplacer("示例声优甲", "错误姓名", "おやすみ", "晚安").Replace(text)
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
			}))
			t.Cleanup(model.Close)
			t.Cleanup(releaseModel)
			s, host, admin, listener := translationHTTPFixture(t)
			seedPrefillCard(t, s, 1, title)
			credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{RelativePath: "readme.txt", VoiceActors: []string{"示例声优甲"}, FetchedAt: "2026-01-01T00:00:00Z"}}}
			if change == "sidecar_timestamp" {
				if err := s.storeCatalogSidecars(context.Background(), 1, credits, "synthetic-before"); err != nil {
					t.Fatal(err)
				}
			}
			configurePrefillModel(t, host, admin, model.URL)
			translationRequest(t, host, admin, "PATCH", "/api/settings/translation", `{"concurrency":2}`, 200)
			done := make(chan error, 1)
			go func() {
				_, err := s.runTranslationPrefillBatch(context.Background())
				done <- err
			}()
			for range 2 {
				select {
				case <-started:
				case <-time.After(10 * time.Second):
					t.Fatal("prefill did not reach the model")
				}
			}
			if change == "sidecar_timestamp" {
				credits.Sidecars[0].FetchedAt = "2026-02-01T00:00:00Z"
				if err := s.storeCatalogSidecars(context.Background(), 1, credits, "synthetic-after"); err != nil {
					t.Fatal(err)
				}
			} else {
				metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000',?);
					UPDATE source_catalog_entry SET primary_code='RJ00000000' WHERE id=1`, title)
				translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
				translationRequest(t, host, admin, "PATCH", "/api/source-catalog/1/user-state", `{"rating":4,"note":"Example review"}`, 200)
			}
			releaseModel()
			select {
			case err := <-done:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("prefill did not settle")
			}
			wantCache := "hit"
			if change == "work_binding" {
				wantCache = "stored"
			}
			result := translationRequest(t, host, listener, "POST", "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
			if result["text"] != "示例声优甲の晚安" || result["cacheStatus"] != wantCache {
				t.Fatalf("%s did not preserve current protected output: %#v", change, result)
			}
		})
	}
}
