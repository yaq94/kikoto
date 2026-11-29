package httpapi

import (
	"net/http"
	"testing"
)

func TestContentTranslationRelocatedEntryUsesSuccessorCreditsAndCache(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, "Example retired directory")
	seedPrefillCard(t, s, 2, title)
	metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET relocated_to_id=2,sidecar_json='{' WHERE id=1`)
	metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET sidecar_json=? WHERE id=2`, `{"sidecars":[{"voiceActors":["示例声优甲"],"circles":[]}]}`)
	configurePrefillModel(t, host, admin, model.URL)
	request := func(id int) map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations",
			string(mustCreditJSON(t, map[string]any{"catalogEntryId": id, "field": "title", "text": title, "language": "zh-cn"})), http.StatusOK)
	}
	if result := request(2); result["original"] != title || result["text"] != "示例声优甲の晚安" || result["cacheStatus"] != "stored" {
		t.Fatalf("successor translation = %#v", result)
	}
	if result := request(1); result["text"] != "示例声优甲の晚安" || result["cacheStatus"] != "hit" {
		t.Fatalf("relocated entry did not reuse the same translation = %#v", result)
	}
	if calls.Load() != 1 {
		t.Fatalf("model calls = %d, want one successor translation", calls.Load())
	}
}
