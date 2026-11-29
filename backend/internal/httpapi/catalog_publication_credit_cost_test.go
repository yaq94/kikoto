package httpapi

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yexca/kikoto/backend/internal/config"
)

func TestCatalogPublicationCreditCleanupSeeksCommittedOperation(t *testing.T) {
	db, counter := openCatalogCountingTestDB(t)
	s := NewServer(db, config.Config{Mode: config.ModeProduction, RootUsername: "synthetic-editor", CacheRoot: t.TempDir()})
	createTestAdministrator(t, s, "synthetic-editor", "synthetic-password")
	host := httptest.NewServer(s.Routes())
	t.Cleanup(host.Close)
	reader := workReferenceLogin(t, host, "synthetic-editor")
	seedPrefillCard(t, s, 1, "Example Voice audio")
	metadataReviewExec(t, db, `INSERT INTO file_source(id,code,display_name,source_type) VALUES(2,'example_remote_b','Example Remote B','openlist')`)
	ctx, pending, err := s.beginCatalogPublication(context.Background(), 1, "synthetic:pending-credits")
	if err != nil {
		t.Fatal(err)
	}
	if err = s.storeCatalogSidecars(ctx, 1, catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"Example Voice"}}}}, "synthetic:pending-credits"); err != nil {
		t.Fatal(err)
	}
	// A retained preparing operation can contain many already prepared model ids.
	// A different source's empty commit must not traverse those identities.
	metadataReviewExec(t, db, `WITH RECURSIVE n(i) AS(SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<10000)
		INSERT INTO content_translation(cache_key,entity_kind,entity_id,entity_key,field,language,source_text,translated_text,origin,config_key)
		SELECT 'synthetic-old-credit-'||i,'entry',1,'folder-'||i,'directory','zh-Hans','Example Voice audio','Example old model','model','synthetic-old-config' FROM n`)
	metadataReviewExec(t, db, `INSERT INTO source_catalog_publication_entity(operation_id,entity_kind,entity_id,translation_prepared,media_prepared)
		SELECT ?,'credit_model',id,1,1 FROM content_translation WHERE origin='model'`, pending)
	otherCtx, committed, err := s.beginCatalogPublication(context.Background(), 2, "synthetic:empty-other-source")
	if err != nil {
		t.Fatal(err)
	}
	counter.reset()
	if err = s.commitCatalogPublication(otherCtx, committed); err != nil {
		t.Fatal(err)
	}
	checked := false
	for _, statement := range counter.snapshot() {
		if strings.Contains(statement, "DELETE FROM source_catalog_publication_entity WHERE (operation_id,entity_kind,entity_id) IN") {
			for _, step := range queryPlan(t, db, statement) {
				if strings.Contains(step, "e ") && !strings.Contains(step, "operation_id=?") {
					t.Fatalf("snapshot cleanup traverses a preparing operation's identities: %s", step)
				}
			}
		}
		if !strings.Contains(statement, "credit.entity_id") || !strings.Contains(statement, "operation.state='committed'") || !strings.Contains(statement, "LIMIT 64") {
			continue
		}
		checked = true
		plan := queryPlan(t, db, statement)
		for _, step := range plan {
			if strings.Contains(step, "credit ") && !strings.Contains(step, "operation_id=?") {
				t.Fatalf("cleanup reads preparing model identities instead of seeking a committed operation: %s", step)
			}
		}
	}
	if !checked {
		t.Fatal("publication did not execute its credit cleanup read")
	}
	card := translationRequest(t, host, reader, "GET", "/api/source-catalog/1", "", 200)
	if card["title"] != "Example Voice audio" {
		t.Fatalf("another source's cleanup changed a preparing card: %#v", card)
	}
}
