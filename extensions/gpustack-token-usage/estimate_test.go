package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer"
)

func TestParseTokenEstimation(t *testing.T) {
	c, err := parseTokenEstimation(gjson.Result{})
	if err != nil || !c.Enabled || c.Options != tokenizer.DefaultOptions() {
		t.Errorf("absent block: %+v, %v; want enabled with defaults", c, err)
	}
	c, err = parseTokenEstimation(gjson.Parse(`{"encoding":null,"ratio":0.8}`))
	if err != nil || c.Enabled { // ratio is irrelevant once estimation is off
		t.Errorf("encoding null must disable: %+v, %v", c, err)
	}
	for _, bad := range []string{`{"enabled":false}`, `{"enabled":"no"}`, `{"ratio":-1}`} {
		if _, err := parseTokenEstimation(gjson.Parse(bad)); err == nil {
			t.Errorf("%s: want an error", bad)
		}
	}
	// An unknown vocabulary name is not an error: it would keep the VM from
	// loading over an auxiliary feature. Estimation goes off, with a warning.
	var warned string
	prev := warnf
	warnf = func(f string, a ...any) { warned = fmt.Sprintf(f, a...) }
	t.Cleanup(func() { warnf = prev })
	if c, err := parseTokenEstimation(gjson.Parse(`{"encoding":"cl100k_base"}`)); err != nil || c.Enabled {
		t.Errorf("unknown encoding: %+v, %v; want disabled without error", c, err)
	}
	if !strings.Contains(warned, "cl100k_base") {
		t.Errorf("warning must name the encoding: %q", warned)
	}
	// The whole config parses with the block in place.
	var cfg PluginConfig
	if err := parseConfig(gjson.Parse(`{"tokenEstimation":{"ratio":1.2}}`), &cfg); err != nil {
		t.Fatal(err)
	}
	if !cfg.TokenEstimation.Enabled || cfg.TokenEstimation.Ratio != 1.2 || cfg.TokenEstimation.Encoding != tokenizer.O200kBase {
		t.Errorf("config: %+v", cfg.TokenEstimation)
	}
}

func TestEstimateTokens(t *testing.T) {
	on := tokenEstimationConfig{Enabled: true, Options: tokenizer.Options{Encoding: tokenizer.O200kBase, Ratio: 1}}
	req := tokenizer.RequestText([]byte(`{"messages":[{"role":"user","content":"hello world"}]}`))
	in, out, err := estimateTokens(on, req, nil)
	if err != nil || in == nil || *in != 2 || out != nil {
		t.Errorf("request only: in=%v out=%v err=%v; want 2, nil", in, out, err)
	}
	// Streaming deltas accumulated -> one count over the whole text.
	acc := tokenizer.AppendDelta(nil, []byte(`{"choices":[{"delta":{"content":"Hel"}}]}`))
	acc = tokenizer.AppendDelta(acc, []byte(`{"choices":[{"delta":{"content":"lo world"}}]}`))
	in, out, err = estimateTokens(on, req, single(acc))
	if err != nil || out == nil || *out != 2 {
		t.Errorf("with output: in=%v out=%v err=%v; want output 2", in, out, err)
	}
	// Ratio applies to both sides.
	x2 := tokenEstimationConfig{Enabled: true, Options: tokenizer.Options{Encoding: tokenizer.O200kBase, Ratio: 2}}
	in, out, _ = estimateTokens(x2, req, single(acc))
	if *in != 4 || *out != 4 {
		t.Errorf("ratio 2: in=%d out=%d, want 4/4", *in, *out)
	}
	// Off: nothing. Unrecognised request: no input estimate, output still counted.
	off := tokenEstimationConfig{}
	if in, out, _ := estimateTokens(off, req, single(acc)); in != nil || out != nil {
		t.Errorf("disabled: in=%v out=%v, want nil/nil", in, out)
	}
	if in, out, _ := estimateTokens(on, tokenizer.Request{}, single(acc)); in != nil || out == nil {
		t.Errorf("unrecognised request: in=%v out=%v, want nil/output", in, out)
	}
	// No response text -> no output estimate (absent, not zero).
	if _, out, _ := estimateTokens(on, req, nil); out != nil {
		t.Errorf("no output text: out=%v, want nil", out)
	}
	// A tokenizer failure is an error, never a zero estimate.
	bad := tokenEstimationConfig{Enabled: true, Options: tokenizer.Options{Encoding: "cl100k_base", Ratio: 1}}
	if _, _, err := estimateTokens(bad, req, nil); err == nil {
		t.Errorf("uncompiled encoding: want an error")
	}
}

