package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yexca/kikoto/backend/internal/testfixture"
)

const identityCreditTitle = "示例声优甲のおやすみ"

// These fixtures enter every identity mutation through authenticated routes.
// SQL only establishes the initial work, catalog and credit relationships.
type identityCreditHTTPFixture struct {
	s                 *Server
	host              *httptest.Server
	admin             *http.Cookie
	viewer            *http.Cookie
	calls             *atomic.Int32
	extraCorpusFields int
}

func newIdentityCreditHTTPFixture(t *testing.T) identityCreditHTTPFixture {
	t.Helper()
	model, calls := creditModelFixture(t)
	s, host, admin, viewer := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, identityCreditTitle)
	seedPrefillCard(t, s, 2, "Example second episode")
	seedPrefillCard(t, s, 3, "Example unrelated title")
	metadataReviewExec(t, s.db, `INSERT INTO work(id,primary_code,title,description)
		VALUES(1,?,?,?),(2,?,'Example unrelated title','')`, testfixture.WorkCode(testfixture.PrefixRJ, 0), identityCreditTitle, identityCreditTitle,
		testfixture.WorkCode(testfixture.PrefixRJ, 1))
	metadataReviewExec(t, s.db, `INSERT INTO catalog_series(id,title,source_id) VALUES(1,?,1)`, identityCreditTitle)
	metadataReviewExec(t, s.db, `UPDATE source_catalog_entry SET work_id=1 WHERE id=1;
		UPDATE source_catalog_entry SET work_id=2 WHERE id=3;
		INSERT INTO catalog_series_member(series_id,catalog_entry_id,position,evidence)
		VALUES(1,1,1,'manual'),(1,2,2,'manual');`)
	configurePrefillModel(t, host, admin, model.URL)
	return identityCreditHTTPFixture{s: s, host: host, admin: admin, viewer: viewer, calls: calls}
}

func (f identityCreditHTTPFixture) translate(t *testing.T, selector string, id int, field, text, language string) map[string]any {
	t.Helper()
	return translationRequest(t, f.host, f.viewer, http.MethodPost, "/api/content-translations",
		string(mustCreditJSON(t, map[string]any{selector: id, "field": field, "text": text, "language": language})), http.StatusOK)
}

func (f identityCreditHTTPFixture) affected(t *testing.T, text, cacheStatus string) {
	t.Helper()
	for _, slot := range []struct{ selector, field string }{
		{"workId", "title"}, {"workId", "description"}, {"catalogEntryId", "title"}, {"seriesId", "title"},
	} {
		result := f.translate(t, slot.selector, 1, slot.field, identityCreditTitle, "zh-cn")
		if result["text"] != text || result["cacheStatus"] != cacheStatus {
			t.Errorf("%s %s translation = %#v, want %q (%s)", slot.selector, slot.field, result, text, cacheStatus)
		}
	}
}

func (f identityCreditHTTPFixture) version(t *testing.T) any {
	t.Helper()
	return translationRequest(t, f.host, f.viewer, http.MethodGet, "/api/content-translations/version", "", http.StatusOK)["version"]
}

func (f identityCreditHTTPFixture) coverage(t *testing.T, model, missing int) {
	t.Helper()
	missing += f.extraCorpusFields
	rows := prefillLanguageRows(t, translationRequest(t, f.host, f.admin, http.MethodGet, "/api/settings/translation/prefill", "", http.StatusOK))
	if rows["zh-Hans"]["model"] != float64(model) || rows["zh-Hans"]["missing"] != float64(missing) || rows["ja"]["native"] != float64(4) {
		t.Errorf("coverage = %#v, want zh-Hans model=%d missing=%d and four native fields", rows, model, missing)
	}
}

func (f identityCreditHTTPFixture) voice(t *testing.T, id int, name string) any {
	t.Helper()
	detail := translationRequest(t, f.host, f.viewer, http.MethodGet, "/api/works/"+strconv.Itoa(id)+"?includeMedia=false", "", http.StatusOK)
	voices, ok := detail["voiceCredits"].([]any)
	if !ok || len(voices) != 1 {
		t.Fatalf("work %d voice credits = %#v", id, detail["voiceCredits"])
	}
	voice := voices[0].(map[string]any)
	if voice["displayName"] != name {
		t.Errorf("work %d voice = %#v, want %q", id, voice, name)
	}
	return voice["personId"]
}

