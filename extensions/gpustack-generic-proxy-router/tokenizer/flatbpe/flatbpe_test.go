package flatbpe_test

import (
	"math/rand"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer/flatbpe"
	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-generic-proxy-router/tokenizer/tiktoken"
)

// The pattern exactly as tiktoken/encoding.go joins it, for the regexp2
// oracle on piece boundaries.
const pattern = `[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
	`|[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?` +
	`|\p{N}{1,3}` +
	`| ?[^\s\p{L}\p{N}]+[\r\n/]*` +
	`|\s*[\r\n]+` +
	`|\s+(?!\S)` +
	`|\s+`

// Hand-picked inputs, one per behaviour of the pattern: the two word
// alternatives and their overlap classes, contractions, the number run, the
// symbol run with its leading space, the three whitespace alternatives and
// the "space before a word belongs to the word" rule, Unicode categories
// that only occur outside ASCII, and bytes that are not UTF-8.
var corpus = []string{
	"", " ", "  ", "   ", "a", "A", "1", "_", "'", " ''",
	"hello world", "Hello World", "HELLO WORLD", "helloWorld", "HelloWorld",
	"I'm", "I'll've", "don't", "can't've", "she's", "it's", "they're", "we've", "you'll", "he'd",
	"IT'S", "Don'T", "They'RE", "we'VE", "I'LL", "class's", "Class'S", "x'ss", "x's1", "a'r", "a're", "a'rex", "a'llx", "a''ll",
	" don't", "  don't", "\tdon't", "x don't", "x  don't",
	"A你B", "你B", "A你", "你好", "你好World", "World你好", "こんにちは世界", "안녕하세요", "Привет мир",
	"İstanbul", "ǅungla", "ﬁle", "ΣΊΣΥΦΟΣ", "é", "e\u0301", "café", "naïve",
	"😀", "😀😀", "a😀b", " 👋", "👨‍👩‍👧", "🇨🇳",
	"1234567", "1234", "123", "12", "1", "3.14", "1,000", "①②③", "Ⅷ", "²", "½", "１２３", "x1y2", "a1 2b",
	"foo_bar", "a-b", "#tag", "@user", "/path/to/file", "C++", "x=/y", " <>", "{}[]()", "a.b.c", "...", "!?", "///", "\r\n/", "a//b\n",
	"line1\nline2", "line1\r\nline2", "a\r\n\r\nb", "\n\n\n", "  \n  x", " \n", "\n ", "a\n\n  b", "a \n \n b",
	"trail ", " lead", "two  spaces", "three   spaces", "tab\there", "tab\t\there", "a\u00a0b", "a\u2028b", "a\u3000b", "a\x85b", "a\u2003b",
	" \u00a0 x", "\v\f", "mixed \t\n \r\n end",
	"The quick brown fox jumps over the lazy dog. " + strings.Repeat("Pack my box with five dozen liquor jugs. ", 20),
	"func main() {\n\tfmt.Println(\"hello\")\n}\n",
	`{"model": "gpt-4o", "messages": [{"role": "user", "content": "hi"}], "n": 1}`,
	"泰国语 ภาษาไทย กับ สระ", "देवनागरी हिन्दी", "العربية", "עברית",
	"\xff\xfe abc", "a\xffb", "\x80\x80\x80", "\xef\xbf\xbd", "valid \xc3\xa9 invalid \xc3",
	"x'", "x'", "'s", " 's", "1's", "'ll", "'LL", "a'b", "a's'",
	"🇺🇸🇯🇵", "e\u0301\u0302", "\U0001F600\U0001F601",
}

func regexp2Pieces(t *testing.T, text string) []string {
	t.Helper()
	re := regexp2.MustCompile(pattern, regexp2.None)
	runes := []rune(text)
	var out []string
	m, err := re.FindRunesMatch(runes)
	if err != nil {
		t.Fatalf("regexp2: %v", err)
	}
	for m != nil {
		out = append(out, string(runes[m.Index:m.Index+m.Length]))
		m, err = re.FindNextMatch(m)
		if err != nil {
			t.Fatalf("regexp2: %v", err)
		}
	}
	return out
}

func flatPieces(text string) []string {
	var out []string
	flatbpe.ForEachPiece(text, func(p string) bool { out = append(out, p); return true })
	return out
}

// The oracle on piece boundaries is regexp2 itself running the published
// pattern. Any divergence here would move a token boundary, so this is the
// property the scanner has to hold on every input, not just the corpus.
func TestPiecesMatchRegexp2(t *testing.T) {
	for _, text := range corpus {
		want, got := regexp2Pieces(t, text), flatPieces(text)
		if strings.Join(want, "\x00") != strings.Join(got, "\x00") {
			t.Errorf("pieces differ for %q:\n regexp2 %q\n scanner %q", text, want, got)
		}
	}
}

// Random rune soup: every Unicode scalar value is fair game (surrogates
// excluded, they are not valid UTF-8), weighted towards the interesting
// ranges -- ASCII, Latin-1, the CJK block, the symbol blocks -- so the
// scanner meets the class overlaps the corpus might miss.
func soup(r *rand.Rand) string {
	n := 1 + r.Intn(60)
	var sb strings.Builder
	for i := 0; i < n; i++ {
		var c rune
		switch k := r.Intn(10); {
		case k < 5:
			c = rune(r.Intn(0x80))
		case k < 7:
			c = rune(0x80 + r.Intn(0x600))
		case k < 8:
			c = rune(0x4E00 + r.Intn(0x5000))
		case k < 9:
			c = rune(0x2000 + r.Intn(0x300))
		default:
			c = rune(r.Intn(0x110000))
			if c >= 0xD800 && c <= 0xDFFF {
				c = 0xFFFD
			}
		}
		sb.WriteRune(c)
	}
	return sb.String()
}

func TestPiecesMatchRegexp2OnRandomRunes(t *testing.T) {
	r := rand.New(rand.NewSource(20261201))
	for i := 0; i < 3000; i++ {
		text := soup(r)
		want, got := regexp2Pieces(t, text), flatPieces(text)
		if strings.Join(want, "\x00") != strings.Join(got, "\x00") {
			t.Fatalf("piece %d: pieces differ for %q:\n regexp2 %q\n scanner %q", i, text, want, got)
		}
	}
}

var (
	oracle *tiktoken.Tiktoken
	flat   *flatbpe.BPE
)

func loadOnce(t *testing.T) {
	t.Helper()
	if oracle == nil {
		var err error
		if oracle, err = tiktoken.New(tiktoken.O200KBase); err != nil {
			t.Fatal(err)
		}
	}
	if flat == nil {
		var err error
		if flat, err = flatbpe.New(flatbpe.O200KBase); err != nil {
			t.Fatal(err)
		}
	}
}

// Token ids, not just counts: a count can agree while the boundaries differ
// by coincidence, the ids cannot.
func TestEncodeOrdinaryMatchesVendored(t *testing.T) {
	loadOnce(t)
	check := func(text string) {
		t.Helper()
		want, got := oracle.EncodeOrdinary(text), flat.EncodeOrdinary(text)
		if len(want) != len(got) {
			t.Fatalf("%q: %d tokens, vendored %d", text, len(got), len(want))
		}
		for i := range want {
			if want[i] != got[i] {
				t.Fatalf("%q: token %d = %d, vendored %d", text, i, got[i], want[i])
			}
		}
	}
	for _, text := range corpus {
		check(text)
	}
	r := rand.New(rand.NewSource(20261202))
	for i := 0; i < 1500; i++ {
		check(soup(r))
	}
}

func TestUnknownEncodingIsAnError(t *testing.T) {
	if _, err := flatbpe.New("cl100k_base"); err != flatbpe.ErrUnknownEncoding {
		t.Fatalf("err = %v, want ErrUnknownEncoding", err)
	}
}

// The point of the package: New must cost nothing to speak of, in time and
// in heap, where the map-based load costs hundreds of milliseconds and tens
// of MB. The numbers are logged so a regression shows up in -v output; the
// allocations assertion is the hard gate (the BPE struct itself is the one).
func TestLoadCost(t *testing.T) {
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	start := time.Now()
	o, err := tiktoken.New(tiktoken.O200KBase)
	vendoredLoad := time.Since(start)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	vendoredHeap := after.HeapAlloc - before.HeapAlloc

	runtime.GC()
	runtime.ReadMemStats(&before)
	start = time.Now()
	f, err := flatbpe.New(flatbpe.O200KBase)
	flatLoad := time.Since(start)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	flatHeap := after.HeapAlloc - before.HeapAlloc
	t.Logf("load: vendored %s / %.1f MB heap, flat %s / %d bytes heap",
		vendoredLoad, float64(vendoredHeap)/1e6, flatLoad, flatHeap)

	if allocs := testing.AllocsPerRun(20, func() { _, _ = flatbpe.New(flatbpe.O200KBase) }); allocs > 1 {
		t.Errorf("flat New allocates %.0f times, want at most the BPE struct", allocs)
	}
	// Keep both handles live so the measurements are not optimised away.
	oracle, flat = o, f
}

var benchText = strings.Repeat("The quick brown fox jumps over the lazy dog. ", 130) // ~7,800 tokens

func BenchmarkVendoredCount(b *testing.B) {
	o, _ := tiktoken.New(tiktoken.O200KBase)
	b.SetBytes(int64(len(benchText)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = o.EncodeOrdinary(benchText)
	}
}

func BenchmarkFlatCount(b *testing.B) {
	f, _ := flatbpe.New(flatbpe.O200KBase)
	b.SetBytes(int64(len(benchText)))
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = f.EncodeOrdinary(benchText)
	}
}
