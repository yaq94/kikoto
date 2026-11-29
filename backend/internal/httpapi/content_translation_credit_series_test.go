package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestContentTranslationRestoredSeriesCreditsRefreshFromParentMembers(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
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
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title,parent_work_id) VALUES(1,'',?,NULL),(2,'RJ00000000','Example restored episode',1);
		INSERT INTO catalog_series(id,title,work_id) VALUES(1,?,1);`, title, title)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	if first := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); first["text"] != "错误姓名の晚安" {
		t.Fatalf("initial restored series: %#v", first)
	}
	translationRequest(t, host, admin, "PATCH", "/api/works/2/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
	if updated := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); updated["text"] != "示例声优甲の晚安" || updated["cacheStatus"] != "stored" {
		t.Errorf("restored member credit did not refresh the series: %#v", updated)
	}
	view := translationRequest(t, host, listener, "GET", "/api/catalog-series/1", "", 200)
	episodes, ok := view["episodes"].([]any)
	if !ok || len(episodes) != 1 || episodes[0].(map[string]any)["workId"] != float64(2) {
		t.Errorf("restored member changed identity or needed a catalog record: %#v", view)
	}
}

func TestContentTranslationSharedSeriesMergeAndSplitRefreshMemberCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, "Example first episode")
	seedPrefillCard(t, s, 2, "Example second episode")
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(11,'',?),(12,'','Example second series');
		INSERT INTO logical_work(id,canonical_work_id) VALUES(11,11),(12,12);
		INSERT INTO work_edition(work_id,logical_work_id,primary_code,is_canonical) VALUES(11,11,'',1),(12,12,'',1);
		INSERT INTO catalog_series(id,title,work_id) VALUES(1,?,11),(2,'Example second series',12);
		INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual'),(2,2,1,'manual');`, title, title)
	metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET sidecar_json=? WHERE id=2`, string(mustCreditJSON(t, catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}})))
	configurePrefillModel(t, host, admin, model.URL)
	request := func() map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": "zh-cn"})), 200)
	}
	request()
	link := translationRequest(t, host, admin, "POST", "/api/shared-associations/previews", `{"left":{"kind":"series","id":1},"right":{"kind":"series","id":2}}`, 201)
	linkURL := "/api/shared-associations/" + strconv.Itoa(int(link["id"].(float64)))
	link = translationRequest(t, host, admin, "POST", linkURL+"/start", string(mustCreditJSON(t, map[string]any{"version": link["version"]})), 200)
	if link["status"] != "completed" {
		t.Fatalf("association not completed: %#v", link)
	}
	merged := translationRequest(t, host, listener, "GET", "/api/catalog-series/1", "", 200)
	if len(merged["episodes"].([]any)) != 2 || merged["workId"] != float64(11) {
		t.Fatalf("shared series view: %#v", merged)
	}
	if result := request(); result["text"] != "示例声优甲の晚安" || result["cacheStatus"] != "stored" {
		t.Errorf("merged member credits not applied: %#v", result)
	}
	split := translationRequest(t, host, admin, "POST", linkURL+"/split-preview", "{}", 201)
	splitURL := "/api/shared-splits/" + strconv.Itoa(int(split["id"].(float64)))
	split = translationRequest(t, host, admin, "POST", splitURL+"/start", string(mustCreditJSON(t, map[string]any{"version": split["version"]})), 200)
	if split["status"] != "completed" {
		t.Fatalf("split not completed: %#v", split)
	}
	if result := request(); result["text"] != "错误姓名の晚安" || result["cacheStatus"] != "stored" {
		t.Errorf("split reused the merged protection set: %#v", result)
	}
	if calls.Load() != 3 {
		t.Errorf("model calls=%d, want initial, merge and split", calls.Load())
	}
}