func TestContentTranslationPersonProviderRenameRefreshesOtherWorkCredits(t *testing.T) {
	f := newIdentityCreditHTTPFixture(t)
	f.extraCorpusFields = 1
	var name atomic.Value
	name.Store("Example Voice")
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var id int
		var code, title string
		switch r.URL.Path {
		case "/api/workInfo/RJ00000000":
			id, code, title = 1, "RJ00000000", identityCreditTitle
		case "/api/workInfo/RJ00000002":
			id, code, title = 4, "RJ00000002", "Example refresh trigger"
		default:
			t.Errorf("unexpected provider path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id": id, "source_id": code, "title": title,
			"vas": []any{map[string]any{"id": "1", "name": name.Load()}}, "tags": []any{}})
	}))
	t.Cleanup(provider.Close)
	metadataReviewExec(t, f.s.db, `INSERT INTO work(id,primary_code,title) VALUES(4,?,'Example refresh trigger')`, testfixture.WorkCode(testfixture.PrefixRJ, 2))
	metadataReviewExec(t, f.s.db, `INSERT INTO file_source(id,code,display_name,source_type) VALUES(2,'example_remote_a','Example Remote A','kikoeru_compatible');
		INSERT INTO app_setting(key,value_json) VALUES('remote_request_delay_base_seconds','0'),('remote_request_delay_random_seconds','0');`)
	metadataReviewExec(t, f.s.db, `INSERT INTO file_source_endpoint(file_source_id,base_url,api_url) VALUES(2,?,?)`, provider.URL, provider.URL)
	f.runWorkflow(t, "/api/works/1/metadata-sync", `{"sourceId":2}`)
	f.runWorkflow(t, "/api/works/4/metadata-sync", `{"sourceId":2}`)
	translationRequest(t, f.host, f.admin, http.MethodPatch, "/api/works/1/manual-overrides",
		string(mustCreditJSON(t, map[string]any{"description": identityCreditTitle})), http.StatusOK)
	person := f.voice(t, 1, "Example Voice")
	if f.voice(t, 4, "Example Voice") != person {
		t.Fatal("the same provider voice id did not resolve to one person")
	}
	before := f.prime(t)
	name.Store("示例声优甲")
	// Refresh only the second work: work 1 and its entry/series must follow
	// the shared person's rename even though their own snapshots did not change.
	f.runWorkflow(t, "/api/works/4/metadata-sync", `{"sourceId":2}`)
	if f.voice(t, 1, "示例声优甲") != person || f.voice(t, 4, "示例声优甲") != person {
		t.Error("provider rename changed person identity")
	}
	f.invalidated(t, before)
	f.affected(t, "示例声优甲の晚安", "stored")
	before, calls := f.version(t), f.calls.Load()
	f.runWorkflow(t, "/api/works/4/metadata-sync", `{"sourceId":2}`)
	f.affected(t, "示例声优甲の晚安", "hit")
	f.coverage(t, 6, 1)
	if f.version(t) != before || f.calls.Load() != calls {
		t.Error("same provider voice name invalidated current translations")
	}
}

func (f identityCreditHTTPFixture) prime(t *testing.T) any {
	t.Helper()
	f.affected(t, "错误姓名の晚安", "stored")
	for _, slot := range []struct{ selector, field string }{
		{"workId", "title"}, {"workId", "description"}, {"catalogEntryId", "title"}, {"seriesId", "title"},
	} {
		result := f.translate(t, slot.selector, 1, slot.field, identityCreditTitle, "ja-jp")
		if result["text"] != identityCreditTitle || result["status"] != "native" {
			t.Fatalf("native field = %#v", result)
		}
	}
	f.translate(t, "catalogEntryId", 3, "title", "Example unrelated title", "zh-cn")
	f.translate(t, "workId", 2, "title", "Example unrelated title", "zh-cn")
	f.coverage(t, 6, 1)
	f.search(t, true)
	return f.version(t)
}

func (f identityCreditHTTPFixture) search(t *testing.T, present bool) {
	t.Helper()
	for _, path := range []string{"/api/works", "/api/remote-sources/1/works"} {
		result := translationRequest(t, f.host, f.viewer, http.MethodGet, path+"?lang=zh-cn&q="+url.QueryEscape("错误姓名"), "", http.StatusOK)
		total, ok := result["total"].(float64)
		if !ok || (total > 0) != present {
			t.Errorf("%s obsolete translation search = %#v, want present=%t", path, result, present)
		}
	}
}

func (f identityCreditHTTPFixture) invalidated(t *testing.T, before any) {
	t.Helper()
	if f.version(t) == before {
		t.Error("identity mutation left the browser translation version unchanged")
	}
	f.search(t, false)
	f.coverage(t, 2, 5)
	calls := f.calls.Load()
	for _, slot := range []struct {
		selector string
		id       int
	}{{"workId", 2}, {"catalogEntryId", 3}} {
		if result := f.translate(t, slot.selector, slot.id, "title", "Example unrelated title", "zh-cn"); result["cacheStatus"] != "hit" {
			t.Errorf("unrelated %s cache = %#v", slot.selector, result)
		}
	}
	for _, slot := range []struct{ selector, field string }{
		{"workId", "title"}, {"workId", "description"}, {"catalogEntryId", "title"}, {"seriesId", "title"},
	} {
		if result := f.translate(t, slot.selector, 1, slot.field, identityCreditTitle, "ja-jp"); result["status"] != "native" || result["text"] != identityCreditTitle {
			t.Errorf("native %s %s = %#v", slot.selector, slot.field, result)
		}
	}
	if f.calls.Load() != calls {
		t.Error("native or unrelated cache required another model request")
	}
}

