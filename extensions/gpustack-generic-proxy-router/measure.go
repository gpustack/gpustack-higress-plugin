package main

// Request **measurement** for gpustack-lb's `contextTokens` / `hasImage`
// group conditions: the BPE token count of the request text, and whether
// the request carries image content parts.
//
// **Why here.** This plugin is the first filter on the chain and the only
// one that reads the body for its own sake -- it has to, to find the model
// name a body-driven request carries. A measurement needs the same bytes, so
// it is taken while they are in this VM and published in the request
// context in filter state (wire.RequestContext.EstimatedTokens /
// HasImage); the context role (AUTHN/340) then evaluates its groups from
// that context alone. Before the
// measurement moved up, the context role buffered the body itself on routes
// with a token or image condition, which made a multimodal request cost three
// VM copies (router, context, finisher) instead of two. This VM also has a
// rebuild policy (see init), so its high-water memory is released; the
// context role's was not.
//
// **What it costs, and how that is bounded.** Measurement is **on by
// default**: a `contextTokens` / `hasImage` group must work the moment an
// operator configures it, with no second switch on a deployment-level CR to
// find and set, and the router cannot know whether any route carries such a
// group (it is the per-route consumer's config, in another VM). So every
// body-driven request pays the encode: the vocabulary is static tables in
// the module (nothing to load), and the encode itself is ~36 ms per MiB of
// text natively, measured at ~8.6x that in V8 (52 ms for 64 KiB of mixed
// prose, wasip1 build under Node 22) -- a few ms for a typical chat prompt,
// on the Envoy worker thread. That is the same count gpustack-token-usage
// takes by default at report time; here it is on the latency path instead.
// An operator who runs no such group, or whose worker time matters more,
// turns it off with `tokenEstimation: null` (or `encoding: null`); the
// remaining bounds are configured under `tokenEstimation`:
//
//   - the request's path must match `enableOnPathSuffix`, the same list that
//     decides whether body-driven routing runs at all -- measurement rides
//     on the routing, it is not a separate switch per model.
//   - `maxBodyBytes`, if set, is the size above which a body is not examined
//     at all ("not measured"). Unset by default: this plugin reads the body
//     of every body-driven request anyway, so a default gate would only ever
//     exclude requests an operator did not ask to exclude. What it bounds
//     when set is the encode, which runs synchronously on the Envoy worker
//     thread; without it that cost is bounded by the tokenizer's own text
//     cap (tokenizer.MaxTextBytes) and the request by maxBodyBytes.
//   - `bufferPathDriven` (default false) opts in to buffering path-driven
//     requests, which this plugin otherwise never reads, so that they can be
//     measured too. Off, a path-driven request is simply not measured.
//
// **Fail-open everywhere.** A body that is not JSON, not a recognised
// request shape, too large, or whose encoding failed publishes no fields;
// the consumer reads that as "no measurement" and the condition does not
// match -- the request goes to the full pool, never to an error.

import (
	"errors"
	"fmt"
	"strconv"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer"
	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer/flatbpe"
)

// ctxKeyMeasureOnly marks a request paused for the body **only** to measure
// it (path-driven opt-in, or a fallback re-entry with an intact
// Content-Length): the body callback measures and publishes, and touches
// nothing else.
const ctxKeyMeasureOnly = "gpustack_grp_measure_only"

// warnf is proxywasm.LogWarnf behind a variable so parse-time warnings stay
// testable: the SDK's hostcall mock panics outside a wasm VM, and the parse
// path runs in unit tests. Tests swap it for a capture. debugf is the same
// for the configure-time readiness line, which every parse now reaches.
var warnf = proxywasm.LogWarnf
var debugf = proxywasm.LogDebugf

type tokenEstimationConfig struct {
	// enabled is whether measurement is on. Off only by an explicit null
	// (`tokenEstimation: null` or `encoding: null`) or an unknown encoding
	// name; the key's absence leaves it on with the default options.
	enabled bool
	opts    tokenizer.Options
	// maxBytes is `tokenEstimation.maxBodyBytes`: 0 means unset, no gate.
	maxBytes int64
	// bufferPathDriven opts path-driven requests into buffering for the
	// measurement; see the package comment.
	bufferPathDriven bool
}

