package server

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// imageTokens is what one image costs in the estimate. Quick reads images as
// attachments, so their bytes never reach the prompt; a flat charge keeps a
// screenshot from looking free while staying well under a real image's tokens.
const imageTokens = 1600

// tokenCountRequest is the part of an Anthropic Messages request the estimate
// reads. Protocol scaffolding (ids, roles, flags) is not content.
type tokenCountRequest struct {
	System   json.RawMessage     `json:"system"`
	Messages []tokenCountMessage `json:"messages"`
	Tools    json.RawMessage     `json:"tools"`
}

type tokenCountMessage struct {
	Content json.RawMessage `json:"content"`
}

type tokenCountBlock struct {
	Type    string          `json:"type"`
	Text    string          `json:"text"`
	Input   json.RawMessage `json:"input"`
	Content json.RawMessage `json:"content"`
}

// estimateInputTokens counts the content of a Messages request: the system
// prompt, message text, tool_use input, tool_result text and the tool
// definitions as compact JSON. ASCII bytes cost a quarter of a token each and
// a non-ASCII rune costs one, which is close to how Claude's tokenizer splits
// English and CJK.
func estimateInputTokens(body []byte) int {
	var request tokenCountRequest
	if err := json.Unmarshal(body, &request); err != nil {
		// Not a Messages request: price what arrived rather than nothing.
		return estimateText(string(body))
	}
	tokens := estimateTextBlock(request.System)
	for _, message := range request.Messages {
		tokens += estimateContent(message.Content)
	}
	tokens += estimateText(compactJSON(request.Tools))
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// estimateTextBlock reads a system prompt, which is a string or an array of
// text blocks.
func estimateTextBlock(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return estimateText(text)
	}
	return estimateContent(raw)
}

// estimateContent reads a message content: a string or an array of blocks.
func estimateContent(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var text string
	if err := json.Unmarshal(raw, &text); err == nil {
		return estimateText(text)
	}
	var blocks []tokenCountBlock
	if err := json.Unmarshal(raw, &blocks); err != nil {
		return 0
	}
	tokens := 0
	for _, block := range blocks {
		switch block.Type {
		case "text":
			tokens += estimateText(block.Text)
		case "image", "document":
			// An image is charged flat; a document is read as an attachment
			// too, so it costs about what its text would.
			tokens += imageTokens
		case "tool_use":
			// The block carries no text: its content is the JSON arguments.
			tokens += estimateText(compactJSON(block.Input))
		case "tool_result":
			tokens += estimateContent(block.Content)
		}
	}
	return tokens
}

// estimateText is the shared rule: ASCII bytes over four, plus one per
// non-ASCII rune. A short string still costs a token.
func estimateText(text string) int {
	if text == "" {
		return 0
	}
	ascii, wide := 0, 0
	for _, r := range text {
		if r < utf8.RuneSelf {
			ascii++
			continue
		}
		wide++
	}
	tokens := (ascii+3)/4 + wide
	if tokens < 1 {
		tokens = 1
	}
	return tokens
}

// compactJSON renders a raw JSON value without the whitespace the client
// happened to send, so formatting does not change the estimate.
func compactJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var buffer bytes.Buffer
	if err := json.Compact(&buffer, raw); err != nil {
		return string(raw)
	}
	return buffer.String()
}
