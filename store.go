package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"sync"
	"time"
)

const (
	minIntervalSeconds = 60
	maxIntervalSeconds = int64((1<<63 - 1) / time.Second)
)

var errRepoChanged = errors.New("repository settings changed during the check")

type repository struct {
	Branches        []string                 `json:"branches"`
	NotifyPR        bool                     `json:"notify_pr"`
	NotifyReleases  bool                     `json:"notify_releases,omitempty"`
	NotifyActions   bool                     `json:"notify_actions,omitempty"`
	IntervalSeconds int64                    `json:"interval_seconds"`
	NextCheck       time.Time                `json:"next_check,omitzero"`
	BranchPages     map[string]page[branch]  `json:"branch_pages,omitempty"`
	PendingBranches map[string]string        `json:"pending_branches,omitempty"`
	Pulls           pullState                `json:"pulls,omitzero"`
	ReleasePages    map[string]page[release] `json:"release_pages,omitempty"`
	Actions         workflowState            `json:"actions,omitzero"`
}

type persistedState struct {
	Repositories map[string]*repository `json:"repositories"`
	Outbox       []string               `json:"outbox,omitempty"`
}

type store struct {
	mu      sync.Mutex
	path    string
	state   persistedState
	changed chan struct{}
}

func openStore(path string) (*store, error) {
	s := &store{
		path:    path,
		changed: make(chan struct{}, 1),
		state:   persistedState{Repositories: make(map[string]*repository)},
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := s.save(s.state); err != nil {
			return nil, err
		}
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &s.state); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if s.state.Repositories == nil {
		return nil, fmt.Errorf("%s: missing repositories object", path)
	}
	for name, repo := range s.state.Repositories {
		if normalized, err := normalizeRepository(name); err != nil || name != normalized ||
			repo == nil || repo.IntervalSeconds < minIntervalSeconds || repo.IntervalSeconds > maxIntervalSeconds {
			return nil, fmt.Errorf("%s: invalid settings for %q", path, name)
		}
	}
	return s, nil
}

// Repository snapshots are immutable. Writers replace them after successfully saving a new file.
func (s *store) repositories() map[string]*repository {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.state.Repositories)
}

func (s *store) update(name string, change func(*repository) (*repository, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	updated, err := change(s.state.Repositories[name])
	if err != nil {
		return err
	}
	if err := s.saveRepository(name, updated, nil); err != nil {
		return err
	}
	select {
	case s.changed <- struct{}{}:
	default:
	}
	return nil
}

func (s *store) finishCheck(name string, before, after *repository, messages []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state.Repositories[name] != before {
		return errRepoChanged
	}
	return s.saveRepository(name, after, messages)
}

func (s *store) saveRepository(name string, repo *repository, messages []string) error {
	next := s.state
	next.Repositories = maps.Clone(next.Repositories)
	if repo == nil {
		delete(next.Repositories, name)
	} else {
		next.Repositories[name] = repo
	}
	next.Outbox = append(next.Outbox, messages...)
	return s.save(next)
}

func (s *store) nextMessage() (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.state.Outbox) == 0 {
		return "", false
	}
	return s.state.Outbox[0], true
}

func (s *store) acknowledgeMessage() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := s.state
	next.Outbox = next.Outbox[1:]
	return s.save(next)
}

func (s *store) save(next persistedState) error {
	file, err := os.CreateTemp(filepath.Dir(s.path), ".repositories-*.json")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	document := json.NewEncoder(file)
	document.SetIndent("", "  ")
	err = document.Encode(next)
	if err == nil {
		err = file.Sync()
	}
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(file.Name(), s.path); err != nil {
		return err
	}
	s.state = next
	return nil
}
