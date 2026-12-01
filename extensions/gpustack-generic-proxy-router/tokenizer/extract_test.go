package tokenizer

import (
	"strings"
	"testing"
)

func TestRequestTextChatCompletions(t *testing.T) {
	body := `{"model":"m","messages":[
		{"role":"system","content":"You are helpful."},
		{"role":"user","content":[
			{"type":"text","text":"What is in"},
			{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}},
			{"type":"text","text":"this image?"}
		]},
		{"role":"assistant","content":null,"tool_calls":[{"function":{"arguments":"{\"city\":\"Paris\"}"}}]}
	],"tools":[{"type":"function","function":{"name":"weather","description":"Get weather","parameters":{"type":"object"}}}]}`
	r := RequestText([]byte(body))
	if !r.OK {
		t.Fatalf("not recognised")
	}
	for _, want := range []string{"You are helpful.", "What is in", "this image?", "weather", "Get weather", `"type":"object"`} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("text missing %q: %q", want, r.Text)
		}
	}
	if strings.Contains(r.Text, "base64") {
		t.Errorf("image bytes leaked into the text")
	}
	if r.Images != 1 {
		t.Errorf("Images = %d, want 1", r.Images)
	}
	// tool_calls arguments in a request are part of the context too
	if !strings.Contains(r.Text, `Paris`) {
		t.Errorf("assistant tool_call arguments missing: %q", r.Text)
	}
}

func TestRequestTextAnthropic(t *testing.T) {
	body := `{"model":"m","system":[{"type":"text","text":"Be brief."}],
		"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"AAAA"}},{"type":"text","text":"hi"}]},
			{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"f","input":{"a":1}}]},
			{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":[{"type":"text","text":"result"}]}]}],
		"tools":[{"name":"f","description":"do f","input_schema":{"type":"object"}}]}`
	r := RequestText([]byte(body))
	if !r.OK || r.Images != 1 {
		t.Fatalf("OK=%v Images=%d", r.OK, r.Images)
	}
	for _, want := range []string{"Be brief.", "hi", `{"a":1}`, "result", "do f"} {
		if !strings.Contains(r.Text, want) {
			t.Errorf("text missing %q: %q", want, r.Text)
		}
	}
}

func TestRequestTextResponsesCompletionsEmbeddingsRerank(t *testing.T) {
	// Responses API: string input + instructions + typed parts
	r := RequestText([]byte(`{"input":"hello","instructions":"Be terse."}`))
	if !r.OK || r.Text != "Be terse.hello" {
		t.Errorf("responses string input: %+v", r)
	}
	r = RequestText([]byte(`{"input":[{"role":"user","content":[{"type":"input_text","text":"q"},{"type":"input_image","image_url":"x"}]},
		{"type":"function_call","arguments":"{}"},{"type":"function_call_output","output":"42"}]}`))
	if !r.OK || r.Images != 1 || !strings.Contains(r.Text, "q") || !strings.Contains(r.Text, "42") {
		t.Errorf("responses items: %+v", r)
	}
	// legacy completions: string, array of strings, token ids
	r = RequestText([]byte(`{"prompt":"once upon"}`))
	if !r.OK || r.Text != "once upon" {
		t.Errorf("prompt string: %+v", r)
	}
	r = RequestText([]byte(`{"prompt":["a","b",[1,2,3]]}`))
	if !r.OK || r.Text != "ab" || r.TokenIDs != 3 {
		t.Errorf("prompt array: %+v", r)
	}
	// embeddings
	r = RequestText([]byte(`{"input":["one","two"]}`))
	if !r.OK || r.Text != "onetwo" {
		t.Errorf("embeddings: %+v", r)
	}
	r = RequestText([]byte(`{"input":[[1,2],[3,4,5]]}`))
	if !r.OK || r.Text != "" || r.TokenIDs != 5 {
		t.Errorf("embeddings token ids: %+v", r)
	}
	// rerank
	r = RequestText([]byte(`{"query":"q","documents":["d1",{"text":"d2"}]}`))
	if !r.OK || r.Text != "qd1d2" {
		t.Errorf("rerank: %+v", r)
	}
}

