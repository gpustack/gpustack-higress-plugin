package tiktoken

// The two encodings the plugins ship, each built from a rank file embedded
// under ./data. This replaces upstream's encoding.go + load.go pair: upstream
// obtains the ranks through a BpeLoader that defaults to an HTTP fetch with an
// on-disk cache, neither of which exists inside a wasm VM. The patterns and
// the special-token tables are copied verbatim from tiktoken-go v0.1.8.

import (
	"bytes"
	"compress/gzip"
	"embed"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/dlclark/regexp2"
)

//go:embed data/o200k_base.tiktoken.gz
var ranksFS embed.FS

// Encoding is the description of one BPE encoding: the pre-tokeniser pattern,
// the mergeable ranks and the special tokens. Mirrors upstream's struct.
type Encoding struct {
	Name           string
	PatStr         string
	MergeableRanks map[string]int
	SpecialTokens  map[string]int
	ExplicitNVocab int
}

const (
	ENDOFTEXT   string = "<|endoftext|>"
	ENDOFPROMPT string = "<|endofprompt|>"
)

// loadRanks decompresses and parses one embedded .tiktoken file: one
// "<base64 token> <rank>" pair per line, the format OpenAI publishes. Parsing
// is upstream's loadTiktokenBpe, minus the cache-directory logic.
func loadRanks(name string) (map[string]int, error) {
	raw, err := ranksFS.ReadFile("data/" + name + ".tiktoken.gz")
	if err != nil {
		return nil, err
	}
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("%s: not gzip: %w", name, err)
	}
	var buf bytes.Buffer
	if _, err := buf.ReadFrom(zr); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	ranks := make(map[string]int)
	for _, line := range strings.Split(buf.String(), "\n") {
		if line == "" {
			continue
		}
		parts := strings.Split(line, " ")
		if len(parts) != 2 {
			return nil, fmt.Errorf("%s: malformed rank line %q", name, line)
		}
		token, err := base64.StdEncoding.DecodeString(parts[0])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		rank, err := strconv.Atoi(parts[1])
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		ranks[string(token)] = rank
	}
	return ranks, nil
}

// O200KBase is the only encoding compiled in: GPT-4o / GPT-4.1 / o-series,
// and the estimator's default for every other model (every shipped model
// has its own vocabulary anyway -- that is what the ratio is for). Each
// further encoding costs its gzip'd rank file in the binary plus ~12-24 MB
// of heap once loaded, so adding one is a deliberate choice, not a default.
const O200KBase = "o200k_base"

// NewO200kBase builds o200k_base.
func NewO200kBase() (*Tiktoken, error) {
	ranks, err := loadRanks(O200KBase)
	if err != nil {
		return nil, err
	}
	pats := []string{
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?`,
		`[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?`,
		`\p{N}{1,3}`,
		` ?[^\s\p{L}\p{N}]+[\r\n/]*`,
		`\s*[\r\n]+`,
		`\s+(?!\S)`,
		`\s+`,
	}
	special := map[string]int{ENDOFTEXT: 199999, ENDOFPROMPT: 200018}
	return newEncoding(O200KBase, ranks, special, strings.Join(pats, "|"))
}

// newEncoding is upstream's GetEncoding with one deliberate omission: it
// builds only what encoding needs. NewCoreBPE also builds a decoder map and
// a sorted byte-slice table for Decode, which together are about half the
// vocabulary's heap footprint (measured in the gateway: the plugin VM sat at
// 112 MB after load with them, 74 MB without); the plugins never decode, so
// newCoreBPEEncoderOnly
// skips both. The duplicate-rank check NewCoreBPE gets "for free" from
// len(decoder) is done explicitly here with a set of ranks.
func newEncoding(name string, ranks, special map[string]int, pattern string) (*Tiktoken, error) {
	bpe, err := newCoreBPEEncoderOnly(ranks, special, pattern)
	if err != nil {
		return nil, err
	}
	set := make(map[string]any, len(special))
	for k := range special {
		set[k] = true
	}
	return NewTiktoken(bpe, &Encoding{Name: name, PatStr: pattern, MergeableRanks: ranks, SpecialTokens: special}, set), nil
}

// newCoreBPEEncoderOnly is NewCoreBPE minus the decode-side tables. Decode
// on the result returns empty strings; the plugins never call it.
func newCoreBPEEncoderOnly(encoder, specialTokensEncoder map[string]int, pattern string) (*CoreBPE, error) {
	regex, err := regexp2.Compile(pattern, regexp2.None)
	if err != nil {
		return nil, fmt.Errorf("error compiling regex: %s", err)
	}
	specialRegexStrs := make([]string, 0, len(specialTokensEncoder))
	for k := range specialTokensEncoder {
		specialRegexStrs = append(specialRegexStrs, regexp.QuoteMeta(k))
	}
	specialRegex, err := regexp2.Compile(strings.Join(specialRegexStrs, "|"), regexp2.None)
	if err != nil {
		return nil, fmt.Errorf("error compiling special regex: %s", err)
	}
	seenRanks := make(map[int]struct{}, len(encoder))
	for _, v := range encoder {
		seenRanks[v] = struct{}{}
	}
	if len(encoder) != len(seenRanks) {
		return nil, errors.New("encoder and decoder map sizes are different")
	}
	return &CoreBPE{
		encoder:              encoder,
		specialTokensEncoder: specialTokensEncoder,
		tlRegex:              regex,
		tlSpecialRegex:       specialRegex,
	}, nil
}

// ErrUnknownEncoding is what New returns for a name this package does not
// carry a rank file for.
var ErrUnknownEncoding = errors.New("unknown encoding")

// New builds the named encoding. Only O200KBase is compiled in; anything
// else is ErrUnknownEncoding rather than a silent fallback, because the whole
// point of choosing an encoding is that the counts differ.
func New(name string) (*Tiktoken, error) {
	if name == O200KBase {
		return NewO200kBase()
	}
	return nil, ErrUnknownEncoding
}
