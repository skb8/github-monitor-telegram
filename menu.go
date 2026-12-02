package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"
)

const menuPageSize = 8

type menuAction func(context.Context) error

type menuChoice struct {
	label string
	run   menuAction
}

// Navigation and input belong to the Telegram polling loop. Repository settings
// are written through the same methods as the text commands.
type telegramMenu struct {
	bot        *bot
	messageID  int64
	generation uint64
	actions    map[string]menuAction
	input      func(context.Context, string) error
}

func (m *telegramMenu) message(ctx context.Context, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	if strings.HasPrefix(text, "/") {
		switch commandName(strings.Fields(text)[0]) {
		case "/start", "/menu":
			m.messageID, m.actions, m.input = 0, nil, nil
			return m.repositories(ctx, 0, "")
		case "/cancel":
			return m.repositories(ctx, 0, "")
		}
		for _, reply := range splitMessages(m.bot.command(ctx, text)) {
			if err := m.bot.telegram.send(ctx, reply); err != nil {
				return err
			}
		}
		return nil
	}
	if m.input != nil {
		return m.input(ctx, text)
	}
	return nil
}

func (m *telegramMenu) callback(ctx context.Context, query *telegramCallback) error {
	params := map[string]string{"callback_query_id": query.ID}
	action := m.actions[query.Data]
	if query.Message.ID != m.messageID || action == nil {
		params["text"] = "Меню устарело. Открой /menu."
		return m.bot.telegram.call(ctx, "answerCallbackQuery", params, nil)
	}
	ackErr := m.bot.telegram.call(ctx, "answerCallbackQuery", params, nil)
	return errors.Join(ackErr, action(ctx))
}

func (m *telegramMenu) show(ctx context.Context, body string, rows ...[]menuChoice) error {
	generation := m.generation + 1
	prefix := strconv.FormatUint(generation, 36) + ":"
	actions := make(map[string]menuAction)
	keyboard := make([][]inlineButton, 0, len(rows))
	for _, row := range rows {
		buttons := make([]inlineButton, 0, len(row))
		for _, choice := range row {
			key := prefix + strconv.Itoa(len(actions))
			actions[key] = choice.run
			buttons = append(buttons, inlineButton{Text: choice.label, Data: key})
		}
		keyboard = append(keyboard, buttons)
	}
	id, err := m.bot.telegram.show(ctx, m.messageID, body, keyboard)
	if err != nil {
		return err
	}
	m.messageID, m.generation, m.actions, m.input = id, generation, actions, nil
	return nil
}

func (m *telegramMenu) prompt(ctx context.Context, body, notice string, back menuAction, input func(context.Context, string) error) error {
	if err := m.show(ctx, menuText(body, notice), []menuChoice{{"Отмена", back}}); err != nil {
		return err
	}
	m.input = input
	return nil
}

func (m *telegramMenu) repositories(ctx context.Context, page int, notice string) error {
	names := slices.Sorted(maps.Keys(m.bot.store.repositories()))
	page, start, end := menuPage(page, len(names))
	title := "Репозитории"
	if len(names) == 0 {
		title += "\nСписок пуст."
	}
	var rows [][]menuChoice
	for _, name := range names[start:end] {
		rows = append(rows, []menuChoice{{shortLabel(name, 55), func(ctx context.Context) error {
			return m.repository(ctx, name, "")
		}}})
	}
	rows = appendPageButtons(rows, page, end < len(names), func(ctx context.Context, target int) error {
		return m.repositories(ctx, target, "")
	})
	rows = append(rows, []menuChoice{
		{"Добавить репозиторий", func(ctx context.Context) error { return m.add(ctx, "") }},
		{"Команды", func(ctx context.Context) error {
			return m.show(ctx, help, []menuChoice{{"Назад", m.toRepositories}})
		}},
	})
	return m.show(ctx, menuText(title, notice), rows...)
}

func (m *telegramMenu) toRepositories(ctx context.Context) error {
	return m.repositories(ctx, 0, "")
}

func (m *telegramMenu) add(ctx context.Context, notice string) error {
	return m.prompt(ctx, "Отправь owner/repo или ссылку на репозиторий GitHub.", notice, m.toRepositories,
		func(ctx context.Context, text string) error {
			name, err := m.bot.addRepository(ctx, text)
			if err != nil {
				return m.add(ctx, settingsReply(err, ""))
			}
			return m.repository(ctx, name, "Репозиторий добавлен.")
		})
}

