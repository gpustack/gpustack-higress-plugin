// Package tokenizer estimates how many tokens a piece of LLM text will cost,
// for the plugins that need the number before the model has answered:
// gpustack-lb's `contextTokens` group condition and gpustack-token-usage's
// `estimated_input_token` / `estimated_output_token` report fields.
//
// The count comes from real byte-pair encoding over OpenAI's o200k_base
// vocabulary (./flatbpe: the ranks and the pre-tokeniser as static tables and
// a scanner, equivalent to the vendored tiktoken under ./tiktoken, which stays
// as the test oracle). Every model has its
// own vocabulary, so the result is an estimate for all but the GPT-4o family
// -- but an estimate whose error is roughly a constant per model, which is
// what a per-deployment ratio can correct. The alternative, a bytes-per-token
// heuristic, is wrong by a different factor for prose, code and JSON, so no
// single ratio fixes it; that is the trade the 1.7 MB vocabulary buys.
//
// Everything here is pure (no proxy-wasm host calls): the plugins own the
// context and the config, this package only counts.
//
// Cost model, measured natively (the wasm figures below are from the
// gateway, k3s / Envoy / V8, e2e on 2026-11-30, with the map-based loader):
// loading the vocabulary is now a pointer into the binary's data segment --
// under a microsecond and 16 bytes of heap, against ~420 ms and ~75 MB per
// VM before -- so Warm is a formality and a VM rebuild costs nothing. A warm
// 160-token request adds a few ms, a 7,800-token (38 KB) prompt was ~70 ms
// in wasm and is 3.3x faster natively than the map-based encode; text is
// capped at MaxTextBytes so a hostile multi-megabyte prompt cannot pin a
// worker for seconds.
package tokenizer

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"

	"github.com/tidwall/gjson"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer/flatbpe"
)

// Encoding names the BPE vocabulary a count is taken with. Only O200kBase is
// compiled in (see flatbpe); the type exists so the config field
// is a validated enum rather than a free string, and so adding a second
// vocabulary later is a generated table plus one case, not a schema change.
type Encoding string

// O200kBase is the GPT-4o / GPT-4.1 / o-series vocabulary and the default for
// everything else.
const O200kBase Encoding = flatbpe.O200KBase

// DefaultEncoding is what an absent `encoding` setting means.
const DefaultEncoding = O200kBase

// MaxTextBytes bounds how much text one count looks at: 4 MiB is about a
// million tokens with o200k_base (English ~4 bytes/token, Chinese ~3.3), so
// a 1M-context prompt is counted in full. It matches the router's
// tokenEstimation.maxBodyBytes default on purpose -- a body gate larger than
// the text cap would let a prompt in only to count a truncated prefix. The
// encode costs ~130 ms per MiB natively, roughly 20x that in the gateway's
// wasm VM, on the Envoy worker thread; that is the price of the 1M default,
// and both numbers are lowered together where long prompts are rare. A
// longer text is NOT truncated to a prefix count: a prefix is a lower
// bound, and a lower bound is safe for a min comparison but not for a max
// one (a prefix under max says nothing about the whole). It is refused
// with ErrTextTooLarge, which every caller turns into "not measured".
const MaxTextBytes = 4 << 20

// ErrTextTooLarge is returned by Count for text over MaxTextBytes, and by
// EstimateRequest for a request whose text was cut while collected.
var ErrTextTooLarge = errors.New("text too large to count")

// ErrUnknownEncoding is returned for an encoding name with no compiled-in
// vocabulary. The supported names are listed in the message.
var ErrUnknownEncoding = errors.New("unknown encoding")

// ParseEncoding validates a configured encoding name. Empty means the default.
// An unknown name is an error rather than a fallback to the default: the two
// encodings count differently (cl100k_base reads Chinese ~55% higher than
// o200k_base), and a typo silently changing which side of a threshold a
// request falls on is exactly the kind of misconfiguration that never shows
// up anywhere else.
func ParseEncoding(raw string) (Encoding, error) {
	switch name := strings.TrimSpace(raw); name {
	case "":
		return DefaultEncoding, nil
	case string(O200kBase):
		return O200kBase, nil
	}
	return "", fmt.Errorf("%w %q (supported: %s)", ErrUnknownEncoding, raw, O200kBase)
}

// Options is the estimator's configuration as both plugins read it from the
// `tokenEstimation` config block: which vocabulary, and the multiplier that
// reconciles it with the served model's own.
type Options struct {
	Encoding Encoding
	// Ratio scales the raw count: the estimate is ceil(count * Ratio). 1 means
	// the o200k_base count as is; a deployment whose model tokenizes Chinese
	// 30% cheaper than o200k_base sets 0.77. Applied before any comparison or
	// report, so one knob is the whole calibration.
	Ratio float64
}

