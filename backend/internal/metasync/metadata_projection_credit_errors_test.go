package metasync

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/yexca/kikoto/backend/internal/testfixture"
)

func TestMetadataProjectionIsolatesInvalidCreditsAndRetainsRetry(t *testing.T) {
	db := openTestDB(t)
	exec := func(query string, args ...any) int64 {
		t.Helper()
		result, err := db.Exec(query, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := result.LastInsertId()
		return id
	}
	exec("DELETE FROM work")
	var provider int64
	if err := db.QueryRow("SELECT id FROM metadata_provider WHERE code='dlsite'").Scan(&provider); err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for ordinal := 0; ordinal < 2; ordinal++ {
		code := testfixture.WorkCode(testfixture.PrefixRJ, ordinal)
		work := exec("INSERT INTO work(primary_code,title) VALUES (?,'Synthetic original')", code)
		ids = append(ids, work)
		logical := exec("INSERT INTO logical_work(canonical_work_id,canonical_code) VALUES (?,?)", work, code)
		exec("INSERT INTO work_edition(work_id,logical_work_id,provider_id,primary_code,is_canonical) VALUES (?,?,?,?,1)", work, logical, provider, code)
		exec("INSERT INTO dlsite_metadata_variant(logical_work_id,work_id,provider_id,external_id,edition_language,request_locale,title) VALUES (?,?,?,?,'ja-jp','ja-jp','Synthetic projected')", logical, work, provider, code)
		raw := `{}`
		if ordinal == 0 {
			raw = "invalid synthetic json"
		}
		exec("INSERT INTO metadata_snapshot(work_id,provider_id,external_id,snapshot_json) VALUES (?,?,?,?)", work, provider, code, raw)
	}
	err := ProjectDLsiteMetadata(context.Background(), db, nil)
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("work %d", ids[0])) {
		t.Fatalf("invalid work lacks a locatable failure: %v", err)
	}
	var badTitle, goodTitle string
	if err := db.QueryRow("SELECT title FROM work WHERE id=?", ids[0]).Scan(&badTitle); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT title FROM work WHERE id=?", ids[1]).Scan(&goodTitle); err != nil {
		t.Fatal(err)
	}
	if badTitle != "Synthetic original" || goodTitle != "Synthetic projected" {
		t.Fatalf("bad title=%q good title=%q", badTitle, goodTitle)
	}
	var pending, complete int
	if err := db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM app_setting WHERE key='metadata_projection_pending'),
		(SELECT COUNT(*) FROM app_setting WHERE key='metadata_tag_projection_version')`).Scan(&pending, &complete); err != nil {
		t.Fatal(err)
	}
	if pending != 1 || complete != 0 {
		t.Fatalf("pending=%d complete=%d", pending, complete)
	}
	exec("UPDATE metadata_snapshot SET snapshot_json='{}' WHERE work_id=?", ids[0])
	if err := BackfillMetadataTags(context.Background(), db, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT title FROM work WHERE id=?", ids[0]).Scan(&badTitle); err != nil || badTitle != "Synthetic projected" {
		t.Fatalf("repaired title=%q error=%v", badTitle, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM app_setting WHERE key='metadata_projection_pending'").Scan(&pending); err != nil || pending != 0 {
		t.Fatalf("retry remains pending=%d error=%v", pending, err)
	}
}
