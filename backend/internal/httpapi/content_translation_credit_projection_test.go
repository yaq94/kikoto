package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yexca/kikoto/backend/internal/dlsite"
)

func seedCreditProjectionFamily(t *testing.T, s *Server, text, projectedTitle string) {
	t.Helper()
	translationEditionFamily(t, s)
	metadataReviewExec(t, s.db, `UPDATE work SET title=?,description=? WHERE id=1`, text, text)
	metadataReviewExec(t, s.db, `UPDATE dlsite_metadata_variant SET title=? WHERE work_id=1`, projectedTitle)
	metadataReviewExec(t, s.db, `UPDATE work SET title=? WHERE id=2`, text)
	metadataReviewExec(t, s.db, `UPDATE dlsite_metadata_variant SET title=? WHERE work_id=2`, text)
	snapshot := string(mustCreditJSON(t, map[string]any{"product": dlsite.Product{
		WorkNo: "RJ00000000", ProductName: projectedTitle, Intro: text,
	}}))
	metadataReviewExec(t, s.db, `INSERT INTO metadata_snapshot(work_id,provider_id,external_id,request_locale,snapshot_json)
		SELECT 1,id,'RJ00000000','ja-jp',? FROM metadata_provider WHERE code='dlsite'`, snapshot)
}

func TestContentTranslationMetadataTagProjectionRefreshesCachedCreditNames(t *testing.T) {
	const text = "示例声优甲のおやすみ"
	const projectedTitle = "CV: 示例声优甲"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedCreditProjectionFamily(t, s, text, projectedTitle)
	configurePrefillModel(t, host, admin, model.URL)
	request := func(field string) map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations",
			string(mustCreditJSON(t, map[string]any{"workId": 1, "field": field, "text": text, "language": "zh-cn"})), http.StatusOK)
	}
	for _, field := range []string{"title", "description"} {
		if before := request(field); before["cacheStatus"] != "stored" || before["text"] != "错误姓名の晚安" {
			t.Fatalf("initial %s translation: %#v", field, before)
		}
		if cached := request(field); cached["cacheStatus"] != "hit" {
			t.Fatalf("initial %s translation was not cached: %#v", field, cached)
		}
	}
	translationRequest(t, host, admin, "PUT", "/api/works/1/metadata-tags", `{"newTags":["Example tag"]}`, http.StatusOK)
	if detail := translationRequest(t, host, listener, "GET", "/api/works/1?includeMedia=false", "", http.StatusOK); detail["title"] != projectedTitle {
		t.Fatalf("tag projection did not publish the selected title: %#v", detail)
	}
	for _, field := range []string{"title", "description"} {
		if after := request(field); after["cacheStatus"] != "stored" || after["text"] != "示例声优甲の晚安" {
			t.Errorf("tag projection retained obsolete %s credits: %#v", field, after)
		}
	}
	if calls.Load() != 4 {
		t.Errorf("model calls=%d, want initial and protected title/description", calls.Load())
	}
}

