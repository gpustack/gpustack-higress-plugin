package main

// What to send to /tokenize.
//
// Chat messages are forwarded **verbatim**: the engine applies the model's own
// chat template, and any client-side rendering (ChatML, Llama, ...) would
// shift the token ids and make every block hash miss. That is the same shape
// Kthena uses for chat input (tokenization/tokenizer_manager.go), and it is
// why this file no longer renders messages into a string.

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// tokenizeInput returns either the original chat messages (raw JSON array) or
// a text prompt. Exactly one of the two is non-empty on success.
func tokenizeInput(body []byte) (prompt string, messages json.RawMessage, chat bool) {
	root := gjson.ParseBytes(body)

	if m := root.Get("messages"); m.IsArray() && len(m.Array()) > 0 {
		return "", json.RawMessage(m.Raw), true
	}

	if p := root.Get("prompt"); p.Exists() {
		if s := promptValue(p); s != "" {
			return s, nil, false
		}
	}

	// The Responses API carries the conversation in `input`; only the string
	// form maps cleanly onto a completion prompt. Structured input items keep
	// their text, which is the closest a prompt-only endpoint can get.
	if in := root.Get("input"); in.Exists() {
		if s := inputText(in); s != "" {
			return s, nil, false
		}
	}

	return "", nil, false
}

func promptValue(v gjson.Result) string {
	switch {
	case v.Type == gjson.String:
		return v.String()
	case v.IsArray():
		var b strings.Builder
		for _, item := range v.Array() {
			// An array of token ids is a different request shape, and mixing
			// it with strings would produce a prefix no engine ever saw.
			if item.Type != gjson.String {
				return ""
			}
			b.WriteString(item.String())
		}
		return b.String()
	default:
		return ""
	}
}

func contentText(v gjson.Result) string {
	if v.Type == gjson.String {
		return v.String()
	}
	if !v.IsArray() {
		return ""
	}
	var b strings.Builder
	for _, part := range v.Array() {
		if text := part.Get("text"); text.Type == gjson.String {
			b.WriteString(text.String())
		}
	}
	return b.String()
}

func inputText(v gjson.Result) string {
	if v.Type == gjson.String {
		return v.String()
	}
	if !v.IsArray() {
		return ""
	}
	var b strings.Builder
	for _, item := range v.Array() {
		if content := item.Get("content"); content.Exists() {
			b.WriteString(contentText(content))
			continue
		}
		if text := item.Get("text"); text.Type == gjson.String {
			b.WriteString(text.String())
		}
	}
	return b.String()
}
