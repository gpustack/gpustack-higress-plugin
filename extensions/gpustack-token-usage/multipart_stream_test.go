package main

import (
	"bytes"
	"fmt"
	"math/rand"
	"mime/multipart"
	"net/textproto"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

type mpPart struct {
	name, filename, value string
}

// cte, when given, sets Content-Transfer-Encoding for the part at that
// index ("" leaves it unset); mime/multipart decodes quoted-printable ones.
func buildMultipart(t testing.TB, boundary string, parts []mpPart, cte ...string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if boundary != "" {
		if err := w.SetBoundary(boundary); err != nil {
			t.Fatal(err)
		}
	}
	for i, p := range parts {
		h := textproto.MIMEHeader{}
		if i < len(cte) && cte[i] != "" {
			h.Set("Content-Transfer-Encoding", cte[i])
		}
		disp := fmt.Sprintf(`form-data; name=%q`, p.name)
		if p.filename != "" {
			disp += fmt.Sprintf(`; filename=%q`, p.filename)
			h.Set("Content-Type", "application/octet-stream")
		}
		h.Set("Content-Disposition", disp)
		pw, err := w.CreatePart(h)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = pw.Write([]byte(p.value))
	}
	w.Close()
	return buf.Bytes(), "multipart/form-data; boundary=" + w.Boundary()
}

func streamFields(body []byte, ct string, chunk int, names ...string) map[string]string {
	s := newMultipartFieldScanner(ct, multipartFieldLimit, names...)
	for len(body) > 0 {
		n := min(chunk, len(body))
		s.Feed(body[:n])
		body = body[n:]
	}
	return s.Fields()
}

// The streaming scanner must find exactly what the buffered stdlib reader
// finds, wherever the body is split. Every chunk size from 1 byte up puts a
// split inside each delimiter, header block and value at some point.
func TestMultipartStreamMatchesBufferedReader(t *testing.T) {
	upload := bytes.Repeat([]byte{0x89, 'P', 'N', 'G', '\r', '\n', '-', '-'}, 512)
	cases := []struct {
		name  string
		parts []mpPart
	}{
		{"edit with fields after files", []mpPart{
			{"image", "in.png", string(upload)}, {"mask", "m.png", string(upload[:300])},
			{"model", "", "flux"}, {"prompt", "", "add a hat"}, {"n", "", "3"}, {"size", "", "1024x768"},
		}},
		{"fields first", []mpPart{{"model", "", "whisper-1"}, {"file", "a.wav", string(upload)}}},
		{"model sent with a filename", []mpPart{{"model", "model.txt", "tts-1"}}},
		{"repeated n and size keep the last", []mpPart{{"n", "", "2"}, {"size", "", "auto"}, {"n", "", "9"}, {"size", "", "512x512"}}},
		{"repeated model keeps the first", []mpPart{{"model", "", "flux"}, {"model", "", "other"}}},
		{"value with CRLF and dashes", []mpPart{{"model", "", "a\r\n--not-a-boundary"}}},
		{"empty value", []mpPart{{"model", "", ""}}},
		{"no wanted fields", []mpPart{{"file", "x.bin", string(upload)}}},
	}
	names := []string{"model", "n", "size"}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, ct := buildMultipart(t, "", c.parts)
			want := readMultipartFields(body, ct, multipartFieldLimit, names...)
			for chunk := 1; chunk <= 97; chunk++ {
				if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, want) {
					t.Fatalf("chunk=%d: got %v; want %v", chunk, got, want)
				}
			}
			if got := streamFields(body, ct, len(body), names...); !reflect.DeepEqual(got, want) {
				t.Fatalf("whole body: got %v; want %v", got, want)
			}
		})
	}
}

