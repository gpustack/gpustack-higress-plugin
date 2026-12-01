package tokenizer

import (
	"strings"
	"testing"
)

func TestRequestTextTruncatedFlag(t *testing.T) {
	big := strings.Repeat("x", MaxTextBytes+4096)
	r := RequestText([]byte(`{"input":"` + big + `"}`))
	if !r.OK || !r.Truncated {
		t.Errorf("a capped request must be OK and Truncated: %+v", r)
	}
	if _, err := (Options{Encoding: O200kBase, Ratio: 1}).EstimateRequest(r); err == nil {
		t.Errorf("a truncated request must be refused, not counted from its prefix")
	}
	r = RequestText([]byte(`{"input":"short"}`))
	if r.Truncated {
		t.Errorf("a short request must not be Truncated")
	}
	if _, err := (Options{Encoding: O200kBase, Ratio: 1}).EstimateRequest(r); err != nil {
		t.Errorf("short request: %v", err)
	}
}

func TestRequestTextFlatTokenIDs(t *testing.T) {
	// Pre-tokenized input as a flat array: every id is one token, and the
	// ratio applies to them exactly as it does to the text count.
	cases := map[string]int{
		`{"input":[1,2,3]}`:         3,
		`{"prompt":[9,8,7,6]}`:      4,
		`{"input":[[1,2],[3,4,5]]}`: 5,
	}
	for body, want := range cases {
		r := RequestText([]byte(body))
		if !r.OK || r.TokenIDs != want {
			t.Errorf("%s: OK=%v TokenIDs=%d, want %d", body, r.OK, r.TokenIDs, want)
		}
		n, err := (Options{Encoding: O200kBase, Ratio: 2}).EstimateRequest(r)
		if err != nil || n != int64(2*want) {
			t.Errorf("%s: EstimateRequest = %d, %v; want %d", body, n, err, 2*want)
		}
	}
}

func TestAppendDeltaLegacyShapes(t *testing.T) {
	// Legacy completions stream the text beside delta; legacy function
	// calls nest arguments under delta.function_call / message.function_call.
	acc := AppendDelta(nil, []byte(`{"choices":[{"index":0,"text":"Hello"}]}`))
	acc = AppendDelta(acc, []byte(`{"choices":[{"index":0,"delta":{"function_call":{"arguments":"{\"a\":1}"}}}]}`))
	if got := string(acc); got != `Hello{"a":1}` {
		t.Errorf("accumulated %q", got)
	}
	// Non-streaming legacy function call: message.function_call.arguments.
	if got := ResponseText([]byte(`{"choices":[{"message":{"function_call":{"arguments":"{\"b\":2}"}}}]}`)); got != `{"b":2}` {
		t.Errorf("ResponseText = %q", got)
	}
}

func TestRequestTextBatchBoundaries(t *testing.T) {
	// Batched input: each string is its own token sequence; "a","b" is two
	// tokens, not the one "ab" costs when concatenated.
	for _, body := range []string{`{"input":["a","b"]}`, `{"prompt":["a","b"]}`} {
		r := RequestText([]byte(body))
		n, err := (Options{Encoding: O200kBase, Ratio: 1}).EstimateRequest(r)
		if err != nil || n != 2 {
			t.Errorf("%s: EstimateRequest = %d, %v; want 2", body, n, err)
		}
	}
	// Legacy function_call in the assistant history is context too.
	r := RequestText([]byte(`{"messages":[{"role":"assistant","function_call":{"name":"f","arguments":"{\"x\":1}"}}]}`))
	if !r.OK || r.Text != `{"x":1}` {
		t.Errorf("legacy function_call: OK=%v text=%q", r.OK, r.Text)
	}
}

func TestRefusalText(t *testing.T) {
	// Responses output block, chat message.refusal, streaming delta.refusal.
	if got := ResponseText([]byte(`{"output":[{"type":"message","content":[{"type":"refusal","refusal":"no"}]}]}`)); got != "no" {
		t.Errorf("responses refusal block: %q", got)
	}
	if got := ResponseText([]byte(`{"choices":[{"message":{"content":null,"refusal":"no"}}]}`)); got != "no" {
		t.Errorf("message.refusal: %q", got)
	}
	if got := AppendDelta(nil, []byte(`{"choices":[{"delta":{"refusal":"no"}}]}`)); string(got) != "no" {
		t.Errorf("delta.refusal: %q", got)
	}
}

