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

/menu — открыть меню с кнопками
/add owner/repo — добавить репозиторий. Вместо имени можно указать ссылку GitHub.
/list — показать настройки репозиториев
/branches owner/repo main release/v2 — отслеживать указанные ветки
/branches owner/repo * — отслеживать все ветки
/pr owner/repo on|off — включить или выключить уведомления о PR
/releases owner/repo on|off — уведомления о публикации релизов
/actions owner/repo on|off — уведомления о завершении GitHub Actions
/interval owner/repo 10m — задать интервал (например, 1m30s или 2h, минимум 1m)
/remove owner/repo — удалить репозиторий
/cancel — отменить ввод и вернуться к списку

По умолчанию отслеживаются все ветки и PR, проверка каждые 10 минут.`

var repoPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*/[a-zA-Z0-9_.-]+$`)

type userError string

func (e userError) Error() string { return string(e) }

const (
	errInvalidRepo = userError("Укажи репозиторий в формате owner/repo или https://github.com/owner/repo.")
	errRepoExists  = userError("Репозиторий уже отслеживается.")
	errRepoMissing = userError("Этот репозиторий пока не отслеживается.")
	errBranches    = userError("Укажи названия веток через пробел или * для всех веток.")
	errInterval    = userError("Укажи интервал с точностью до секунды, не меньше 1m. Примеры: 10m, 1m30s, 2h.")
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
	command := commandName(args[0])
	switch command {
	case "/start", "/help":
		return help
	case "/list":
		return b.listRepositories()
	case "/add", "/remove", "/branches", "/pr", "/releases", "/actions", "/interval":
		return b.repositoryCommand(ctx, command, args[1:])
	default:
		return "Меню доступно в /menu, команды — в /help."
	}
}

func commandName(firstWord string) string {
	command, _, _ := strings.Cut(firstWord, "@")
	return command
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
		fmt.Fprintf(&list, "%s\nВетки: %s · PR: %s · Релизы: %s · Actions: %s · Интервал: %s\n\n",
			name, branchLabel(repo.Branches), prLabel(repo.NotifyPR), prLabel(repo.NotifyReleases), prLabel(repo.NotifyActions), intervalLabel(repo.IntervalSeconds))
	}
	return strings.TrimSpace(list.String())
}

func (b *bot) repositoryCommand(ctx context.Context, command string, args []string) string {
	syntax := map[string]string{
		"/add":      "/add owner/repo",
		"/remove":   "/remove owner/repo",
		"/branches": "/branches owner/repo * или /branches owner/repo main release/v2",
		"/pr":       "/pr owner/repo on|off",
		"/releases": "/releases owner/repo on|off",
		"/actions":  "/actions owner/repo on|off",
		"/interval": "/interval owner/repo 10m",
	}
	if len(args) == 0 || ((command == "/add" || command == "/remove") && len(args) != 1) ||
		((command == "/pr" || command == "/releases" || command == "/actions" || command == "/interval") && len(args) != 2) ||
		(command == "/branches" && len(args) < 2) {
		return syntax[command]
	}
	if command == "/add" {
		name, err := b.addRepository(ctx, args[0])
		return settingsReply(err, "Добавлен "+name+". Все ветки и PR, интервал 10 минут. Настройки доступны в /menu.")
	}
	name, err := normalizeRepository(args[0])
	if err != nil {
		return err.Error()
	}
	switch command {
	case "/remove":
		return settingsReply(b.removeRepository(name), name+" удалён из списка отслеживания.")
	case "/branches":
		selected, err := parseBranches(args[1:])
		if err != nil {
			return syntax[command]
		}
		return settingsReply(b.setBranches(name, selected), name+"\nВетки: "+branchLabel(selected))
	case "/pr", "/releases", "/actions":
		if args[1] != "on" && args[1] != "off" {
			return syntax[command]
		}
		enabled := args[1] == "on"
		switch command {
		case "/pr":
			return settingsReply(b.setPR(name, enabled), name+"\nУведомления о PR: "+prLabel(enabled))
		case "/releases":
			return settingsReply(b.setReleases(name, enabled), name+"\nУведомления о релизах: "+prLabel(enabled))
		case "/actions":
			return settingsReply(b.setActions(name, enabled), name+"\nУведомления о GitHub Actions: "+prLabel(enabled))
		}
	case "/interval":
		interval, err := parseInterval(args[1])
		if err != nil {
			return err.Error()
		}
		return settingsReply(b.setInterval(name, interval), name+"\nИнтервал: "+interval.String())
	}
	return ""
}

