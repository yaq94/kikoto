package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"testing"
)

func seedSharedPublicationCreditSeries(t *testing.T, s *Server, host *httptest.Server, admin *http.Cookie) {
	t.Helper()
	for i, title := range []string{"Example A episode 1", "Example A episode 2", "Example B episode 1", "Example B episode 2", "Example independent title"} {
		seedPrefillCard(t, s, int64(i+1), title)
	}
	metadataReviewExec(t, s.db, `INSERT INTO file_source(id,code,display_name,source_type) VALUES(2,'example_remote_b','Example Remote B','openlist')`)
	metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET file_source_id=2 WHERE id IN (3,4)`)
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title) VALUES(11,'',?),(12,'','Example B series')`, "示例声优甲のおやすみ")
	metadataReviewExec(t, s.db, `INSERT INTO logical_work(id,canonical_work_id) VALUES(11,11),(12,12)`)
	metadataReviewExec(t, s.db, `INSERT INTO work_edition(work_id,logical_work_id,primary_code,is_canonical) VALUES(11,11,'',1),(12,12,'',1)`)
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series(id,title,work_id,source_id) VALUES(1,?,11,1),(2,'Example B series',12,2)`, "示例声优甲のおやすみ")
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence) VALUES(1,1,1,'manual'),(1,2,2,'manual'),(2,3,1,'manual'),(2,4,2,'manual')`)
	link := translationRequest(t, host, admin, "POST", "/api/shared-associations/previews", `{"left":{"kind":"series","id":1},"right":{"kind":"series","id":2}}`, http.StatusCreated)
	path := "/api/shared-associations/" + strconv.Itoa(int(link["id"].(float64))) + "/start"
	link = translationRequest(t, host, admin, "POST", path, string(mustCreditJSON(t, map[string]any{"version": link["version"]})), http.StatusOK)
	if link["status"] != "completed" {
		t.Fatalf("shared series association did not complete: %#v", link)
	}
}

func TestContentTranslationPublicationRetiresSharedPeerCredits(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, calls := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedSharedPublicationCreditSeries(t, s, host, admin)
	configurePrefillModel(t, host, admin, model.URL)
	request := func(language string) map[string]any {
		return translationRequest(t, host, listener, "POST", "/api/content-translations",
			string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": language})), http.StatusOK)
	}
	if first := request("zh-cn"); first["cacheStatus"] != "stored" || first["text"] != "错误姓名の晚安" {
		t.Fatalf("initial shared title: %#v", first)
	}
	if native := request("ja-jp"); native["status"] != "native" {
		t.Fatalf("shared origin title was not stored as native: %#v", native)
	}
	independentBody := `{"catalogEntryId":5,"field":"title","text":"Example independent title","language":"zh-cn"}`
	translationRequest(t, host, listener, "POST", "/api/content-translations", independentBody, http.StatusOK)
	before := translationRequest(t, host, listener, "GET", "/api/catalog-series/1", "", http.StatusOK)
	if len(before["episodes"].([]any)) != 4 || before["workId"] != float64(11) {
		t.Fatalf("two-source series members were not published: %#v", before)
	}
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 2, "synthetic:peer-credits")
	if err != nil {
		t.Fatal(err)
	}
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{RelativePath: "readme.txt", VoiceActors: []string{"示例声优甲"}}}}
	if err = s.storeCatalogSidecars(ctx, 3, credits, "synthetic:peer-credits"); err != nil {
		t.Fatal(err)
	}
	if preparing := request("zh-cn"); preparing["cacheStatus"] != "hit" || preparing["text"] != "错误姓名の晚安" {
		t.Fatalf("unpublished peer changed the public title: %#v", preparing)
	}
	if err = s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	search := translationRequest(t, host, listener, "GET", "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", http.StatusOK)
	if search["total"] != float64(0) {
		t.Errorf("shared peer's retired names remain searchable: %#v", search)
	}
	coverage := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", http.StatusOK))
	if coverage["zh-Hans"]["model"] != float64(1) || coverage["ja"]["native"] != float64(1) {
		t.Errorf("shared peer coverage retained an obsolete model or lost native: %#v", coverage)
	}
	if after := request("zh-cn"); after["cacheStatus"] != "stored" || after["text"] != "示例声优甲の晚安" {
		t.Errorf("published peer reused old title names: %#v", after)
	}
	if independent := translationRequest(t, host, listener, "POST", "/api/content-translations", independentBody, http.StatusOK); independent["cacheStatus"] != "hit" {
		t.Errorf("publication invalidated an unrelated model: %#v", independent)
	}
	if calls.Load() != 3 {
		t.Errorf("model calls=%d, want two originals and one shared peer refresh", calls.Load())
	}
}

