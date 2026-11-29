package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestContentTranslationRemoteCreditsIsolateSameTextCache(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	var credited atomic.Bool
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/workInfo/RJ00000000" {
			http.NotFound(w, r)
			return
		}
		actors := []any{}
		if credited.Load() {
			actors = append(actors, map[string]string{"id": "1", "name": "示例声优甲"})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "source_id": "RJ00000000", "title": title, "vas": actors, "tags": []any{}})
	}))
	defer source.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	metadataReviewExec(t, s.db, `INSERT INTO file_source(id,code,display_name,source_type) VALUES(1,'example_remote','Example remote','kikoeru_compatible');
		INSERT INTO file_source_endpoint(file_source_id,base_url,api_url) VALUES(1,?,?)`, source.URL, source.URL)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"sourceId": 1, "code": "RJ00000000", "field": "title", "text": title, "language": "zh-cn"}))
	translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200)
	credited.Store(true)
	s.invalidateRemoteWorkCache(1)
	if result := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); result["text"] != "示例声优甲の晚安" || result["cacheStatus"] != "stored" {
		t.Errorf("remote names reused an unprotected source cache: %#v", result)
	}
	if result := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); result["cacheStatus"] != "hit" {
		t.Errorf("same remote credits did not reuse the cache: %#v", result)
	}
	if calls.Load() != 2 {
		t.Errorf("model calls=%d, want initial and new credit set", calls.Load())
	}
}

func TestContentTranslationNewCreditsDoNotReuseSharedTagVocabulary(t *testing.T) {
	const tag = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000','Example work');
		INSERT INTO tag(id,namespace,normalized_name,display_name) VALUES(1,'dlsite','example-credit-tag',?);
		INSERT INTO work_tag(work_id,tag_id,source) VALUES(1,1,'dlsite');`, tag)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"workId": 1, "field": "tag", "text": tag, "language": "zh-cn"}))
	translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200)
	translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
	if result := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); result["text"] != "示例声优甲の晚安" || result["cacheStatus"] != "stored" {
		t.Errorf("new names reused unprotected tag vocabulary: %#v", result)
	}
	if calls.Load() != 2 {
		t.Errorf("model calls=%d, want one new protected tag", calls.Load())
	}
}
