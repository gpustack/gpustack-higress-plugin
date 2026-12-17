package main

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/tidwall/gjson"
)

// The timing extras are computed on the first usage-bearing frame, which for a
// cumulative stream reports zero completion tokens. Both extras must stay
// non-negative there: tokens_per_second had no output-token guard and a first
// frame landing 1 ms after the first token produced -1000.
func TestCumulativeStreamTimingExtrasAreNotNegative(t *testing.T) {
	frame := func(completion int) []byte {
		return []byte(fmt.Sprintf("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}],\"usage\":{\"prompt_tokens\":25,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n", completion, 25+completion))
	}
	_, body := runImageExchangeWithBody(t, imageExchange{
		path: "/v1/chat/completions", contentType: "application/json", status: "200",
		body:        []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":{"include_usage":true,"continuous_usage_stats":true}}`),
		respHeaders: sseType(),
		chunks:      [][]byte{frame(0), frame(1), frame(5), []byte("data: [DONE]\n\n")},
	})
	frames := 0
	for line := range bytes.SplitSeq(body, []byte("\n")) {
		payload := bytes.TrimPrefix(line, []byte("data: "))
		if !gjson.GetBytes(payload, "usage.time_to_first_token_ms").Exists() {
			continue
		}
		frames++
		for _, key := range []string{"time_per_output_token_ms", "tokens_per_second"} {
			if v := gjson.GetBytes(payload, "usage."+key).Float(); v < 0 {
				t.Fatalf("usage.%s = %v on a zero-token cumulative frame: %s", key, v, payload)
			}
		}
	}
	if frames != 3 {
		t.Fatalf("got %d frames carrying timing extras; want 3: %s", frames, body)
	}
}

func TestStreamingReportUsesFinalCumulativeUsage(t *testing.T) {
	for _, tc := range []struct {
		name      string
		options   string
		early     []int
		final     int
		usageOnly bool
	}{
		{"continuous", `{"include_usage":true,"continuous_usage_stats":true}`, []int{0, 1, 2, 3, 4}, 5, true},
		{"continuous without final usage-only frame", `{"include_usage":true,"continuous_usage_stats":true}`, []int{0, 1, 5}, 5, false},
		{"usage only", `{"include_usage":true}`, nil, 5, true},
		{"zero completion", `{"include_usage":true,"continuous_usage_stats":true}`, []int{0}, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame := func(choices string, completion int) []byte {
				return []byte(fmt.Sprintf("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":%s,\"usage\":{\"prompt_tokens\":25,\"completion_tokens\":%d,\"total_tokens\":%d}}\n\n", choices, completion, 25+completion))
			}
			var chunks [][]byte
			if len(tc.early) == 0 {
				chunks = append(chunks, []byte("data: {\"id\":\"chatcmpl-1\",\"object\":\"chat.completion.chunk\",\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"},\"finish_reason\":null}]}\n\n"))
			}
			for _, output := range tc.early {
				chunks = append(chunks, frame(`[{"index":0,"delta":{"content":"x"},"finish_reason":null}]`, output))
			}
			if tc.usageOnly {
				chunks = append(chunks, frame("[]", tc.final))
			}
			chunks = append(chunks, []byte("data: [DONE]\n\n"))
			report := runImageExchange(t, imageExchange{
				path: "/v1/chat/completions", contentType: "application/json", status: "200",
				body:        []byte(fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"hi"}],"stream":true,"stream_options":%s}`, tc.options)),
				respHeaders: sseType(), chunks: chunks,
			})
			if !report.Get("completed").Bool() || report.Get("input_token").Int() != 25 ||
				report.Get("output_token").Int() != int64(tc.final) || report.Get("total_token").Int() != int64(25+tc.final) {
				t.Fatalf("wrong final usage report: %s", report.Raw)
			}
		})
	}
}
