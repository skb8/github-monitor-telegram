package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestInlineMenuThroughTelegram(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	state := mustOpenStore(t, filepath.Join(t.TempDir(), "repositories.json"))
	const name = "octocat/demo"
	const longBranch = "release/" + "a-long-name-that-would-exceed-the-limit-of-telegram-callback-data-if-it-were-sent-directly"

	type step struct {
		wantBody string
		text     string
		button   string
		sender   int
		chatType string
		stale    bool
	}
	steps := []step{
		{text: "/start"},
		{wantBody: "Список пуст", button: "Добавить репозиторий"},
		{wantBody: "Отправь owner/repo", text: "octocat/ignored", sender: 2},
		{wantBody: "Отправь owner/repo", text: "invalid"},
		{wantBody: "Укажи репозиторий", text: "https://github.com/Octocat/Demo"},
		{wantBody: "Репозиторий добавлен", button: "Выключить PR", sender: 2},
		{wantBody: "Уведомления о PR: вкл", button: "Выключить PR", chatType: "group"},
		{wantBody: "Уведомления о PR: вкл", button: "Выключить PR"},
		{wantBody: "Уведомления о PR: выкл", stale: true},
		{wantBody: "Уведомления о PR: выкл", button: "Включить релизы"},
		{wantBody: "Релизы: вкл", button: "Включить Actions"},
		{wantBody: "GitHub Actions: вкл", button: "Ветки"},
		{wantBody: "Выбери ветки", button: "main"},
		{wantBody: "Выбери ветки", button: "Следующая →"},
		{wantBody: "Выбери ветки", button: "release/"},
		{wantBody: "Выбери ветки", button: "Сохранить (2)"},
		{wantBody: "Ветки: main, release/", button: "Интервал"},
		{wantBody: "Интервал проверки", button: "5 мин"},
		{wantBody: "Интервал: 5m0s", button: "Интервал"},
		{wantBody: "Интервал проверки", button: "Свой интервал"},
		{wantBody: "Отправь интервал", text: "30s"},
		{wantBody: "Укажи интервал", text: "1m30s"},
		{wantBody: "Интервал: 1m30s", button: "Удалить"},
		{wantBody: "Убрать " + name, button: "Отмена"},
		{wantBody: "Интервал: 1m30s", button: "Ветки"},
		{wantBody: "Выбери ветки", button: "Ввести названия"},
		{wantBody: "Отправь названия", text: "future/one main"},
		{wantBody: "Ветки: future/one, main", button: "Ветки"},
		{wantBody: "Выбери ветки", button: "Все ветки"},
		{wantBody: "Ветки: все", button: "Удалить"},
		{wantBody: "Убрать " + name, button: "Удалить из списка"},
	}

	var mu sync.Mutex
	var body, oldButton string
	var keyboard [][]inlineButton
	var acked []string
	var staleAnswered, finished bool
	var branchRequests int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()

		switch r.URL.Path {
		case "/repos/octocat/demo":
			fmt.Fprint(w, "{\"full_name\":\"Octocat/Demo\"}")
		case "/repos/octocat/demo/branches":
			branchRequests++
			branches := make([]branch, 0)
			for _, ref := range []string{"main", "patch/1", "patch/2", "patch/3", "patch/4", "patch/5", "patch/6", "patch/7", longBranch} {
				branches = append(branches, branch{Name: ref})
			}
			_ = json.NewEncoder(w).Encode(branches)
		case "/sendMessage", "/editMessageText":
			var params struct {
				Text      string `json:"text"`
				ChatID    int64  `json:"chat_id"`
				MessageID int64  `json:"message_id"`
				Markup    struct {
					Keyboard [][]inlineButton `json:"inline_keyboard"`
				} `json:"reply_markup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
			}
			if params.ChatID != 1 || (r.URL.Path == "/editMessageText" && params.MessageID != 700) {
				t.Errorf("unexpected Telegram target: %+v", params)
			}
			body, keyboard = params.Text, params.Markup.Keyboard
			for _, row := range keyboard {
				for _, button := range row {
					if len(button.Data) == 0 || len(button.Data) > 64 {
						t.Errorf("invalid callback data: %q", button.Data)
					}
				}
			}
			fmt.Fprint(w, "{\"ok\":true,\"result\":{\"message_id\":700}}")
		case "/answerCallbackQuery":
			var params map[string]string
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
			}
			acked = append(acked, params["callback_query_id"])
			if strings.Contains(params["text"], "/menu") {
				staleAnswered = true
			}
			fmt.Fprint(w, "{\"ok\":true,\"result\":true}")
		case "/getUpdates":
			var params struct {
				Offset  int      `json:"offset"`
				Allowed []string `json:"allowed_updates"`
			}
			if err := json.NewDecoder(r.Body).Decode(&params); err != nil {
				t.Error(err)
			}
			if !slices.Contains(params.Allowed, "callback_query") {
				t.Error("getUpdates did not subscribe to callback queries")
			}
			index := max(0, params.Offset-1)
			if index == len(steps) {
				finished = true
				cancel()
				return
			}
			s := steps[index]
			if !strings.Contains(body, s.wantBody) {
				t.Errorf("step %d: menu = %q, want %q", index, body, s.wantBody)
			}
			if s.wantBody == "Ветки: main, release/" {
				repo := state.repositories()[name]
				if repo == nil || !reflect.DeepEqual(repo.Branches, []string{"main", longBranch}) || repo.NotifyPR ||
					!repo.NotifyReleases || !repo.NotifyActions {
					t.Errorf("wrong saved branches or notification preferences: %+v", repo)
				}
			}
			if s.wantBody == "Интервал: 1m30s" {
				repo := state.repositories()[name]
				if repo == nil || repo.IntervalSeconds != 90 {
					t.Errorf("custom interval was not saved: %+v", repo)
				}
			}
			sender := max(1, s.sender)
			chatID, chatType := 1, "private"
			if s.chatType != "" {
				chatID, chatType = -1, s.chatType
			}
			if s.button == "" && !s.stale {
				fmt.Fprintf(w, "{\"ok\":true,\"result\":[{\"update_id\":%d,\"message\":{\"from\":{\"id\":%d},\"chat\":{\"id\":%d,\"type\":%q},\"text\":%q}}]}",
					index+1, sender, chatID, chatType, s.text)
				return
			}
			key := oldButton
			if !s.stale {
				key = ""
				for _, row := range keyboard {
					for _, button := range row {
						if strings.HasPrefix(button.Text, s.button) {
							key = button.Data
							break
						}
					}
				}
				if key == "" {
					t.Errorf("step %d: could not find %q in %v", index, s.button, keyboard)
				}
				if s.button == "Выключить PR" {
					oldButton = key
				}
			}
			fmt.Fprintf(w, "{\"ok\":true,\"result\":[{\"update_id\":%d,\"callback_query\":{\"id\":%q,\"from\":{\"id\":%d},\"message\":{\"message_id\":700,\"chat\":{\"id\":%d,\"type\":%q}},\"data\":%q}}]}",
				index+1, fmt.Sprintf("callback-%d", index), sender, chatID, chatType, key)
		default:
			t.Errorf("unexpected HTTP request: %s", r.URL)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	b := &bot{
		store:    state,
		github:   testGitHub(t, server, ""),
		telegram: &telegramClient{base: server.URL, http: server.Client(), ownerID: 1},
	}
	b.pollTelegram(ctx)
	mu.Lock()
	defer mu.Unlock()
	if !finished || !staleAnswered || branchRequests != 3 || !strings.Contains(body, "Список пуст") {
		t.Errorf("flow did not finish as expected: finished=%t stale=%t branch requests=%d last menu=%q", finished, staleAnswered, branchRequests, body)
	}
	for i, s := range steps {
		wantAck := (s.button != "" || s.stale) && s.sender != 2 && s.chatType != "group"
		if got := slices.Contains(acked, fmt.Sprintf("callback-%d", i)); got != wantAck {
			t.Errorf("step %d: callback acknowledgement = %t, want %t", i, got, wantAck)
		}
	}
	if repos := mustOpenStore(t, state.path).repositories(); len(repos) != 0 {
		t.Errorf("expected empty repository store after confirmed removal, got %v", repos)
	}
}
