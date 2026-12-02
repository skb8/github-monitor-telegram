package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestSettingsReadOptionalGitHubToken(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	for _, test := range []struct{ entry, token string }{
		{},
		{entry: "GITHUB_TOKEN= # anonymous\n"},
		{entry: "GITHUB_TOKEN='example'\n", token: "example"},
	} {
		data := "TELEGRAM_BOT_TOKEN=123:fake\nTELEGRAM_OWNER_ID=12345678901\n" + test.entry
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
		config, err := readSettings(path)
		if err != nil {
			t.Fatal(err)
		}
		if config.githubToken != test.token || config.ownerID != 12345678901 {
			t.Fatalf("unexpected settings for %q: %+v", test.entry, config)
		}
	}
}

func TestPollUsesSavedETagsAndNotifiesOnce(t *testing.T) {
	ctx := t.Context()
	var step atomic.Int32
	var compares atomic.Int32
	repoName := "octocat/demo"
	var eventSecond atomic.Int64

	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer example" {
			t.Errorf("unexpected authorization: %q", got)
		}
		var tag string
		var payload string
		switch r.URL.Path {
		case "/repos/" + repoName + "/compare/0123456789...9876543210":
			compares.Add(1)
			if step.Load() != 1 || r.URL.Query().Get("per_page") != "100" {
				t.Errorf("unexpected compare request at stage %d: %s", step.Load(), r.URL)
			}
			if r.URL.Query().Get("page") == "2" {
				fmt.Fprint(w, `{"total_commits":5,"commits":[{"sha":"abc4","commit":{"message":"Fourth"}},{"sha":"abc5","commit":{"message":"Fifth"}}]}`)
			} else {
				w.Header().Set("Link", fmt.Sprintf(`<http://%s%s?per_page=100&page=2>; rel="next"`, r.Host, r.URL.Path))
				fmt.Fprint(w, `{"total_commits":5,"commits":[{"sha":"abc1","commit":{"message":"First\nHidden body","author":{"name":"Alice"}}},{"sha":"abc2","author":{"login":"bob"},"commit":{"message":"Second"}},{"sha":"abc3","commit":{"message":"Third"}}]}`)
			}
			return
		case "/repos/" + repoName + "/branches":
			tag = "branches"
			payload = `[{"name":"main","commit":{"sha":"0123456789"}},{"name":"ignored","commit":{"sha":"aaaa"}}]`
			if step.Load() != 0 {
				payload = `[{"name":"main","commit":{"sha":"9876543210"}},{"name":"ignored","commit":{"sha":"bbbb"}}]`
			}
		case "/repos/" + repoName + "/pulls":
			if r.URL.Query().Get("state") != "all" || r.URL.Query().Get("sort") != "updated" {
				t.Errorf("unexpected PR query: %s", r.URL.RawQuery)
			}
			tag = "pulls"
			payload = `[]`
			if step.Load() != 0 {
				event := time.Unix(eventSecond.Load(), 0).UTC().Format(time.RFC3339)
				payload = fmt.Sprintf(`[{"number":7,"title":"Example","created_at":%[1]q,"updated_at":%[1]q,"closed_at":%[1]q,"merged_at":%[1]q,"base":{"ref":"main"}},
					{"number":8,"title":"Other","created_at":%[1]q,"updated_at":%[1]q,"base":{"ref":"ignored"}}]`, event)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		tagFor := func(n int32) string { return fmt.Sprintf(`W/"%s-%d"`, tag, n) }
		current := step.Load()
		expected := ""
		if current > 0 {
			expected = tagFor(current - 1)
		}
		if got := r.Header.Get("If-None-Match"); got != expected {
			t.Errorf("stage %d %s If-None-Match = %q, want %q", current, tag, got, expected)
		}
		if current == 2 {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", tagFor(current))
		fmt.Fprint(w, payload)
	}))
	defer httpServer.Close()
	api := testGitHub(t, httpServer, "example")
	file := filepath.Join(t.TempDir(), "repositories.json")
	state := mustOpenStore(t, file)
	if err := state.update(repoName, func(*repository) (*repository, error) {
		return &repository{Branches: []string{"main"}, NotifyPR: true, IntervalSeconds: 240}, nil
	}); err != nil {
		t.Fatal(err)
	}
	b := &bot{store: state, github: api}
	if err := b.checkRepository(ctx, repoName, state.repositories()[repoName]); err != nil {
		t.Fatal(err)
	}
	if _, ok := state.nextMessage(); ok {
		t.Fatal("initial poll queued a notification")
	}

	eventSecond.Store(state.repositories()[repoName].Pulls.StartedAt.Unix())
	step.Store(1)
	state = mustOpenStore(t, file)
	b.store = state
	if err := b.checkRepository(ctx, repoName, state.repositories()[repoName]); err != nil {
		t.Fatal(err)
	}
	state = mustOpenStore(t, file)
	b.store = state
	message, ok := state.nextMessage()
	if !ok || !strings.Contains(message, "Ветка main обновилась") || !strings.Contains(message, "PR #7 открыт") ||
		!strings.Contains(message, "PR #7 влит") || strings.Contains(message, "ignored") || strings.Contains(message, "#8") ||
		!strings.Contains(message, "Коммиты (5)\n• abc1 First — Alice\n• abc2 Second — bob\n• abc3 Third\n• abc4 Fourth\n• abc5 Fifth") ||
		strings.Contains(message, "Hidden body") {
		t.Fatalf("unexpected persisted notification: %q", message)
	}
	if err := state.acknowledgeMessage(); err != nil {
		t.Fatal(err)
	}

	step.Store(2)
	if err := b.checkRepository(ctx, repoName, state.repositories()[repoName]); err != nil {
		t.Fatal(err)
	}
	if _, ok := state.nextMessage(); ok {
		t.Fatal("304 responses queued a duplicate notification")
	}
	if compares.Load() != 2 {
		t.Errorf("expected two pages for a single comparison, got %d requests", compares.Load())
	}
}

