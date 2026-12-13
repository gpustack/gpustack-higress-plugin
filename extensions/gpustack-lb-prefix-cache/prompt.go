package main

// Prompt extraction and the rolling hash chain.
//
// Both halves are pure functions, which is deliberate: the hash algorithm is
// the one place where a silent change is invisible (every score just becomes
// slightly wrong, forever), so it has to be pinned down by tests without a
// wasm host.

import (
	"strconv"
	"strings"

	"github.com/cespare/xxhash/v2"
	"github.com/tidwall/gjson"
)

// promptFromBody extracts the text the engine will actually condition on.
//
// The three shapes cover the API surfaces aistack routes:
//
//	prompt    / completions, string or array of strings
//	messages  / chat/completions, rendered as ChatML
//	input     / responses, a string or an array of message items
//
// ChatML is Kthena's rendering (utils.GetPromptString) and the same template
// vLLM applies for these models in practice. It is an approximation of the
// engine's own tokenizer input -- good enough for prefix *matching*, which
// only needs requests with the same prefix to produce the same bytes.
func promptFromBody(body []byte) string {
	root := gjson.ParseBytes(body)

	if p := root.Get("prompt"); p.Exists() {
		if s := promptValue(p); s != "" {
			return s
		}
	}

	if messages := root.Get("messages"); messages.IsArray() {
		if s := chatML(messages); s != "" {
			return s
		}
	}

	if in := root.Get("input"); in.Exists() {
		if s := inputText(in); s != "" {
			return s
		}
	}

	return ""
}

func promptValue(v gjson.Result) string {
	switch {
	case v.Type == gjson.String:
		return v.String()
	case v.IsArray():
		var b strings.Builder
		for _, item := range v.Array() {
			// An array of token ids is a different request shape, and mixing
			// it with strings would produce a prefix that no engine ever saw.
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

func chatML(messages gjson.Result) string {
	var b strings.Builder
	for _, msg := range messages.Array() {
		role := msg.Get("role").String()
		content := contentText(msg.Get("content"))
		if role == "" || content == "" {
			continue
		}
		b.WriteString("<|im_start|>")
		b.WriteString(role)
		b.WriteString("\n")
		b.WriteString(content)
		b.WriteString("<|im_end|>\n")
	}
	return b.String()
}

// contentText handles both the string form and the parts form
// (`[{"type":"text","text":"..."}]`). Non-text parts -- images, audio -- are
// skipped: they do not contribute to a text prefix.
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

// hashPrompt is the rolling hash chain, ported from Kthena's
// prefix_cache.go:229.
//
// Each hash is xxhash(decimal(previousHash) ++ block). Prev is seeded with the
// model name so two models with the same prompt cannot share blocks. Because
// every hash depends on all earlier ones, "the hash at position i matches"
// proves blocks 0..i match -- which is why matching only has to look for the
// **last** matching hash.
//
// The block count is capped at maxBlocks: prompts beyond the cap are scored on
// their first maxBlocks blocks only, so one pathological request cannot make
// every other request expensive.
func hashPrompt(model, prompt string, blockSize, maxBlocks int) []uint64 {
	if prompt == "" || blockSize <= 0 || maxBlocks <= 0 {
		return nil
	}

	prev := xxhash.Sum64String(model)
	res := make([]uint64, 0, minBlocks(len(prompt), blockSize, maxBlocks))

	// Reused across iterations: AppendUint + block bytes is byte-identical to
	// fmt.Sprintf("%d%s", prev, block) without an allocation per block.
	var buf []byte
	start := 0
	for i := 0; i < maxBlocks && start < len(prompt); i++ {
		end := start + blockSize
		if end > len(prompt) {
			end = len(prompt)
		}

		buf = buf[:0]
		buf = strconv.AppendUint(buf, prev, 10)
		buf = append(buf, prompt[start:end]...)
		curr := xxhash.Sum64(buf)

		res = append(res, curr)
		prev = curr
		start = end
		if start == len(prompt) {
			break
		}
	}
	return res
}

func minBlocks(length, blockSize, maxBlocks int) int {
	blocks := (length + blockSize - 1) / blockSize
	if blocks > maxBlocks {
		return maxBlocks
	}
	return blocks
}
