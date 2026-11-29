package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const publicationWindowTitle = "示例声优甲のおやすみ"

func publicationWindowModel(t *testing.T) (*httptest.Server, <-chan struct{}, func()) {
	t.Helper()
	started, released := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	var once sync.Once
	release := func() { once.Do(func() { close(released) }) }
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || len(payload.Messages) != 1 {
			t.Error("invalid model request")
			return
		}
		_, text, _ := strings.Cut(payload.Messages[0].Content, "\n\n")
		if strings.Contains(text, "示例声优甲") && first.CompareAndSwap(false, true) {
			close(started)
			select {
			case <-released:
			case <-r.Context().Done():
				return
			}
		}
		text = strings.NewReplacer("示例声优甲", "错误姓名", "おやすみ", "晚安").Replace(text)
		_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": text}, "finish_reason": "stop"}}})
	}))
	t.Cleanup(model.Close)
	t.Cleanup(release)
	return model, started, release
}

type publicationWindowResponse struct {
	status int
	body   map[string]any
	err    error
}

func publicationWindowHTTPRequest(host *httptest.Server, cookie *http.Cookie, method, path, body string) publicationWindowResponse {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, host.URL+path, strings.NewReader(body))
	if err != nil {
		return publicationWindowResponse{err: err}
	}
	req.AddCookie(cookie)
	req.Header.Set("Content-Type", "application/json")
	res, err := host.Client().Do(req)
	if err != nil {
		return publicationWindowResponse{err: err}
	}
	defer func() { _ = res.Body.Close() }()
	result := publicationWindowResponse{status: res.StatusCode}
	result.err = json.NewDecoder(res.Body).Decode(&result.body)
	return result
}

func publicationWindowAsyncRequest(host *httptest.Server, cookie *http.Cookie) <-chan publicationWindowResponse {
	done := make(chan publicationWindowResponse, 1)
	go func() {
		done <- publicationWindowHTTPRequest(host, cookie, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`)
	}()
	return done
}

func awaitPublicationWindow(t *testing.T, done <-chan publicationWindowResponse) publicationWindowResponse {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		return result
	case <-time.After(10 * time.Second):
		t.Fatal("translation response did not complete")
		return publicationWindowResponse{}
	}
}

func stagePublicationWindowCredits(t *testing.T, s *Server) (context.Context, int64) {
	t.Helper()
	ctx, operation, err := s.beginCatalogPublication(context.Background(), 1, "synthetic:publication-window")
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.execCatalogWrite(ctx, `UPDATE source_catalog_entry SET sidecar_json=? WHERE id=1`, string(mustCreditJSON(t, catalogSidecarCache{Sidecars: []catalogSidecarMeta{{VoiceActors: []string{"示例声优甲"}}}})))
	if err != nil {
		t.Fatal(err)
	}
	return ctx, operation
}

func seedPublicationWindowControls(t *testing.T, s *Server, host *httptest.Server, admin, listener *http.Cookie, modelURL string) {
	t.Helper()
	seedPrefillCard(t, s, 1, publicationWindowTitle)
	seedPrefillCard(t, s, 2, "Example unrelated audio")
	configurePrefillModel(t, host, admin, modelURL)
	translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"ja-jp"}`, 200)
	translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":2,"field":"title","text":"Example unrelated audio","language":"zh-cn"}`, 200)
}

func TestContentTranslationPublicationRepreparesLateOldCreditResult(t *testing.T) {
	model, started, release := publicationWindowModel(t)
	defer release()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPublicationWindowControls(t, s, host, admin, listener, model.URL)
	old := publicationWindowAsyncRequest(host, listener)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("old public Names did not reach the model")
	}
	ctx, operation := stagePublicationWindowCredits(t, s)
	metadataReviewExec(t, s.db, `CREATE TRIGGER synthetic_credit_marker_pause BEFORE UPDATE OF state ON source_catalog_publication WHEN NEW.state='committed' BEGIN SELECT RAISE(ABORT,'synthetic marker pause'); END`)
	if err := s.commitCatalogPublication(ctx, operation); err == nil || !strings.Contains(err.Error(), "synthetic marker pause") {
		t.Fatalf("marker fault did not hold publication: %v", err)
	}
	release()
	late := awaitPublicationWindow(t, old)
	if late.status != http.StatusOK || late.body["cacheStatus"] != "stored" || late.body["text"] != "错误姓名の晚安" {
		t.Fatalf("preparing candidate changed the public translation: %#v", late)
	}
	searchPath := "/api/remote-sources/1/works?lang=zh-cn&q=" + url.QueryEscape("错误姓名")
	if during := translationRequest(t, host, listener, http.MethodGet, searchPath, "", 200); during["total"] != float64(1) {
		t.Fatalf("late public result is not searchable before marker: %#v", during)
	}
	metadataReviewExec(t, s.db, `DROP TRIGGER synthetic_credit_marker_pause`)
	if err := s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	if after := translationRequest(t, host, listener, http.MethodGet, searchPath, "", 200); after["total"] != float64(0) {
		t.Fatalf("publication did not retire the late old-Names result: %#v", after)
	}
	coverage := prefillLanguageRows(t, translationRequest(t, host, admin, http.MethodGet, "/api/settings/translation/prefill", "", 200))
	if coverage["zh-Hans"]["model"] != float64(1) || coverage["ja"]["native"] != float64(1) {
		t.Fatalf("publication retires unrelated or native rows: %#v", coverage)
	}
	current := translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
	if current["cacheStatus"] != "stored" || current["text"] != "示例声优甲の晚安" {
		t.Fatalf("current Names reused the late result: %#v", current)
	}
}

