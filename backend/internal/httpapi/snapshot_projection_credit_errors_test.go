package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/yexca/kikoto/backend/internal/translation"
)

func TestSnapshotProjectionIsolatesInvalidCreditsAndRetries(t *testing.T) {
	for _, raw := range []string{"invalid synthetic json", `{"product":[]}`, `{"product":{"maker_name":42}}`} {
		t.Run(raw, func(t *testing.T) {
			db := openMigratedTestDB(t)
			metadataReviewExec(t, db, "INSERT INTO work(id,primary_code,title) VALUES (1,'RJ00000000','Synthetic invalid'),(2,'RJ00000001','Synthetic valid')")
			insertProjectionSnapshot(t, db, 1, "2025-01-01 00:00:00", `{}`)
			s := &Server{db: db}
			if err := s.projectChangedSnapshots(context.Background()); err != nil {
				t.Fatal(err)
			}
			var beforeSnapshot int64
			if err := db.QueryRow("SELECT snapshot_id FROM work_snapshot_projection WHERE work_id=1 AND kind='voice_credit'").Scan(&beforeSnapshot); err != nil {
				t.Fatal(err)
			}
			insertProjectionSnapshot(t, db, 1, "2026-01-01 00:00:00", raw)
			insertProjectionSnapshot(t, db, 2, "2026-01-01 00:00:00", `{"creaters":{"voice_by":[{"name":"Synthetic voice"}]}}`)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			if err := s.projectChangedSnapshots(context.Background()); err != nil {
				t.Fatalf("invalid work blocked other projections: %v", err)
			}
			var badCredits, goodCredits, badMarkers int
			if err := db.QueryRow(`SELECT
				(SELECT COUNT(*) FROM work_credit WHERE work_id=1),
				(SELECT COUNT(*) FROM work_credit WHERE work_id=2),
				(SELECT COUNT(*) FROM work_snapshot_projection WHERE work_id=1 AND snapshot_id<>?)`, beforeSnapshot).Scan(&badCredits, &goodCredits, &badMarkers); err != nil {
				t.Fatal(err)
			}
			if badCredits != 1 || goodCredits != 1 || badMarkers != 0 {
				t.Fatalf("bad credits=%d good credits=%d bad completion markers=%d", badCredits, goodCredits, badMarkers)
			}
			if !strings.Contains(logs.String(), "work_id=1") || !strings.Contains(logs.String(), "snapshot_id=") {
				t.Fatalf("failure cannot be located: %s", logs.String())
			}
			if _, err := translation.LoadCreditNames(context.Background(), db, "work", 1); err == nil {
				t.Fatal("invalid evidence became readable to translation")
			}
			// Repair the same historical snapshot: no new snapshot id is required.
			metadataReviewExec(t, db, `UPDATE metadata_snapshot SET snapshot_json='{"creaters":{"voice_by":[{"name":"Synthetic repaired voice"}]}}' WHERE work_id=1`)
			if err := s.projectChangedSnapshots(context.Background()); err != nil {
				t.Fatal(err)
			}
			var repaired int
			if err := db.QueryRow("SELECT COUNT(*) FROM work_credit JOIN person ON person.id=work_credit.person_id WHERE work_id=1 AND person.display_name='Synthetic repaired voice'").Scan(&repaired); err != nil || repaired != 1 {
				t.Fatalf("historical snapshot retry credits=%d error=%v", repaired, err)
			}
		})
	}
}

func TestSnapshotProjectionPropagatesDatabaseFailure(t *testing.T) {
	db := openMigratedTestDB(t)
	metadataReviewExec(t, db, "INSERT INTO work(id,primary_code,title) VALUES (1,'RJ00000000','Synthetic valid')")
	insertProjectionSnapshot(t, db, 1, "2026-01-01 00:00:00", `{}`)
	metadataReviewExec(t, db, `CREATE TRIGGER synthetic_credit_failure BEFORE INSERT ON work_credit BEGIN SELECT RAISE(ABORT,'synthetic credit failure'); END`)
	s := &Server{db: db}
	if err := s.projectChangedVoiceCredits(context.Background()); err == nil || !strings.Contains(err.Error(), "synthetic credit failure") {
		t.Fatalf("database failure was hidden: %v", err)
	}
}

func TestSnapshotProjectionRollsBackCreditWritesWhenEvidenceBecomesInvalid(t *testing.T) {
	db := openMigratedTestDB(t)
	metadataReviewExec(t, db, "INSERT INTO work(id,primary_code,title) VALUES (1,'RJ00000000','Synthetic first'),(2,'RJ00000001','Synthetic second')")
	insertProjectionSnapshot(t, db, 1, "2026-01-01 00:00:00", `{"creaters":{"voice_by":[{"name":"Synthetic first voice"}]}}`)
	insertProjectionSnapshot(t, db, 2, "2026-01-01 00:00:00", `{"creaters":{"voice_by":[{"name":"Synthetic second voice"}]}}`)
	metadataReviewExec(t, db, `CREATE TRIGGER synthetic_invalid_credit_evidence AFTER INSERT ON work_credit WHEN new.work_id=1
		BEGIN UPDATE metadata_snapshot SET snapshot_json='invalid synthetic json' WHERE work_id=1; END`)
	s := &Server{db: db}
	if err := s.projectChangedVoiceCredits(context.Background()); err != nil {
		t.Fatal(err)
	}
	var first, second, markers int
	var raw string
	if err := db.QueryRow(`SELECT
		(SELECT COUNT(*) FROM work_credit WHERE work_id=1),
		(SELECT COUNT(*) FROM work_credit WHERE work_id=2),
		(SELECT COUNT(*) FROM work_snapshot_projection WHERE work_id=1),
		(SELECT snapshot_json FROM metadata_snapshot WHERE work_id=1)`).Scan(&first, &second, &markers, &raw); err != nil {
		t.Fatal(err)
	}
	if first != 0 || second != 1 || markers != 0 || !json.Valid([]byte(raw)) {
		t.Fatalf("partial invalid projection: first=%d second=%d markers=%d snapshot=%q", first, second, markers, raw)
	}
}

func TestContentTranslationRejectsInvalidSnapshotBeforeDispatch(t *testing.T) {
	model, calls := creditModelFixture(t)
	s, host, admin, viewer := translationHTTPFixture(t)
	metadataReviewExec(t, s.db, "INSERT INTO work(id,primary_code,title) VALUES (1,'RJ00000000','Example title')")
	insertProjectionSnapshot(t, s.db, 1, "2026-01-01 00:00:00", "invalid synthetic json")
	configurePrefillModel(t, host, admin, model.URL)
	result := translationRequest(t, host, viewer, http.MethodPost, "/api/content-translations",
		`{"workId":1,"field":"title","text":"Example title","language":"zh-cn"}`, http.StatusServiceUnavailable)
	if calls.Load() != 0 || result["code"] != "translation_content_unavailable" {
		t.Fatalf("invalid translation evidence dispatched: calls=%d result=%#v", calls.Load(), result)
	}
}
