package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type settings struct {
	telegramToken string
	ownerID       int64
	githubToken   string
}

var telegramTokenPattern = regexp.MustCompile(`^[0-9]+:[A-Za-z0-9_-]+$`)

func readSettings(path string) (settings, error) {
	file, err := os.Open(path)
	if err != nil {
		return settings{}, err
	}
	defer file.Close()

	values := make(map[string]string)
	scanner := bufio.NewScanner(file)
	for lineNumber := 1; scanner.Scan(); lineNumber++ {
		line := strings.TrimSpace(strings.TrimPrefix(scanner.Text(), "\ufeff"))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, ok := strings.Cut(line, "=")
		key = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(key), "export "))
		if !ok || key == "" {
			return settings{}, fmt.Errorf(".env: expected KEY=VALUE on line %d", lineNumber)
		}
		value = strings.TrimSpace(value)
		if value != "" && (value[0] == '\'' || value[0] == '"') {
			quoted, comment, closed := strings.Cut(value[1:], value[:1])
			comment = strings.TrimSpace(comment)
			if !closed || (comment != "" && !strings.HasPrefix(comment, "#")) {
				return settings{}, fmt.Errorf(".env: invalid quoted value on line %d", lineNumber)
			}
			value = quoted
		} else if parts := strings.Fields(value); len(parts) > 1 && strings.HasPrefix(parts[1], "#") {
			value = parts[0]
		} else if strings.HasPrefix(value, "#") {
			value = ""
		}
		values[key] = value
	}
	if err := scanner.Err(); err != nil {
		return settings{}, fmt.Errorf("read .env: %w", err)
	}

	owner, err := strconv.ParseInt(values["TELEGRAM_OWNER_ID"], 10, 64)
	if err != nil || owner <= 0 {
		return settings{}, errors.New("TELEGRAM_OWNER_ID must be a positive numeric Telegram user ID")
	}
	if !telegramTokenPattern.MatchString(values["TELEGRAM_BOT_TOKEN"]) {
		return settings{}, errors.New("TELEGRAM_BOT_TOKEN must contain the token from BotFather")
	}
	return settings{telegramToken: values["TELEGRAM_BOT_TOKEN"], ownerID: owner, githubToken: values["GITHUB_TOKEN"]}, nil
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return err
	}
	dir := filepath.Dir(executable)
	config, err := readSettings(filepath.Join(dir, ".env"))
	if err != nil {
		return err
	}
	store, err := openStore(filepath.Join(dir, "repositories.json"))
	if err != nil {
		return err
	}

	github := &githubClient{
		base:  &url.URL{Scheme: "https", Host: "api.github.com"},
		token: config.githubToken,
	}
	github.http = &http.Client{Timeout: 15 * time.Second, CheckRedirect: github.checkRedirect}
	telegram := &telegramClient{
		base: "https://api.telegram.org/bot" + config.telegramToken,
		http: &http.Client{
			Timeout: 40 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		ownerID: config.ownerID,
	}
	bot := &bot{store: store, github: github, telegram: telegram}
	if err := telegram.call(ctx, "getMe", map[string]any{}, nil); err != nil {
		if ctx.Err() != nil {
			return nil
		}
		return fmt.Errorf("connect to Telegram: %w", err)
	}

	log.Printf("Monitoring GitHub repositories with Telegram owner %d", config.ownerID)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		bot.monitor(ctx)
	}()
	bot.pollTelegram(ctx)
	<-stopped
	return nil
}
