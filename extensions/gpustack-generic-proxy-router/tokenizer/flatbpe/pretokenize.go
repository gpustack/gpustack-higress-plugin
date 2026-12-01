package flatbpe

import (
	"unicode"
	"unicode/utf8"
)

// The o200k_base pre-tokeniser pattern, as OpenAI publishes it:
//
//	[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?
//	|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?
//	|\p{N}{1,3}
//	| ?[^\s\p{L}\p{N}]+[\r\n/]*
//	|\s*[\r\n]+
//	|\s+(?!\S)
//	|\s+
//
// The vendored implementation runs it through regexp2 (a backtracking engine,
// .NET semantics: alternatives tried top to bottom at each position, greedy
// quantifiers with one-at-a-time back-off). regexp2 cannot compile into a wasm
// VM for free -- the compiled program is part of the load cost -- and Go's RE2
// cannot express the (?!\S) lookahead, so this file is the pattern as a
// scanner. Every alternative below states the backtracking order it mirrors;
// the equivalence test checks the piece boundaries against regexp2 itself on
// prose, code, CJK, emoji and random rune soup, so a divergence is a test
// failure, not a drift in counts.
//
// Rune classes, with the overlap that matters: U = Lu|Lt|Lm|Lo|M and
// l = Ll|Lm|Lo|M share Lm, Lo and M, which is why the first alternative has
// to back off at all.

const (
	bitU      uint8 = 1 << iota // \p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}
	bitL                        // \p{Ll}\p{Lm}\p{Lo}\p{M}
	bitLetter                   // \p{L}
	bitNumber                   // \p{N}
	bitSpace                    // \s: [\f\n\r\t\v\x85\p{Z}], which is unicode.IsSpace
	bitNL                       // \r or \n
)

func classify(c rune) uint8 {
	// ASCII fast path: the vast majority of prompt bytes never reach the
	// unicode tables. A-Z: upper-case letter; a-z: lower-case letter; 0-9:
	// digit; ASCII whitespace (\r \n get the newline bit too); the rest is
	// a symbol with no class bit.
	if c < 0x80 {
		switch {
		case c >= 'A' && c <= 'Z':
			return bitU | bitLetter
		case c >= 'a' && c <= 'z':
			return bitL | bitLetter
		case c >= '0' && c <= '9':
			return bitNumber
		case c == '\r' || c == '\n':
			return bitSpace | bitNL
		case c == ' ' || c == '\t' || c == '\v' || c == '\f':
			return bitSpace
		}
		return 0
	}
	var f uint8
	if unicode.Is(unicode.Lu, c) || unicode.Is(unicode.Lt, c) || unicode.Is(unicode.Lm, c) ||
		unicode.Is(unicode.Lo, c) || unicode.Is(unicode.M, c) {
		f |= bitU
	}
	if unicode.Is(unicode.Ll, c) || unicode.Is(unicode.Lm, c) || unicode.Is(unicode.Lo, c) ||
		unicode.Is(unicode.M, c) {
		f |= bitL
	}
	if unicode.IsLetter(c) {
		f |= bitLetter
	}
	if unicode.IsNumber(c) {
		f |= bitNumber
	}
	if unicode.IsSpace(c) {
		f |= bitSpace
	}
	if c == '\r' || c == '\n' {
		f |= bitNL
	}
	return f
}

// isLeading is the optional first char of the two word alternatives:
// [^\r\n\p{L}\p{N}] -- a symbol or a space, but never a newline.
func isLeading(c uint8) bool {
	return c&(bitNL|bitLetter|bitNumber) == 0
}

// ForEachPiece calls fn with every pre-token piece of text in order. Pieces
// of valid UTF-8 are sub-slices of text (no copy); invalid bytes decode to
// U+FFFD, whose re-encoding changes the bytes, so that case rebuilds the
// piece from the runes the way the rune-slicing original did.
//
// Exported for the equivalence test, which checks the piece boundaries
// against regexp2 before anything is merged: a boundary is a property of
// the scanner alone, and a wrong one is far easier to read as pieces than
// as token ids.
// fn returns false to stop; the remaining pieces are not visited.
func ForEachPiece(text string, fn func(string) bool) {
	if text == "" {
		return
	}
	r := []rune(text)
	n := len(r)
	cls := make([]uint8, n)
	for i, c := range r {
		cls[i] = classify(c)
	}
	valid := utf8.ValidString(text)
	// int32 offsets: a 4 MiB text has 4M of them, 16 MB instead of 32 MB of
	// transient memory on top of the runes.
	bo := make([]int32, n+1)
	if valid {
		off := 0
		for i, c := range r {
			bo[i] = int32(off)
			off += utf8.RuneLen(c)
		}
		bo[n] = int32(len(text))
	}
	for i := 0; i < n; {
		end := matchAt(r, cls, n, i)
		if end <= i {
			// Unreachable for this pattern (every rune is a letter, a number,
			// whitespace or a symbol), but a scanner must always advance.
			end = i + 1
		}
		var more bool
		if valid {
			more = fn(text[bo[i]:bo[end]])
		} else {
			more = fn(string(r[i:end]))
		}
		if !more {
			return
		}
		i = end
	}
}

