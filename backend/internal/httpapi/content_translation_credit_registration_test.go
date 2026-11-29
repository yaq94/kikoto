package httpapi

import (
	"net/url"
	"testing"
)

func TestContentTranslationSeriesRegistrationRetainsUnchangedCredits(t *testing.T) {
	for _, writer := range []string{"review", "personal-import"} {
		t.Run(writer, func(t *testing.T) {
			const title = "示例声优甲のおやすみ"
			model, calls := creditModelFixture(t)
			s, host, admin, listener := translationHTTPFixture(t)
			seedPrefillCard(t, s, 1, "Example first episode")
			seedPrefillCard(t, s, 2, "Example second episode")
			metadataReviewExec(t, s.db, `INSERT INTO catalog_series(id,title,source_id) VALUES(1,?,1)`, title)
			metadataReviewExec(t, s.db, `INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual'),(1,2,2,'manual')`)
			metadataReviewExec(t, s.db, `UPDATE personal_transfer_ref SET ref='s:00000000000000000000000000000001' WHERE series_id=1`)
			configurePrefillModel(t, host, admin, model.URL)
			request := func(language string) map[string]any {
				return translationRequest(t, host, listener, "POST", "/api/content-translations", string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": language})), 200)
			}
			if first := request("zh-cn"); first["cacheStatus"] != "stored" || first["text"] != "错误姓名の晚安" {
				t.Fatalf("initial series translation: %#v", first)
			}
			request("ja-jp")
			version := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]
			if writer == "review" {
				translationRequest(t, host, admin, "PATCH", "/api/catalog-series/1/user-state", `{"rating":4,"note":"Example series review"}`, 200)
			} else {
				backup := string(mustCreditJSON(t, map[string]any{"format": "kikoto", "conflict": "keep", "data": map[string]any{
					"format": "kikoto-user-data", "version": 2, "works": []any{map[string]any{
						"identity":        map[string]string{"ref": "s:00000000000000000000000000000001", "kind": "series", "title": title},
						"listeningStatus": "none", "rating": 4, "note": "Example series review"}}}}))
				result := translationRequest(t, host, admin, "POST", "/api/user-data/import", backup, 200)
				if result["importedWorks"] != float64(1) {
					t.Fatalf("series import did not register its evaluation: %#v", result)
				}
			}
			view := translationRequest(t, host, admin, "GET", "/api/catalog-series/1", "", 200)
			if view["workId"] == nil || len(view["episodes"].([]any)) != 2 {
				t.Fatalf("series registration changed its members: %#v", view)
			}
			assertReview(t, view, float64(4), "Example series review")
			if after := request("zh-cn"); after["cacheStatus"] != "hit" || after["text"] != "错误姓名の晚安" || calls.Load() != 1 {
				t.Fatalf("same-title registration invalidates unchanged Names: %#v; calls=%d", after, calls.Load())
			}
			if current := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]; current != version {
				t.Fatalf("unchanged Names changed the browser version: %v != %v", current, version)
			}
			coverage := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", 200))
			if coverage["zh-Hans"]["model"] != float64(1) || coverage["ja"]["native"] != float64(1) {
				t.Fatalf("same-name registration loses model/native coverage: %#v", coverage)
			}
		})
	}
}

func TestContentTranslationPersonalParentImportRefreshesSeriesCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, "Example first episode")
	seedPrefillCard(t, s, 2, "Example second episode")
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(10,'',?),(20,'RJ00000000','Example restored episode')`, title)
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series(id,title,work_id,source_id) VALUES(1,?,10,1)`, title)
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual'),(1,2,2,'manual')`)
	metadataReviewExec(t, s.db, `UPDATE personal_transfer_ref SET ref='s:00000000000000000000000000000001' WHERE series_id=1`)
	metadataReviewExec(t, s.db, `UPDATE personal_transfer_ref SET ref='w:00000000000000000000000000000020',object_kind='episode' WHERE work_id=20 AND is_primary=1`)
	translationRequest(t, host, admin, "PATCH", "/api/works/20/manual-overrides", `{"voiceActors":[{"name":"示例声优甲"}]}`, 200)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	if initial := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); initial["text"] != "错误姓名の晚安" {
		t.Fatalf("unrelated episode leaks its Names into the series: %#v", initial)
	}
	backup := string(mustCreditJSON(t, map[string]any{"format": "kikoto", "conflict": "keep", "data": map[string]any{
		"format": "kikoto-user-data", "version": 2, "works": []any{map[string]any{
			"identity": map[string]any{"ref": "w:00000000000000000000000000000020", "kind": "episode", "title": "Example restored episode",
				"parent": map[string]string{"ref": "s:00000000000000000000000000000001", "kind": "series", "title": title}},
			"listeningStatus": "none", "rating": 3, "note": "Example episode review"}}}}))
	result := translationRequest(t, host, admin, "POST", "/api/user-data/import", backup, 200)
	if result["importedWorks"] != float64(1) {
		t.Fatalf("explicit episode parent did not import: %#v", result)
	}
	view := translationRequest(t, host, admin, "GET", "/api/catalog-series/1", "", 200)
	found := false
	for _, episode := range view["episodes"].([]any) {
		if episode.(map[string]any)["workId"] == float64(20) {
			found = true
		}
	}
	if !found || view["workId"] != float64(10) || len(view["episodes"].([]any)) != 3 {
		t.Fatalf("explicit parent changed the identities or lost source members: %#v", view)
	}
	assertReview(t, translationRequest(t, host, admin, "GET", "/api/works/20?includeMedia=false", "", 200), float64(3), "Example episode review")
	search := translationRequest(t, host, listener, "GET", "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", 200)
	if search["total"] != float64(0) {
		t.Fatalf("old series Names remain searchable after parent import: %#v", search)
	}
	if current := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); current["text"] != "示例声优甲の晚安" || current["cacheStatus"] != "stored" {
		t.Fatalf("parent import did not refresh current series Names: %#v", current)
	}
	version := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]
	translationRequest(t, host, admin, "POST", "/api/user-data/import", backup, 200)
	if repeated := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); repeated["cacheStatus"] != "hit" || calls.Load() != 2 {
		t.Fatalf("repeated parent import invalidates the same Names: %#v; calls=%d", repeated, calls.Load())
	}
	if repeated := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", 200)["version"]; repeated != version {
		t.Fatalf("repeated parent import changes version: %v != %v", repeated, version)
	}
}