func (m *telegramMenu) repository(ctx context.Context, name, notice string) error {
	repo := m.bot.store.repositories()[name]
	if repo == nil {
		if notice == "" {
			notice = errRepoMissing.Error()
		}
		return m.repositories(ctx, 0, notice)
	}
	text := fmt.Sprintf("%s\n\nВетки: %s\nУведомления о PR: %s\nРелизы: %s\nGitHub Actions: %s\nИнтервал: %s",
		name, shortLabel(branchLabel(repo.Branches), 180), prLabel(repo.NotifyPR), prLabel(repo.NotifyReleases),
		prLabel(repo.NotifyActions), intervalLabel(repo.IntervalSeconds))
	toggle := func(label string, enabled bool, set func(string, bool) error) menuChoice {
		verb := "Включить "
		if enabled {
			verb = "Выключить "
		}
		return menuChoice{verb + label, func(ctx context.Context) error {
			err := set(name, !enabled)
			return m.repository(ctx, name, settingsReply(err, ""))
		}}
	}
	return m.show(ctx, menuText(text, notice),
		[]menuChoice{
			{"Ветки", func(ctx context.Context) error { return m.branches(ctx, name) }},
			toggle("PR", repo.NotifyPR, m.bot.setPR),
		},
		[]menuChoice{
			toggle("релизы", repo.NotifyReleases, m.bot.setReleases),
			toggle("Actions", repo.NotifyActions, m.bot.setActions),
		},
		[]menuChoice{{"Интервал", func(ctx context.Context) error { return m.intervals(ctx, name) }}},
		[]menuChoice{
			{"Назад", m.toRepositories},
			{"Удалить", func(ctx context.Context) error { return m.confirmRemoval(ctx, name) }},
		},
	)
}

func (m *telegramMenu) confirmRemoval(ctx context.Context, name string) error {
	return m.show(ctx, "Убрать "+name+" из списка отслеживания?",
		[]menuChoice{
			{"Отмена", func(ctx context.Context) error { return m.repository(ctx, name, "") }},
			{"Удалить из списка", func(ctx context.Context) error {
				if err := m.bot.removeRepository(name); err != nil {
					return m.repository(ctx, name, settingsReply(err, ""))
				}
				return m.repositories(ctx, 0, name+" удалён из списка.")
			}},
		},
	)
}

func (m *telegramMenu) intervals(ctx context.Context, name string) error {
	makeChoice := func(label string, interval time.Duration) menuChoice {
		return menuChoice{label, func(ctx context.Context) error {
			return m.saveInterval(ctx, name, interval)
		}}
	}
	return m.show(ctx, name+"\n\nИнтервал проверки",
		[]menuChoice{makeChoice("1 мин", time.Minute), makeChoice("5 мин", 5*time.Minute), makeChoice("10 мин", 10*time.Minute)},
		[]menuChoice{makeChoice("30 мин", 30*time.Minute), makeChoice("1 ч", time.Hour)},
		[]menuChoice{
			{"Свой интервал", func(ctx context.Context) error { return m.customInterval(ctx, name, "") }},
			{"Назад", func(ctx context.Context) error { return m.repository(ctx, name, "") }},
		},
	)
}

func (m *telegramMenu) customInterval(ctx context.Context, name, notice string) error {
	return m.prompt(ctx, name+"\n\nОтправь интервал, например 1m30s, 10m или 2h. Минимум 1m.", notice,
		func(ctx context.Context) error { return m.intervals(ctx, name) },
		func(ctx context.Context, text string) error {
			interval, err := parseInterval(text)
			if err != nil {
				return m.customInterval(ctx, name, err.Error())
			}
			return m.saveInterval(ctx, name, interval)
		})
}

func (m *telegramMenu) saveInterval(ctx context.Context, name string, interval time.Duration) error {
	err := m.bot.setInterval(name, interval)
	return m.repository(ctx, name, settingsReply(err, "Интервал сохранён."))
}

type branchSelection struct {
	repo     string
	names    []string
	selected map[string]bool
}

