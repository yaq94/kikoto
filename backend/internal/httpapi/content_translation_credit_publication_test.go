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
)

func creditModelFixture(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	calls := new(atomic.Int32)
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
	t.Cleanup(model.Close)
	return model, calls
}

func TestContentTranslationPublicationChangesOnlyPublishedCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	seedPrefillCard(t, s, 2, "Example second episode")
	seedPrefillCard(t, s, 3, "Example independent work")
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series(id,title,source_id) VALUES(1,?,1);
		INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual'),(1,2,2,'manual');`, title)
	configurePrefillModel(t, host, admin, model.URL)
	request := func(selector string, id int, text, language string) map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{selector: id, "field": "title", "text": text, "language": language})), 200)
	}
	request("catalogEntryId", 1, title, "zh-cn")
	request("seriesId", 1, title, "zh-cn")
	request("catalogEntryId", 3, "Example independent work", "zh-cn")
	request("catalogEntryId", 1, title, "ja-jp")
	version := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 1, "synthetic:credits")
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
	for _, selector := range []string{"catalogEntryId", "seriesId"} {
		if before := request(selector, 1, title, "zh-cn"); before["cacheStatus"] != "hit" || before["text"] != "错误姓名の晚安" {
			t.Errorf("preparing credits changed published %s: %#v", selector, before)
		}
	}
	if during := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]; during != version {
		t.Error("unpublished credits invalidated browsers")
	}
	if err = s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	search := translationRequest(t, host, listener, "GET", "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", 200)
	if search["total"] != float64(0) {
		t.Errorf("committed stale credits remain searchable: %#v", search)
	}
	coverage := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
	if coverage["zh-Hans"]["model"] != float64(1) || coverage["ja"]["native"] != float64(1) {
		t.Errorf("published credit coverage retains stale models or loses native: %#v", coverage)
	}
	for _, selector := range []string{"catalogEntryId", "seriesId"} {
		if after := request(selector, 1, title, "zh-cn"); after["cacheStatus"] != "stored" || after["text"] != "示例声优甲の晚安" {
			t.Errorf("published %s used obsolete credit cache: %#v", selector, after)
		}
	}
	if other := request("catalogEntryId", 3, "Example independent work", "zh-cn"); other["cacheStatus"] != "hit" {
		t.Error("unrelated model was invalidated")
	}
	if calls.Load() != 5 {
		t.Errorf("model calls=%d, want three originals and two affected refreshes", calls.Load())
	}
}