func TestMultipartStreamRandomBodies(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	alphabet := []string{"a", "-", "\r", "\n", "--", "\r\n", "x", "=", "\""}
	val := func(n int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			b.WriteString(alphabet[rng.Intn(len(alphabet))])
		}
		return b.String()
	}
	names := []string{"model", "n", "size"}
	pool := []string{"model", "n", "size", "image", "mask", "prompt"}
	for i := 0; i < 1500; i++ {
		var parts []mpPart
		var cte []string
		for j := 0; j < 1+rng.Intn(5); j++ {
			p := mpPart{name: pool[rng.Intn(len(pool))], value: val(rng.Intn(300))}
			if rng.Intn(3) == 0 {
				p.filename = "f.bin"
			}
			parts = append(parts, p)
			// A third of the parts are quoted-printable, encoded or not.
			if rng.Intn(3) == 0 {
				cte = append(cte, "quoted-printable")
			} else {
				cte = append(cte, "")
			}
		}
		body, ct := buildMultipart(t, "", parts, cte...)
		want := readMultipartFields(body, ct, multipartFieldLimit, names...)
		chunk := 1 + rng.Intn(80)
		if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunk=%d: got %v; want %v\nbody %q", chunk, got, want, body)
		}
	}
}

// A quoted-printable part is decoded as mime/multipart's NextPart does. An
// undecodable one keeps whatever the decoder produced, as readMultipartFields
// ignores the read error; Go's decoder takes an invalid "=ZZ" as a literal.
func TestMultipartStreamDecodesQuotedPrintable(t *testing.T) {
	names := []string{"model", "n", "size"}
	cases := []struct {
		name  string
		parts []mpPart
		cte   []string
		want  map[string]string
	}{
		{"encoded fields after a file", []mpPart{
			{"image", "in.png", "PNG\r\n--bX"}, {"model", "", "flux=2D1"}, {"n", "", "=32"}, {"size", "", "512x512"},
		}, []string{"", "quoted-printable", "quoted-printable", ""}, map[string]string{"model": "flux-1", "n": "2", "size": "512x512"}},
		{"space and encoded line break", []mpPart{{"model", "", "hello=20world=0D=0Aline2"}},
			[]string{"quoted-printable"}, map[string]string{"model": "hello world\r\nline2"}},
		{"invalid escape is a literal", []mpPart{{"model", "", "bad=ZZ"}},
			[]string{"quoted-printable"}, map[string]string{"model": "bad=ZZ"}},
		{"no encoding header is verbatim", []mpPart{{"model", "", "flux=2D1"}},
			nil, map[string]string{"model": "flux=2D1"}},
		{"only the encoded part is decoded", []mpPart{{"model", "", "flux=2D1"}, {"size", "", "512x512"}},
			[]string{"", "quoted-printable"}, map[string]string{"model": "flux=2D1", "size": "512x512"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, ct := buildMultipart(t, "b", c.parts, c.cte...)
			if std := readMultipartFields(body, ct, multipartFieldLimit, names...); !reflect.DeepEqual(std, c.want) {
				t.Fatalf("stdlib read %v; the expectation %v is wrong", std, c.want)
			}
			for chunk := 1; chunk <= 40; chunk++ {
				if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, c.want) {
					t.Fatalf("chunk=%d: got %v; want %v", chunk, got, c.want)
				}
			}
		})
	}
}

