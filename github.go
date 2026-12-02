package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const githubPageSize = 100

type githubClient struct {
	base  *url.URL
	token string
	http  *http.Client

	mu           sync.Mutex
	blockedUntil time.Time
	rateBackoff  time.Duration
}

type githubError struct {
	status int
	retry  time.Time
}

func (e *githubError) Error() string {
	if !e.retry.IsZero() {
		return "GitHub rate limit until " + e.retry.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("GitHub HTTP %d", e.status)
}

type githubResponse struct {
	notModified bool
	etag        string
	link        string
}

type page[T any] struct {
	ETag  string `json:"etag,omitempty"`
	Next  string `json:"next,omitempty"`
	Items []T    `json:"items"`
}

type branch struct {
	Name   string `json:"name"`
	Commit struct {
		SHA string `json:"sha"`
	} `json:"commit"`
}

type pullRequest struct {
	Number    int       `json:"number"`
	Title     string    `json:"title"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	ClosedAt  time.Time `json:"closed_at,omitzero"`
	MergedAt  time.Time `json:"merged_at,omitzero"`
	Base      struct {
		Ref string `json:"ref"`
	} `json:"base"`
}

func (g *githubClient) sameOrigin(target *url.URL) bool {
	return target.Scheme == g.base.Scheme && target.Host == g.base.Host && target.User == nil
}

func (g *githubClient) checkRedirect(req *http.Request, via []*http.Request) error {
	if !g.sameOrigin(req.URL) || len(via) >= 10 {
		return http.ErrUseLastResponse
	}
	return nil
}

func (g *githubClient) repositoryName(ctx context.Context, name string) (string, error) {
	var repo struct {
		FullName string `json:"full_name"`
	}
	if _, err := g.get(ctx, "/repos/"+name, "", &repo); err != nil {
		return "", err
	}
	return normalizeRepository(repo.FullName)
}

func (g *githubClient) get(ctx context.Context, path, etag string, dest any) (githubResponse, error) {
	g.mu.Lock()
	defer g.mu.Unlock()

	if err := ctx.Err(); err != nil {
		return githubResponse{}, err
	}
	if time.Now().Before(g.blockedUntil) {
		return githubResponse{}, &githubError{retry: g.blockedUntil}
	}
	target, err := g.base.Parse(path)
	if err != nil || !g.sameOrigin(target) {
		return githubResponse{}, errors.New("invalid GitHub API URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return githubResponse{}, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "github-monitor-telegram")
	if g.token != "" {
		req.Header.Set("Authorization", "Bearer "+g.token)
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	res, err := g.http.Do(req)
	if err != nil {
		return githubResponse{}, err
	}
	defer res.Body.Close()

	now := time.Now()
	if res.Header.Get("X-RateLimit-Remaining") == "0" {
		if reset, err := strconv.ParseInt(res.Header.Get("X-RateLimit-Reset"), 10, 64); err == nil {
			g.blockedUntil = maxTime(g.blockedUntil, time.Unix(reset, 0).Add(time.Second))
		}
	}
	if res.StatusCode != http.StatusOK && res.StatusCode != http.StatusNotModified {
		return githubResponse{}, g.responseError(res, now)
	}
	g.rateBackoff = 0
	result := githubResponse{
		notModified: res.StatusCode == http.StatusNotModified,
		etag:        res.Header.Get("ETag"),
		link:        strings.Join(res.Header.Values("Link"), ","),
	}
	if result.notModified {
		return result, nil
	}
	if err := json.NewDecoder(res.Body).Decode(dest); err != nil {
		return githubResponse{}, fmt.Errorf("decode GitHub response: %w", err)
	}
	return result, nil
}

func (g *githubClient) responseError(res *http.Response, now time.Time) error {
	result := &githubError{status: res.StatusCode}
	if res.StatusCode != http.StatusTooManyRequests && res.StatusCode != http.StatusForbidden {
		return result
	}
	var body struct {
		Message string `json:"message"`
	}
	_ = json.NewDecoder(io.LimitReader(res.Body, 64<<10)).Decode(&body)
	retry := res.Header.Get("Retry-After")
	if res.StatusCode != http.StatusTooManyRequests && retry == "" && res.Header.Get("X-RateLimit-Remaining") != "0" &&
		!strings.Contains(strings.ToLower(body.Message), "rate limit") {
		return result
	}
	if seconds, err := strconv.Atoi(retry); err == nil && seconds >= 0 {
		g.blockedUntil = maxTime(g.blockedUntil, now.Add(time.Duration(seconds)*time.Second))
	} else if until, err := http.ParseTime(retry); err == nil {
		g.blockedUntil = maxTime(g.blockedUntil, until)
	}
	if !g.blockedUntil.After(now) {
		g.rateBackoff = min(15*time.Minute, max(time.Minute, 2*g.rateBackoff))
		g.blockedUntil = now.Add(g.rateBackoff)
	}
	result.retry = g.blockedUntil
	return result
}

func fetchPage[T any](ctx context.Context, github *githubClient, path string, cached page[T]) (page[T], error) {
	return fetchPageWith(ctx, github, path, cached, func(items *[]T) any { return items })
}

func fetchPageWith[T any](ctx context.Context, github *githubClient, path string, cached page[T], target func(*[]T) any) (page[T], error) {
	var result page[T]
	response, err := github.get(ctx, path, cached.ETag, target(&result.Items))
	if err != nil {
		return result, err
	}
	if response.notModified {
		if cached.ETag == "" {
			return result, errors.New("GitHub returned 304 without a cached page")
		}
		result = cached
	} else {
		result.ETag = response.etag
	}
	if response.link != "" {
		result.Next, err = github.nextLink(response.link)
		if err != nil {
			return page[T]{}, err
		}
	}
	// A full final page can acquire a next page without changing its own ETag.
	if result.Next == "" && len(result.Items) == githubPageSize {
		target, err := url.Parse(path)
		if err != nil {
			return page[T]{}, err
		}
		query := target.Query()
		number, _ := strconv.Atoi(query.Get("page"))
		query.Set("page", strconv.Itoa(max(1, number)+1))
		target.RawQuery = query.Encode()
		result.Next = target.RequestURI()
	}
	return result, nil
}

func fetchPages[T any](ctx context.Context, github *githubClient, path string, cached map[string]page[T]) (map[string]page[T], error) {
	pages := make(map[string]page[T])
	for path != "" {
		if _, visited := pages[path]; visited {
			return nil, errors.New("GitHub returned a repeated page")
		}
		result, err := fetchPage(ctx, github, path, cached[path])
		if err != nil {
			return nil, err
		}
		pages[path] = result
		path = result.Next
	}
	return pages, nil
}

func (g *githubClient) nextLink(header string) (string, error) {
	for link := range strings.SplitSeq(header, ",") {
		target, rel, _ := strings.Cut(strings.TrimSpace(link), ">")
		if !strings.Contains(rel, `rel="next"`) {
			continue
		}
		next, err := g.base.Parse(strings.TrimPrefix(target, "<"))
		if err != nil || !g.sameOrigin(next) {
			return "", errors.New("invalid GitHub pagination link")
		}
		return next.RequestURI(), nil
	}
	return "", nil
}