// DefaultOptions is an absent `tokenEstimation` block.
func DefaultOptions() Options {
	return Options{Encoding: DefaultEncoding, Ratio: 1}
}

// ParseOptions reads `encoding` and `ratio` from a JSON object (the
// `tokenEstimation` block). A null or absent object is the default. Both
// fields are validated strictly -- a non-string encoding or a ratio that is
// not a positive finite number is an error, since gjson would otherwise
// coerce it to something that silently produces zero or negative counts.
func ParseOptions(j gjson.Result) (Options, error) {
	opts := DefaultOptions()
	if !j.Exists() || j.Type == gjson.Null {
		return opts, nil
	}
	if !j.IsObject() {
		return opts, errors.New("tokenEstimation must be an object")
	}
	if e := j.Get("encoding"); e.Exists() && e.Type != gjson.Null {
		if e.Type != gjson.String {
			return opts, fmt.Errorf("tokenEstimation.encoding must be a string, got %s", e.Raw)
		}
		enc, err := ParseEncoding(e.String())
		if err != nil {
			return opts, err
		}
		opts.Encoding = enc
	}
	if r := j.Get("ratio"); r.Exists() && r.Type != gjson.Null {
		if r.Type != gjson.Number {
			return opts, fmt.Errorf("tokenEstimation.ratio must be a number, got %s", r.Raw)
		}
		v := r.Num
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return opts, fmt.Errorf("tokenEstimation.ratio must be a positive finite number, got %s", r.Raw)
		}
		opts.Ratio = v
	}
	return opts, nil
}

// Estimate is the configured estimate for text: the raw token count under the
// configured encoding, scaled by the ratio (rounded up). A count error (the
// vocabulary could not be loaded) is returned rather than turned into zero,
// so callers can tell "no measurement" from "zero tokens".
func (o Options) Estimate(text string) (int64, error) {
	n, err := Count(o.Encoding, text)
	if err != nil {
		return 0, err
	}
	return ApplyRatio(n, o.Ratio), nil
}

// ApplyRatio scales a raw count and rounds up. Ceil rather than round: a
// ratio above 1 never under-reports and a ratio below 1 never turns a
// non-empty text into zero tokens, which both matter for a min-threshold.
func ApplyRatio(n int, ratio float64) int64 {
	if n <= 0 {
		return 0
	}
	if ratio == 1 {
		return int64(n)
	}
	return int64(math.Ceil(float64(n) * ratio))
}

// cache holds the encoders, one per encoding, for the life of the VM. With
// flatbpe there is nothing expensive to load -- the tables are static data --
// but a load failure (an unknown encoding) stays sticky here exactly as
// before, and the encoder handle is still built once. The mutex is for the
// native test runner -- inside a VM the chain is single-threaded.
var cache = struct {
	mu     sync.Mutex
	byName map[string]*flatbpe.BPE
	errs   map[string]error
}{byName: map[string]*flatbpe.BPE{}, errs: map[string]error{}}

// Count returns the number of BPE tokens in text under enc. The encoder is
// normally created at configure time (Warm); a Count that gets there first
// creates it just the same, and keeps it. Two refusals, both reported as
// errors so callers publish "not measured" instead of a number: text over
// MaxTextBytes (ErrTextTooLarge -- a prefix count would be a lower bound,
// which a max comparison cannot use) and a single pre-token piece over
// flatbpe.MaxPieceBytes (the merge loop is quadratic in the piece). Any
// failure is sticky per encoding and reported every time, so a broken build
// fails visibly on every request instead of once.
func Count(enc Encoding, text string) (int, error) {
	if len(text) > MaxTextBytes {
		return 0, ErrTextTooLarge
	}
	name := string(enc)
	cache.mu.Lock()
	tk, ok := cache.byName[name]
	if !ok {
		if err := cache.errs[name]; err != nil {
			cache.mu.Unlock()
			return 0, err
		}
		var err error
		tk, err = flatbpe.New(name)
		if err != nil {
			cache.errs[name] = err
			cache.mu.Unlock()
			return 0, err
		}
		cache.byName[name] = tk
	}
	cache.mu.Unlock()
	ids, err := tk.EncodeBounded(text)
	if err != nil {
		return 0, fmt.Errorf("%w: %w", ErrTextTooLarge, err)
	}
	return len(ids), nil
}

// Warm creates the encoder for enc at configure time. With the flat tables
// this costs microseconds -- it exists so a bad encoding name is reported at
// configure rather than on the first counted request, and so the plugin's
// warm-up log line still marks the moment. Idempotent; a failure stays
// failed and is returned to every Count just as the lazy path would.
func Warm(enc Encoding) error {
	_, err := Count(enc, "")
	return err
}