func TestMultipartStreamEdgeCases(t *testing.T) {
	t.Run("value capped at the limit", func(t *testing.T) {
		body, ct := buildMultipart(t, "", []mpPart{{"model", "", strings.Repeat("m", 5000)}, {"n", "", "2"}})
		s := newMultipartFieldScanner(ct, multipartFieldLimit, "model", "n")
		for b := body; len(b) > 0; {
			k := min(13, len(b))
			s.Feed(b[:k])
			b = b[k:]
		}
		if got := s.Fields()["model"]; len(got) != multipartFieldLimit {
			t.Errorf("len = %d; want %d", len(got), multipartFieldLimit)
		}
		if !s.Truncated("model") || s.Truncated("n") {
			t.Errorf("truncated flags: model=%v n=%v; want true, false", s.Truncated("model"), s.Truncated("n"))
		}
		fields, trunc := readMultipartFieldsWithTruncation(body, ct, multipartFieldLimit, "model", "n")
		if len(fields["model"]) != multipartFieldLimit || !trunc["model"] || trunc["n"] {
			t.Errorf("buffered truncation mismatch: len=%d trunc=%v", len(fields["model"]), trunc)
		}
	})
	t.Run("preamble and epilogue are ignored", func(t *testing.T) {
		body, ct := buildMultipart(t, "XyZ", []mpPart{{"model", "", "flux"}})
		body = append([]byte("this is a preamble\r\n"), body...)
		body = append(body, []byte("\r\nepilogue --XyZ\r\n")...)
		if got := streamFields(body, ct, 5, "model")["model"]; got != "flux" {
			t.Errorf("model = %q", got)
		}
	})
	t.Run("truncated body keeps only closed fields", func(t *testing.T) {
		body, ct := buildMultipart(t, "BOUNDARY", []mpPart{{"model", "", "flux"}, {"n", "", "4"}})
		cut := bytes.LastIndex(body, []byte("\r\n\r\n4"))
		got := streamFields(body[:cut+5], ct, 3, "model", "n")
		if got["model"] != "flux" || got["n"] != "" {
			t.Errorf("got %v", got)
		}
	})
	t.Run("missing or bad boundary reads nothing", func(t *testing.T) {
		for _, ct := range []string{"multipart/form-data", "multipart/form-data; boundary=", "garbage;;"} {
			if got := streamFields([]byte("--x\r\n\r\n"), ct, 4, "model"); len(got) != 0 {
				t.Errorf("%q: got %v", ct, got)
			}
		}
	})
	t.Run("oversized part headers stop the scan", func(t *testing.T) {
		ct := "multipart/form-data; boundary=b"
		body := "--b\r\nX-Pad: " + strings.Repeat("p", multipartHeaderCap) + "\r\n" +
			"Content-Disposition: form-data; name=\"model\"\r\n\r\nflux\r\n--b--\r\n"
		if got := streamFields([]byte(body), ct, 512, "model"); len(got) != 0 {
			t.Errorf("got %v", got)
		}
	})
}

// A 20 MiB upload must pass through the scanner without any allocation that
// grows with it: the image is walked over, never copied.
func TestMultipartStreamDoesNotRetainUploads(t *testing.T) {
	img := bytes.Repeat([]byte("PNGDATA-\r\n-"), 20<<20/11)
	body, ct := buildMultipart(t, "", []mpPart{
		{"image", "in.png", string(img)}, {"model", "", "flux"}, {"n", "", "2"}, {"size", "", "512x512"},
	})
	const chunk = 64 << 10
	var fields map[string]string
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	s := newMultipartFieldScanner(ct, multipartFieldLimit, "model", "n", "size")
	for b := body; len(b) > 0; {
		n := min(chunk, len(b))
		s.Feed(b[:n])
		b = b[n:]
	}
	fields = s.Fields()
	runtime.ReadMemStats(&after)
	if fields["model"] != "flux" || fields["n"] != "2" || fields["size"] != "512x512" {
		t.Fatalf("fields = %v", fields)
	}
	// Only small carry windows per chunk; one copied chunk would blow this.
	if got := after.TotalAlloc - before.TotalAlloc; got > 256<<10 {
		t.Errorf("scanning a %d MiB upload allocated %d bytes", len(body)>>20, got)
	}
}

func BenchmarkMultipartStream20MiB(b *testing.B) {
	img := bytes.Repeat([]byte("PNGDATA-\r\n-"), 20<<20/11)
	body, ct := buildMultipart(b, "", []mpPart{{"image", "in.png", string(img)}, {"model", "", "flux"}})
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := newMultipartFieldScanner(ct, multipartFieldLimit, "model")
		for c := body; len(c) > 0; {
			n := min(64<<10, len(c))
			s.Feed(c[:n])
			c = c[n:]
		}
	}
}