func TestContentTranslationMetadataTagProjectionPreservesUnchangedAndNativeRows(t *testing.T) {
	for _, projectedTitle := range []string{"CV: 示例声优甲", "Example projected title"} {
		t.Run(projectedTitle, func(t *testing.T) {
			const text = "示例声优甲のおやすみ"
			const nativeText = "示例作品标题"
			model, calls := creditModelFixture(t)
			s, host, admin, listener := translationHTTPFixture(t)
			seedCreditProjectionFamily(t, s, text, projectedTitle)
			seedPrefillCard(t, s, 1, nativeText)
			seedPrefillCard(t, s, 2, "Example independent title")
			metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET work_id=1 WHERE id=1`)
			configurePrefillModel(t, host, admin, model.URL)
			request := func(selector string, id int, title string) map[string]any {
				return translationRequest(t, host, listener, "POST", "/api/content-translations",
					string(mustCreditJSON(t, map[string]any{selector: id, "field": "title", "text": title, "language": "zh-cn"})), http.StatusOK)
			}
			if native := request("catalogEntryId", 1, nativeText); native["status"] != "native" {
				t.Fatalf("linked title was not stored as native: %#v", native)
			}
			request("workId", 2, text)
			request("catalogEntryId", 2, "Example independent title")
			version := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", http.StatusOK)["version"]
			translationRequest(t, host, admin, "PUT", "/api/works/1/metadata-tags", `{"newTags":["Example tag"]}`, http.StatusOK)
			after := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", http.StatusOK)["version"]
			if (after != version) != (projectedTitle == "CV: 示例声优甲") {
				t.Errorf("browser version did not follow changed names: before=%v after=%v", version, after)
			}
			coverage := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", http.StatusOK))
			if coverage["zh-Hans"]["native"] != float64(1) {
				t.Errorf("projection removed the linked native row: %#v", coverage)
			}
			if sibling := request("workId", 2, text); sibling["cacheStatus"] != "hit" {
				t.Errorf("unchanged edition lost its model row: %#v", sibling)
			}
			if independent := request("catalogEntryId", 2, "Example independent title"); independent["cacheStatus"] != "hit" {
				t.Errorf("unrelated entry lost its model row: %#v", independent)
			}
			translationRequest(t, host, admin, "PUT", "/api/works/1/metadata-tags", `{"newTags":["Example tag"]}`, http.StatusOK)
			if repeated := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", http.StatusOK)["version"]; repeated != after {
				t.Errorf("unchanged projection invalidated browser version: %v != %v", repeated, after)
			}
			if calls.Load() != 2 {
				t.Errorf("unchanged or native rows reached the model again: calls=%d", calls.Load())
			}
		})
	}
}

func TestContentTranslationMetadataTagProjectionRejectsInflightOldNames(t *testing.T) {
	for _, field := range []string{"title", "description"} {
		t.Run(field, func(t *testing.T) {
			const text = "示例声优甲のおやすみ"
			started, release := make(chan struct{}), make(chan struct{}, 1)
			defer close(release)
			var calls atomic.Int32
			var protectedPrompt promptCapture
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				call := calls.Add(1)
				if call == 1 {
					close(started)
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				var payload struct {
					Messages []struct{ Content string } `json:"messages"`
				}
				if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
					t.Error("invalid model request")
					return
				}
				if call > 1 {
					protectedPrompt.Set(payload.Messages[0].Content)
				}
				_, value, _ := strings.Cut(payload.Messages[0].Content, "\n\n")
				value = strings.NewReplacer("示例声优甲", "错误姓名", "おやすみ", "晚安").Replace(value)
				_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": value}, "finish_reason": "stop"}}})
			}))
			t.Cleanup(model.Close)
			s, host, admin, listener := translationHTTPFixture(t)
			seedCreditProjectionFamily(t, s, text, "CV: 示例声优甲")
			configurePrefillModel(t, host, admin, model.URL)
			body := string(mustCreditJSON(t, map[string]any{"workId": 1, "field": field, "text": text, "language": "zh-cn"}))
			done := startCreditTranslation(host, listener, body)
			select {
			case <-started:
			case <-time.After(3 * time.Second):
				t.Fatal("model request did not start")
			}
			translationRequest(t, host, admin, "PUT", "/api/works/1/metadata-tags", `{"newTags":["Example tag"]}`, http.StatusOK)
			release <- struct{}{}
			result := waitCreditTranslation(t, done)
			if result.status != http.StatusConflict || result.body["code"] != "translation_content_changed" || result.body["retryable"] != true {
				t.Fatalf("projection published old in-flight %s names: status=%d body=%#v", field, result.status, result.body)
			}
			if retried := translationRequest(t, host, listener, "POST", "/api/content-translations", body, http.StatusOK); retried["cacheStatus"] != "stored" || retried["text"] != "示例声优甲の晚安" {
				t.Errorf("late %s result poisoned the retry: %#v", field, retried)
			}
			if calls.Load() != 2 || strings.Contains(protectedPrompt.Get(), "示例声优甲") {
				t.Errorf("protected %s retry reached the model with wrong names: calls=%d prompt=%q", field, calls.Load(), protectedPrompt.Get())
			}
		})
	}
}
