package main

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
)

type comparisonCommit struct {
	SHA    string `json:"sha"`
	Author struct {
		Login string `json:"login"`
	} `json:"author"`
	Commit struct {
		Message string `json:"message"`
		Author  struct {
			Name string `json:"name"`
		} `json:"author"`
	} `json:"commit"`
}

type commitRange struct {
	old string
	new string
}

func (r commitRange) ref() string {
	return url.PathEscape(r.old) + "..." + url.PathEscape(r.new)
}

func (g *githubClient) compareCommits(ctx context.Context, name string, commits commitRange) ([]comparisonCommit, error) {
	path := "/repos/" + name + "/compare/" + commits.ref() + "?per_page=" + strconv.Itoa(githubPageSize)
	visited := make(map[string]bool)
	var all []comparisonCommit
	var total int
	for path != "" {
		if visited[path] {
			return nil, errors.New("GitHub returned a repeated compare page")
		}
		visited[path] = true
		var data struct {
			Commits []comparisonCommit `json:"commits"`
			Total   int                `json:"total_commits"`
		}
		response, err := g.get(ctx, path, "", &data)
		if err != nil {
			return nil, err
		}
		if response.notModified {
			return nil, errors.New("GitHub returned 304 for an uncached comparison")
		}
		all = append(all, data.Commits...)
		total = max(total, data.Total)
		path, err = g.nextLink(response.link)
		if err != nil {
			return nil, err
		}
	}
	if len(all) < total {
		return nil, fmt.Errorf("GitHub comparison returned %d of %d commits", len(all), total)
	}
	return all, nil
}

func (g *githubClient) branchChanges(ctx context.Context, name string, repo *repository, pages map[string]page[branch], recordError func(string, error)) ([]string, map[string]string) {
	if repo.BranchPages == nil {
		return nil, nil
	}
	before := branchHeads(repo.BranchPages, repo.Branches)
	after := branchHeads(pages, repo.Branches)
	names := maps.Clone(after)
	maps.Copy(names, before)

	type comparison struct {
		commits []comparisonCommit
		err     error
	}
	cache := make(map[commitRange]comparison)
	pending := make(map[string]string)
	var messages []string
	for _, branch := range slices.Sorted(maps.Keys(names)) {
		old, existed := before[branch]
		sha, exists := after[branch]
		if base, retry := repo.PendingBranches[branch]; retry {
			old = base
		}
		switch {
		case !exists:
			messages = append(messages, fmt.Sprintf("Ветка %s удалена", branch))
		case !existed:
			link := "https://github.com/" + name + "/commit/" + url.PathEscape(sha)
			messages = append(messages, fmt.Sprintf("Ветка %s создана (%s)\n%s", branch, shortSHA(sha), link))
		case old != sha:
			pair := commitRange{old, sha}
			result, fetched := cache[pair]
			if !fetched {
				result.commits, result.err = g.compareCommits(ctx, name, pair)
				cache[pair] = result
			}
			if result.err != nil {
				recordError("compare "+branch, result.err)
				if shouldRetryComparison(result.err) {
					pending[branch] = old
					continue
				}
			}
			messages = append(messages, branchUpdate(name, branch, pair, result.commits, result.err))
		}
	}
	return messages, pending
}

func shouldRetryComparison(err error) bool {
	var apiErr *githubError
	if errors.As(err, &apiErr) && apiErr.retry.IsZero() {
		return apiErr.status < http.StatusBadRequest || apiErr.status >= http.StatusInternalServerError
	}
	return true
}

func branchUpdate(name, branch string, pair commitRange, commits []comparisonCommit, compareErr error) string {
	var body strings.Builder
	fmt.Fprintf(&body, "Ветка %s обновилась (%s → %s)\nhttps://github.com/%s/compare/%s", branch, shortSHA(pair.old), shortSHA(pair.new), name, pair.ref())
	switch {
	case compareErr != nil:
		body.WriteString("\nGitHub не вернул список коммитов.")
	case len(commits) == 0:
		body.WriteString("\nНовых коммитов в сравнении нет.")
	default:
		fmt.Fprintf(&body, "\n\nКоммиты (%d)", len(commits))
		for _, item := range commits {
			subject, _, _ := strings.Cut(strings.TrimSpace(item.Commit.Message), "\n")
			author := strings.TrimSpace(item.Commit.Author.Name)
			if author == "" {
				author = item.Author.Login
			}
			fmt.Fprintf(&body, "\n• %s %s", shortSHA(item.SHA), strings.TrimSpace(subject))
			if author != "" {
				body.WriteString(" — " + strings.Join(strings.Fields(author), " "))
			}
		}
	}
	return body.String()
}
