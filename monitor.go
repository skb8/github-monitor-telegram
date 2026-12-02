package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

const pullOverlap = time.Minute

type pullState struct {
	StartedAt time.Time                    `json:"started_at"`
	CheckedAt time.Time                    `json:"checked_at"`
	Seen      map[string]time.Time         `json:"seen,omitempty"`
	Pages     map[string]page[pullRequest] `json:"pages,omitempty"`
}

func (b *bot) monitor(ctx context.Context) {
	var deliveryAt time.Time
	delivered := false
	for ctx.Err() == nil {
		now := time.Now()
		var next time.Time
		var name string
		var repo *repository
		for key, candidate := range b.store.repositories() {
			if repo == nil || candidate.NextCheck.Before(next) || (candidate.NextCheck.Equal(next) && key < name) {
				name, repo, next = key, candidate, candidate.NextCheck
			}
		}
		if repo != nil && !next.After(now) {
			if err := b.checkRepository(ctx, name, repo); err != nil && !errors.Is(err, errRepoChanged) && ctx.Err() == nil {
				log.Printf("Save check for %s: %v", name, err)
				wait(ctx, 5*time.Second)
			}
			continue
		}
		if message, pending := b.store.nextMessage(); pending {
			if !deliveryAt.After(now) {
				delay := time.Second
				if !delivered {
					err := b.telegram.send(ctx, message)
					delivered = err == nil
					if err != nil && ctx.Err() == nil {
						log.Printf("Deliver Telegram notification: %v", err)
						delay = telegramRetry(err, 30*time.Second)
					}
				}
				if delivered {
					if err := b.store.acknowledgeMessage(); err != nil {
						log.Printf("Acknowledge Telegram notification: %v", err)
						delay = 30 * time.Second
					} else {
						delivered = false
					}
				}
				deliveryAt = time.Now().Add(delay)
				continue
			}
			if next.IsZero() || deliveryAt.Before(next) {
				next = deliveryAt
			}
		}
		b.waitForWork(ctx, next)
	}
}

func (b *bot) waitForWork(ctx context.Context, next time.Time) {
	var wake <-chan time.Time
	if !next.IsZero() {
		timer := time.NewTimer(time.Until(next))
		defer timer.Stop()
		wake = timer.C
	}
	select {
	case <-ctx.Done():
	case <-b.store.changed:
	case <-wake:
	}
}

