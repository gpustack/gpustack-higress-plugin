package main

import (
	"fmt"
	"strings"
	"testing"

	"github.com/tidwall/gjson"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer"
)

func init() {
	// parseConfig warms the encoder by default now, and that logs; the SDK's
	// hostcall mock panics outside a wasm VM.
	debugf = func(string, ...any) {}
}

func TestParseTokenEstimation(t *testing.T) {
	// Absent key: on with the plugin defaults, so a contextTokens / hasImage
	// group needs no second switch on the deployment-level CR.
	c, err := parseTokenEstimation(gjson.Parse(`{}`))
	if err != nil || !c.enabled || c.opts.Encoding != tokenizer.DefaultEncoding || c.opts.Ratio != 1 {
		t.Fatalf("absent key must be on with the defaults: %+v %v", c, err)
	}
	if c.maxBytes != 0 || c.bufferPathDriven {
		t.Fatalf("absent key must carry no gate: %+v", c)
	}

	c, err = parseTokenEstimation(gjson.Parse(`{"tokenEstimation": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !c.enabled || c.opts.Ratio != 1 || c.maxBytes != 0 || c.bufferPathDriven {
		t.Fatalf("unexpected defaults: no gate unless configured: %+v", c)
	}

	// Off is explicit, in either spelling, and carries no options.
	for _, off := range []string{`{"tokenEstimation": null}`, `{"tokenEstimation": {"encoding": null}}`} {
		c, err = parseTokenEstimation(gjson.Parse(off))
		if err != nil || c.enabled || c.opts != (tokenizer.Options{}) {
			t.Fatalf("%s: must be off: %+v %v", off, c, err)
		}
	}

	c, err = parseTokenEstimation(gjson.Parse(`{"tokenEstimation": {"encoding": "o200k_base", "ratio": 1.2, "maxBodyBytes": 4096, "bufferPathDriven": true}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.opts.Ratio != 1.2 || c.maxBytes != 4096 || !c.bufferPathDriven {
		t.Fatalf("unexpected config: %+v", c)
	}

	for _, bad := range []string{
		`{"tokenEstimation": 1}`,
		`{"tokenEstimation": {"maxBodyBytes": 0}}`,
		`{"tokenEstimation": {"maxBodyBytes": "x"}}`,
		`{"tokenEstimation": {"bufferPathDriven": "yes"}}`,
		`{"tokenEstimation": {"ratio": -1}}`,
	} {
		if _, err := parseTokenEstimation(gjson.Parse(bad)); err == nil {
			t.Errorf("%s: expected an error", bad)
		}
	}
}

func TestParseTokenEstimationUnknownEncodingDisables(t *testing.T) {
	var warned string
	prev := warnf
	warnf = func(f string, a ...any) { warned = fmt.Sprintf(f, a...) }
	t.Cleanup(func() { warnf = prev })

	// Not an error: a vocabulary name must not keep the VM -- routing
	// included -- from loading. Estimation goes off and the log says why.
	c, err := parseTokenEstimation(gjson.Parse(`{"tokenEstimation": {"encoding": "cl100k_base", "ratio": 1.2}}`))
	if err != nil || c.enabled {
		t.Fatalf("unknown encoding must disable without an error: %+v, %v", c, err)
	}
	if !strings.Contains(warned, "tokenEstimation disabled") || !strings.Contains(warned, "cl100k_base") {
		t.Fatalf("warning must name the encoding: %q", warned)
	}
}

func TestMeasurementBufferEligible(t *testing.T) {
	// The default config: a fallback re-entry pass (not opt-in) with a JSON
	// body on a routed path is a candidate -- its filter state did not
	// survive the redirect, so the measurement has to be taken again.
	on, _ := parseTokenEstimation(gjson.Parse(`{}`))
	if !measurementBufferEligible(on, true, mtJSON, true, false) {
		t.Fatal("default config must be eligible for a body-driven JSON fallback pass")
	}
	// Path-driven (opt-in) stays off by default: that path never read the body.
	if measurementBufferEligible(on, true, mtJSON, true, true) {
		t.Fatal("default config must not buffer a path-driven request")
	}
	optIn, _ := parseTokenEstimation(gjson.Parse(`{"tokenEstimation": {"bufferPathDriven": true}}`))
	if !measurementBufferEligible(optIn, true, mtJSON, true, true) {
		t.Fatal("bufferPathDriven must make a path-driven request eligible")
	}
	// Shape gates: not JSON, no body, or a path this plugin does not route.
	for _, c := range []struct {
		path bool
		mt   string
		body bool
	}{{true, "multipart/form-data; boundary=x", true}, {true, mtJSON, false}, {false, mtJSON, true}} {
		if measurementBufferEligible(on, c.path, c.mt, c.body, false) {
			t.Errorf("ineligible shape accepted: %+v", c)
		}
	}
	// Off: never, whatever the shape.
	off, _ := parseTokenEstimation(gjson.Parse(`{"tokenEstimation": null}`))
	if measurementBufferEligible(off, true, mtJSON, true, false) {
		t.Fatal("off config must never buffer for the measurement")
	}
}

func TestBodyModelOf(t *testing.T) {
	cfg := PluginConfig{modelKey: "model"}
	if got := bodyModelOf(cfg, []byte(`{"model":"m","x":1}`)); got != "m" {
		t.Fatalf("got %q", got)
	}
	if got := bodyModelOf(cfg, []byte(`{"x":1}`)); got != "" {
		t.Fatalf("got %q", got)
	}
	if got := bodyModelOf(cfg, []byte(`not json`)); got != "" {
		t.Fatalf("got %q", got)
	}
}

func TestMeasureBody(t *testing.T) {
	c, err := parseTokenEstimation(gjson.Parse(`{"tokenEstimation": {"maxBodyBytes": 2048}}`))
	if err != nil {
		t.Fatal(err)
	}

	// Chat shape with an image part: counted and flagged.
	m, err := measureBody(c, []byte(`{"model":"m","messages":[{"role":"user","content":[{"type":"text","text":"hello world"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !m.hasTokens || m.tokens < 2 || m.tokens > 6 || !m.hasImage || !m.image {
		t.Fatalf("unexpected measurement %+v", m)
	}

	// Text only: image measured as false, not absent.
	m, err = measureBody(c, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || !m.hasImage || m.image || !m.hasTokens {
		t.Fatalf("unexpected measurement %+v %v", m, err)
	}

	// Not a recognised shape: nothing measured.
	m, err = measureBody(c, []byte(`{"foo":"bar"}`))
	if err != nil || m.hasTokens || m.hasImage {
		t.Fatalf("unexpected measurement %+v %v", m, err)
	}

	// No gate configured: a body well past a quarter MiB is still measured
	// (its count bounded only by the tokenizer's text cap).
	c.maxBytes = 0
	big := []byte(`{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("hello world ", 30000) + `"}]}`)
	if m, err = measureBody(c, big); err != nil || !m.hasTokens || m.tokens < 50000 {
		t.Fatalf("ungated body must be measured: %+v %v", m, err)
	}

	// Over the gate: not examined.
	c.maxBytes = 16
	m, err = measureBody(c, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || m.hasTokens || m.hasImage {
		t.Fatalf("over-gate body must not be measured: %+v %v", m, err)
	}

	// Off: never measured.
	d, _ := parseTokenEstimation(gjson.Parse(`{"tokenEstimation": null}`))
	m, err = measureBody(d, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || m.hasTokens || m.hasImage {
		t.Fatalf("disabled config must not measure: %+v %v", m, err)
	}

	// Default config: measured -- the case every deployment is in.
	d, _ = parseTokenEstimation(gjson.Parse(`{}`))
	m, err = measureBody(d, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
	if err != nil || !m.hasTokens || m.tokens < 1 || !m.hasImage {
		t.Fatalf("default config must measure: %+v %v", m, err)
	}
}
