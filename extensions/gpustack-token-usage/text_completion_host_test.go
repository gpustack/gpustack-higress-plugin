package main

import (
	"fmt"
	"testing"
)

func TestTextCompletionCumulativeUsageReport(t *testing.T) {
	frame := func(tokens int) []byte {
		return []byte(fmt.Sprintf("data: {\"id\":\"cmpl-1\",\"object\":\"text_completion\",\"model\":\"m\",\"choices\":[{\"index\":0,\"text\":\"x\",\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":25,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n", tokens, 25+tokens))
	}
	report := runImageExchange(t, imageExchange{
		path: "/v1/completions", contentType: "application/json", status: "200",
		body:        []byte(`{"model":"m","prompt":"hi","stream":true,"stream_options":{"include_usage":true,"continuous_usage_stats":true}}`),
		respHeaders: sseType(),
		chunks:      [][]byte{frame(0), frame(2), frame(5), []byte("data: {\"object\":\"unrelated\",\"usage\":{\"prompt_tokens\":25,\"completion_tokens\":15,\"total_tokens\":40}}\n\n"), []byte("data: [DONE]\n\n")},
	})
	if !report.Get("completed").Bool() || report.Get("input_token").Int() != 25 ||
		report.Get("output_token").Int() != 5 || report.Get("total_token").Int() != 30 {
		t.Fatalf("wrong final text completion usage report: %s", report.Raw)
	}
}
