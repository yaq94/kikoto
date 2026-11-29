package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/yexca/kikoto/backend/internal/dlsite"
)

func TestContentTranslationMetadataPreviewDescriptionRefreshesTitleCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(1,'RJ00000000',?)`, title)
	s.dlsiteClient = previewDLsiteClient{product: dlsite.Product{WorkNo: "RJ00000000", ProductName: title}}
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"workId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200)
	preview := translationRequest(t, host, admin, "POST", "/api/works/1/metadata-preview", "{}", 200)
	apply := string(mustCreditJSON(t, map[string]any{"previewId": preview["previewId"], "baseUpdatedAt": preview["baseUpdatedAt"],
		"selections": map[string]string{"description": "manual"}, "values": map[string]string{"description": "CV: 示例声优甲"}}))
	translationRequest(t, host, admin, "POST", "/api/works/1/metadata-preview/apply", apply, 200)
	if result := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); result["cacheStatus"] != "stored" || result["text"] != "示例声优甲の晚安" {
		t.Errorf("preview description kept old title credit cache: %#v", result)
	}
	if calls.Load() != 2 {
		t.Errorf("model calls=%d, want initial and protected title", calls.Load())
	}
}

func TestContentTranslationRemoteMetadataTitleRefreshesDescriptionCredits(t *testing.T) {
	const description = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	var credited atomic.Bool
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/workInfo/RJ00000000" {
			http.NotFound(w, r)
			return
		}
		title := "Example Work"
		if credited.Load() {
			title = "CV: 示例声优甲"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": 1, "source_id": "RJ00000000", "title": title, "tags": []any{}})
	}))
	defer remote.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title,description) VALUES(1,'RJ00000000','Example Work',?)`, description)
	metadataReviewExec(t, s.db, `INSERT INTO file_source(id,code,display_name,source_type) VALUES(1,'example_remote_a','Example Remote A','kikoeru_compatible');
		INSERT INTO file_source_endpoint(file_source_id,base_url,api_url) VALUES(1,?,?);
		INSERT INTO app_setting(key,value_json) VALUES('remote_request_delay_base_seconds','0'),('remote_request_delay_random_seconds','0');`, remote.URL, remote.URL)
	refresh := func() {
		run := translationRequest(t, host, admin, "POST", "/api/works/1/metadata-sync", `{"sourceId":1}`, http.StatusAccepted)
		for step := 0; step < 16; step++ {
			if err := s.runNextQueuedWorkflowJob(context.Background()); err != nil {
				t.Fatal(err)
			}
			state := translationRequest(t, host, admin, "GET", "/api/workflow-runs/"+strconv.FormatInt(int64(run["runId"].(float64)), 10), "", http.StatusOK)
			if state["status"] == "succeeded" {
				return
			}
			if state["status"] != "queued" && state["status"] != "running" {
				t.Fatalf("metadata refresh status=%v, summary=%v", state["status"], state["summaryJson"])
			}
		}
		t.Fatal("metadata refresh did not settle after processing its ready jobs")
	}
	refresh()
	translationRequest(t, host, admin, "PATCH", "/api/works/1/manual-overrides",
		string(mustCreditJSON(t, map[string]any{"description": description})), http.StatusOK)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"workId": 1, "field": "description", "text": description, "language": "zh-cn"}))
	translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200)
	credited.Store(true)
	refresh()
	if detail := translationRequest(t, host, listener, "GET", "/api/works/1?includeMedia=false", "", 200); detail["title"] != "CV: 示例声优甲" {
		t.Fatalf("remote title did not reach the public work: %#v", detail)
	}
	if result := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); result["cacheStatus"] != "stored" || result["text"] != "示例声优甲の晚安" {
		t.Errorf("metadata title retained obsolete description credits: %#v", result)
	}
	if calls.Load() != 2 {
		t.Errorf("model calls=%d, want initial and protected description", calls.Load())
	}
}
