package tokenizer

import (
	"errors"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestParseEncoding(t *testing.T) {
	if e, err := ParseEncoding(""); err != nil || e != DefaultEncoding {
		t.Errorf("empty: got %v, %v; want default %v", e, err, DefaultEncoding)
	}
	if e, err := ParseEncoding(" o200k_base "); err != nil || e != O200kBase {
		t.Errorf("o200k_base: got %v, %v", e, err)
	}
	if _, err := ParseEncoding("cl100k_base"); err == nil {
		t.Errorf("cl100k_base is not compiled in, want an error")
	}
}

func TestParseOptions(t *testing.T) {
	def, err := ParseOptions(gjson.Parse(`{}`))
	if err != nil || def != DefaultOptions() {
		t.Errorf("empty object: got %+v, %v; want %+v", def, err, DefaultOptions())
	}
	if o, err := ParseOptions(gjson.Result{}); err != nil || o.Ratio != 1 {
		t.Errorf("absent: got %+v, %v", o, err)
	}
	if o, err := ParseOptions(gjson.Parse(`{"encoding":"o200k_base","ratio":0.77}`)); err != nil || o.Encoding != O200kBase || o.Ratio != 0.77 {
		t.Errorf("explicit: got %+v, %v", o, err)
	}
	bad := []string{
		`{"encoding":"cl100k_base"}`,
		`{"encoding":true}`,
		`{"ratio":"1.2"}`,
		`{"ratio":0}`,
		`{"ratio":-1}`,
		`[]`,
	}
	for _, raw := range bad {
		if _, err := ParseOptions(gjson.Parse(raw)); err == nil {
			t.Errorf("%s: want an error", raw)
		}
	}
}

func TestApplyRatio(t *testing.T) {
	cases := []struct {
		n    int
		r    float64
		want int64
	}{
		{0, 1, 0},
		{10, 1, 10},
		{10, 1.2, 12},
		{10, 1.21, 13}, // ceil
		{1, 0.001, 1},  // a non-empty text never rounds to zero
		{10, 0.77, 8},  // ceil(7.7)
	}
	for _, c := range cases {
		if got := ApplyRatio(c.n, c.r); got != c.want {
			t.Errorf("ApplyRatio(%d, %v) = %d, want %d", c.n, c.r, got, c.want)
		}
	}
}

// The count is the real BPE count, so pin it against known tokenisations:
// "hello world" is two tokens under every OpenAI vocabulary.
func TestCount(t *testing.T) {
	n, err := Count(O200kBase, "hello world")
	if err != nil {
		t.Fatalf("count: %v", err)
	}
	if n != 2 {
		t.Errorf(`"hello world" = %d tokens, want 2`, n)
	}
	if n, _ := Count(O200kBase, ""); n != 0 {
		t.Errorf("empty text = %d tokens, want 0", n)
	}
	if n, _ := Count(O200kBase, "你好，世界"); n == 0 || n > 10 {
		t.Errorf(`"你好，世界" = %d tokens, want a small positive count`, n)
	}
	if _, err := Count(Encoding("cl100k_base"), "x"); err == nil {
		t.Errorf("counting with an uncompiled encoding must fail")
	}
}

// Warm is the configure-time load: it must succeed where Count would and
// leave the vocabulary in place (a following Count does not reload), and it
// must report the same failure the lazy path would.
func TestWarm(t *testing.T) {
	if err := Warm(O200kBase); err != nil {
		t.Fatalf("warm: %v", err)
	}
	// Idempotent, and the second call is served from the cache.
	if err := Warm(O200kBase); err != nil {
		t.Fatalf("second warm: %v", err)
	}
	if _, ok := cache.byName[string(O200kBase)]; !ok {
		t.Errorf("warm left no vocabulary in the cache")
	}
	if err := Warm(Encoding("cl100k_base")); err == nil {
		t.Errorf("warming an uncompiled encoding must fail")
	}
}

// A text past the cap is refused, not counted from its prefix: a prefix
// count is a lower bound, which a `contextTokens` max rule cannot use.
func TestCountRefusesPastCapAndEstimate(t *testing.T) {
	huge := strings.Repeat("hello world ", MaxTextBytes/12+10)
	if _, err := Count(O200kBase, huge); !errors.Is(err, ErrTextTooLarge) {
		t.Errorf("Count past the cap: err = %v, want ErrTextTooLarge", err)
	}
	opts := Options{Encoding: O200kBase, Ratio: 2}
	if e, _ := opts.Estimate("hello world"); e != 4 {
		t.Errorf("Estimate with ratio 2 = %d, want 4", e)
	}
	if _, err := opts.EstimateRequest(Request{OK: true, Truncated: true, Text: "hi"}); !errors.Is(err, ErrTextTooLarge) {
		t.Errorf("EstimateRequest on a truncated request: err = %v, want ErrTextTooLarge", err)
	}
}

// One pre-token piece past flatbpe.MaxPieceBytes would cost quadratic merge
// time; it is refused too.
func TestCountRefusesHugePiece(t *testing.T) {
	word := strings.Repeat("a", 4096)
	if _, err := Count(O200kBase, word); err == nil {
		t.Errorf("Count of a %d-byte word: want an error", len(word))
	}
	// A long text of ordinary pieces is fine.
	if n, err := Count(O200kBase, strings.Repeat("hello world ", 4000)); err != nil || n < 7000 {
		t.Errorf("Count of ordinary text = %d, %v; want about 8000, nil", n, err)
	}
}