// matchAt is the alternation: the first alternative that matches at rune i
// wins, and its end is returned (-1 when none does).
func matchAt(r []rune, cls []uint8, n, i int) int {
	if e := altLowerWord(r, cls, n, i); e > 0 {
		return e
	}
	if e := altUpperWord(r, cls, n, i); e > 0 {
		return e
	}
	if e := altNumber(cls, n, i); e > 0 {
		return e
	}
	if e := altSymbols(r, cls, n, i); e > 0 {
		return e
	}
	if e := altNewlines(r, cls, n, i); e > 0 {
		return e
	}
	if e := altSpaceKeepingLast(cls, n, i); e > 0 {
		return e
	}
	return altSpace(cls, n, i)
}

// altLowerWord: [^\r\n\p{L}\p{N}]? U* l+ contraction?
//
// The optional leading char is tried present first (greedy), then absent.
// U* is greedy and backs off one rune at a time until l+ finds an l-class
// rune there; l+ then runs greedily over l-class runes.
func altLowerWord(r []rune, cls []uint8, n, i int) int {
	if isLeading(cls[i]) {
		if e, ok := lowerBody(cls, n, i+1); ok {
			return contraction(r, n, e)
		}
	}
	if e, ok := lowerBody(cls, n, i); ok {
		return contraction(r, n, e)
	}
	return -1
}

func lowerBody(cls []uint8, n, j int) (int, bool) {
	k := j
	for k < n && cls[k]&bitU != 0 {
		k++
	}
	for u := k; u >= j; u-- {
		if u < n && cls[u]&bitL != 0 {
			m := u + 1
			for m < n && cls[m]&bitL != 0 {
				m++
			}
			return m, true
		}
	}
	return 0, false
}

// altUpperWord: [^\r\n\p{L}\p{N}]? U+ l* contraction?
//
// Same leading-char order as altLowerWord. U+ is greedy; l* may be empty,
// so once U+ has one rune nothing after it can fail.
func altUpperWord(r []rune, cls []uint8, n, i int) int {
	if isLeading(cls[i]) {
		if e, ok := upperBody(cls, n, i+1); ok {
			return contraction(r, n, e)
		}
	}
	if e, ok := upperBody(cls, n, i); ok {
		return contraction(r, n, e)
	}
	return -1
}

func upperBody(cls []uint8, n, j int) (int, bool) {
	k := j
	for k < n && cls[k]&bitU != 0 {
		k++
	}
	if k == j {
		return 0, false
	}
	for k < n && cls[k]&bitL != 0 {
		k++
	}
	return k, true
}

// contraction: (?i:'s|'t|'re|'ve|'m|'ll|'d)? -- an ASCII apostrophe suffix,
// case-insensitive, or nothing.
func contraction(r []rune, n, e int) int {
	if e+1 >= n || r[e] != '\'' {
		return e
	}
	switch c1 := unicode.ToLower(r[e+1]); c1 {
	case 's', 't', 'm', 'd':
		return e + 2
	case 'r', 'v':
		if e+2 < n && unicode.ToLower(r[e+2]) == 'e' {
			return e + 3
		}
	case 'l':
		if e+2 < n && unicode.ToLower(r[e+2]) == 'l' {
			return e + 3
		}
	}
	return e
}

// altNumber: \p{N}{1,3} -- up to three number runes.
func altNumber(cls []uint8, n, i int) int {
	k := i
	for k < n && k < i+3 && cls[k]&bitNumber != 0 {
		k++
	}
	if k == i {
		return -1
	}
	return k
}

// altSymbols: ?[^\s\p{L}\p{N}]+[\r\n/]* -- an optional plain space, then a
// run of symbols. The trailing class is already inside the run's class
// (newline and slash are neither space, letter nor number), so it adds
// nothing; the loop is kept so the shape reads like the pattern.
func altSymbols(r []rune, cls []uint8, n, i int) int {
	j := i
	if r[i] == ' ' {
		j = i + 1
	}
	k := j
	for k < n && cls[k]&(bitSpace|bitLetter|bitNumber) == 0 {
		k++
	}
	if k == j {
		return -1
	}
	for k < n && (r[k] == '\r' || r[k] == '\n' || r[k] == '/') {
		k++
	}
	return k
}

// altNewlines: \s*[\r\n]+ -- \s* is greedy over the whitespace run and backs
// off until [\r\n]+ finds a newline, i.e. the last newline of the run; the +
// then takes any newlines that follow it.
func altNewlines(r []rune, cls []uint8, n, i int) int {
	w := i
	for w < n && cls[w]&bitSpace != 0 {
		w++
	}
	for p := w - 1; p >= i; p-- {
		if cls[p]&bitNL != 0 {
			k := p
			for k < n && cls[k]&bitNL != 0 {
				k++
			}
			return k
		}
	}
	return -1
}

// altSpaceKeepingLast: \s+(?!\S) -- the whitespace run but for its last
// rune when a non-space follows. Greedy \s+ takes the run, the lookahead
// rejects it, and the back-off stops at the first length whose successor is
// whitespace (or the end of the text). A single space before a word fails
// here and is picked up by the word alternatives' leading char instead.
func altSpaceKeepingLast(cls []uint8, n, i int) int {
	w := i
	for w < n && cls[w]&bitSpace != 0 {
		w++
	}
	for k := w; k > i; k-- {
		if k == n || cls[k]&bitSpace != 0 {
			return k
		}
	}
	return -1
}

// altSpace: \s+ -- the whole whitespace run.
func altSpace(cls []uint8, n, i int) int {
	w := i
	for w < n && cls[w]&bitSpace != 0 {
		w++
	}
	if w == i {
		return -1
	}
	return w
}