// "\r\n--b" inside content is a delimiter only when followed by a space,
// tab, CR, LF or "--", as in mime/multipart; anything else is content. A
// one-byte boundary makes such matches easy to hit.
func TestMultipartStreamFalseDelimiters(t *testing.T) {
	names := []string{"model", "n", "size"}
	cases := []struct {
		name     string
		preamble string
		parts    []mpPart
	}{
		{"boundary followed by a letter", "", []mpPart{
			{"image", "in.png", "PNG\r\n--bXYZ\r\n--bb"}, {"model", "", "flux"}, {"n", "", "3"},
		}},
		{"boundary followed by a single dash", "", []mpPart{
			{"image", "in.png", "PNG\r\n--b-x"}, {"model", "", "flux"},
		}},
		{"false match inside a field value", "", []mpPart{{"model", "", "a\r\n--bz"}, {"n", "", "2"}}},
		{"preamble line that is not a delimiter", "--b X\r\n", []mpPart{{"model", "", "flux"}, {"n", "", "3"}}},
		{"preamble with padding and junk", "--b \t-x\r\n--b-\r\n", []mpPart{{"model", "", "flux"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, ct := buildMultipart(t, "b", c.parts)
			body = append([]byte(c.preamble), body...)
			want := readMultipartFields(body, ct, multipartFieldLimit, names...)
			if want["model"] == "" {
				t.Fatalf("stdlib read no model: %v", want)
			}
			for chunk := 1; chunk <= 40; chunk++ {
				if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, want) {
					t.Fatalf("chunk=%d: got %v; want %v", chunk, got, want)
				}
			}
		})
	}

	rng := rand.New(rand.NewSource(11))
	// False matches, real delimiters with padding or "--" mid-value, and
	// header-like junk; CRLF only (see TestMultipartStreamRequiresCRLF).
	pieces := []string{"x", "-", "--b", "b", " ", "\t", "\r\n--bX", "\r\n--b-x", "\r\n--bb", "\r\n--b ",
		"\r\n--b\t", "\r\n--b-", "\r\n--b--", "\r\n--b\r\n", "\r\n", "Content-Disposition: form-data; name=\"n\"", "a: b", ":"}
	pool := []string{"model", "n", "size", "image"}
	for i := 0; i < 5000; i++ {
		var parts []mpPart
		for j := 0; j < 1+rng.Intn(4); j++ {
			var v strings.Builder
			for k := 0; k < rng.Intn(10); k++ {
				v.WriteString(pieces[rng.Intn(len(pieces))])
			}
			parts = append(parts, mpPart{name: pool[rng.Intn(len(pool))], value: v.String()})
		}
		body, ct := buildMultipart(t, "b", parts)
		want := readMultipartFields(body, ct, multipartFieldLimit, names...)
		chunk := 1 + rng.Intn(30)
		if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunk=%d: got %v; want %v\nbody %q", chunk, got, want, body)
		}
	}
}

// CRLF only, on purpose: mime/multipart also takes bare LF, but real clients
// send CRLF. Pinned so the difference stays deliberate.
func TestMultipartStreamRequiresCRLF(t *testing.T) {
	body, ct := buildMultipart(t, "b", []mpPart{{"model", "", "flux"}, {"n", "", "3"}})
	lf := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	if std := readMultipartFields(lf, ct, multipartFieldLimit, "model", "n"); std["model"] != "flux" {
		t.Fatalf("stdlib read %v; the LF body is not what this test assumes", std)
	}
	if got := streamFields(lf, ct, 7, "model", "n"); len(got) != 0 {
		t.Errorf("LF-only body: got %v; want no fields", got)
	}
}

// A chunk that ends one byte past a delimiter ("\r\n--b\r") must not make
// the scanner copy the next chunk to finish reading the delimiter line.
func TestMultipartStreamSplitAfterDelimiterDoesNotCopy(t *testing.T) {
	img := bytes.Repeat([]byte("PNGDATA."), 1<<20/8)
	body, ct := buildMultipart(t, "b", []mpPart{
		{"model", "", "flux"}, {"n", "", "2"}, {"image", "in.png", string(img)},
	})
	// Cut right after the delimiter that opens the image part, so the
	// next chunk is a full 64 KiB of upload.
	j := bytes.LastIndex(body[:bytes.Index(body, []byte(`name="image"`))], []byte("\r\n--b\r\n"))
	cut := j + len("\r\n--b\r")

	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	s := newMultipartFieldScanner(ct, multipartFieldLimit, "model", "n")
	s.Feed(body[:cut])
	for b := body[cut:]; len(b) > 0; {
		n := min(64<<10, len(b))
		s.Feed(b[:n])
		b = b[n:]
	}
	runtime.ReadMemStats(&after)
	if f := s.Fields(); f["model"] != "flux" || f["n"] != "2" {
		t.Fatalf("fields = %v", f)
	}
	// About 5 KB either way the body is split. Copying the next chunk
	// would be 64 KiB, and over-reading into it for headers up to 8 KiB.
	if got := after.TotalAlloc - before.TotalAlloc; got > 10<<10 {
		t.Errorf("allocated %d bytes", got)
	}
}

