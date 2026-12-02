package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"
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
	ID       int64             `json:"update_id"`
	Message  *telegramMessage  `json:"message"`
	Callback *telegramCallback `json:"callback_query"`
}

type telegramUser struct {
	ID int64 `json:"id"`
}

type telegramMessage struct {
	ID   int64         `json:"message_id"`
	Text string        `json:"text"`
	From *telegramUser `json:"from"`
	Chat struct {
		ID   int64  `json:"id"`
		Type string `json:"type"`
	} `json:"chat"`
}

type telegramCallback struct {
	ID      string           `json:"id"`
	From    *telegramUser    `json:"from"`
	Message *telegramMessage `json:"message"`
	Data    string           `json:"data"`
}

type inlineButton struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

func (t *telegramClient) isOwner(message *telegramMessage, sender *telegramUser) bool {
	return message != nil && sender != nil && sender.ID == t.ownerID &&
		message.Chat.ID == t.ownerID && message.Chat.Type == "private"
}

func (t *telegramClient) call(ctx context.Context, method string, params any, result any) error {
	data, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return t.request(ctx, method, "application/json", bytes.NewReader(data), result)
}

func (t *telegramClient) request(ctx context.Context, method, contentType string, data io.Reader, result any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.base+"/"+method, data)
	if err != nil {
		return errors.New("build Telegram request")
	}
	req.Header.Set("Content-Type", contentType)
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
	_, err := t.show(ctx, 0, text, nil)
	return err
}

func (t *telegramClient) sendNotification(ctx context.Context, text string) error {
	if telegramMessageFits(text) {
		return t.send(ctx, text)
	}

	// Keep a long commit batch together in a single document message.
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	if err := writer.WriteField("chat_id", strconv.FormatInt(t.ownerID, 10)); err != nil {
		return err
	}
	lines := strings.SplitN(text, "\n", 5)
	caption := shortLabel(strings.Join(lines[:min(4, len(lines))], "\n"), 400) + "\n\nПолный список изменений в файле."
	if err := writer.WriteField("caption", caption); err != nil {
		return err
	}
	file, err := writer.CreateFormFile("document", "commits.txt")
	if err != nil {
		return err
	}
	if _, err := io.WriteString(file, text); err != nil {
		return err
	}
	if err := writer.Close(); err != nil {
		return err
	}
	return t.request(ctx, "sendDocument", writer.FormDataContentType(), &body, nil)
}

func telegramMessageFits(text string) bool {
	length := 0
	for _, char := range text {
		length += utf16.RuneLen(char)
		if length > 4096 {
			return false
		}
	}
	return true
}

func (t *telegramClient) show(ctx context.Context, messageID int64, text string, keyboard [][]inlineButton) (int64, error) {
	params := map[string]any{
		"chat_id":              t.ownerID,
		"text":                 text,
		"link_preview_options": map[string]bool{"is_disabled": true},
	}
	if keyboard != nil {
		params["reply_markup"] = map[string]any{"inline_keyboard": keyboard}
	}
	if messageID != 0 {
		params["message_id"] = messageID
		return messageID, t.call(ctx, "editMessageText", params, nil)
	}
	var result telegramMessage
	err := t.call(ctx, "sendMessage", params, &result)
	return result.ID, err
}

func (b *bot) pollTelegram(ctx context.Context) {
	var offset int64
	backoff := time.Second
	menu := telegramMenu{bot: b}
	for ctx.Err() == nil {
		var updates []telegramUpdate
		err := b.telegram.call(ctx, "getUpdates", map[string]any{
			"offset":          offset,
			"timeout":         30,
			"allowed_updates": []string{"message", "callback_query"},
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
			var err error
			switch {
			case update.Callback != nil && b.telegram.isOwner(update.Callback.Message, update.Callback.From):
				err = menu.callback(ctx, update.Callback)
			case update.Message != nil && b.telegram.isOwner(update.Message, update.Message.From):
				err = menu.message(ctx, update.Message.Text)
			}
			if err != nil && ctx.Err() == nil {
				log.Printf("Handle Telegram update: %v", err)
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