func TestRequestTextUnrecognised(t *testing.T) {
	if r := RequestText([]byte(`not json`)); r.OK {
		t.Errorf("non-JSON recognised: %+v", r)
	}
	if r := RequestText([]byte(`{"model":"m","stream":true}`)); r.OK {
		t.Errorf("JSON without text fields recognised: %+v", r)
	}
	if r := RequestText([]byte(`{"input":5}`)); r.OK {
		t.Errorf("numeric input recognised: %+v", r)
	}
	opts := Options{Encoding: O200kBase, Ratio: 1}
	if n, err := opts.EstimateRequest(Request{}); err != nil || n != 0 {
		t.Errorf("EstimateRequest on unrecognised = %d, %v; want 0 (no measurement)", n, err)
	}
}

func TestRequestTextCap(t *testing.T) {
	big := strings.Repeat("x", MaxTextBytes+4096)
	r := RequestText([]byte(`{"input":"` + big + `"}`))
	if len(r.Text) != MaxTextBytes {
		t.Errorf("collected %d bytes, want the cap %d", len(r.Text), MaxTextBytes)
	}
	// instructions is walked before input, so once it fills the cap the input
	// that follows is dropped rather than appended past the cap.
	if r := RequestText([]byte(`{"instructions":"` + big + `","input":"tail"}`)); strings.Contains(r.Text, "tail") {
		t.Errorf("kept appending past the cap")
	}
}

func TestResponseText(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"openai", `{"choices":[{"message":{"role":"assistant","content":"Hello there","reasoning_content":"thinking","tool_calls":[{"function":{"arguments":"{}"}}]}}]}`,
			"Hello therethinking{}"},
		{"legacy", `{"choices":[{"text":"once"}]}`, "once"},
		{"anthropic", `{"content":[{"type":"thinking","thinking":"hmm"},{"type":"text","text":"answer"},{"type":"tool_use","input":{"x":1}}],"usage":{"output_tokens":3}}`,
			"hmmanswer" + `{"x":1}`},
		{"responses", `{"output":[{"type":"message","content":[{"type":"output_text","text":"resp"}]},{"type":"function_call","arguments":"[]"}]}`,
			"resp[]"},
		{"embeddings", `{"data":[{"embedding":[0.1,0.2]}]}`, ""},
		{"error", `{"error":{"message":"boom"}}`, ""},
	}
	for _, c := range cases {
		if got := ResponseText([]byte(c.body)); got != c.want {
			t.Errorf("%s: got %q, want %q", c.name, got, c.want)
		}
	}
}

func TestAppendDelta(t *testing.T) {
	var acc []byte
	for _, p := range []string{
		`{"choices":[{"delta":{"role":"assistant"}}]}`,
		`{"choices":[{"delta":{"content":"Hel"}}]}`,
		`{"choices":[{"delta":{"content":"lo"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"..."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"function":{"arguments":"{}"}}]}}]}`,
		`{"choices":[],"usage":{"total_tokens":5}}`,
		`not json`,
		`{"type":"content_block_start"}`,
		`{"type":"content_block_delta","delta":{"type":"text_delta","text":" world"}}`,
		`{"type":"response.output_text.delta","delta":"!"}`,
		`{"type":"response.completed","response":{"usage":{}}}`,
	} {
		acc = AppendDelta(acc, []byte(p))
	}
	if string(acc) != "Hello...{} world!" {
		t.Errorf("accumulated %q", acc)
	}
	// The accumulator stops at the cap.
	full := []byte(strings.Repeat("a", MaxTextBytes))
	if got := AppendDelta(full, []byte(`{"choices":[{"delta":{"content":"more"}}]}`)); len(got) != MaxTextBytes {
		t.Errorf("kept %d bytes past the cap", len(got))
	}
	if got := AppendDelta(full, []byte(`{"choices":[{"delta":{"content":"`+strings.Repeat("b", 100)+`"}}]}`)); len(got) != MaxTextBytes {
		t.Errorf("a chunk crossing the cap was not cut: %d bytes", len(got))
	}
}