// parseTokenEstimation reads the tokenEstimation key. Absent = on with the
// default vocabulary and ratio, so a `contextTokens` / `hasImage` group
// works without a second switch (see the package comment). Off is explicit:
// `tokenEstimation: null`, or `encoding: null` -- the same spelling
// gpustack-token-usage documents for its switch, so one block turns both
// plugins' estimation off the same way.
//
// An unknown encoding name is NOT an error: estimation is auxiliary and
// fail-open by design, and refusing the config would take this VM -- routing
// included -- down over a vocabulary name. It disables estimation and warns.
func parseTokenEstimation(j gjson.Result) (tokenEstimationConfig, error) {
	c := tokenEstimationConfig{enabled: true, opts: tokenizer.DefaultOptions()}
	te := j.Get("tokenEstimation")
	if !te.Exists() {
		return c, nil
	}
	if te.Type == gjson.Null {
		return tokenEstimationConfig{}, nil
	}
	if !te.IsObject() {
		return c, errors.New("tokenEstimation must be an object")
	}
	if e := te.Get("encoding"); e.Exists() && e.Type == gjson.Null {
		return tokenEstimationConfig{}, nil
	}

	opts, err := tokenizer.ParseOptions(te)
	if errors.Is(err, tokenizer.ErrUnknownEncoding) {
		warnf("%s: tokenEstimation disabled: %v", pluginName, err)
		return tokenEstimationConfig{}, nil
	}
	if err != nil {
		return c, err
	}
	c.opts = opts

	if m := te.Get("maxBodyBytes"); m.Exists() && m.Type != gjson.Null {
		if m.Type != gjson.Number {
			return c, fmt.Errorf("tokenEstimation.maxBodyBytes must be an integer, got %s", m.Raw)
		}
		v := m.Int()
		if v <= 0 {
			return c, fmt.Errorf("tokenEstimation.maxBodyBytes must be a positive integer, got %d", v)
		}
		c.maxBytes = v
	}
	if b := te.Get("bufferPathDriven"); b.Exists() && b.Type != gjson.Null {
		if b.Type != gjson.True && b.Type != gjson.False {
			return c, fmt.Errorf("tokenEstimation.bufferPathDriven must be a boolean, got %s", b.Raw)
		}
		c.bufferPathDriven = b.Bool()
	}
	return c, nil
}

// gateNote names the configured size gate in a log line, if any.
func (c tokenEstimationConfig) gateNote() string {
	if c.maxBytes > 0 {
		return fmt.Sprintf(", or over %d bytes", c.maxBytes)
	}
	return ""
}

// warmTokenEstimation creates the encoder at configure time instead of on the
// first counted request. With the flat tables (tokenizer/flatbpe) there is
// no vocabulary to load -- this costs microseconds -- so the value is that
// an encoder that cannot be built is reported here, at configure, rather
// than as a sticky failure on the first counted request, and that the log
// line marks the moment. Only when measurement is on (the explicit nulls and
// an unknown encoding name never get here: parseTokenEstimation already
// turned it off). A failure stays sticky in the tokenizer cache and is
// reported by every counted request, so it is logged here, not hidden.
func warmTokenEstimation(te tokenEstimationConfig) {
	if !te.enabled {
		return
	}
	if err := tokenizer.Warm(te.opts.Encoding); err != nil {
		proxywasm.LogWarnf(
			"tokenEstimation: encoder failed to initialise (%v); every counted request will report it",
			err,
		)
		return
	}
	// Debug, not Info: measurement is on by default and this VM is rebuilt
	// periodically, so at Info it would be a line per rebuild per worker.
	debugf("tokenEstimation: %s encoder ready at configure", te.opts.Encoding)
}

// measurement is what the body said. The flags keep "not measured" apart
// from a measured zero / false, which the consumer needs (wire.go).
type measurement struct {
	tokens    int64
	hasTokens bool
	image     bool
	hasImage  bool
}

