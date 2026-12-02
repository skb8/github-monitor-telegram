package main

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"time"
)

type release struct {
	ID          int64     `json:"id"`
	Tag         string    `json:"tag_name"`
	Name        string    `json:"name"`
	Draft       bool      `json:"draft,omitempty"`
	Prerelease  bool      `json:"prerelease,omitempty"`
	PublishedAt time.Time `json:"published_at,omitzero"`
}

func (g *githubClient) releaseChanges(ctx context.Context, name string, previous map[string]page[release]) (map[string]page[release], []string, error) {
	path := "/repos/" + name + "/releases?per_page=" + strconv.Itoa(githubPageSize)
	pages, err := fetchPages(ctx, g, path, previous)
	if err != nil || previous == nil {
		return pages, nil, err
	}
	known := publishedReleases(previous)
	var published []release
	for id, item := range publishedReleases(pages) {
		if _, exists := known[id]; !exists {
			published = append(published, item)
		}
	}
	slices.SortFunc(published, func(a, b release) int {
		if order := a.PublishedAt.Compare(b.PublishedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var messages []string
	for _, item := range published {
		kind := "Релиз"
		if item.Prerelease {
			kind = "Предрелиз"
		}
		title := item.Tag
		if item.Name != "" && item.Name != item.Tag {
			title += " — " + item.Name
		}
		messages = append(messages, fmt.Sprintf("%s %s опубликован\nhttps://github.com/%s/releases/tag/%s", kind, title, name, url.PathEscape(item.Tag)))
	}
	return pages, messages, nil
}

func publishedReleases(pages map[string]page[release]) map[int64]release {
	published := make(map[int64]release)
	for _, result := range pages {
		for _, item := range result.Items {
			if !item.Draft && !item.PublishedAt.IsZero() {
				published[item.ID] = item
			}
		}
	}
	return published
}

const workflowOverlap = time.Minute

type workflowRun struct {
	ID         int64     `json:"id"`
	Name       string    `json:"name"`
	Number     int       `json:"run_number"`
	Attempt    int       `json:"run_attempt"`
	Branch     string    `json:"head_branch"`
	Status     string    `json:"status"`
	Conclusion string    `json:"conclusion,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
	UpdatedAt  time.Time `json:"updated_at"`
}

type finishedWorkflow struct {
	Attempt   int       `json:"attempt"`
	UpdatedAt time.Time `json:"updated_at"`
}

type workflowState struct {
	CheckedAt time.Time                    `json:"checked_at"`
	Pages     map[string]page[workflowRun] `json:"pages,omitempty"`
	Pending   map[int64]string             `json:"pending,omitempty"`
	Finished  map[int64]finishedWorkflow   `json:"finished,omitempty"`
}

func (g *githubClient) workflowChanges(ctx context.Context, name string, previous workflowState, recordError func(string, error)) (workflowState, []string, error) {
	started := maxTime(previous.CheckedAt, time.Now().UTC().Truncate(time.Second))
	initial := previous.CheckedAt.IsZero()
	cutoff := previous.CheckedAt.Add(-workflowOverlap)
	next := workflowState{
		CheckedAt: started,
		Pages:     make(map[string]page[workflowRun]),
		Pending:   make(map[int64]string),
		Finished:  make(map[int64]finishedWorkflow),
	}
	for id, item := range previous.Finished {
		if !item.UpdatedAt.Before(started.Add(-workflowOverlap)) {
			next.Finished[id] = item
		}
	}
	seen := make(map[int64]bool)
	var completed []workflowRun
	observe := func(run workflowRun, etag string) {
		if seen[run.ID] {
			return
		}
		seen[run.ID] = true
		last, finished := previous.Finished[run.ID]
		if finished {
			next.Finished[run.ID] = last
		}
		if run.Status != "completed" || run.Conclusion == "" {
			next.Pending[run.ID] = etag
			return
		}
		run.Attempt = max(1, run.Attempt)
		if last.Attempt >= run.Attempt {
			return
		}
		next.Finished[run.ID] = finishedWorkflow{Attempt: run.Attempt, UpdatedAt: run.UpdatedAt}
		_, wasPending := previous.Pending[run.ID]
		if !initial && (wasPending || !run.UpdatedAt.Before(cutoff)) {
			completed = append(completed, run)
		}
	}

	path := "/repos/" + name + "/actions/runs?per_page=" + strconv.Itoa(githubPageSize)
	for path != "" {
		if _, visited := next.Pages[path]; visited {
			return workflowState{}, nil, errors.New("GitHub returned a repeated workflow runs page")
		}
		result, err := fetchPageWith(ctx, g, path, previous.Pages[path], func(items *[]workflowRun) any {
			return &struct {
				Runs *[]workflowRun `json:"workflow_runs"`
			}{items}
		})
		if err != nil {
			return workflowState{}, nil, err
		}
		next.Pages[path] = result
		for _, run := range result.Items {
			observe(run, previous.Pending[run.ID])
		}
		if initial || len(result.Items) == 0 || result.Items[len(result.Items)-1].CreatedAt.Before(cutoff) {
			break
		}
		path = result.Next
	}

	// Runs are listed by creation time. A long-running workflow can leave the
	// recent pages before it finishes, so keep polling active runs by ID.
	for _, id := range slices.Sorted(maps.Keys(previous.Pending)) {
		if seen[id] {
			continue
		}
		etag := previous.Pending[id]
		var run workflowRun
		path := fmt.Sprintf("/repos/%s/actions/runs/%d", name, id)
		response, err := g.get(ctx, path, etag, &run)
		if err == nil && !response.notModified && run.ID != id {
			err = errors.New("GitHub returned a different workflow run")
		}
		if err != nil {
			var apiErr *githubError
			if errors.As(err, &apiErr) && apiErr.status == http.StatusNotFound {
				continue
			}
			recordError("workflow run "+strconv.FormatInt(id, 10), err)
		} else if !response.notModified {
			observe(run, response.etag)
			continue
		}
		next.Pending[id] = etag
		if last, finished := previous.Finished[id]; finished {
			next.Finished[id] = last
		}
	}

	slices.SortFunc(completed, func(a, b workflowRun) int {
		if order := a.UpdatedAt.Compare(b.UpdatedAt); order != 0 {
			return order
		}
		return cmp.Compare(a.ID, b.ID)
	})
	var messages []string
	for _, run := range completed {
		title := fmt.Sprintf("Actions: %s #%d — %s", run.Name, run.Number, run.Conclusion)
		if run.Branch != "" {
			title += " (" + run.Branch + ")"
		}
		link := fmt.Sprintf("https://github.com/%s/actions/runs/%d", name, run.ID)
		if run.Attempt > 1 {
			title += fmt.Sprintf(", попытка %d", run.Attempt)
			link += fmt.Sprintf("/attempts/%d", run.Attempt)
		}
		messages = append(messages, title+"\n"+link)
	}
	return next, messages, nil
}
