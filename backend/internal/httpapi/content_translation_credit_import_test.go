package httpapi

import "testing"

func TestContentTranslationPersonalImportBindingRefreshesCatalogCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET sidecar_json=? WHERE id=1`, string(mustCreditJSON(t, catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}})))
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(11,'','Example series');
		INSERT INTO catalog_series(id,title,work_id) VALUES(1,'Example series',11);
		INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual');
		UPDATE personal_transfer_ref SET ref='c:00000000000000000000000000000001' WHERE catalog_entry_id=1;`)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"catalogEntryId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	if before := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); before["text"] != "示例声优甲の晚安" {
		t.Fatalf("sidecar names not protected: %#v", before)
	}
	backup := string(mustCreditJSON(t, map[string]any{"format": "kikoto", "conflict": "keep", "data": map[string]any{
		"format": "kikoto-user-data", "version": 2, "works": []any{map[string]any{
			"identity":        map[string]string{"ref": "c:00000000000000000000000000000001", "kind": "episode", "title": title},
			"listeningStatus": "none", "rating": 4, "note": "Example restored review"}}}}))
	result := translationRequest(t, host, admin, "POST", "/api/user-data/import", backup, 200)
	if result["importedWorks"] != float64(1) {
		t.Fatalf("import did not register the episode: %#v", result)
	}
	entry := translationRequest(t, host, admin, "GET", "/api/source-catalog/1", "", 200)
	if entry["workId"] == nil {
		t.Fatalf("missing registration: %#v", entry)
	}
	assertReview(t, entry, float64(4), "Example restored review")
	// A registered entry uses its work's names, not an unpublished source
	// sidecar. Reusing the pre-registration row would keep the wrong name set.
	if after := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); after["cacheStatus"] != "stored" || after["text"] != "错误姓名の晚安" {
		t.Errorf("import retained the pre-binding credit cache: %#v", after)
	}
	if calls.Load() != 2 {
		t.Errorf("model calls=%d, want exactly one registration refresh", calls.Load())
	}
}
