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

func TestTranslationPrefillPublicationRenewsChangedCreditFailureBudget(t *testing.T) {
	var available atomic.Bool
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !available.Load() {
			http.Error(w, "synthetic model unavailable", http.StatusServiceUnavailable)
			return
		}
		var payload struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
			t.Error("invalid model payload")
			return
		}
		_, text, _ := strings.Cut(payload.Messages[0].Content, "\n\n")
		text = strings.ReplaceAll(text, "おやすみ", "晚安")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(model.Close)
	s, host, admin, _ := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, "示例声优甲のおやすみ")
	seedPrefillCard(t, s, 2, "Example unrelated audio")
	configurePrefillModel(t, host, admin, model.URL)
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := s.runTranslationPrefillBatch(context.Background()); err != nil {
			t.Fatal(err)
		}
		if attempt < 3 {
			// Advance only the external retry clock; each language still owns its budget.
			metadataReviewExec(t, s.db, `UPDATE translation_prefill_failure SET next_retry_at=datetime('now','-1 minute')`)
		}
	}
	before := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
	if before["zh-Hans"]["failed"] != float64(2) {
		t.Fatalf("initial failed cards: %#v", before)
	}
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 1, "synthetic:credit-failure")
	if err != nil {
		t.Fatal(err)
	}
	tx, release, err := beginTxWithDatabaseBusyRetry(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE source_catalog_entry SET sidecar_json=? WHERE id=1`, string(mustCreditJSON(t, catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}})))
	if err == nil {
		err = tx.Commit()
	}
	release()
	if err != nil {
		t.Fatal(err)
	}
	during := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
	if during["zh-Hans"]["failed"] != float64(2) {
		t.Fatalf("preparation changes public failure budget: %#v", during)
	}
	if err = s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	after := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
	if after["zh-Hans"]["failed"] != float64(1) || after["zh-Hans"]["missing"] != float64(1) {
		t.Fatalf("published Names reuse an obsolete failure budget: %#v", after)
	}
	available.Store(true)
	for range 3 {
		if _, err := s.runTranslationPrefillBatch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	resumed := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
	if resumed["zh-Hans"]["model"] != float64(1) || resumed["zh-Hans"]["failed"] != float64(1) || resumed["ja"]["native"] != float64(1) || resumed["en"]["native"] != float64(1) {
		t.Fatalf("renewed budget loses current or unrelated state: %#v", resumed)
	}
}

func TestTranslationPrefillLateFailureCannotSpendPublishedCreditBudget(t *testing.T) {
	started := make(chan struct{}, 2)
	released := make(chan struct{})
	var releaseOnce sync.Once
	releaseModel := func() { releaseOnce.Do(func() { close(released) }) }
	defer releaseModel()
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			started <- struct{}{}
			<-released
			http.Error(w, "synthetic old request failure", http.StatusServiceUnavailable)
			return
		}
		var payload struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
			t.Error("invalid model payload")
			return
		}
		_, text, _ := strings.Cut(payload.Messages[0].Content, "\n\n")
		text = strings.ReplaceAll(text, "おやすみ", "晚安")
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(model.Close)
	t.Cleanup(releaseModel)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, "示例声优甲のおやすみ")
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
			t.Fatal("old prefill requests did not reach the model")
		}
	}
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 1, "synthetic:late-credit-failure")
	if err != nil {
		t.Fatal(err)
	}
	tx, release, err := beginTxWithDatabaseBusyRetry(ctx, s.db)
	if err != nil {
		t.Fatal(err)
	}
	_, err = tx.ExecContext(ctx, `UPDATE source_catalog_entry SET sidecar_json=? WHERE id=1`, string(mustCreditJSON(t, catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}})))
	if err == nil {
		err = tx.Commit()
	}
	release()
	if err != nil {
		t.Fatal(err)
	}
	if err = s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	releaseModel()
	select {
	case err = <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("old prefill requests did not finish")
	}
	view := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
	for _, language := range []string{"en", "zh-Hans", "ko"} {
		if view[language]["retry"] != float64(0) || view[language]["failed"] != float64(0) || view[language]["missing"] != float64(1) {
			t.Fatalf("late old-Names failure spends the current %s budget: %#v", language, view)
		}
	}
	for range 2 {
		if _, err = s.runTranslationPrefillBatch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	translated := translationRequest(t, host, listener, "POST", "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
	if translated["cacheStatus"] != "hit" || translated["text"] != "示例声优甲の晚安" || calls.Load() != 5 {
		t.Fatalf("current Names cannot retry immediately: %#v; calls=%d", translated, calls.Load())
	}
}