// The fields ride on the report only when estimated (omitempty), so a
// consumer can tell "not estimated" from "estimated as zero".
func TestReportCarriesEstimates(t *testing.T) {
	b, _ := json.Marshal(ModelUsageMetrics{Model: "m"})
	if strings.Contains(string(b), "estimated_") {
		t.Errorf("report without estimates carries the fields: %s", b)
	}
	two := int64(2)
	b, _ = json.Marshal(ModelUsageMetrics{EstimatedInputToken: &two, EstimatedOutputToken: &two})
	if !strings.Contains(string(b), `"estimated_input_token":2`) || !strings.Contains(string(b), `"estimated_output_token":2`) {
		t.Errorf("report with estimates: %s", b)
	}
}

// ctx is a host-free HttpContext: only the context-map methods are used by
// the accumulation path under test; anything else panics (the embedded
// interface is nil), which is the signal that the code under test reached
// for the host.
type ctx struct {
	wrapper.HttpContext
	m map[string]any
}

func newCtx() *ctx { return &ctx{m: map[string]any{}} }

func (c *ctx) SetContext(k string, v any) { c.m[k] = v }
func (c *ctx) GetContext(k string) any    { return c.m[k] }
func (c *ctx) GetBoolContext(k string, d bool) bool {
	if b, ok := c.m[k].(bool); ok {
		return b
	}
	return d
}
func (c *ctx) GetByteSliceContext(k string, d []byte) []byte {
	if b, ok := c.m[k].([]byte); ok {
		return b
	}
	return d
}
func (c *ctx) GetStringContext(k string, d string) string {
	if s, ok := c.m[k].(string); ok {
		return s
	}
	return d
}

// The streaming path: every complete event's text lands in the accumulator,
// and only when the request asked for estimation.
func TestAccumulateOutputText(t *testing.T) {
	c := newCtx()
	accumulateOutputText(c, []byte(`{"choices":[{"delta":{"content":"ignored"}}]}`))
	if got, _ := c.GetContext(OutputTextKey).(map[int][]byte); got != nil {
		t.Errorf("accumulated without EstimateOutputKey: %q", got)
	}
	c.SetContext(EstimateOutputKey, true)
	for _, payload := range []string{
		`{"choices":[{"delta":{"content":"Hel"}}]}`,
		`{"choices":[{"delta":{"content":"lo"}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"!"}}]}`,
		`not json`,
	} {
		accumulateOutputText(c, []byte(payload))
	}
	acc, _ := c.GetContext(OutputTextKey).(map[int][]byte)
	if got := string(acc[0]); got != "Hello!" {
		t.Errorf("accumulated %q, want %q", got, "Hello!")
	}
}

// End to end through the SSE rewriter (the hook the response path actually
// uses), then the estimate: a three-chunk stream spelling "hello world".
func TestStreamEstimateThroughRewriter(t *testing.T) {
	c := newCtx()
	c.SetContext(EstimateOutputKey, true)
	events := []string{
		`data: {"choices":[{"delta":{"content":"hel"}}]}`,
		`data: {"choices":[{"delta":{"content":"lo"}}]}`,
		`data: {"choices":[{"delta":{"content":" world"}}]}`,
	}
	var out []byte
	for _, e := range events {
		out = rewriteCompleteSSEEvents(c, []byte(e), 1<<20)
	}
	if string(out) == "" {
		t.Fatalf("rewriter emitted nothing")
	}
	acc, _ := c.GetContext(OutputTextKey).(map[int][]byte)
	if string(acc[0]) != "hello world" {
		t.Fatalf("accumulated %q, want %q", acc[0], "hello world")
	}
	_, n, err := estimateTokens(tokenEstimationConfig{Enabled: true, Options: tokenizer.DefaultOptions()}, tokenizer.Request{}, acc)
	if err != nil || n == nil || *n != 2 {
		t.Errorf("output estimate = %v, %v; want 2", n, err)
	}
}

// single wraps one accumulated buffer as the one-choice map the context holds.
func single(acc []byte) map[int][]byte {
	if len(acc) == 0 {
		return nil
	}
	return map[int][]byte{0: acc}
}

func TestEstimateTokensPerChoice(t *testing.T) {
	on := tokenEstimationConfig{Enabled: true, Options: tokenizer.DefaultOptions()}
	// Two choices whose fragments would merge if interleaved in one buffer.
	var acc map[int][]byte
	acc = tokenizer.AppendDeltaEach(acc, []byte(`{"choices":[{"index":0,"delta":{"content":"Hel"}},{"index":1,"delta":{"content":"Goodby"}}]}`))
	acc = tokenizer.AppendDeltaEach(acc, []byte(`{"choices":[{"index":0,"delta":{"content":"lo"}},{"index":1,"delta":{"content":"e"}}]}`))
	_, out, err := estimateTokens(on, tokenizer.Request{}, acc)
	if err != nil || out == nil {
		t.Fatalf("out=%v err=%v", out, err)
	}
	a, _ := tokenizer.Count(tokenizer.O200kBase, "Hello")
	b, _ := tokenizer.Count(tokenizer.O200kBase, "Goodbye")
	if *out != int64(a+b) {
		t.Errorf("out=%d, want %d + %d", *out, a, b)
	}
}
