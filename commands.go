package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
)

const help = `Мониторинг GitHub

/add owner/repo — добавить репозиторий. Можно отправить ссылку GitHub после /add.
/list — показать настройки репозиториев
/branches owner/repo main release/v2 — отслеживать указанные ветки
/branches owner/repo * — отслеживать все ветки
/pr owner/repo on|off — включить или выключить уведомления о PR
/interval owner/repo 10m — задать интервал (например, 1m30s или 2h, минимум 1m)
/remove owner/repo — удалить репозиторий

По умолчанию отслеживаются все ветки и PR, проверка каждые 10 минут.`

var (
	repoPattern    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9_.-]+$`)
	errInvalidRepo = errors.New("укажи репозиторий в формате owner/repo или https://github.com/owner/repo")
	errRepoExists  = errors.New("репозиторий уже отслеживается")
	errRepoMissing = errors.New("этот репозиторий пока не отслеживается")
)

type bot struct {
	store    *store
	github   *githubClient
	telegram *telegramClient
}

func normalizeRepository(input string) (string, error) {
	if strings.Contains(input, "://") {
		link, err := url.Parse(input)
		if err != nil || (link.Scheme != "https" && link.Scheme != "http") ||
			!strings.EqualFold(link.Host, "github.com") || link.User != nil {
			return "", errInvalidRepo
		}
		input = strings.TrimPrefix(link.Path, "/")
	}
	input = strings.ToLower(strings.TrimSuffix(input, "/"))
	input = strings.TrimSuffix(input, ".git")
	_, name, _ := strings.Cut(input, "/")
	if !repoPattern.MatchString(input) || name == "." || name == ".." {
		return "", errInvalidRepo
	}
	return input, nil
}

func (b *bot) command(ctx context.Context, text string) string {
	args := strings.Fields(text)
	if len(args) == 0 || !strings.HasPrefix(args[0], "/") {
		return ""
	}
	command, _, _ := strings.Cut(args[0], "@")
	switch command {
	case "/start", "/help":
		return help
	case "/list":
		return b.listRepositories()
	case "/add", "/remove", "/branches", "/pr", "/interval":
		return b.repositoryCommand(ctx, command, args[1:])
	default:
		return "Команды бота доступны в /help."
	}
}

func (b *bot) listRepositories() string {
	repos := b.store.repositories()
	if len(repos) == 0 {
		return "Список пуст. Добавь репозиторий командой /add owner/repo."
	}
	names := make([]string, 0, len(repos))
	for name := range repos {
		names = append(names, name)
	}
	slices.Sort(names)
	var list strings.Builder
	for _, name := range names {
		repo := repos[name]
		fmt.Fprintf(&list, "%s\nВетки: %s · PR: %s · Интервал: %s\n\n", name, branchLabel(repo.Branches), prLabel(repo.NotifyPR), intervalLabel(repo.IntervalSeconds))
	}
	return strings.TrimSpace(list.String())
}

func (b *bot) repositoryCommand(ctx context.Context, command string, args []string) string {
	syntax := map[string]string{
		"/add":      "/add owner/repo",
		"/remove":   "/remove owner/repo",
		"/branches": "/branches owner/repo * или /branches owner/repo main release/v2",
		"/pr":       "/pr owner/repo on|off",
		"/interval": "/interval owner/repo 10m",
	}
	if len(args) == 0 || ((command == "/add" || command == "/remove") && len(args) != 1) ||
		((command == "/pr" || command == "/interval") && len(args) != 2) || (command == "/branches" && len(args) < 2) {
		return syntax[command]
	}
	name, err := normalizeRepository(args[0])
	if err != nil {
		return err.Error()
	}
	if command == "/add" {
		return b.addRepository(ctx, name)
	}
	if command == "/remove" {
		err := b.store.update(name, func(repo *repository) (*repository, error) {
			if repo == nil {
				return nil, errRepoMissing
			}
			return nil, nil
		})
		return settingsReply(err, name+" удалён из списка отслеживания.")
	}

	var apply func(*repository) string
	switch command {
	case "/branches":
		selected := args[1:]
		if len(selected) == 1 && selected[0] == "*" {
			selected = nil
		}
		if slices.Contains(selected, "*") {
			return syntax[command]
		}
		slices.Sort(selected)
		selected = slices.Compact(selected)
		apply = func(repo *repository) string {
			if !slices.Equal(repo.Branches, selected) {
				repo.Branches = selected
				repo.Pulls = pullState{}
				repo.NextCheck = time.Time{}
			}
			return "Ветки: " + branchLabel(selected)
		}
	case "/pr":
		if args[1] != "on" && args[1] != "off" {
			return syntax[command]
		}
		enabled := args[1] == "on"
		apply = func(repo *repository) string {
			if repo.NotifyPR != enabled {
				repo.NotifyPR = enabled
				repo.Pulls = pullState{}
				if enabled {
					repo.NextCheck = time.Time{}
				}
			}
			return "Уведомления о PR: " + prLabel(enabled)
		}
	case "/interval":
		interval, err := time.ParseDuration(args[1])
		if err != nil || interval < time.Minute || interval%time.Second != 0 {
			return "Укажи интервал с точностью до секунды, не меньше 1m. Пример: /interval owner/repo 10m"
		}
		apply = func(repo *repository) string {
			repo.IntervalSeconds = int64(interval / time.Second)
			if !repo.NextCheck.IsZero() {
				repo.NextCheck = time.Now().Add(interval)
			}
			return "Интервал: " + intervalLabel(repo.IntervalSeconds)
		}
	}
	var reply string
	err = b.store.update(name, func(repo *repository) (*repository, error) {
		if repo == nil {
			return nil, errRepoMissing
		}
		next := *repo
		reply = apply(&next)
		return &next, nil
	})
	return settingsReply(err, name+"\n"+reply)
}

func (b *bot) addRepository(ctx context.Context, name string) string {
	if b.store.repositories()[name] != nil {
		return errRepoExists.Error()
	}
	canonical, err := b.github.repositoryName(ctx, name)
	if err != nil {
		log.Printf("Find GitHub repository %s: %v", name, err)
		var apiErr *githubError
		if errors.As(err, &apiErr) {
			switch {
			case !apiErr.retry.IsZero():
				return "Достигнут лимит запросов GitHub. Повтори после " + apiErr.retry.UTC().Format("15:04 UTC") + "."
			case apiErr.status == http.StatusNotFound:
				return "Репозиторий не найден или недоступен. Проверь имя и права токена GitHub."
			case apiErr.status == http.StatusUnauthorized || apiErr.status == http.StatusForbidden:
				return "GitHub отклонил запрос. Проверь GITHUB_TOKEN и его права."
			}
		}
		return "Не удалось проверить репозиторий через GitHub. Попробуй ещё раз позже."
	}
	err = b.store.update(canonical, func(repo *repository) (*repository, error) {
		if repo != nil {
			return nil, errRepoExists
		}
		return &repository{NotifyPR: true, IntervalSeconds: 600}, nil
	})
	return settingsReply(err, "Добавлен "+canonical+". Все ветки и PR, интервал 10 минут. Настройки доступны в /help.")
}

func settingsReply(err error, reply string) string {
	switch {
	case err == nil:
		return reply
	case errors.Is(err, errRepoMissing), errors.Is(err, errRepoExists):
		return err.Error()
	default:
		log.Printf("Save repository settings: %v", err)
		return "Не удалось сохранить repositories.json. Проверь журнал бота."
	}
}

func branchLabel(branches []string) string {
	if len(branches) == 0 {
		return "все"
	}
	return strings.Join(branches, ", ")
}

func prLabel(enabled bool) string {
	if enabled {
		return "вкл"
	}
	return "выкл"
}

func intervalLabel(seconds int64) string {
	return time.Duration(seconds * int64(time.Second)).String()
}