// The same for a part's header block: when its terminator ("\r\n\r\n") is
// split across chunks, the content behind it must not be read as headers.
func TestMultipartStreamHeaderTerminatorSplitDoesNotCopy(t *testing.T) {
	img := bytes.Repeat([]byte("PNGDATA."), 1<<20/8)
	body, ct := buildMultipart(t, "b", []mpPart{{"model", "", "flux"}, {"image", "in.png", string(img)}})
	h := bytes.Index(body, []byte(`name="image"`))
	end := bytes.Index(body[h:], []byte("\r\n\r\n")) + h + 4 // end of the image part's header block
	streamFields(body, ct, 4096, "model")                    // warm up textproto so its init is not counted
	for _, back := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("last %d bytes of the terminator in chunk 2", back), func(t *testing.T) {
			runtime.GC()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			s := newMultipartFieldScanner(ct, multipartFieldLimit, "model")
			s.Feed(body[:end-back])
			for b := body[end-back:]; len(b) > 0; {
				n := min(64<<10, len(b))
				s.Feed(b[:n])
				b = b[n:]
			}
			runtime.ReadMemStats(&after)
			if f := s.Fields(); f["model"] != "flux" {
				t.Fatalf("fields = %v", f)
			}
			// Reading the content behind the terminator would be 8 KiB.
			if got := after.TotalAlloc - before.TotalAlloc; got > 10<<10 {
				t.Errorf("allocated %d bytes", got)
			}
		})
	}
}

// In the preamble, mime/multipart ends the body only on a "--b--" line with
// nothing but padding after it; "--b--not-a-delimiter" is skipped like any
// other preamble line.
func TestMultipartStreamPreambleClosingBoundary(t *testing.T) {
	names := []string{"model", "n", "size"}
	for _, pre := range []string{
		"--b--not-a-delimiter\r\n",
		"--b-- x\r\n",
		"--b --\r\n",
		"--b--\t\rx\r\n",
	} {
		body, ct := buildMultipart(t, "b", []mpPart{{"model", "", "flux"}, {"n", "", "3"}})
		body = append([]byte(pre), body...)
		want := readMultipartFields(body, ct, multipartFieldLimit, names...)
		if want["model"] != "flux" {
			t.Fatalf("%q: stdlib read %v", pre, want)
		}
		for chunk := 1; chunk <= 30; chunk++ {
			if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, want) {
				t.Fatalf("%q chunk=%d: got %v; want %v", pre, chunk, got, want)
			}
		}
	}
	// A real closing line in the preamble still ends the body, as in stdlib.
	body, ct := buildMultipart(t, "b", []mpPart{{"model", "", "flux"}})
	body = append([]byte("--b-- \t\r\n"), body...)
	if std, got := readMultipartFields(body, ct, multipartFieldLimit, "model"), streamFields(body, ct, 3, "model"); len(std) != 0 || len(got) != 0 {
		t.Errorf("closing line in preamble: stdlib=%v scanner=%v; want both empty", std, got)
	}
}

// The value limit applies to decoded bytes: an n of 342 soft line breaks
// and "=32" is 1029 bytes on the wire but decodes to "2".
func TestMultipartStreamQuotedPrintableLimitIsDecoded(t *testing.T) {
	n := strings.Repeat("=\r\n", 342) + "=32"
	long := strings.Repeat("=\r\n", 2000) + strings.Repeat("A=\r\n", 1500) // decodes to 1500 bytes
	body, ct := buildMultipart(t, "b", []mpPart{{"n", "", n}, {"model", "", long}},
		"quoted-printable", "quoted-printable")
	want := readMultipartFields(body, ct, multipartFieldLimit, "model", "n")
	if want["n"] != "2" || len(want["model"]) != multipartFieldLimit {
		t.Fatalf("stdlib read n=%q model len %d", want["n"], len(want["model"]))
	}
	for _, chunk := range []int{1, 2, 3, 7, 64, 4096, len(body)} {
		if got := streamFields(body, ct, chunk, "model", "n"); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunk=%d: n=%q model len %d", chunk, got["n"], len(got["model"]))
		}
	}
}