func TestContentTranslationPublicationRejectsOldCreditResponseAfterMarker(t *testing.T) {
	model, started, release := publicationWindowModel(t)
	defer release()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPublicationWindowControls(t, s, host, admin, listener, model.URL)
	old := publicationWindowAsyncRequest(host, listener)
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("old public Names did not reach the model")
	}
	ctx, operation := stagePublicationWindowCredits(t, s)
	if err := s.commitCatalogPublication(ctx, operation); err != nil {
		t.Fatal(err)
	}
	release()
	late := awaitPublicationWindow(t, old)
	if late.status != http.StatusConflict || late.body["code"] != "translation_content_changed" || late.body["retryable"] != true {
		t.Fatalf("old-Names response is usable after publication: %#v", late)
	}
	search := translationRequest(t, host, listener, http.MethodGet, "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", 200)
	if search["total"] != float64(0) {
		t.Fatalf("rejected old response enters search: %#v", search)
	}
	coverage := prefillLanguageRows(t, translationRequest(t, host, admin, http.MethodGet, "/api/settings/translation/prefill", "", 200))
	if coverage["zh-Hans"]["model"] != float64(1) || coverage["zh-Hans"]["missing"] != float64(1) || coverage["ja"]["native"] != float64(1) {
		t.Fatalf("rejected response changes current coverage or controls: %#v", coverage)
	}
	for _, expectedCache := range []string{"stored", "hit"} {
		current := translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
		if current["cacheStatus"] != expectedCache || current["text"] != "示例声优甲の晚安" {
			t.Fatalf("current Names cannot replace the rejected response: %#v", current)
		}
	}
}

