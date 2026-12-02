package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReleaseAndWorkflowMonitoring(t *testing.T) {
	const name = "octocat/demo"
	var stage atomic.Int32
	var detailChecks atomic.Int32
	recent := time.Now().UTC().Truncate(time.Second)
	old := recent.Add(-time.Hour)
	oldRelease := release{ID: 1, Tag: "v1", PublishedAt: old}
	draft := release{ID: 2, Tag: "v2", Draft: true}
	makeRun := func(id int64, status, conclusion string, attempt int, created, updated time.Time) workflowRun {
		return workflowRun{
			ID: id, Name: "CI", Number: int(id), Branch: "main", Status: status,
			Conclusion: conclusion, Attempt: attempt, CreatedAt: created, UpdatedAt: updated,
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var tag string
		var data any
		current := stage.Load()
		switch r.URL.Path {
		case "/repos/" + name + "/branches":
			tag, data = "branches", []branch{}
		case "/repos/" + name + "/releases":
			tag, data = "releases-0", []release{draft, oldRelease}
			if current >= 1 {
				tag = "releases-1"
				data = []release{
					{ID: 4, Tag: "hidden", Draft: true, PublishedAt: recent},
					{ID: 3, Tag: "beta/v3", Prerelease: true, PublishedAt: recent},
					{ID: draft.ID, Tag: draft.Tag, PublishedAt: recent},
					oldRelease,
				}
			}
		case "/repos/" + name + "/actions/runs":
			var runs []workflowRun
			switch current {
			case 0:
				tag = "runs-0"
				runs = []workflowRun{
					makeRun(20, "in_progress", "", 1, old, old),
					makeRun(10, "completed", "success", 1, old, old),
				}
			case 1:
				tag = "runs-1"
				runs = []workflowRun{makeRun(31, "queued", "", 1, recent, recent)}
			case 2, 3:
				tag = "runs-2"
				runs = []workflowRun{makeRun(31, "completed", "success", 1, recent, recent)}
			case 4:
				tag = "runs-4"
				runs = []workflowRun{makeRun(31, "completed", "failure", 2, recent, recent)}
			}
			data = map[string]any{"workflow_runs": runs}
		case "/repos/" + name + "/actions/runs/20":
			detailChecks.Add(1)
			switch current {
			case 1:
				tag, data = "detail-1", makeRun(20, "in_progress", "", 1, old, old)
			case 2:
				if got := r.Header.Get("If-None-Match"); got != "\"detail-1\"" {
					t.Errorf("missing persisted detail ETag: %q", got)
				}
				tag, data = "detail-2", makeRun(20, "completed", "cancelled", 1, old, recent)
			default:
				t.Errorf("unexpected workflow detail lookup at stage %d", current)
			}
		default:
			t.Errorf("unexpected GitHub request: %s", r.URL)
			http.NotFound(w, r)
			return
		}
		etag := fmt.Sprintf("%q", tag)
		w.Header().Set("ETag", etag)
		if r.Header.Get("If-None-Match") == etag {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		_ = json.NewEncoder(w).Encode(data)
	}))
	defer server.Close()

	file := filepath.Join(t.TempDir(), "repositories.json")
	b := &bot{store: mustOpenStore(t, file), github: testGitHub(t, server, "")}
	if err := b.store.update(name, func(*repository) (*repository, error) {
		return &repository{IntervalSeconds: 600}, nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"/releases " + name + " on", "/actions " + name + " on"} {
		if reply := b.command(t.Context(), command); !strings.HasSuffix(reply, "вкл") {
			t.Fatalf("unexpected settings reply %q", reply)
		}
	}

	check := func(n int32, want ...string) {
		t.Helper()
		stage.Store(n)
		b.store = mustOpenStore(t, file)
		if err := b.checkRepository(t.Context(), name, b.store.repositories()[name]); err != nil {
			t.Fatal(err)
		}
		message, ok := b.store.nextMessage()
		if ok != (len(want) > 0) {
			t.Fatalf("stage %d, unexpected notification: %q", n, message)
		}
		for _, part := range want {
			if !strings.Contains(message, part) {
				t.Fatalf("stage %d, missing %q in %q", n, part, message)
			}
		}
		if ok {
			if strings.Contains(message, "hidden") || strings.Contains(message, "Релиз v1") || strings.Contains(message, "#10") {
				t.Fatalf("stage %d, draft or historical event leaked: %q", n, message)
			}
			if err := b.store.acknowledgeMessage(); err != nil {
				t.Fatal(err)
			}
			if extra, ok := b.store.nextMessage(); ok {
				t.Fatalf("stage %d, unexpected second notification: %q", n, extra)
			}
		}
	}
	check(0)
	check(1, "Релиз v2 опубликован", "Предрелиз beta/v3 опубликован", "/releases/tag/beta%2Fv3")
	check(2, "Actions: CI #31 — success", "Actions: CI #20 — cancelled")
	check(3)
	check(4, "Actions: CI #31 — failure", "попытка 2", "/actions/runs/31/attempts/2")
	if detailChecks.Load() != 2 {
		t.Fatalf("expected only two detail requests for the disappearing active run, got %d", detailChecks.Load())
	}
}

func TestComparisonRetriesAfterRestartWithUnchangedBranchPage(t *testing.T) {
	const name = "octocat/demo"
	var stage atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/" + name + "/branches":
			sha := "old-sha"
			if stage.Load() > 0 {
				sha = "new-sha"
			}
			etag := fmt.Sprintf("%q", sha)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			fmt.Fprintf(w, "[{\"name\":\"main\",\"commit\":{\"sha\":%q}}]", sha)
		case "/repos/" + name + "/compare/old-sha...new-sha":
			if stage.Load() == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, "{\"total_commits\":1,\"commits\":[{\"sha\":\"new-sha\",\"commit\":{\"message\":\"Recovered comparison\"}}]}")
		default:
			t.Errorf("unexpected GitHub request: %s", r.URL)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "repositories.json")
	b := &bot{store: mustOpenStore(t, file), github: testGitHub(t, server, "")}
	if err := b.store.update(name, func(*repository) (*repository, error) {
		return &repository{IntervalSeconds: 600}, nil
	}); err != nil {
		t.Fatal(err)
	}
	for n := range 3 {
		stage.Store(int32(n))
		b.store = mustOpenStore(t, file)
		if err := b.checkRepository(t.Context(), name, b.store.repositories()[name]); err != nil {
			t.Fatal(err)
		}
		if n == 1 && b.store.repositories()[name].PendingBranches["main"] != "old-sha" {
			t.Fatal("comparison failure was not saved for retry")
		}
		message, ok := b.store.nextMessage()
		if ok != (n == 2) || (ok && !strings.Contains(message, "Recovered comparison")) {
			t.Fatalf("stage %d, unexpected notification %q", n, message)
		}
	}
	if len(b.store.repositories()[name].PendingBranches) != 0 {
		t.Fatal("completed comparison is still pending")
	}
}