func TestContentTranslationCircleManualRenameRefreshesDependentCredits(t *testing.T) {
	f := newIdentityCreditHTTPFixture(t)
	metadataReviewExec(t, f.s.db, `INSERT INTO party(id,display_name,provider_name) VALUES(1,'Example Circle','Example Circle');
		INSERT INTO work_party(work_id,party_id,role) VALUES(1,1,'circle')`)
	before := f.prime(t)
	translationRequest(t, f.host, f.admin, http.MethodPatch, "/api/metadata/circles/1", `{"manualName":"示例声优甲"}`, http.StatusOK)
	f.invalidated(t, before)
	f.affected(t, "示例声优甲の晚安", "stored")
	before, calls := f.version(t), f.calls.Load()
	translationRequest(t, f.host, f.admin, http.MethodPatch, "/api/metadata/circles/1", `{"manualName":"示例声优甲"}`, http.StatusOK)
	f.affected(t, "示例声优甲の晚安", "hit")
	if f.version(t) != before || f.calls.Load() != calls {
		t.Error("same public circle name invalidated effective translations")
	}
}

func TestContentTranslationCircleMergeAndUndoRefreshDependentCredits(t *testing.T) {
	f := newIdentityCreditHTTPFixture(t)
	metadataReviewExec(t, f.s.db, `INSERT INTO party(id,display_name,provider_name)
		VALUES(1,'Example Circle','Example Circle'),(2,'示例声优甲','示例声优甲');
		INSERT INTO work_party(work_id,party_id,role) VALUES(1,1,'circle')`)
	before := f.prime(t)
	merged := translationRequest(t, f.host, f.admin, http.MethodPost, "/api/metadata/circles/2/merge", `{"sourcePartyId":1}`, http.StatusOK)
	f.invalidated(t, before)
	f.affected(t, "示例声优甲の晚安", "stored")
	before = f.version(t)
	translationRequest(t, f.host, f.admin, http.MethodPost,
		"/api/metadata/circles/2/merges/"+strconv.Itoa(int(merged["mergeId"].(float64)))+"/undo", "{}", http.StatusOK)
	f.invalidated(t, before)
	f.affected(t, "错误姓名の晚安", "stored")
	for id, name := range map[int]string{1: "Example Circle", 2: "示例声优甲"} {
		circle := translationRequest(t, f.host, f.admin, http.MethodGet, "/api/metadata/circles/"+strconv.Itoa(id), "", http.StatusOK)
		if circle["displayName"] != name {
			t.Errorf("circle %d after undo = %#v", id, circle)
		}
	}
}

func TestContentTranslationPersonMergeAndUndoRefreshDependentCredits(t *testing.T) {
	f := newIdentityCreditHTTPFixture(t)
	metadataReviewExec(t, f.s.db, `INSERT INTO person(id,display_name,sort_name)
		VALUES(1,'Example Voice','example voice'),(2,'示例声优甲','示例声优甲');
		INSERT INTO work_credit(work_id,person_id,role,source) VALUES(1,1,'voice_actor','metadata_snapshot')`)
	before := f.prime(t)
	merged := translationRequest(t, f.host, f.admin, http.MethodPost, "/api/voices/2/merge", `{"sourcePersonId":1}`, http.StatusOK)
	if f.voice(t, 1, "示例声优甲") != float64(2) {
		t.Error("voice merge did not select the retained person")
	}
	f.invalidated(t, before)
	f.affected(t, "示例声优甲の晚安", "stored")
	before = f.version(t)
	translationRequest(t, f.host, f.admin, http.MethodPost,
		"/api/voices/2/merges/"+strconv.Itoa(int(merged["mergeId"].(float64)))+"/undo", "{}", http.StatusOK)
	if f.voice(t, 1, "Example Voice") != float64(1) {
		t.Error("voice undo did not restore the source person")
	}
	f.invalidated(t, before)
	f.affected(t, "错误姓名の晚安", "stored")
}

func (f identityCreditHTTPFixture) runWorkflow(t *testing.T, path, body string) {
	t.Helper()
	run := translationRequest(t, f.host, f.admin, http.MethodPost, path, body, http.StatusAccepted)
	for step := 0; step < 16; step++ {
		if err := f.s.runNextQueuedWorkflowJob(context.Background()); err != nil {
			t.Fatal(err)
		}
		state := translationRequest(t, f.host, f.admin, http.MethodGet,
			"/api/workflow-runs/"+strconv.Itoa(int(run["runId"].(float64))), "", http.StatusOK)
		if state["status"] == "succeeded" {
			return
		}
		if state["status"] != "queued" && state["status"] != "running" {
			t.Fatalf("identity refresh failed: %#v", state)
		}
	}
	t.Fatal("identity refresh did not settle after its ready jobs")
}

