package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestContentTranslationCatalogBindingRefreshesCreditNames(t *testing.T) {
	for _, operation := range []string{"review", "matching"} {
		t.Run(operation, func(t *testing.T) {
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
			seedPrefillCard(t, s, 1, title)
			seedPrefillCard(t, s, 2, "Example second episode")
			metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000',?);
		UPDATE source_catalog_entry SET primary_code='RJ00000000' WHERE id=1;
		INSERT INTO catalog_series(id,title,source_id) VALUES(1,?,1);
		INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual'),(1,2,2,'manual');`, title, title)
			translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
			configurePrefillModel(t, host, admin, model.URL)
			request := func(selector string) map[string]any {
				return translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{selector: 1, "field": "title", "text": title, "language": "zh-cn"})), 200)
			}
			for _, selector := range []string{"catalogEntryId", "seriesId"} {
				if first := request(selector); first["text"] != "错误姓名の晚安" {
					t.Fatalf("initial unbound %s: %#v", selector, first)
				}
			}
			if operation == "review" {
				translationRequest(t, host, admin, "PATCH", "/api/source-catalog/1/user-state", `{"rating":4,"note":"Example retained review"}`, 200)
			} else {
				matched := translationRequest(t, host, admin, "POST", "/api/work-matching", `{"kind":"catalog","id":1}`, 200)
				if matched["status"] != "existing" {
					t.Fatalf("matching did not use the numbered work: %#v", matched)
				}
			}
			entry := translationRequest(t, host, admin, "GET", "/api/source-catalog/1", "", 200)
			if entry["workId"] != float64(1) || entry["primaryCode"] != "RJ00000000" {
				t.Errorf("catalog registration changed numbered identity: %#v", entry)
			}
			if operation == "review" {
				assertReview(t, entry, float64(4), "Example retained review")
			}
			for _, selector := range []string{"catalogEntryId", "seriesId"} {
				if updated := request(selector); updated["text"] != "示例声优甲の晚安" || updated["cacheStatus"] != "stored" {
					t.Errorf("registration kept stale %s credits: %#v", selector, updated)
				}
			}
			if calls.Load() != 4 {
				t.Errorf("model calls=%d, want initial and protected entry/series titles", calls.Load())
			}
		})
	}
}