func (m *telegramMenu) branches(ctx context.Context, name string) error {
	repo := m.bot.store.repositories()[name]
	if repo == nil {
		return m.repository(ctx, name, "")
	}
	pages := repo.BranchPages
	if pages == nil {
		var err error
		pages, err = m.bot.github.branchPages(ctx, name, nil)
		if err != nil && ctx.Err() == nil {
			log.Printf("Load branch choices for %s: %v", name, err)
		}
	}
	heads := branchHeads(pages, nil)
	selected := make(map[string]bool, len(repo.Branches))
	for _, branch := range repo.Branches {
		selected[branch] = true
		heads[branch] = ""
	}
	draft := branchSelection{name, slices.Sorted(maps.Keys(heads)), selected}
	return m.branchChoices(ctx, draft, 0)
}

func (m *telegramMenu) branchChoices(ctx context.Context, draft branchSelection, page int) error {
	page, start, end := menuPage(page, len(draft.names))
	body := draft.repo + "\n\nВыбери ветки и нажми «Сохранить»."
	if len(draft.names) == 0 {
		body = draft.repo + "\n\nСписок веток пуст или недоступен. Названия можно ввести вручную."
	}
	rows := [][]menuChoice{{{"Все ветки", func(ctx context.Context) error {
		return m.saveBranches(ctx, draft.repo, nil)
	}}}}
	for _, branch := range draft.names[start:end] {
		label := shortLabel(branch, 52)
		if draft.selected[branch] {
			label = "✓ " + label
		}
		rows = append(rows, []menuChoice{{label, func(ctx context.Context) error {
			next := draft
			next.selected = maps.Clone(draft.selected)
			if next.selected[branch] {
				delete(next.selected, branch)
			} else {
				next.selected[branch] = true
			}
			return m.branchChoices(ctx, next, page)
		}}})
	}
	rows = appendPageButtons(rows, page, end < len(draft.names), func(ctx context.Context, target int) error {
		return m.branchChoices(ctx, draft, target)
	})
	if len(draft.selected) > 0 {
		label := fmt.Sprintf("Сохранить (%d)", len(draft.selected))
		rows = append(rows, []menuChoice{{label, func(ctx context.Context) error {
			return m.saveBranches(ctx, draft.repo, slices.Collect(maps.Keys(draft.selected)))
		}}})
	}
	rows = append(rows, []menuChoice{
		{"Ввести названия", func(ctx context.Context) error { return m.customBranches(ctx, draft, page, "") }},
		{"Назад", func(ctx context.Context) error { return m.repository(ctx, draft.repo, "") }},
	})
	return m.show(ctx, body, rows...)
}

func (m *telegramMenu) customBranches(ctx context.Context, draft branchSelection, page int, notice string) error {
	return m.prompt(ctx, draft.repo+"\n\nОтправь названия веток через пробел, например main release/v2.", notice,
		func(ctx context.Context) error { return m.branchChoices(ctx, draft, page) },
		func(ctx context.Context, text string) error {
			branches, err := parseBranches(strings.Fields(text))
			if err != nil {
				return m.customBranches(ctx, draft, page, err.Error())
			}
			return m.saveBranches(ctx, draft.repo, branches)
		})
}

func (m *telegramMenu) saveBranches(ctx context.Context, name string, branches []string) error {
	err := m.bot.setBranches(name, branches)
	return m.repository(ctx, name, settingsReply(err, "Ветки сохранены."))
}

func menuPage(page, count int) (number, start, end int) {
	number = min(page, max(0, count-1)/menuPageSize)
	start = number * menuPageSize
	end = min(start+menuPageSize, count)
	return
}

func appendPageButtons(rows [][]menuChoice, page int, more bool, navigate func(context.Context, int) error) [][]menuChoice {
	var buttons []menuChoice
	if page > 0 {
		buttons = append(buttons, menuChoice{"← Предыдущая", func(ctx context.Context) error { return navigate(ctx, page-1) }})
	}
	if more {
		buttons = append(buttons, menuChoice{"Следующая →", func(ctx context.Context) error { return navigate(ctx, page+1) }})
	}
	if len(buttons) == 0 {
		return rows
	}
	return append(rows, buttons)
}

func menuText(body, notice string) string {
	if notice == "" {
		return body
	}
	return body + "\n\n" + notice
}

func shortLabel(label string, maxRunes int) string {
	runes := []rune(label)
	if len(runes) <= maxRunes {
		return label
	}
	return string(runes[:maxRunes-1]) + "…"
}
