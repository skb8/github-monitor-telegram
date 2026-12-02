package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"
)

type telegramClient struct {
	base    string
	http    *http.Client
	ownerID int64
}

type telegramError struct {
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
	Parameters  struct {
		RetryAfter int `json:"retry_after"`
	} `json:"parameters"`
}

func (e *telegramError) Error() string {
	return fmt.Sprintf("Telegram API %d: %s", e.ErrorCode, e.Description)
}

type telegramUpdate struct {
	ID      int64 `json:"update_id"`
	Message *struct {
		Text string `json:"text"`
		From *struct {
			ID int64 `json:"id"`
		} `json:"from"`
		Chat struct {
			ID   int64  `json:"id"`
			Type string `json:"type"`
		} `json:"chat"`
	} `json:"message"`
}

func (t *telegramClient) call(ctx context.Context, method string, params any, result any) error {
	data, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/"+method, bytes.NewReader(data))
	if err != nil {
		return errors.New("build Telegram request")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := t.http.Do(req)
	if err != nil {
		var transportErr *url.Error
		if errors.As(err, &transportErr) {
			return fmt.Errorf("Telegram request: %w", transportErr.Err)
		}
		return errors.New("send Telegram request")
	}
	defer res.Body.Close()
	var response struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		telegramError
	}
	if err := json.NewDecoder(res.Body).Decode(&response); err != nil {
		return fmt.Errorf("decode Telegram response (HTTP %d): %w", res.StatusCode, err)
	}
	if !response.OK {
		return &response.telegramError
	}
	if result != nil {
		return json.Unmarshal(response.Result, result)
	}
	return nil
}

func (t *telegramClient) send(ctx context.Context, text string) error {
	return t.call(ctx, "sendMessage", map[string]any{
		"chat_id":              t.ownerID,
		"text":                 text,
		"link_preview_options": map[string]bool{"is_disabled": true},
	}, nil)
}

func (b *bot) pollTelegram(ctx context.Context) {
	var offset int64
	backoff := time.Second
	for ctx.Err() == nil {
		var updates []telegramUpdate
		err := b.telegram.call(ctx, "getUpdates", map[string]any{
			"offset":          offset,
			"timeout":         30,
			"allowed_updates": []string{"message"},
		}, &updates)
		if err != nil {
			if ctx.Err() == nil {
				log.Printf("Get Telegram updates: %v", err)
				wait(ctx, telegramRetry(err, backoff))
				backoff = min(backoff*2, 30*time.Second)
			}
			continue
		}
		backoff = time.Second
		for _, update := range updates {
			if ctx.Err() != nil {
				return
			}
			offset = max(offset, update.ID+1)
			msg := update.Message
			if msg == nil || msg.From == nil || msg.From.ID != b.telegram.ownerID ||
				msg.Chat.ID != b.telegram.ownerID || msg.Chat.Type != "private" {
				continue
			}
			for _, reply := range splitMessages(b.command(ctx, msg.Text)) {
				if err := b.telegram.send(ctx, reply); err != nil && ctx.Err() == nil {
					log.Printf("Reply to Telegram command: %v", err)
					break
				}
			}
		}
	}
}

func telegramRetry(err error, fallback time.Duration) time.Duration {
	var apiErr *telegramError
	if errors.As(err, &apiErr) && apiErr.Parameters.RetryAfter > 0 {
		return time.Duration(apiErr.Parameters.RetryAfter) * time.Second
	}
	return fallback
}

func wait(ctx context.Context, delay time.Duration) {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-ctx.Done():
	}
}

func splitMessages(text string) []string {
	const limit = 4000
	var messages []string
	for len(text) > limit {
		end := limit
		if newline := strings.LastIndexByte(text[:end], '\n'); newline >= limit/2 {
			end = newline + 1
		} else {
			for !utf8.RuneStart(text[end]) {
				end--
			}
		}
		messages = append(messages, text[:end])
		text = text[end:]
	}
	if text != "" {
		messages = append(messages, text)
	}
	return messages
}
