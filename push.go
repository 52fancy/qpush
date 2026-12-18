package main

import (
	"fmt"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxMessageRunes is the maximum rendered message length accepted by the notification API.
const MaxMessageRunes = 4000

// timestampDivider separates the message body from the timestamp line in plain-text messages.
const timestampDivider = "──────────────"

// ValidationError marks invalid caller input. HTTP handlers map it to 400 Bad Request.
type ValidationError struct {
	Message string
}

func (validationError *ValidationError) Error() string {
	return validationError.Message
}

func newValidationError(format string, arguments ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, arguments...)}
}

// PushInput is the request body accepted by POST /notific.
type PushInput struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type renderedPushMessage struct {
	Title string
	Text  string
}

var messageTimeZone = time.FixedZone("UTC+8", 8*60*60)

// renderPushMessage validates input and composes the plain-text QQ message:
// a bracketed title, optional body, divider, and timestamp on the last line,
// each on consecutive lines with no blank lines between sections.
func renderPushMessage(input PushInput, sentAt time.Time) (renderedPushMessage, error) {
	title := collapseWhitespace(input.Title)
	if title == "" {
		return renderedPushMessage{}, newValidationError("title 不能为空")
	}

	messageBody := normalizeMultilineText(input.Body)
	sections := []string{"【" + title + "】"}
	if messageBody != "" {
		sections = append(sections, messageBody)
	}
	sections = append(sections, timestampDivider+"\n"+formatTimestamp(sentAt))

	messageText := strings.Join(sections, "\n")
	if utf8.RuneCountInString(messageText) > MaxMessageRunes {
		return renderedPushMessage{}, newValidationError(
			"生成的消息超过 %d 个字符，请缩短 title 或 body", MaxMessageRunes,
		)
	}

	return renderedPushMessage{Title: title, Text: messageText}, nil
}

// formatTimestamp renders the timestamp line in Beijing time (UTC+8).
func formatTimestamp(sentAt time.Time) string {
	return sentAt.In(messageTimeZone).Format("2006-01-02 15:04:05")
}

// collapseWhitespace trims text and folds any whitespace run into a single space.
func collapseWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// normalizeMultilineText normalizes line endings and trims outer blank lines while keeping paragraphs.
func normalizeMultilineText(text string) string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	for index, line := range lines {
		lines[index] = strings.TrimRight(line, " \t")
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