func parseBranches(branches []string) ([]string, error) {
	if len(branches) == 1 && branches[0] == "*" {
		return nil, nil
	}
	if len(branches) == 0 || slices.Contains(branches, "*") {
		return nil, errBranches
	}
	return branches, nil
}

func parseInterval(text string) (time.Duration, error) {
	interval, err := time.ParseDuration(text)
	if err != nil || interval < time.Minute || interval%time.Second != 0 {
		return 0, errInterval
	}
	return interval, nil
}

func (b *bot) addRepository(ctx context.Context, input string) (string, error) {
	name, err := normalizeRepository(input)
	if err != nil {
		return "", err
	}
	if b.store.repositories()[name] != nil {
		return "", errRepoExists
	}
	canonical, err := b.github.repositoryName(ctx, name)
	if err != nil {
		log.Printf("Find GitHub repository %s: %v", name, err)
		return "", repositoryLookupError(err)
	}
	err = b.store.update(canonical, func(repo *repository) (*repository, error) {
		if repo != nil {
			return nil, errRepoExists
		}
		return &repository{NotifyPR: true, IntervalSeconds: 600}, nil
	})
	return canonical, err
}

func repositoryLookupError(err error) error {
	var apiErr *githubError
	if errors.As(err, &apiErr) {
		switch {
		case !apiErr.retry.IsZero():
			return userError("Достигнут лимит запросов GitHub. Повтори после " + apiErr.retry.UTC().Format("15:04 UTC") + ".")
		case apiErr.status == http.StatusNotFound:
			return userError("Репозиторий не найден или недоступен. Проверь имя и права токена GitHub.")
		case apiErr.status == http.StatusUnauthorized || apiErr.status == http.StatusForbidden:
			return userError("GitHub отклонил запрос. Проверь GITHUB_TOKEN и его права.")
		}
	}
	return userError("Не удалось проверить репозиторий через GitHub. Попробуй ещё раз позже.")
}

func (b *bot) removeRepository(name string) error {
	return b.store.update(name, func(repo *repository) (*repository, error) {
		if repo == nil {
			return nil, errRepoMissing
		}
		return nil, nil
	})
}

func (b *bot) editRepository(name string, apply func(*repository)) error {
	return b.store.update(name, func(repo *repository) (*repository, error) {
		if repo == nil {
			return nil, errRepoMissing
		}
		next := *repo
		apply(&next)
		return &next, nil
	})
}

func (b *bot) setBranches(name string, selected []string) error {
	selected = slices.Clone(selected)
	slices.Sort(selected)
	selected = slices.Compact(selected)
	return b.editRepository(name, func(repo *repository) {
		if !slices.Equal(repo.Branches, selected) {
			repo.Branches = selected
			repo.Pulls = pullState{}
			repo.NextCheck = time.Time{}
		}
	})
}

func (b *bot) setPR(name string, enabled bool) error {
	return b.editRepository(name, func(repo *repository) {
		if repo.NotifyPR != enabled {
			repo.NotifyPR = enabled
			repo.Pulls = pullState{}
			if enabled {
				repo.NextCheck = time.Time{}
			}
		}
	})
}

func (b *bot) setReleases(name string, enabled bool) error {
	return b.editRepository(name, func(repo *repository) {
		if repo.NotifyReleases != enabled {
			repo.NotifyReleases = enabled
			repo.ReleasePages = nil
			if enabled {
				repo.NextCheck = time.Time{}
			}
		}
	})
}

func (b *bot) setActions(name string, enabled bool) error {
	return b.editRepository(name, func(repo *repository) {
		if repo.NotifyActions != enabled {
			repo.NotifyActions = enabled
			repo.Actions = workflowState{}
			if enabled {
				repo.NextCheck = time.Time{}
			}
		}
	})
}

func (b *bot) setInterval(name string, interval time.Duration) error {
	return b.editRepository(name, func(repo *repository) {
		repo.IntervalSeconds = int64(interval / time.Second)
		if !repo.NextCheck.IsZero() {
			repo.NextCheck = time.Now().Add(interval)
		}
	})
}

func settingsReply(err error, reply string) string {
	if err == nil {
		return reply
	}
	var message userError
	if errors.As(err, &message) {
		return message.Error()
	}
	log.Printf("Save repository settings: %v", err)
	return "Не удалось сохранить repositories.json. Проверь журнал бота."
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
