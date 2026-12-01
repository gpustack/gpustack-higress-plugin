package main

import (
	"strings"
	"testing"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer"
)

func TestNonStreamingOutputPerChoice(t *testing.T) {
	// Two one-token answers are two tokens, not the one a concatenated
	// "ab" would cost.
	body := []byte(`{"choices":[{"index":0,"message":{"content":"a"}},{"index":1,"message":{"content":"b"}}]}`)
	acc, truncated := tokenizer.ResponseTextEach(body)
	if truncated {
		t.Fatalf("truncated")
	}
	_, out, err := estimateTokens(tokenEstimationConfig{Enabled: true, Options: tokenizer.DefaultOptions()}, tokenizer.Request{}, acc)
	if err != nil || out == nil || *out != 2 {
		t.Errorf("out=%v err=%v, want 2", out, err)
	}
}

func TestAccumulateOutputTextFlagsTruncation(t *testing.T) {
	c := newCtx()
	c.SetContext(EstimateOutputKey, true)
	full := strings.Repeat("a", tokenizer.MaxTextBytes)
	accumulateOutputText(c, []byte(`{"choices":[{"delta":{"content":"`+full+`"}}]}`))
	if !c.GetBoolContext(OutputTruncatedKey, false) {
		t.Errorf("a stream that reached the cap must be flagged truncated")
	}
	accumulateOutputText(c, []byte(`{"choices":[{"delta":{"content":"more"}}]}`))
	acc, _ := c.GetContext(OutputTextKey).(map[int][]byte)
	if tokenizer.TotalBytes(acc) != tokenizer.MaxTextBytes {
		t.Errorf("retained %d bytes, want the cap", tokenizer.TotalBytes(acc))
	}
}