func TestOversizedCommitBatchRemainsOneTelegramMessage(t *testing.T) {
	const name = "octocat/demo"
	batch := "Ветка main обновилась\nhttps://github.com/" + name + "/compare/old...new\n\n" + strings.Repeat("• Commit 😺\n", 500)
	grouped := groupNotifications(name, []string{batch, "Actions: CI #1 — success"})
	if len(grouped) != 2 || grouped[0] != name+"\n\n"+batch {
		t.Fatal("large commit batch was split or reordered")
	}
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if r.URL.Path != "/sendDocument" {
			t.Errorf("expected a single document, got %s", r.URL.Path)
		}
		file, header, err := r.FormFile("document")
		if err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		defer r.MultipartForm.RemoveAll()
		data, err := io.ReadAll(file)
		if err != nil || string(data) != grouped[0] || header.Filename != "commits.txt" {
			t.Errorf("unexpected commit document: %q (%d bytes, %v)", header.Filename, len(data), err)
		}
		if r.FormValue("chat_id") != "1" || !strings.Contains(r.FormValue("caption"), "Ветка main обновилась") {
			t.Error("unexpected Telegram recipient or missing branch summary")
		}
		fmt.Fprint(w, "{\"ok\":true,\"result\":{}}")
	}))
	defer server.Close()
	client := &telegramClient{base: server.URL, http: server.Client(), ownerID: 1}
	if err := client.sendNotification(t.Context(), grouped[0]); err != nil {
		t.Fatal(err)
	}
	if requests.Load() != 1 {
		t.Fatalf("expected one Telegram request, got %d", requests.Load())
	}
}
