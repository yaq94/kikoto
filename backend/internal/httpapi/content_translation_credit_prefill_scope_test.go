package httpapi

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yexca/kikoto/backend/internal/config"
	"github.com/yexca/kikoto/backend/internal/translation"
)

// The corpus page is a snapshot, not permission to send a later model request
// or write native coverage after its source becomes unreadable.
func TestTranslationPrefillRechecksSourceAfterEnumeration(t *testing.T) {
	for _, kind := range []string{"entry", "series"} {
		for _, change := range []struct{ name, statement string }{
			{"disabled", `UPDATE file_source SET enabled=0 WHERE id=1`},
			{"foreign_type", `UPDATE file_source SET source_type='localfs' WHERE id=1`},
		} {
			t.Run(kind+"/"+change.name, func(t *testing.T) {
				db := openMigratedTestDB(t)
				s := NewServer(db, config.Config{})
				seedPrefillCard(t, s, 1, "Example title")
				if kind == "series" {
					seedPrefillCard(t, s, 2, "Example episode")
					metadataReviewExec(t, db, `INSERT INTO catalog_series(id,title) VALUES(1,'Example series');
						INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence)
						VALUES(1,1,1,'manual'),(1,2,2,'manual')`)
				}
				ctx := context.Background()
				items, _, err := s.translationCorpusPage(ctx, translationPrefillCursor{Kind: kind, Field: "title"}, 4)
				if err != nil {
					t.Fatal(err)
				}
				if len(items) != 4 || items[0].EntityKind != kind {
					t.Fatalf("expected four admitted %s languages, got %#v", kind, items)
				}
				var calls atomic.Int32
				model := successfulPrefillModel(t, &calls)
				defer model.Close()
				cfg := prefillScopeConfig(t, s, model.URL)
				metadataReviewExec(t, db, change.statement)
				written, failures, err := s.translationPrefillItems(ctx, cfg, items)
				if err != nil {
					t.Fatal(err)
				}
				if calls.Load() != 0 || written != 0 {
					t.Errorf("revoked source: model calls=%d, writes=%d, want zero", calls.Load(), written)
				}
				assertPrefillScopeRetired(t, s, failures, 4)
			})
		}
	}
}

func TestTranslationPrefillRechecksSourceAfterQueueWait(t *testing.T) {
	db := openMigratedTestDB(t)
	s := NewServer(db, config.Config{})
	seedPrefillCard(t, s, 1, "Example title")
	var calls atomic.Int32
	model := successfulPrefillModel(t, &calls)
	defer model.Close()
	cfg := prefillScopeConfig(t, s, model.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	queue := s.contentTranslationQueue(cfg)
	started, released := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(released) }) }
	defer release()
	holderDone := make(chan error, 1)
	go func() {
		_, err := queue.Do(ctx, "synthetic-prefill-scope-holder", 10*time.Second, false, func(callCtx context.Context) (translation.Result, error) {
			close(started)
			select {
			case <-released:
				return translation.Result{}, nil
			case <-callCtx.Done():
				return translation.Result{}, callCtx.Err()
			}
		})
		holderDone <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal("queue holder did not start")
	}
	done := startPrefillScopeItem(ctx, s, cfg)
	for queue.Stats().Background != 1 {
		select {
		case <-ctx.Done():
			t.Fatal("prefill did not wait in the background queue")
		case <-time.After(time.Millisecond):
		}
	}
	metadataReviewExec(t, db, `UPDATE file_source SET enabled=0 WHERE id=1`)
	release()
	if err := <-holderDone; err != nil {
		t.Fatal(err)
	}
	result := waitPrefillScopeItem(t, ctx, done)
	if calls.Load() != 0 || result.written != 0 {
		t.Errorf("queued revoked source: model calls=%d, writes=%d, want zero", calls.Load(), result.written)
	}
	assertPrefillScopeRetired(t, s, result.failures, 1)
}

func TestTranslationPrefillSourceRevocationDiscardsInflightOutcome(t *testing.T) {
	for _, outcome := range []string{"success", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			db := openMigratedTestDB(t)
			s := NewServer(db, config.Config{})
			seedPrefillCard(t, s, 1, "Example title")
			started, released := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(func() { close(released) }) }
			model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-released:
				case <-r.Context().Done():
					return
				}
				if outcome == "failure" {
					http.Error(w, "synthetic model failure", http.StatusServiceUnavailable)
					return
				}
				_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"示例译文"},"finish_reason":"stop"}]}`))
			}))
			defer model.Close()
			defer release()
			cfg := prefillScopeConfig(t, s, model.URL)
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			done := startPrefillScopeItem(ctx, s, cfg)
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("model request did not start")
			}
			metadataReviewExec(t, db, `UPDATE file_source SET source_type='localfs' WHERE id=1`)
			release()
			result := waitPrefillScopeItem(t, ctx, done)
			if result.written != 0 {
				t.Errorf("revoked source persisted %d model rows", result.written)
			}
			assertPrefillScopeRetired(t, s, result.failures, 1)
		})
	}
}

func prefillScopeConfig(t *testing.T, s *Server, baseURL string) translation.Config {
	t.Helper()
	minFree, concurrency := int64(0), 1
	if _, err := translation.NewStore(s.db).Update(context.Background(), translation.Patch{
		BaseURL: &baseURL, MinFreeBytes: &minFree, Concurrency: &concurrency,
	}); err != nil {
		t.Fatal(err)
	}
	return mustTranslationConfig(t, s)
}

type prefillScopeResult struct {
	written  int
	failures map[string]error
	err      error
}

func startPrefillScopeItem(ctx context.Context, s *Server, cfg translation.Config) <-chan prefillScopeResult {
	done := make(chan prefillScopeResult, 1)
	go func() {
		written, failures, err := s.translationPrefillItems(ctx, cfg, []translationCorpusItem{{
			EntityKind: "entry", EntityID: 1, Field: "title", Language: "zh-Hans", SourceText: "Example title",
		}})
		done <- prefillScopeResult{written, failures, err}
	}()
	return done
}

func waitPrefillScopeItem(t *testing.T, ctx context.Context, done <-chan prefillScopeResult) prefillScopeResult {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		return result
	case <-ctx.Done():
		t.Fatal("prefill did not settle")
		return prefillScopeResult{}
	}
}

func assertPrefillScopeRetired(t *testing.T, s *Server, failures map[string]error, count int) {
	t.Helper()
	if len(failures) != count {
		t.Errorf("retired items=%d, want %d", len(failures), count)
	}
	for key, err := range failures {
		if !translation.CreditsChanged(err) {
			t.Errorf("item %s failure=%v, want retryable content change", key, err)
		}
	}
	for _, table := range []string{"content_translation", "translation_prefill_failure"} {
		var rows int
		if err := s.db.QueryRow(`SELECT count(*) FROM ` + table).Scan(&rows); err != nil {
			t.Fatal(err)
		}
		if rows != 0 {
			t.Errorf("source revocation left %d rows in %s", rows, table)
		}
	}
}
