package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestContentTranslationNewSidecarCreditsInvalidateOnlyAffectedModelRows(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
			t.Error("invalid model request")
			return
		}
		text := strings.SplitN(payload.Messages[0].Content, "\n\n", 2)[1]
		text = strings.NewReplacer("示例声优甲", "错误姓名", "おやすみ", "听见音乐").Replace(text)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
	}))
	defer model.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	seedPrefillCard(t, s, 2, "Example independent title")
	configurePrefillModel(t, host, admin, model.URL)
	request := func(id int64, text string) map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{"catalogEntryId": id, "field": "title", "text": text, "language": "zh-cn"})), 200)
	}
	if first := request(1, title); first["text"] != "错误姓名の听见音乐" {
		t.Fatalf("initial model output: %#v", first)
	}
	request(2, "Example independent title")
	translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{"catalogEntryId": 1, "field": "title", "text": title, "language": "ja-jp"})), 200)
	metadataReviewExec(t, s.db, `UPDATE translation_prefill_state SET status='complete',checked_revision=(SELECT revision FROM translation_corpus_revision WHERE id=1)`)
	versionBefore := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{RelativePath: "readme.txt", VoiceActors: []string{"示例声优甲"}, FetchedAt: "2026-01-01T00:00:00Z"}}}
	if err := s.storeCatalogSidecars(context.Background(), 1, credits, "fixture-1"); err != nil {
		t.Fatal(err)
	}
	versionAfter := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]
	if versionBefore == versionAfter {
		t.Error("browser still accepts the obsolete credit cache")
	}
	search := translationRequest(t, host, listener, "GET", "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", 200)
	if search["total"] != float64(0) {
		t.Error("obsolete credit remains searchable")
	}
	view := translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200)
	languages := prefillLanguageRows(t, view)
	if languages["zh-Hans"]["model"] != float64(1) || languages["zh-Hans"]["missing"] != float64(1) || languages["ja"]["native"] != float64(1) {
		t.Errorf("credit update coverage lost native or kept old model: %#v", languages)
	}
	if second := request(1, title); second["text"] != "示例声优甲の听见音乐" || second["cacheStatus"] != "stored" {
		t.Errorf("updated credit not respected: %#v", second)
	}
	if other := request(2, "Example independent title"); other["cacheStatus"] != "hit" {
		t.Error("unrelated model row was invalidated")
	}
	credits.Sidecars[0].FetchedAt = "2026-02-01T00:00:00Z"
	if err := s.storeCatalogSidecars(context.Background(), 1, credits, "fixture-2"); err != nil {
		t.Fatal(err)
	}
	if version := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]; version != versionAfter {
		t.Error("unchanged credits invalidated browser cache")
	}
	if unchanged := request(1, title); unchanged["cacheStatus"] != "hit" {
		t.Error("timestamp-only sidecar refresh invalidated translation")
	}
	if calls.Load() != 3 {
		t.Errorf("model calls=%d, want initial two and one affected refresh", calls.Load())
	}
}

func TestContentTranslationCreditUpdateRejectsInflightOldNames(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"错误姓名の音乐"},"finish_reason":"stop"}]}`))
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"⟪KIKOTO_NAME_0⟫の音乐"},"finish_reason":"stop"}]}`))
	}))
	defer model.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"catalogEntryId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	done := make(chan map[string]any, 1)
	go func() { done <- translationRequest(t, host, listener, "POST", "/api/content-translations", body, 409) }()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("model request did not start")
	}
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{RelativePath: "readme.txt", VoiceActors: []string{"示例声优甲"}}}}
	if err := s.storeCatalogSidecars(context.Background(), 1, credits, "fixture"); err != nil {
		close(release)
		t.Fatal(err)
	}
	close(release)
	result := <-done
	if result["code"] != "translation_content_changed" || result["retryable"] != true {
		t.Errorf("old in-flight names were published: %#v", result)
	}
	if retried := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); retried["text"] != "示例声优甲の音乐" || retried["cacheStatus"] != "stored" {
		t.Errorf("old result poisoned retry: %#v", retried)
	}
}

func TestContentTranslationManualCreditsInvalidateWorkAndLinkedCatalog(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
			t.Error("invalid model request")
			return
		}
		text := strings.SplitN(payload.Messages[0].Content, "\n\n", 2)[1]
		text = strings.NewReplacer("示例声优甲", "错误姓名", "おやすみ", "听见音乐").Replace(text)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
	}))
	defer model.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000',?); UPDATE source_catalog_entry SET work_id=1 WHERE id=1`, title)
	configurePrefillModel(t, host, admin, model.URL)
	request := func(selector string) map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{selector: 1, "field": "title", "text": title, "language": "zh-cn"})), 200)
	}
	request("workId")
	request("catalogEntryId")
	translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
	for _, selector := range []string{"workId", "catalogEntryId"} {
		if result := request(selector); result["text"] != "示例声优甲の听见音乐" || result["cacheStatus"] != "stored" {
			t.Errorf("manual credits not respected for %s: %#v", selector, result)
		}
	}
}

func TestContentTranslationDescriptionCreditsInvalidateUnchangedTitle(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var payload struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
			t.Error("invalid model request")
			return
		}
		_, text, _ := strings.Cut(payload.Messages[0].Content, "\n\n")
		text = strings.NewReplacer("示例声优甲", "错误姓名", "おやすみ", "晚安").Replace(text)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
	}))
	defer model.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000',?)`, title)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"workId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	if first := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); first["text"] != "错误姓名の晚安" {
		t.Fatalf("initial model output: %#v", first)
	}
	translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides", `{"description":"作品紹介\nCV: 示例声优甲"}`, 200)
	if updated := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); updated["text"] != "示例声优甲の晚安" || updated["cacheStatus"] != "stored" {
		t.Fatalf("description credit kept an unprotected title: %#v", updated)
	}
	if calls.Load() != 2 {
		t.Errorf("model calls=%d, want one old and one protected translation", calls.Load())
	}
}

func TestContentTranslationLinkedEntryIgnoresUnpublishedSidecarCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"⟪KIKOTO_NAME_0⟫の晚安"},"finish_reason":"stop"}]}`))
	}))
	defer model.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000',?); UPDATE source_catalog_entry SET work_id=1 WHERE id=1`, title)
	translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"catalogEntryId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	first := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200)
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{RelativePath: "readme.txt", VoiceActors: []string{"Example unused voice"}}}}
	if err := s.storeCatalogSidecars(context.Background(), 1, credits, "fixture"); err != nil {
		t.Fatal(err)
	}
	updated := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200)
	if updated["cacheStatus"] != "hit" || updated["version"] != first["version"] || calls.Load() != 1 {
		t.Fatalf("sidecar outside the linked work's protection set invalidated its cache: %#v, calls=%d", updated, calls.Load())
	}
}