// Random quoted-printable values against NextPart: soft breaks with
// padding, bad and lowercase escapes, control bytes, bare CR / LF, and
// lines past quotedprintable's 4096-byte buffer.
//
// Input that fails to decode only goes in the last part. After a decode
// error NextPart discards the rest of the part through the same failing
// decoder, which leaves it mid-part and drops every later part; the scanner
// keeps reading them. That stdlib quirk is not worth copying.
//
// A soft break with padding before the newline ("= \r\n") is skipped too:
// Go 1.24's reader rejects it and 1.25+ accepts it, so the oracle depends on
// the toolchain. TestMultipartStreamQuotedPrintablePaddedSoftBreak pins it.
func TestMultipartStreamQuotedPrintableMatchesStdlib(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	safe := []string{"a", "Z", " ", "\t", "=3D", "=3d", "=ZZ", "=\r\n", "=\n",
		"\r\n", "\n", "\r", "\xc3\xa9", "~", "=20\r\n", " \r\n"}
	failing := append([]string{"=", "=4", "= x\r\n", "\x01"}, safe...)
	names := []string{"model", "n", "size"}
	for i := 0; i < 3000; i++ {
		var parts []mpPart
		var cte []string
		count := 1 + rng.Intn(3)
		for j := 0; j < count; j++ {
			pieces := safe
			var v strings.Builder
			if j == count-1 {
				pieces = failing
				if rng.Intn(10) == 0 {
					v.WriteString(strings.Repeat("x", 4000+rng.Intn(200)))
				}
			}
			for k := 0; k < rng.Intn(40); k++ {
				v.WriteString(pieces[rng.Intn(len(pieces))])
			}
			value := v.String()
			if paddedSoftBreak.MatchString(value) {
				value = paddedSoftBreak.ReplaceAllString(value, "=$1")
			}
			parts = append(parts, mpPart{name: names[rng.Intn(len(names))], value: value})
			cte = append(cte, "quoted-printable")
		}
		body, ct := buildMultipart(t, "", parts, cte...)
		want := readMultipartFields(body, ct, multipartFieldLimit, names...)
		chunk := 1 + rng.Intn(100)
		if got := streamFields(body, ct, chunk, names...); !reflect.DeepEqual(got, want) {
			t.Fatalf("chunk=%d: got %q; want %q\nbody %q", chunk, got, want, body)
		}
	}
}

// A quoted-printable field holds at most one 4096-byte line while decoding,
// however long the line on the wire and however the body is chunked.
func TestMultipartStreamQuotedPrintableLineIsBounded(t *testing.T) {
	body, ct := buildMultipart(t, "b", []mpPart{{"model", "", strings.Repeat("=41", 1<<20) + "\r\nend"}},
		"quoted-printable")
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	s := newMultipartFieldScanner(ct, multipartFieldLimit, "model")
	s.Feed(body) // one chunk, so the line's newline is in view
	runtime.ReadMemStats(&after)
	if got := s.Fields()["model"]; len(got) != multipartFieldLimit || got[0] != 'A' {
		t.Fatalf("model len %d", len(got))
	}
	if got := after.TotalAlloc - before.TotalAlloc; got > 64<<10 {
		t.Errorf("decoding a 3 MiB line allocated %d bytes", got)
	}
}

// "=" then padding then a line end (or the end of the value).
var paddedSoftBreak = regexp.MustCompile(`=[ \t]+(\r?\n|$)`)

// RFC 2045 says trailing whitespace on a line is dropped, so "= \r\n" is a
// soft line break. Go 1.25+ decodes it that way; 1.24, which builds the
// wasm, stops at it. The scanner follows the RFC whatever the toolchain.
func TestMultipartStreamQuotedPrintablePaddedSoftBreak(t *testing.T) {
	body, ct := buildMultipart(t, "b", []mpPart{{"model", "", "fl= \r\nux=\t\r\n-1= "}}, "quoted-printable")
	for chunk := 1; chunk <= len(body); chunk++ {
		if got := streamFields(body, ct, chunk, "model")["model"]; got != "flux-1" {
			t.Fatalf("chunk=%d: model = %q; want flux-1", chunk, got)
		}
	}
}