func (b *bot) checkRepository(ctx context.Context, name string, previous *repository) error {
	next := *previous
	var messages []string
	var retryAt time.Time
	recordError := func(area string, err error) {
		if ctx.Err() == nil {
			log.Printf("Check %s (%s): %v", name, area, err)
		}
		var apiErr *githubError
		if errors.As(err, &apiErr) {
			retryAt = maxTime(retryAt, apiErr.retry)
		}
	}

	branchPages, err := b.github.branchPages(ctx, name, previous.BranchPages)
	if err != nil {
		recordError("branches", err)
	} else {
		next.BranchPages = branchPages
		messages = branchChanges(name, previous, branchPages)
	}
	if previous.NotifyPR && ctx.Err() == nil {
		pulls, changes, err := b.github.pullChanges(ctx, name, previous)
		if err != nil {
			recordError("pull requests", err)
		} else {
			next.Pulls = pulls
			messages = append(messages, changes...)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	next.NextCheck = maxTime(time.Now().Add(time.Duration(next.IntervalSeconds)*time.Second), retryAt)
	if len(messages) > 0 {
		messages = splitMessages(name + "\n\n" + strings.Join(messages, "\n\n"))
	}
	return b.store.finishCheck(name, previous, &next, messages)
}

func (g *githubClient) branchPages(ctx context.Context, name string, cached map[string]page[branch]) (map[string]page[branch], error) {
	pages := make(map[string]page[branch])
	path := "/repos/" + name + "/branches?per_page=" + strconv.Itoa(githubPageSize)
	for path != "" {
		if _, visited := pages[path]; visited {
			return nil, errors.New("GitHub returned a repeated branches page")
		}
		result, err := fetchPage(ctx, g, path, cached[path])
		if err != nil {
			return nil, err
		}
		pages[path] = result
		path = result.Next
	}
	return pages, nil
}

func branchHeads(pages map[string]page[branch], selected []string) map[string]string {
	heads := make(map[string]string)
	for _, result := range pages {
		for _, item := range result.Items {
			if tracksBranch(selected, item.Name) {
				heads[item.Name] = item.Commit.SHA
			}
		}
	}
	return heads
}

func branchChanges(name string, repo *repository, pages map[string]page[branch]) []string {
	if repo.BranchPages == nil {
		return nil
	}
	before := branchHeads(repo.BranchPages, repo.Branches)
	after := branchHeads(pages, repo.Branches)
	changes := make(map[string]string)
	for branch, sha := range after {
		link := "https://github.com/" + name + "/commit/" + url.PathEscape(sha)
		switch old, exists := before[branch]; {
		case !exists:
			changes[branch] = fmt.Sprintf("Ветка %s создана (%s)\n%s", branch, shortSHA(sha), link)
		case old != sha:
			changes[branch] = fmt.Sprintf("Ветка %s обновилась (%s → %s)\n%s", branch, shortSHA(old), shortSHA(sha), link)
		}
	}
	for branch := range before {
		if _, exists := after[branch]; !exists {
			changes[branch] = fmt.Sprintf("Ветка %s удалена", branch)
		}
	}
	branches := make([]string, 0, len(changes))
	for branch := range changes {
		branches = append(branches, branch)
	}
	slices.Sort(branches)
	messages := make([]string, 0, len(changes))
	for _, branch := range branches {
		messages = append(messages, changes[branch])
	}
	return messages
}

func tracksBranch(selected []string, name string) bool {
	return len(selected) == 0 || slices.Contains(selected, name)
}

func shortSHA(sha string) string {
	return sha[:min(8, len(sha))]
}

type pullEvent struct {
	at      time.Time
	number  int
	action  string
	message string
}

func (g *githubClient) pullChanges(ctx context.Context, name string, repo *repository) (pullState, []string, error) {
	previous := repo.Pulls
	started := time.Now().UTC().Truncate(time.Second)
	if previous.CheckedAt.After(started) {
		started = previous.CheckedAt
	}
	next := pullState{
		StartedAt: previous.StartedAt,
		CheckedAt: started,
		Seen:      make(map[string]time.Time),
		Pages:     make(map[string]page[pullRequest]),
	}
	initial := previous.StartedAt.IsZero()
	if initial {
		next.StartedAt = started
	}
	cutoff := maxTime(next.StartedAt, previous.CheckedAt.Add(-pullOverlap))
	keepSince := maxTime(next.StartedAt, started.Add(-pullOverlap))
	for key, at := range previous.Seen {
		if !at.Before(keepSince) {
			next.Seen[key] = at
		}
	}
	// Revisit a short overlap to catch changes arriving during pagination or at the same second.
	seen := make(map[string]bool)
	var events []pullEvent
	path := "/repos/" + name + "/pulls?direction=desc&per_page=" + strconv.Itoa(githubPageSize) + "&sort=updated&state=all"
	for path != "" {
		if _, visited := next.Pages[path]; visited {
			return pullState{}, nil, errors.New("GitHub returned a repeated pull requests page")
		}
		result, err := fetchPage(ctx, g, path, previous.Pages[path])
		if err != nil {
			return pullState{}, nil, err
		}
		next.Pages[path] = result
		if len(result.Items) == 0 {
			break
		}
		for _, item := range result.Items {
			if item.UpdatedAt.Before(cutoff) || !tracksBranch(repo.Branches, item.Base.Ref) {
				continue
			}
			newEvents := []pullEvent{{at: item.CreatedAt, action: "открыт"}}
			if !item.MergedAt.IsZero() {
				newEvents = append(newEvents, pullEvent{at: item.MergedAt, action: "влит"})
			} else if !item.ClosedAt.IsZero() {
				newEvents = append(newEvents, pullEvent{at: item.ClosedAt, action: "закрыт"})
			}
			for _, event := range newEvents {
				if event.at.Before(cutoff) {
					continue
				}
				key := fmt.Sprintf("%d/%s/%d", item.Number, event.action, event.at.Unix())
				if _, delivered := previous.Seen[key]; delivered || seen[key] {
					continue
				}
				seen[key] = true
				if !event.at.Before(keepSince) {
					next.Seen[key] = event.at
				}
				if initial {
					continue
				}
				event.number = item.Number
				event.message = fmt.Sprintf("PR #%d %s → %s\n%s\nhttps://github.com/%s/pull/%d", item.Number, event.action, item.Base.Ref, item.Title, name, item.Number)
				events = append(events, event)
			}
		}
		if initial || result.Items[len(result.Items)-1].UpdatedAt.Before(cutoff) {
			break
		}
		path = result.Next
	}
	slices.SortStableFunc(events, func(a, b pullEvent) int {
		if order := a.at.Compare(b.at); order != 0 {
			return order
		}
		return a.number - b.number
	})
	messages := make([]string, 0, len(events))
	for _, event := range events {
		messages = append(messages, event.message)
	}
	return next, messages, nil
}

func maxTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}
