package main

import (
	"errors"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-lb/internal/flatbpe"
	"github.com/tidwall/gjson"
)

// Target IDs identify deployments and provider models even when they
// share an upstream cluster. An unavailable target has no live candidate.
type contextLengthRule struct {
	threshold       int64
	shortID, longID string
}

func parseContextLength(raw gjson.Result, config *Config) error {
	if !raw.Exists() || raw.Type == gjson.Null {
		return nil
	}
	threshold, err := intField(raw.Get("promptTokensThreshold"), "contextLengthRouting.promptTokensThreshold")
	short, long := raw.Get("shortTargetId"), raw.Get("longTargetId")
	if err != nil || threshold <= 0 || threshold > 1<<53-1 || short.Type != gjson.String || long.Type != gjson.String || short.Str == "" || long.Str == "" || short.Str == long.Str {
		return errors.New("contextLengthRouting requires a positive integer threshold and two distinct target IDs")
	}
	for _, candidate := range config.candidates {
		if candidate.Weight != nil || (candidate.TargetID != short.Str && candidate.TargetID != long.Str) {
			return errors.New("contextLengthRouting accepts only unweighted candidates belonging to the two branches")
		}
	}
	config.contextLength = &contextLengthRule{threshold, short.Str, long.Str}
	config.lbMode = true
	return nil
}

func (rule contextLengthRule) selectBranch(config Config, body []byte) Config {
	id := rule.longID
	if shortPrompt(body, rule.threshold) {
		id = rule.shortID
	}
	// Keep every instance of the selected deployment. Health checks and
	// fail-open may only consider instances belonging to this branch.
	var selected []candidateSpec
	for _, c := range config.candidates {
		if c.TargetID == id {
			selected = append(selected, c)
		}
	}
	config.candidates = selected
	return config
}

// Count prompt fields independently so BPE cannot merge across messages.
// Unknown, multimodal or over-budget prompts take the long branch.
func shortPrompt(body []byte, threshold int64) bool {
	if len(body) > 4<<20 || !gjson.ValidBytes(body) {
		return false
	}
	p := promptBudget{remaining: threshold}
	gjson.ParseBytes(body).ForEach(func(key, value gjson.Result) bool {
		switch key.Str {
		case "messages", "input", "prompt", "instructions", "system", "query", "documents":
			p.content(value, 0)
		case "tools", "functions":
			if value.IsArray() {
				p.text(value.Raw)
			}
		}
		return p.remaining > 0
	})
	return p.measured && p.remaining > 0
}

type promptBudget struct {
	remaining int64
	measured  bool
}

func (p *promptBudget) text(text string) {
	if p.remaining <= 0 {
		return
	}
	n, ok := flatbpe.Count(text, p.remaining)
	if !ok {
		p.remaining = 0
		return
	}
	p.remaining -= n
}

func (p *promptBudget) content(v gjson.Result, depth int) {
	if depth > 12 {
		p.remaining = 0
		return
	}
	switch {
	case v.Type == gjson.String:
		p.measured = true
		p.text(v.Str)
	case v.Type == gjson.Number:
		// Pre-tokenized prompt/input arrays carry one token per element.
		p.measured = true
		p.remaining--
	case v.IsArray():
		v.ForEach(func(_, item gjson.Result) bool { p.content(item, depth+1); return p.remaining > 0 })
	case v.IsObject():
		v.ForEach(func(key, item gjson.Result) bool {
			switch key.Str {
			case "content", "text", "thinking", "arguments", "output", "reasoning_content":
				p.content(item, depth+1)
			case "tool_calls", "function_call", "input":
				p.text(item.Raw)
			case "type":
				switch item.Str {
				case "image", "image_url", "input_image", "input_audio", "input_file":
					p.remaining = 0
				}
			}
			return p.remaining > 0
		})
	}
}