func TestAnonymousPaginationAndRateLimit(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" {
			t.Error("anonymous request sent an Authorization header")
		}
		switch requests.Add(1) {
		case 1:
			w.Header().Set("Link", fmt.Sprintf(`<http://%s/repositories/123/branches?page=2>; rel="next"`, r.Host))
			fmt.Fprint(w, `[{"name":"main","commit":{"sha":"abcd"}}]`)
		case 2:
			if r.URL.Path != "/repositories/123/branches" || r.URL.Query().Get("page") != "2" {
				t.Errorf("did not follow Link: %s", r.URL)
			}
			fmt.Fprint(w, `[{"name":"release/v2","commit":{"sha":"ef01"}}]`)
		case 3:
			w.Header().Set("Retry-After", "120")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"message":"rate limit exceeded"}`)
		default:
			t.Error("made an HTTP request while rate limited")
		}
	}))
	defer server.Close()
	api := testGitHub(t, server, "")
	pages, err := api.branchPages(t.Context(), "octocat/demo", nil)
	if err != nil {
		t.Fatal(err)
	}
	heads := branchHeads(pages, nil)
	if len(heads) != 2 || heads["release/v2"] != "ef01" {
		t.Fatalf("unexpected heads: %v", heads)
	}
	var expectedRetry time.Time
	for range 2 {
		_, err := api.branchPages(t.Context(), "octocat/other", nil)
		var apiErr *githubError
		if !errors.As(err, &apiErr) || time.Until(apiErr.retry) < 110*time.Second {
			t.Fatalf("expected rate limit backoff, got %v", err)
		}
		if !expectedRetry.IsZero() && !apiErr.retry.Equal(expectedRetry) {
			t.Errorf("retry time changed from %s to %s", expectedRetry, apiErr.retry)
		}
		expectedRetry = apiErr.retry
	}
}

func TestOwnerConfiguresRepositoriesFromTelegram(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var replies atomic.Int32
	var pullChecks atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/octocat/demo", "/repos/octocat/other":
			fmt.Fprintf(w, `{"full_name":%q}`, strings.TrimPrefix(r.URL.Path, "/repos/"))
		case "/repos/octocat/demo/branches", "/repos/octocat/other/branches":
			fmt.Fprint(w, `[]`)
		case "/repos/octocat/other/pulls":
			pullChecks.Add(1)
			fmt.Fprint(w, `[]`)
		case "/getUpdates":
			var params struct {
				Offset int64 `json:"offset"`
			}
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
			}
			if params.Offset == 0 {
				fmt.Fprint(w, `{"ok":true,"result":[
					{"update_id":1,"message":{"from":{"id":2},"chat":{"id":2,"type":"private"},"text":"/remove octocat/demo"}},
					{"update_id":2,"message":{"from":{"id":1},"chat":{"id":-1,"type":"group"},"text":"/start"}},
					{"update_id":3,"message":{"from":{"id":1},"chat":{"id":1,"type":"private"},"text":"/add https://github.com/Octocat/Demo"}},
					{"update_id":4,"message":{"from":{"id":1},"chat":{"id":1,"type":"private"},"text":"/branches octocat/demo main release/v2"}},
					{"update_id":5,"message":{"from":{"id":1},"chat":{"id":1,"type":"private"},"text":"/pr octocat/demo off"}},
					{"update_id":6,"message":{"from":{"id":1},"chat":{"id":1,"type":"private"},"text":"/interval octocat/demo 1m30s"}},
					{"update_id":7,"message":{"from":{"id":1},"chat":{"id":1,"type":"private"},"text":"/add octocat/other"}},
					{"update_id":8,"message":{"from":{"id":2},"chat":{"id":2,"type":"private"},"text":"/remove octocat/demo"}}
				]}`)
			} else {
				if params.Offset != 9 {
					t.Errorf("unexpected offset: %d", params.Offset)
				}
				cancel()
				fmt.Fprint(w, `{"ok":true,"result":[]}`)
			}
		case "/sendMessage":
			var params struct {
				ChatID int64 `json:"chat_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil || params.ChatID != 1 {
				t.Errorf("unexpected Telegram chat: %d, %v", params.ChatID, err)
			}
			replies.Add(1)
			fmt.Fprint(w, `{"ok":true,"result":{}}`)
		default:
			t.Errorf("unexpected request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "repositories.json")
	b := &bot{
		store:    mustOpenStore(t, file),
		github:   testGitHub(t, server, ""),
		telegram: &telegramClient{base: server.URL, http: server.Client(), ownerID: 1},
	}
	b.pollTelegram(ctx)
	if replies.Load() != 5 {
		t.Errorf("got %d replies, want 5", replies.Load())
	}
	b.store = mustOpenStore(t, file)
	repos := b.store.repositories()
	if repo := repos["octocat/demo"]; repo == nil || repo.IntervalSeconds != 90 || repo.NotifyPR || strings.Join(repo.Branches, " ") != "main release/v2" {
		t.Fatalf("unexpected demo config: %+v", repo)
	}
	if repo := repos["octocat/other"]; repo == nil || repo.IntervalSeconds != 600 || !repo.NotifyPR || len(repo.Branches) != 0 {
		t.Fatalf("unexpected other config: %+v", repo)
	}
	for name, repo := range repos {
		before := time.Now()
		if err := b.checkRepository(t.Context(), name, repo); err != nil {
			t.Fatal(err)
		}
		due := b.store.repositories()[name].NextCheck
		interval := time.Duration(repo.IntervalSeconds) * time.Second
		if due.Before(before.Add(interval)) || due.After(time.Now().Add(interval)) {
			t.Errorf("unexpected next check for %s: %s", name, due)
		}
	}
	if pullChecks.Load() != 1 {
		t.Errorf("got %d PR checks, want 1", pullChecks.Load())
	}
}

func testGitHub(t *testing.T, server *httptest.Server, token string) *githubClient {
	t.Helper()
	base, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return &githubClient{base: base, token: token, http: server.Client()}
}

func mustOpenStore(t *testing.T, path string) *store {
	t.Helper()
	state, err := openStore(path)
	if err != nil {
		t.Fatal(err)
	}
	return state
}