// measureBody is the pure half: what the body says under the configured
// vocabulary. Bodies over maxBytes are not examined. An error is a tokenizer
// failure (never a request problem): the caller logs it and publishes no
// token count.
func measureBody(c tokenEstimationConfig, body []byte) (measurement, error) {
	var m measurement
	if !c.enabled || (c.maxBytes > 0 && int64(len(body)) > c.maxBytes) {
		return m, nil
	}
	req := tokenizer.RequestText(body)
	if !req.OK {
		return m, nil
	}
	m.image, m.hasImage = req.Images > 0, true
	// The same estimator token-usage reports with: ratio on text + token
	// ids together, and a truncated request refused rather than counted
	// from its prefix.
	n, err := c.opts.EstimateRequest(req)
	if err != nil {
		return m, err
	}
	m.tokens, m.hasTokens = n, true
	return m, nil
}

// measureRequest measures the body for the request context when configured.
// The caller has already established that this request's path is one the
// plugin routes (enableOnPathSuffix) -- measurement rides on routing. Never
// fails the request: a tokenizer error yields an empty measurement.
func measureRequest(config PluginConfig, body []byte) measurement {
	if !config.tokenEstimation.enabled {
		return measurement{}
	}
	m, err := measureBody(config.tokenEstimation, body)
	switch {
	case errors.Is(err, tokenizer.ErrTextTooLarge):
		// A request property, not a plugin fault: debug, like the other
		// not-measured outcomes. A prefix count would be a lower bound a
		// max rule cannot use, so nothing is published.
		proxywasm.LogDebugf("%s: request not measured (text over the cap or a piece over %d bytes)", pluginName, flatbpe.MaxPieceBytes)
		return measurement{}
	case err != nil:
		proxywasm.LogWarnf("%s: token estimation failed (%v); request not measured", pluginName, err)
		return measurement{}
	case m.hasTokens:
		proxywasm.LogDebugf("%s: request measured: %d estimated tokens (ratio %v), image=%t", pluginName, m.tokens, config.tokenEstimation.opts.Ratio, m.image)
	default:
		proxywasm.LogDebugf("%s: request body not measured (not a recognised text shape%s)", pluginName, config.tokenEstimation.gateNote())
	}
	return m
}

// contentLength reads Content-Length; ok is false when absent or malformed.
func contentLength() (int64, bool) {
	v, err := proxywasm.GetHttpRequestHeader("content-length")
	if err != nil || v == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return 0, false
	}
	return n, true
}

// measurementBufferEligible is the body-independent half of
// shouldBufferForMeasurement: whether a request of this shape could be
// buffered for the measurement at all, before its Content-Length is read.
func measurementBufferEligible(te tokenEstimationConfig, pathSuffixMatched bool, mediaType string, hasBody bool, optIn bool) bool {
	if !te.enabled || (optIn && !te.bufferPathDriven) || mediaType != mtJSON || !hasBody || !pathSuffixMatched {
		return false
	}
	return true
}

// shouldBufferForMeasurement decides whether to pause for the body solely
// to measure it: a path-driven request (optIn -- only when bufferPathDriven
// is set, since that path never read the body before) or a fallback
// re-entry pass with an intact Content-Length (always: pass 1 measured it
// and filter state did not survive the redirect). The path must match
// enableOnPathSuffix, like every other body read here. JSON bodies with a
// known Content-Length only, and that length must be within both the
// configured gate (if any) and this plugin's own maxBodyBytes: imposing the
// buffer limit on an upload the first upstream already accepted would turn
// a measurement into a 413.
func shouldBufferForMeasurement(config PluginConfig, pathSuffixMatched bool, mediaType string, hasBody bool, optIn bool) bool {
	te := config.tokenEstimation
	if !measurementBufferEligible(te, pathSuffixMatched, mediaType, hasBody, optIn) {
		return false
	}
	n, ok := contentLength()
	if !ok || n > int64(config.maxBodyBytes) {
		return false
	}
	return te.maxBytes == 0 || n <= te.maxBytes
}

// armMeasurementOnly pauses for the body to measure it. Content-Length is
// left in place: nothing rewrites the body on this path.
func armMeasurementOnly(ctx wrapper.HttpContext, config PluginConfig) types.Action {
	ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
	ctx.SetContext(ctxKeyMeasureOnly, true)
	return types.HeaderStopIteration
}

// bodyModelOf returns the model name a JSON body carries, for
// wire.RequestContext.BodyModel. Empty for anything else.
func bodyModelOf(config PluginConfig, body []byte) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	return gjson.GetBytes(body, config.modelKey).String()
}