func TestContentTranslationCircleProviderRenameRespectsCurrentDisplayName(t *testing.T) {
	f := newIdentityCreditHTTPFixture(t)
	if err := f.s.ensureSystemWorkflowDefinitions(context.Background()); err != nil {
		t.Fatal(err)
	}
	metadataReviewExec(t, f.s.db, `INSERT INTO party(id,display_name,provider_name) VALUES(1,'Example Circle','Example Circle');
		INSERT INTO work_party(work_id,party_id,role) VALUES(1,1,'circle');
		INSERT INTO party_external_id(party_id,provider_id,id_type,external_id)
		SELECT 1,id,'maker_id','RG00000000' FROM metadata_provider WHERE code='dlsite'`)
	var name atomic.Value
	name.Store("示例声优甲")
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/circle/profile/") || !strings.Contains(r.URL.Path, "RG00000000") {
			t.Errorf("unexpected provider request: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = fmt.Fprintf(w, `<html><head><title>%s | DLsite</title></head><body><div id="search_result_list"></div></body></html>`, name.Load())
	}))
	t.Cleanup(provider.Close)
	providerURL, err := url.Parse(provider.URL)
	if err != nil {
		t.Fatal(err)
	}
	// The provider is the external seam; its real HTML client/parser and the
	// queued creator workflow still run against a local HTTP server.
	f.s.metadataHTTPClient = &http.Client{Transport: updateRoundTripper(func(r *http.Request) (*http.Response, error) {
		request := r.Clone(r.Context())
		request.URL.Scheme, request.URL.Host = providerURL.Scheme, providerURL.Host
		return provider.Client().Transport.RoundTrip(request)
	})}
	refresh := func() {
		f.runWorkflow(t, "/api/circles/RG00000000/refresh", `{"catalogRefresh":"incremental","metadataRefresh":"off"}`)
	}
	before := f.prime(t)
	refresh()
	if requests.Load() == 0 {
		t.Fatal("creator refresh did not read the provider")
	}
	circle := translationRequest(t, f.host, f.admin, http.MethodGet, "/api/metadata/circles/1", "", http.StatusOK)
	if circle["displayName"] != "示例声优甲" || circle["providerName"] != "示例声优甲" {
		t.Fatalf("provider rename not published: %#v", circle)
	}
	f.invalidated(t, before)
	f.affected(t, "示例声优甲の晚安", "stored")
	translationRequest(t, f.host, f.admin, http.MethodPatch, "/api/metadata/circles/1", `{"manualName":"示例声优甲"}`, http.StatusOK)
	before, calls := f.version(t), f.calls.Load()
	name.Store("Example provider rename")
	refresh()
	circle = translationRequest(t, f.host, f.admin, http.MethodGet, "/api/metadata/circles/1", "", http.StatusOK)
	if circle["displayName"] != "示例声优甲" || circle["providerName"] != "Example provider rename" {
		t.Fatalf("manual display name not retained: %#v", circle)
	}
	f.affected(t, "示例声优甲の晚安", "hit")
	f.coverage(t, 6, 1)
	if f.version(t) != before || f.calls.Load() != calls {
		t.Error("provider-only rename invalidated the unchanged public name")
	}

	// A confirmed merged provider name is an alias, even with no manual name.
	name.Store("示例声优甲")
	refresh()
	translationRequest(t, f.host, f.admin, http.MethodPatch, "/api/metadata/circles/1", `{"manualName":""}`, http.StatusOK)
	metadataReviewExec(t, f.s.db, `INSERT INTO party(id,display_name,provider_name)
		VALUES(3,'Example merged circle','Example merged circle')`)
	translationRequest(t, f.host, f.admin, http.MethodPost, "/api/metadata/circles/1/merge", `{"sourcePartyId":3}`, http.StatusOK)
	before, calls = f.version(t), f.calls.Load()
	name.Store("Example merged circle")
	refresh()
	circle = translationRequest(t, f.host, f.admin, http.MethodGet, "/api/metadata/circles/1", "", http.StatusOK)
	if circle["displayName"] != "示例声优甲" || circle["manualName"] != "" || circle["providerName"] != "示例声优甲" {
		t.Fatalf("merged provider alias replaced the retained name: %#v", circle)
	}
	f.affected(t, "示例声优甲の晚安", "hit")
	f.coverage(t, 6, 1)
	if f.version(t) != before || f.calls.Load() != calls {
		t.Error("merged provider alias invalidated the retained public name")
	}
}