func TestAppendDeltaEachKeepsChoicesApart(t *testing.T) {
	var acc map[int][]byte
	acc = AppendDeltaEach(acc, []byte(`{"choices":[{"index":0,"delta":{"content":"Hello "}},{"index":1,"delta":{"content":"Goodbye "}}]}`))
	acc = AppendDeltaEach(acc, []byte(`{"choices":[{"index":0,"delta":{"content":"world"}},{"index":1,"delta":{"content":"world"}}]}`))
	if string(acc[0]) != "Hello world" || string(acc[1]) != "Goodbye world" {
		t.Fatalf("choices interleaved: %q / %q", acc[0], acc[1])
	}
	// No choice index (Anthropic / Responses events) stays under its own key.
	acc = AppendDeltaEach(acc, []byte(`{"type":"response.output_text.delta","delta":"!"}`))
	if string(acc[0]) != "Hello world" || string(acc[-1]) != "!" {
		t.Fatalf("index-less delta: %q / %q", acc[0], acc[-1])
	}
	total, err := CountEach(O200kBase, acc)
	if err != nil {
		t.Fatal(err)
	}
	one, _ := Count(O200kBase, "Hello world!")
	two, _ := Count(O200kBase, "Goodbye world")
	if total != one+two {
		t.Errorf("CountEach = %d, want %d + %d", total, one, two)
	}
}

func TestAppendDeltaEachSharedBudget(t *testing.T) {
	// Two 3 MiB choices in one payload: the pair must not exceed the single
	// MaxTextBytes cap, and the stream must be marked as cut.
	big := strings.Repeat("a", 3<<20)
	payload := []byte(`{"choices":[{"index":0,"delta":{"content":"` + big + `"}},{"index":1,"delta":{"content":"` + big + `"}}]}`)
	acc := AppendDeltaEach(nil, payload)
	if TotalBytes(acc) != MaxTextBytes {
		t.Fatalf("retained %d bytes across choices, want the cap %d", TotalBytes(acc), MaxTextBytes)
	}
	if len(acc[0]) != 3<<20 || len(acc[1]) != MaxTextBytes-(3<<20) {
		t.Errorf("split %d / %d", len(acc[0]), len(acc[1]))
	}
	// Once the budget is spent nothing more is retained.
	acc = AppendDeltaEach(acc, []byte(`{"choices":[{"index":0,"delta":{"content":"more"}}]}`))
	if TotalBytes(acc) != MaxTextBytes {
		t.Errorf("kept appending past the cap: %d", TotalBytes(acc))
	}
}

func TestResponseTextEach(t *testing.T) {
	// Non-streaming n > 1: per choice, so "a" and "b" are two tokens, not
	// the one token "ab" would be.
	acc, truncated := ResponseTextEach([]byte(`{"choices":[{"index":0,"message":{"content":"a"}},{"index":1,"message":{"content":"b"}}]}`))
	if truncated || string(acc[0]) != "a" || string(acc[1]) != "b" {
		t.Fatalf("acc=%v truncated=%v", acc, truncated)
	}
	n, _ := CountEach(O200kBase, acc)
	if n != 2 {
		t.Errorf("CountEach = %d, want 2", n)
	}
	if ResponseText([]byte(`{"choices":[{"index":0,"message":{"content":"a"}},{"index":1,"message":{"content":"b"}}]}`)) != "ab" {
		t.Errorf("ResponseText concatenation")
	}
	// Single-answer shapes land under the non-choice key.
	acc, truncated = ResponseTextEach([]byte(`{"content":[{"type":"text","text":"hi"}]}`))
	if truncated || string(acc[-1]) != "hi" {
		t.Fatalf("anthropic: acc=%v", acc)
	}
	// A body past the cap is cut and reported as such.
	acc, truncated = ResponseTextEach([]byte(`{"choices":[{"index":0,"text":"` + strings.Repeat("x", MaxTextBytes+10) + `"}]}`))
	if !truncated || TotalBytes(acc) != MaxTextBytes {
		t.Errorf("truncated=%v total=%d", truncated, TotalBytes(acc))
	}
}

func TestRequestTextNoEmptyBoundaries(t *testing.T) {
	// Empty strings and fields past the cap record no boundary, so a batch
	// of a million empty strings holds no per-item metadata.
	many := strings.Repeat(`"",`, 2000)
	r := RequestText([]byte(`{"input":[` + many + `"x"]}`))
	if len(r.Bounds) != 1 {
		t.Errorf("Bounds = %v, want one boundary", r.Bounds)
	}
	big := strings.Repeat("x", MaxTextBytes)
	r = RequestText([]byte(`{"input":"` + big + `","system":"dropped","tools":[{"type":"function","function":{"name":"f","parameters":{"a":1}}}]}`))
	// system is walked before input: one boundary for it, one for the cut
	// input, none for the tool name that follows the spent budget.
	if !r.Truncated || len(r.Bounds) != 2 {
		t.Errorf("truncated=%v Bounds=%v, want 2 boundaries", r.Truncated, r.Bounds)
	}
}
