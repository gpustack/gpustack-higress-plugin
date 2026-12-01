// Package tiktoken is the BPE core of github.com/pkoukk/tiktoken-go
// (v0.1.8, MIT), vendored for the wasm plugins.
//
// Role since the flat tables: the ORACLE, not the implementation. The plugins
// count with ../flatbpe, which reproduces this package's EncodeOrdinary
// token for token from static tables (no map, no regex engine); the
// equivalence tests in ../flatbpe load this package and compare. It is
// therefore linked into the test binary only -- not into any wasm module --
// and should stay exactly as upstream unless the pattern or the ranks
// change, so the oracle stays independent of the thing it checks.
//
// What is here is bytePairEncode (bpe.go), the regex pre-tokeniser + BPE
// merge loop (core_bpe.go) and the Tiktoken wrapper (tiktoken.go), copied
// verbatim. What is NOT here is load.go -- the default BPE loader, which
// fetches the rank file over net/http and caches it on disk. A wasm plugin
// has neither, and because the loader was reachable from a package-level
// variable it dragged the whole net/http + crypto/tls stack into every
// binary that called the library: +7.7 MB on gpustack-lb versus +2.4 MB for
// this copy (of which 1.7 MB is the gzip'd o200k_base rank file itself).
// The rank files are embedded under ./data instead; see encoding.go for the
// two encodings built from them.
//
// Upstream: https://github.com/pkoukk/tiktoken-go -- see LICENSE.
package tiktoken

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/dlclark/regexp2"
)

type Tiktoken struct {
	bpe              *CoreBPE
	pbeEncoding      *Encoding
	specialTokensSet map[string]any
}

func (t *Tiktoken) Encode(text string, allowedSpecial []string, disallowedSpecial []string) []int {
	var allowedSpecialSet map[string]any
	if len(allowedSpecial) == 0 {
		allowedSpecialSet = map[string]any{}
	} else if len(allowedSpecial) == 1 && allowedSpecial[0] == "all" {
		allowedSpecialSet = t.specialTokensSet
	} else {
		allowedSpecialSet = map[string]any{}
		for _, v := range allowedSpecial {
			allowedSpecialSet[v] = nil
		}
	}

	disallowedSpecialSet := map[string]any{}
	for _, v := range disallowedSpecial {
		disallowedSpecialSet[v] = nil
	}
	if len(disallowedSpecial) == 1 && disallowedSpecial[0] == "all" {
		disallowedSpecialSet = difference(t.specialTokensSet, allowedSpecialSet)
	}

	if len(disallowedSpecialSet) > 0 {
		specialRegex := t.SpecialTokenRegex(disallowedSpecialSet)
		m := findRegex2StringMatch(text, specialRegex)
		if m != "" {
			panic(fmt.Sprintf("text contains disallowed special token %s", m))
		}
	}

	tokens, _ := t.bpe.encodeNative(text, allowedSpecialSet)
	return tokens
}

func (t *Tiktoken) EncodeOrdinary(text string) []int {
	return (t.bpe.encodeOrdinaryNative(text))
}

func (t *Tiktoken) Decode(tokens []int) string {
	return string(t.bpe.decodeNative(tokens))
}

func (t *Tiktoken) SpecialTokenRegex(disallowedSpecialSet map[string]any) *regexp2.Regexp {
	specialRegexStrs := make([]string, 0, len(disallowedSpecialSet))
	for k := range disallowedSpecialSet {
		specialRegexStrs = append(specialRegexStrs, regexp.QuoteMeta(k))
	}
	specialRegex := regexp2.MustCompile(strings.Join(specialRegexStrs, "|"), regexp2.None)
	return specialRegex
}

func findRegex2StringMatch(text string, reg *regexp2.Regexp) string {
	m, _ := reg.FindStringMatch(text)
	if m == nil {
		return ""
	}

	return m.String()
}

func difference(setA, setB map[string]any) map[string]any {
	result := make(map[string]any)
	for k := range setA {
		if _, ok := setB[k]; !ok {
			result[k] = true
		}
	}
	return result
}

// NewTiktoken can be used to create a *Tiktoken with custom parameters.
func NewTiktoken(bpe *CoreBPE, encoding *Encoding, specialTokensSet map[string]any) *Tiktoken {
	return &Tiktoken{
		bpe:              bpe,
		pbeEncoding:      encoding,
		specialTokensSet: specialTokensSet,
	}
}
