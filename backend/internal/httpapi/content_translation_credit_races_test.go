package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type creditTranslationResult struct {
	status int
	body   map[string]any
	err    error
}

func startCreditTranslation(host *httptest.Server, user *http.Cookie, body string) <-chan creditTranslationResult {
	done := make(chan creditTranslationResult, 1)
	go func() {
		request, err := http.NewRequest("POST", host.URL+"/api/content-translations", strings.NewReader(body))
		if err != nil {
			done <- creditTranslationResult{err: err}
			return
		}
		request.Header.Set("Content-Type", "application/json")
		request.AddCookie(user)
		response, err := host.Client().Do(request)
		if err != nil {
			done <- creditTranslationResult{err: err}
			return
		}
		defer func() { _ = response.Body.Close() }()
		var result map[string]any
		err = json.NewDecoder(response.Body).Decode(&result)
		done <- creditTranslationResult{status: response.StatusCode, body: result, err: err}
	}()
	return done
}

func waitCreditTranslation(t *testing.T, done <-chan creditTranslationResult) creditTranslationResult {
	t.Helper()
	select {
	case result := <-done:
		if result.err != nil {
			t.Fatal(result.err)
		}
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("translation did not settle")
		return creditTranslationResult{}
	}
}

func TestContentTranslationUnrelatedCreditsKeepInflightResult(t *testing.T) {
	const title = "静かなおやすみ"
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		close(started)
		select {
		case <-release:
		case <-r.Context().Done():
			return
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"安静的晚安"},"finish_reason":"stop"}]}`))
	}))
	defer model.Close()
	s, host, admin, listener := translationHTTPFixture(t)
	seedPrefillCard(t, s, 1, title)
	seedPrefillCard(t, s, 2, "示例声优乙の音声")
	configurePrefillModel(t, host, admin, model.URL)
	body := string(mustCreditJSON(t, map[string]any{"catalogEntryId": 1, "field": "title", "text": title, "language": "zh-cn"}))
	done := startCreditTranslation(host, listener, body)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("model request did not start")
	}
	credits := catalogSidecarCache{Sidecars: []catalogSidecarMeta{{RelativePath: "readme.txt", VoiceActors: []string{"示例声优乙"}}}}
	err := s.storeCatalogSidecars(context.Background(), 2, credits, "fixture")
	close(release)
	if err != nil {
		t.Fatal(err)
	}
	result := waitCreditTranslation(t, done)
	if result.status != http.StatusOK || result.body["text"] != "安静的晚安" || result.body["cacheStatus"] != "stored" {
		t.Fatalf("unrelated credits rejected this translation: status=%d body=%#v", result.status, result.body)
	}
	if cached := translationRequest(t, host, listener, "POST", "/api/content-translations", body, 200); cached["cacheStatus"] != "hit" {
		t.Errorf("unchanged entry did not reuse the completed result: %#v", cached)
	}
	if calls.Load() != 1 {
		t.Errorf("model calls=%d, want one", calls.Load())
	}
}