func TestContentTranslationPublicationSharedPeersStayWithinWriteBudget(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, _ := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedSharedPublicationCreditSeries(t, s, host, admin)
	// The association route establishes the identity; the additional fixtures
	// represent already associated, source-less series with no extra work codes.
	metadataReviewExec(t, s.db, `WITH RECURSIVE n(id) AS(SELECT 20 UNION ALL SELECT id+1 FROM n WHERE id<89)
		INSERT INTO work(id,primary_code,title) SELECT id,'','Example peer series '||id FROM n`)
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series(id,title,work_id)
		SELECT id,title,id FROM work WHERE id BETWEEN 20 AND 89`)
	metadataReviewExec(t, s.db, `INSERT INTO shared_identity_member(work_id,identity_work_id,operation_id)
		SELECT id,11,(SELECT operation_id FROM shared_identity_member WHERE identity_work_id=11 LIMIT 1)
		FROM work WHERE id BETWEEN 20 AND 89`)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	translationRequest(t, host, listener, "POST", "/api/content-translations", body, http.StatusOK)
	metadataReviewExec(t, s.db, `CREATE TABLE synthetic_peer_batch_key(id INTEGER PRIMARY KEY);
		CREATE TABLE synthetic_peer_batch_peak(n INTEGER NOT NULL); INSERT INTO synthetic_peer_batch_peak VALUES(0);
		CREATE TRIGGER synthetic_peer_batch_reset AFTER UPDATE OF operation_id ON source_catalog_publication_writer
		WHEN NEW.operation_id>0 BEGIN DELETE FROM synthetic_peer_batch_key; END;
		CREATE TRIGGER synthetic_peer_batch_insert AFTER INSERT ON source_catalog_publication_entity
		WHEN NEW.entity_kind='series' AND (SELECT operation_id FROM source_catalog_publication_writer WHERE id=1)>0
		BEGIN
			INSERT OR IGNORE INTO synthetic_peer_batch_key VALUES(NEW.entity_id);
			UPDATE synthetic_peer_batch_peak SET n=max(n,(SELECT count(*) FROM synthetic_peer_batch_key));
			SELECT CASE WHEN (SELECT count(*) FROM synthetic_peer_batch_key)>64 THEN RAISE(ABORT,'peer batch exceeded 64 keys') END;
		END;
		CREATE TRIGGER synthetic_peer_batch_cursor AFTER UPDATE OF after_location_id,media_prepared ON source_catalog_publication_entity
		WHEN NEW.entity_kind='series' AND (SELECT operation_id FROM source_catalog_publication_writer WHERE id=1)>0
		BEGIN
			INSERT OR IGNORE INTO synthetic_peer_batch_key VALUES(NEW.entity_id);
			UPDATE synthetic_peer_batch_peak SET n=max(n,(SELECT count(*) FROM synthetic_peer_batch_key));
			SELECT CASE WHEN (SELECT count(*) FROM synthetic_peer_batch_key)>64 THEN RAISE(ABORT,'peer batch exceeded 64 keys') END;
		END;`)
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 2, "synthetic:peer-budget")
	if err != nil {
		t.Fatal(err)
	}
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}}
	if err = s.storeCatalogSidecars(ctx, 3, credits, "synthetic:peer-budget"); err != nil {
		t.Fatal(err)
	}
	checks := 0
	ctx = context.WithValue(ctx, catalogPublicationResourceGuardKey{}, func() error {
		checks++
		if checks > 48 {
			return fmt.Errorf("shared peer publication exceeded 48 writer checks")
		}
		return nil
	})
	if err = s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	if after := translationRequest(t, host, listener, "POST", "/api/content-translations", body, http.StatusOK); after["cacheStatus"] != "stored" || after["text"] != "示例声优甲の晚安" {
		t.Fatalf("bounded publication did not refresh the shared title: %#v", after)
	}
	var peak int
	if err = s.db.QueryRow(`SELECT n FROM synthetic_peer_batch_peak`).Scan(&peak); err != nil {
		t.Fatal(err)
	}
	if peak < 2 || peak > 64 {
		t.Fatalf("shared peer writer peak=%d, budget 64", peak)
	}
	t.Logf("shared_peer_writer_checks=%d peak_keys=%d", checks, peak)
}

func TestContentTranslationPublicationSharedPeerPreparationKeepsPublicSnapshot(t *testing.T) {
	const title = "示例声优甲のおやすみ"
	model, _ := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedSharedPublicationCreditSeries(t, s, host, admin)
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	translationRequest(t, host, listener, "POST", "/api/content-translations", body, http.StatusOK)
	version := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", http.StatusOK)["version"]
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 2, "synthetic:peer-marker")
	if err != nil {
		t.Fatal(err)
	}
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}}
	if err = s.storeCatalogSidecars(ctx, 3, credits, "synthetic:peer-marker"); err != nil {
		t.Fatal(err)
	}
	metadataReviewExec(t, s.db, `CREATE TRIGGER synthetic_peer_marker_failure BEFORE UPDATE OF state ON source_catalog_publication
		WHEN NEW.state='committed' BEGIN SELECT RAISE(ABORT,'synthetic marker failure'); END`)
	if err = s.commitCatalogPublication(ctx, operation); err == nil {
		t.Fatal("publication ignored the marker failure")
	}
	if preparing := translationRequest(t, host, listener, "POST", "/api/content-translations", body, http.StatusOK); preparing["cacheStatus"] != "hit" || preparing["text"] != "错误姓名の晚安" {
		t.Errorf("prepared peer changed the public title before its marker: %#v", preparing)
	}
	searchPath := "/api/remote-sources/1/works?lang=zh-cn&q=" + url.QueryEscape("错误姓名")
	if search := translationRequest(t, host, listener, "GET", searchPath, "", http.StatusOK); search["total"] != float64(1) {
		t.Errorf("prepared peer changed public search before its marker: %#v", search)
	}
	coverage := prefillLanguageRows(t, translationRequest(t, host, admin, "GET", "/api/settings/translation/prefill", "", http.StatusOK))
	if coverage["zh-Hans"]["model"] != float64(1) {
		t.Errorf("prepared peer changed public coverage before its marker: %#v", coverage)
	}
	if preparingVersion := translationRequest(t, host, listener, "GET", "/api/content-translations/version", "", http.StatusOK)["version"]; preparingVersion != version {
		t.Errorf("failed marker changed the browser version: %v != %v", preparingVersion, version)
	}
	// A successful old-public result arriving after preparation must reset this
	// peer's ownership cursor, so retry retires it alongside the earlier model.
	lateBody := string(mustCreditJSON(t, map[string]any{"seriesId": 1, "field": "title", "text": title, "language": "en-us"}))
	if late := translationRequest(t, host, listener, "POST", "/api/content-translations", lateBody, http.StatusOK); late["cacheStatus"] != "stored" || late["text"] != "错误姓名の晚安" {
		t.Fatalf("old-public late model did not reach the peer: %#v", late)
	}
	metadataReviewExec(t, s.db, `DROP TRIGGER synthetic_peer_marker_failure`)
	if err = s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	if search := translationRequest(t, host, listener, "GET", searchPath, "", http.StatusOK); search["total"] != float64(0) {
		t.Errorf("resumed marker left the old shared peer searchable: %#v", search)
	}
	if after := translationRequest(t, host, listener, "POST", "/api/content-translations", body, http.StatusOK); after["cacheStatus"] != "stored" || after["text"] != "示例声优甲の晚安" {
		t.Errorf("resumed marker did not replace the old peer result: %#v", after)
	}
	if after := translationRequest(t, host, listener, "POST", "/api/content-translations", lateBody, http.StatusOK); after["cacheStatus"] != "stored" || after["text"] != "示例声优甲の晚安" {
		t.Errorf("resumed marker kept the peer's late old model: %#v", after)
	}
}