func TestContentTranslationPublicationCleanupKeepsNewCreditResult(t *testing.T) {
	model, _ := creditModelFixture(t)
	s, host, admin, listener := translationHTTPFixture(t)
	seedPublicationWindowControls(t, s, host, admin, listener, model.URL)
	old := translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
	if old["text"] != "错误姓名の晚安" {
		t.Fatalf("initial unprotected cache: %#v", old)
	}
	initialVersion := translationRequest(t, host, listener, http.MethodGet, "/api/content-translations/version", "", 200)["version"]
	ctx, operation := stagePublicationWindowCredits(t, s)
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	marker, cleanup := make(chan struct{}), make(chan struct{})
	var markOnce, cleanupOnce sync.Once
	releaseCleanup := func() { cleanupOnce.Do(func() { close(cleanup) }) }
	defer releaseCleanup()
	// The production guard runs before acquiring the next write transaction.
	// Wait only once the public version proves that the marker has committed;
	// the paused cleanup owns neither a connection nor the SQLite writer lock.
	guarded := context.WithValue(ctx, catalogPublicationResourceGuardKey{}, func() error {
		view := publicationWindowHTTPRequest(host, listener, http.MethodGet, "/api/content-translations/version", "")
		if view.err != nil {
			return view.err
		}
		if view.status != http.StatusOK || view.body["version"] == nil {
			return fmt.Errorf("public version read failed: status=%d body=%v", view.status, view.body)
		}
		if view.body["version"] == initialVersion {
			return nil
		}
		markOnce.Do(func() { close(marker) })
		select {
		case <-cleanup:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	done := make(chan error, 1)
	go func() { done <- s.commitCatalogPublication(guarded, operation) }()
	select {
	case <-marker:
	case err := <-done:
		t.Fatalf("publication did not reach the cleanup window: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("publication marker did not become readable")
	}
	search := translationRequest(t, host, listener, http.MethodGet, "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", 200)
	if search["total"] != float64(0) {
		t.Fatalf("old-Names result remains searchable at marker: %#v", search)
	}
	// Recomputing source availability must not revive a model retired by Names.
	// This update is reachable while a committed publication awaits cleanup.
	for _, enabled := range []bool{false, true} {
		input := string(mustCreditJSON(t, map[string]any{"displayName": "Example Source", "sourceType": "openlist", "enabled": enabled,
			"config":   map[string]any{"openListRoots": []string{"/" + publicationWindowTitle, "/Example unrelated audio"}},
			"endpoint": map[string]string{"baseUrl": "https://source.example.invalid", "apiUrl": "https://source.example.invalid"}}))
		translationRequest(t, host, admin, http.MethodPatch, "/api/file-sources/1", input, 200)
	}
	short := translationRequest(t, host, listener, http.MethodGet, "/api/remote-sources/1/works?lang=zh-cn&q="+url.QueryEscape("错误"), "", 200)
	if short["total"] != float64(0) {
		t.Fatalf("source refresh revives retired Names in short search: %#v", short)
	}
	coverage := prefillLanguageRows(t, translationRequest(t, host, admin, http.MethodGet, "/api/settings/translation/prefill", "", 200))
	if coverage["zh-Hans"]["model"] != float64(1) || coverage["ja"]["native"] != float64(1) {
		t.Errorf("marker coverage counts stale models or loses native: %#v", coverage)
	}
	current := translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
	if current["cacheStatus"] != "stored" || current["text"] != "示例声优甲の晚安" {
		t.Fatalf("current Names cannot generate before cleanup: %#v", current)
	}
	releaseCleanup()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("released cleanup did not finish")
	}
	retained := translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":1,"field":"title","text":"示例声优甲のおやすみ","language":"zh-cn"}`, 200)
	if retained["cacheStatus"] != "hit" || retained["text"] != "示例声优甲の晚安" {
		t.Fatalf("cleanup deletes the current-Names replacement: %#v", retained)
	}
	unrelated := translationRequest(t, host, listener, http.MethodPost, "/api/content-translations", `{"catalogEntryId":2,"field":"title","text":"Example unrelated audio","language":"zh-cn"}`, 200)
	if unrelated["cacheStatus"] != "hit" {
		t.Fatalf("cleanup deletes unrelated cache: %#v", unrelated)
	}
	after := prefillLanguageRows(t, translationRequest(t, host, admin, http.MethodGet, "/api/settings/translation/prefill", "", 200))
	if after["zh-Hans"]["model"] != float64(2) || after["ja"]["native"] != float64(1) {
		t.Fatalf("cleanup changes current or native coverage: %#v", after)
	}
}
