package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"math/rand"
	"mime/multipart"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tidwall/gjson"
)

// The parsing cases below are the GPUStack server's own
// (tests/schemas/test_images.py): a request must be metered the same through
// the gateway as through the server's proxy.

func TestParseImageSize(t *testing.T) {
	cases := []struct {
		size   string
		w, h   int64
		wantOK bool
	}{
		{"1024x1024", 1024, 1024, true},
		{"1792X1024", 1792, 1024, true},
		{" 512 x 768 ", 512, 768, true},
		{"512*512", 512, 512, true},
		{"999999x999999", 999999, 999999, true},
		{"auto", 0, 0, false},
		{"", 0, 0, false},
		{"0x1024", 0, 0, false},
		{"1024", 0, 0, false},
		{"-1x5", 0, 0, false},
		{"1024x1024x3", 0, 0, false},
		{"1000000x1", 0, 0, false},
		{"x1024", 0, 0, false},
	}
	for _, c := range cases {
		w, h, ok := parseImageSize(c.size)
		if ok != c.wantOK || w != c.w || h != c.h {
			t.Errorf("parseImageSize(%q) = %d, %d, %v; want %d, %d, %v", c.size, w, h, ok, c.w, c.h, c.wantOK)
		}
	}
}

func TestParseImageRequestJSON(t *testing.T) {
	cases := []struct {
		body string
		want imageRequestParams
	}{
		{`{}`, imageRequestParams{N: 1}},
		{`{"n": 4, "size": "512x512"}`, imageRequestParams{N: 4, Size: "512x512"}},
		{`{"n": "2", "size": "256x256"}`, imageRequestParams{N: 2, Size: "256x256"}},
		{`{"n": "many"}`, imageRequestParams{N: 1}},
		{`{"n": 0}`, imageRequestParams{N: 1}},
		{`{"n": -3}`, imageRequestParams{N: 1}},
		{`{"n": 2.9}`, imageRequestParams{N: 2}},
		{`{"n": null}`, imageRequestParams{N: 1}},
		{`{"n": true}`, imageRequestParams{N: 1}},
		{`{"n": 1e30}`, imageRequestParams{N: math.MaxInt64}},
		{`{"n": -1e30}`, imageRequestParams{N: 1}},
		{`{"n": 0.5}`, imageRequestParams{N: 1}},
		{`{"size": 1024}`, imageRequestParams{N: 1}},
		{`{"n": 2, "stream": true}`, imageRequestParams{N: 2}},
		{`not json`, imageRequestParams{N: 1}},
	}
	for _, c := range cases {
		if got := parseImageRequestJSON([]byte(c.body)); got != c.want {
			t.Errorf("parseImageRequestJSON(%s) = %+v; want %+v", c.body, got, c.want)
		}
	}
}

// An images/edits upload carries the image and mask as file parts, usually
// ahead of the text fields; they must be stepped over.
func TestImageRequestFromMultipart(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	image, _ := w.CreateFormFile("image", "in.png")
	_, _ = image.Write(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 1<<18))
	for _, f := range [][2]string{{"model", "flux"}, {"n", "3"}, {"size", "1024x768"}} {
		fw, _ := w.CreateFormField(f[0])
		fmt.Fprint(fw, f[1])
	}
	w.Close()
	ct := "multipart/form-data; boundary=" + w.Boundary()

	fields := readMultipartFields(buf.Bytes(), ct, multipartFieldLimit, "model", "n", "size")
	if fields["model"] != "flux" {
		t.Errorf("model = %q", fields["model"])
	}
	got := imageRequestFromMultipart(fields)
	want := imageRequestParams{N: 3, Size: "1024x768"}
	if got != want {
		t.Errorf("got %+v; want %+v", got, want)
	}

	if got := imageRequestFromMultipart(nil); got != (imageRequestParams{N: 1}) {
		t.Errorf("no fields: got %+v", got)
	}
}

// The model name is read whatever the client put in the part's
// Content-Disposition, as it always was: some clients send every field with
// a filename.
func TestMultipartModelWithFilename(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, _ := w.CreateFormFile("model", "model.txt")
	fmt.Fprint(fw, "whisper-1")
	w.Close()
	got := extractModelFromMultipart(buf.Bytes(), "multipart/form-data; boundary="+w.Boundary())
	if got != "whisper-1" {
		t.Errorf("model = %q; want whisper-1", got)
	}
}

func TestComputeImageUsage(t *testing.T) {
	ok := func(o imageResponseOutcome) imageResponseOutcome {
		o.Status, o.Completed, o.Scanned = 200, true, true
		return o
	}
	p := imageRequestParams{N: 4, Size: "1024x1024"}
	px := int64(1024 * 1024)
	cases := []struct {
		name       string
		params     imageRequestParams
		outcome    imageResponseOutcome
		wantCount  int64
		wantPixels int64
	}{
		{"json body counts the images returned", p, ok(imageResponseOutcome{SawData: true, Images: 2}), 2, 2 * px},
		{"json body with an empty data array", p, ok(imageResponseOutcome{SawData: true, Images: 0}), 0, 0},
		{"stream meters the finished images", p, ok(imageResponseOutcome{SawData: true, Images: 3}), 3, 3 * px},
		{"stream failing after one image", p, ok(imageResponseOutcome{Failed: true, SawData: true, Images: 1}), 1, px},
		{"stream failing before any image", p, ok(imageResponseOutcome{Failed: true}), 0, 0},
		{"stream failing after progress only", p, ok(imageResponseOutcome{Failed: true, SawData: true}), 0, 0},
		{"clean body without per-image data", p, ok(imageResponseOutcome{}), 4, 4 * px},
		{"stream cut before [DONE]", p, ok(imageResponseOutcome{Unterminated: true}), 0, 0},
		{"stream cut before [DONE] after one image", p, ok(imageResponseOutcome{Unterminated: true, SawData: true, Images: 1}), 1, px},
		{"compressed 2xx body", p, imageResponseOutcome{Status: 200, Completed: true}, 4, 4 * px},
		{"non-2xx", p, imageResponseOutcome{Status: 503, Completed: true, Scanned: true}, 0, 0},
		{"no upstream status", p, imageResponseOutcome{Completed: true}, 0, 0},
		{"abandoned before end of stream", p, imageResponseOutcome{Status: 200, Scanned: true, SawData: true, Images: 1}, 0, 0},
		{"header-only 2xx", p, imageResponseOutcome{Status: 200, Completed: true, EmptyBody: true}, 0, 0},
		{"symbolic size counts images only", imageRequestParams{N: 2, Size: "auto"}, ok(imageResponseOutcome{}), 2, 0},
		{"saturates at the BIGINT range", imageRequestParams{N: math.MaxInt64, Size: "999999x999999"}, ok(imageResponseOutcome{}), math.MaxInt64, math.MaxInt64},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			count, pixels := computeImageUsage(c.params, c.outcome)
			if count != c.wantCount || pixels != c.wantPixels {
				t.Errorf("got (%d, %d); want (%d, %d)", count, pixels, c.wantCount, c.wantPixels)
			}
		})
	}
}

type scanResult struct {
	failed, sawData bool
	images          int64
}

// scan feeds body in chunks of the given size; 0 feeds it whole.
func scan(sse bool, body string, chunk int) scanResult {
	s := newImageResponseScanner(sse)
	b := []byte(body)
	if chunk <= 0 {
		chunk = len(b) + 1
	}
	for len(b) > 0 {
		n := min(chunk, len(b))
		s.Feed(b[:n])
		b = b[n:]
	}
	s.Finish()
	var r scanResult
	r.failed, r.sawData, r.images = s.Outcome()
	return r
}

func imagesBody(n int, b64 string) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"b64_json":%q,"revised_prompt":"a \"quoted\" {not} [json]"}`, b64)
	}
	return fmt.Sprintf(`{"created":1,"data":[%s],"usage":{"total_tokens":0}}`, strings.Join(items, ","))
}

func TestScanJSONImagesResponse(t *testing.T) {
	cases := []struct {
		name string
		body string
		want scanResult
	}{
		{"two images", imagesBody(2, "aGVsbG8="), scanResult{sawData: true, images: 2}},
		{"url images", `{"data":[{"url":"https://x/1.png"},{"url":"https://x/2.png"},{"url":"https://x/3.png"}]}`, scanResult{sawData: true, images: 3}},
		{"empty data", `{"data":[]}`, scanResult{sawData: true}},
		{"null data", `{"created":1,"data":null,"usage":{}}`, scanResult{}},
		{"non-array data", `{"data":{"url":"u"}}`, scanResult{}},
		{"nested arrays inside an element", `{"data":[{"meta":{"tags":[1,[2,3]]},"url":"u"}]}`, scanResult{sawData: true, images: 1}},
		{"error object", `{"error":{"message":"bad","code":400}}`, scanResult{failed: true}},
		{"error string", `{"error":"bad"}`, scanResult{failed: true}},
		// Only a truthy error fails, as the server's payload.get("error").
		{"null error is not a failure", `{"error":null,"data":[{"url":"u"}]}`, scanResult{sawData: true, images: 1}},
		{"null error alone", `{"error":null}`, scanResult{}},
		{"false error", `{"error":false}`, scanResult{}},
		{"empty string error", `{"error":""}`, scanResult{}},
		{"zero error", `{"error":0.0}`, scanResult{}},
		{"empty object error", `{"error":{ }}`, scanResult{}},
		{"empty array error", `{"error":[]}`, scanResult{}},
		{"true error", `{"error":true}`, scanResult{failed: true}},
		{"numeric error", `{"error":503}`, scanResult{failed: true}},
		{"non-empty array error", `{"error":[0]}`, scanResult{failed: true}},
		{"nested empty error", `{"error":{"x":{}}}`, scanResult{failed: true}},
		{"escaped error string", `{"error":"b"}`, scanResult{failed: true}},
		{"nested data key is not the images", `{"usage":{"data":[1,2]}}`, scanResult{}},
		{"no data", `{"created":1}`, scanResult{}},
		{"surrounding whitespace", " \r\n{\"data\":[{\"url\":\"u\"}]}\n ", scanResult{sawData: true, images: 1}},
		// Not one complete JSON object: the server's json.loads raises and
		// it meters nothing, however many images were seen.
		{"cut short", `{"data":[{"url":"u"},{"url":"v"}`, scanResult{failed: true}},
		{"cut inside a string", `{"data":[{"b64_json":"aGVs`, scanResult{failed: true}},
		{"trailing bytes", `{"data":[{"url":"u"}]}x`, scanResult{failed: true}},
		{"two documents", `{"data":[]}{"data":[]}`, scanResult{failed: true}},
		{"top-level array", `[{"url":"u"}]`, scanResult{failed: true}},
		{"empty body", ``, scanResult{failed: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			whole := scan(false, c.body, 0)
			if whole != c.want {
				t.Fatalf("whole body: got %+v; want %+v", whole, c.want)
			}
			// Envoy may split a body anywhere, including inside an escape.
			if byByte := scan(false, c.body, 1); byByte != c.want {
				t.Errorf("byte by byte: got %+v; want %+v", byByte, c.want)
			}
		})
	}
}

func sseEvent(v any) string {
	b, _ := json.Marshal(v)
	return "data: " + string(b) + "\n\n"
}

func imageChunk(index int, finish any) map[string]any {
	return map[string]any{"created": 1, "data": []any{map[string]any{
		"index": index, "progress": 50.0, "b64_json": "aGVsbG8=", "finish_reason": finish,
	}}}
}

func TestScanSSEImagesResponse(t *testing.T) {
	errEvent := sseEvent(map[string]any{"error": map[string]any{"message": "boom", "code": 503}})
	cases := []struct {
		name string
		body string
		want scanResult
	}{
		{
			"finished images are counted once",
			sseEvent(imageChunk(0, nil)) + sseEvent(imageChunk(0, "stop")) + sseEvent(imageChunk(0, "stop")) +
				sseEvent(imageChunk(1, nil)) + sseEvent(imageChunk(1, "stop")) + "data: [DONE]\n\n",
			scanResult{sawData: true, images: 2},
		},
		{"progress only", sseEvent(imageChunk(0, nil)) + sseEvent(imageChunk(1, "")), scanResult{}},
		{"error before any image", errEvent, scanResult{failed: true}},
		{
			"error after one finished image",
			sseEvent(imageChunk(0, "stop")) + sseEvent(imageChunk(1, nil)) + errEvent,
			scanResult{failed: true, sawData: true, images: 1},
		},
		{"usage-only stream", sseEvent(map[string]any{"created": 1, "usage": map[string]any{"total_tokens": 0}}) + "data: [DONE]\n\n", scanResult{}},
		{
			"event, id and comment fields are ignored",
			": keep-alive\n\nevent: image\nid: 7\n" + sseEvent(imageChunk(4, "stop")) + "event: error\ndata: {\"data\":[]}\n\n",
			scanResult{sawData: true, images: 1},
		},
		{
			"CRLF line endings",
			strings.ReplaceAll(sseEvent(imageChunk(0, "stop"))+sseEvent(imageChunk(1, "length")), "\n", "\r\n"),
			scanResult{sawData: true, images: 2},
		},
		{
			"CRLF payload split over data lines",
			"data: {\"data\":[{\"index\":2,\r\ndata: \"finish_reason\":\"stop\"}]}\r\n\r\n" +
				strings.ReplaceAll(sseEvent(imageChunk(5, "stop")), "\n", "\r\n"),
			scanResult{sawData: true, images: 2},
		},
		{
			"CR-only line endings",
			"data: {\"data\":[{\"index\":0,\rdata: \"finish_reason\":\"stop\"}]}\r\r",
			scanResult{sawData: true, images: 1},
		},
		{
			"a payload split over data lines",
			"data: {\"data\":[{\"index\":2,\ndata: \"finish_reason\":\"stop\"}]}\n\n",
			scanResult{sawData: true, images: 1},
		},
		{"missing index defaults to 0", "data: {\"data\":[{\"finish_reason\":\"stop\"}]}\n\n" + sseEvent(imageChunk(0, "stop")), scanResult{sawData: true, images: 1}},
		{"final event without a blank line", strings.TrimSuffix(sseEvent(imageChunk(3, "stop")), "\n\n"), scanResult{sawData: true, images: 1}},
		{"truncated event does not leak into the next", "data: {\"data\":[{\"index\":9,\"finish_reason\":\"st\n\n" + sseEvent(imageChunk(1, nil)), scanResult{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			for _, chunk := range []int{0, 1, 7} {
				if got := scan(true, c.body, chunk); got != c.want {
					t.Errorf("chunk=%d: got %+v; want %+v", chunk, got, c.want)
				}
			}
		})
	}
}

// The scanner sits on bodies of tens of MB. It must hold none of it: no
// allocation per byte, whatever the size of the base64 it walks over.
func TestScannerDoesNotRetainLargeBodies(t *testing.T) {
	b64 := strings.Repeat("QUJDRA==", 4<<20/8) // 4 MiB per image
	body := []byte(imagesBody(3, b64))
	const chunk = 64 << 10

	allocs := testing.AllocsPerRun(3, func() {
		s := newImageResponseScanner(false)
		for b := body; len(b) > 0; {
			n := min(chunk, len(b))
			s.Feed(b[:n])
			b = b[n:]
		}
		s.Finish()
		if _, _, images := s.Outcome(); images != 3 {
			t.Fatalf("images = %d; want 3", images)
		}
	})
	// One allocation for the scanner itself; nothing proportional to the
	// 12 MiB of base64.
	if allocs > 1 {
		t.Errorf("scanning a %d MiB body made %.0f allocations; want at most 1", len(body)>>20, allocs)
	}

	sse := []byte(sseEvent(map[string]any{"data": []any{map[string]any{"index": 0, "finish_reason": "stop", "b64_json": b64}}}))
	allocs = testing.AllocsPerRun(3, func() {
		s := newImageResponseScanner(true)
		for b := sse; len(b) > 0; {
			n := min(chunk, len(b))
			s.Feed(b[:n])
			b = b[n:]
		}
		s.Finish()
	})
	// The scanner and the one-entry set of finished indexes.
	if allocs > 3 {
		t.Errorf("scanning a %d MiB SSE event made %.0f allocations", len(sse)>>20, allocs)
	}
}

// The wire is the contract with the server: image fields are present, 0
// included, on an image endpoint's report and absent from every other one,
// so an older server or a non-image report sees the payload it always did.
func TestImageFieldsOnTheWire(t *testing.T) {
	zero := int64(0)
	withImages, _ := json.Marshal(ModelUsageMetrics{Model: "m", ImageCount: &zero, ImagePixelCount: &zero})
	if !gjson.GetBytes(withImages, "image_count").Exists() || gjson.GetBytes(withImages, "image_pixel_count").Int() != 0 {
		t.Errorf("image report must carry both fields: %s", withImages)
	}
	plain, _ := json.Marshal(ModelUsageMetrics{Model: "m"})
	if strings.Contains(string(plain), "image_") {
		t.Errorf("non-image report must not carry image fields: %s", plain)
	}
}

func benchmarkScan(b *testing.B, sse bool, body []byte) {
	b.SetBytes(int64(len(body)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := newImageResponseScanner(sse)
		for c := body; len(c) > 0; {
			n := min(64<<10, len(c))
			s.Feed(c[:n])
			c = c[n:]
		}
		s.Finish()
	}
}

// A 20 MiB b64_json response, the size the image path has to handle.
func BenchmarkScan20MiBJSON(b *testing.B) {
	benchmarkScan(b, false, []byte(imagesBody(1, strings.Repeat("QUJDRA==", 20<<20/8))))
}

func BenchmarkScan20MiBSSE(b *testing.B) {
	event := sseEvent(map[string]any{"data": []any{map[string]any{
		"index": 0, "finish_reason": "stop", "b64_json": strings.Repeat("QUJDRA==", 20<<20/8),
	}}})
	benchmarkScan(b, true, []byte(event))
}

// The IndexByte fast path must not change what the scanner sees. Compare it
// with the plain byte loop on bodies built from the awkward parts: long
// strings with escaped quotes and backslashes past imageScalarCap, braces
// inside strings, error keys, CRLF, all split at random chunk sizes.
func TestScannerFastPathMatchesByteLoop(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	long := func() string {
		parts := []string{strings.Repeat("A", 40+rng.Intn(200)), `\"`, `\\`, "{[", `\u0041`, "]}", ",", `\/`}
		var b strings.Builder
		for i := 0; i < 1+rng.Intn(6); i++ {
			b.WriteString(parts[rng.Intn(len(parts))])
		}
		return b.String()
	}
	element := func(i int) string {
		finish := []string{`"stop"`, `null`, `""`, `"` + long() + `"`}[rng.Intn(4)]
		return fmt.Sprintf(`{"b64_json":"%s","index":%d,"note":"%s","finish_reason":%s}`, long(), i, long(), finish)
	}
	body := func() string {
		var items []string
		for i := 0; i < rng.Intn(4); i++ {
			items = append(items, element(rng.Intn(3)))
		}
		doc := fmt.Sprintf(`{"x":"%s","data":[%s]}`, long(), strings.Join(items, ","))
		if rng.Intn(4) == 0 {
			doc = fmt.Sprintf(`{"error":{"message":"%s"},"data":[%s]}`, long(), strings.Join(items, ","))
		}
		return doc
	}
	bytewise := func(sse bool, in []byte) scanResult {
		s := newImageResponseScanner(sse)
		for _, c := range in {
			if sse {
				s.sseByte(c)
			} else {
				s.jsonByte(c)
			}
		}
		s.Finish()
		var r scanResult
		r.failed, r.sawData, r.images = s.Outcome()
		return r
	}
	for i := 0; i < 2000; i++ {
		sse := i%2 == 1
		in := body()
		if sse {
			var ev strings.Builder
			for j := 0; j < 1+rng.Intn(3); j++ {
				ev.WriteString("data: " + body() + "\n\n")
			}
			in = ev.String()
			if rng.Intn(2) == 0 {
				in = strings.ReplaceAll(in, "\n", "\r\n")
			}
		}
		want := bytewise(sse, []byte(in))
		if got := scan(sse, in, 1+rng.Intn(64)); got != want {
			t.Fatalf("sse=%v: fast path %+v, byte loop %+v\nbody: %s", sse, got, want, in)
		}
	}
}

// A long string full of `\/` escapes, which JSON-encoded base64 can hold,
// must not make the fast path rescan to the closing quote at every escape.
func TestScannerEscapedSlashesStayLinear(t *testing.T) {
	b64 := strings.Repeat(`QUJD\/`, 1<<20/6) // one 1 MiB chunk
	for _, sse := range []bool{false, true} {
		body := `{"data":[{"index":0,"b64_json":"` + b64 + `","finish_reason":"stop"}]}`
		if sse {
			body = "data: " + body + "\n\n"
		}
		start := time.Now()
		r := scan(sse, body, 0)
		// Linear is about a millisecond; the quadratic rescan was minutes.
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("sse=%v: scanning took %v", sse, d)
		}
		if r.images != 1 {
			t.Errorf("sse=%v: images = %d; want 1", sse, r.images)
		}
	}
}

// json.loads decodes escapes in keys, so the scanner must too.
func TestScannerDecodesEscapedKeys(t *testing.T) {
	cases := []struct {
		name string
		sse  bool
		body string
		want scanResult
	}{
		{"escaped data key", false, `{"\u0064ata":[{},{}]}`, scanResult{sawData: true, images: 2}},
		{"escaped error key", false, `{"\u0065rror":{"message":"x"}}`, scanResult{failed: true}},
		{"escaped index keeps images apart", true,
			sseEvent(map[string]any{"x": 1}) +
				"data: {\"data\":[{\"\\u0069ndex\":0,\"finish_reason\":\"stop\"}]}\n\n" +
				"data: {\"data\":[{\"\\u0069ndex\":1,\"finish\\u005freason\":\"stop\"}]}\n\n",
			scanResult{sawData: true, images: 2}},
		{"other escapes in keys", false, `{"d\/ata":[{}],"\"data\"":[{}]}`, scanResult{}},
		{"escaped newline is not the letter n", true,
			`data: {"data":[{"index":0,"fi\nish_reason":"stop"}]}` + "\n\n", scanResult{}},
	}
	for _, c := range cases {
		for _, chunk := range []int{0, 1, 3} {
			if got := scan(c.sse, c.body, chunk); got != c.want {
				t.Errorf("%s (chunk %d): got %+v; want %+v", c.name, chunk, got, c.want)
			}
		}
	}
}

// The server drops an SSE event that json.loads rejects, so an event counts
// only once its payload closes as one JSON object.
func TestScannerIgnoresIncompleteEvents(t *testing.T) {
	finished := `{"data":[{"index":1,"finish_reason":"stop"}]}`
	cases := []struct {
		name string
		body string
		want scanResult
	}{
		{"body ends inside the event", "data: " + finished[:len(finished)-1], scanResult{}},
		{"truncated event then a clean one", "data: " + finished[:len(finished)-1] + "\n\n" +
			`data: {"data":[{"index":0,"finish_reason":"stop"}]}` + "\n\n", scanResult{sawData: true, images: 1}},
		{"trailing junk after the object", "data: " + finished + " x\n\n", scanResult{}},
		{"truncated error event", "data: " + finished + "\n\ndata: {\"error\":{\"code\":5\n\n",
			scanResult{sawData: true, images: 1}},
		{"complete event", "data: " + finished + "\n\n", scanResult{sawData: true, images: 1}},
	}
	for _, c := range cases {
		for _, chunk := range []int{0, 1, 7} {
			if got := scan(true, c.body, chunk); got != c.want {
				t.Errorf("%s (chunk %d): got %+v; want %+v", c.name, chunk, got, c.want)
			}
		}
	}
}

// A usage event ends a stream as [DONE] does, but only a non-empty one:
// the server's is_usage_chunk tests `if chunk.usage`, which is falsy for
// an empty dict, so `"usage": {}` must leave the stream unterminated.
func TestScannerUsageEventTerminates(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{"usage with a key", "data: {\"usage\":{\"total_tokens\":0}}\n\n", true},
		{"empty usage", "data: {\"created\":1,\"object\":\"list\",\"usage\":{}}\n\n", false},
		{"usage null", "data: {\"usage\":null}\n\n", false},
		{"truncated usage event", "data: {\"usage\":{\"total_tokens\"\n\n", false},
		{"usage key under another object", "data: {\"meta\":{\"usage\":{}}}\n\n", false},
	}
	for _, c := range cases {
		for _, chunk := range []int{0, 1, 7} {
			s := newImageResponseScanner(true)
			b := []byte(c.body)
			n := chunk
			if n <= 0 {
				n = len(b) + 1
			}
			for len(b) > 0 {
				k := min(n, len(b))
				s.Feed(b[:k])
				b = b[k:]
			}
			s.Finish()
			if got := s.Terminated(); got != c.want {
				t.Errorf("%s (chunk %d): Terminated = %v; want %v", c.name, chunk, got, c.want)
			}
		}
	}
}

// A repeated form field: model keeps its first value (routing reads it),
// n and size their last, as the server's FormData.get() does.
func TestMultipartRepeatedFields(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	for _, f := range [][2]string{
		{"model", "flux"}, {"size", "auto"}, {"n", "1"},
		{"model", "other"}, {"size", "1024x1024"}, {"n", "3"},
	} {
		fw, _ := w.CreateFormField(f[0])
		fmt.Fprint(fw, f[1])
	}
	w.Close()
	fields := readMultipartFields(buf.Bytes(), "multipart/form-data; boundary="+w.Boundary(),
		multipartFieldLimit, "model", "n", "size")
	if fields["model"] != "flux" {
		t.Errorf("model = %q; want flux", fields["model"])
	}
	got := imageRequestFromMultipart(fields)
	if want := (imageRequestParams{N: 3, Size: "1024x1024"}); got != want {
		t.Errorf("got %+v; want %+v", got, want)
	}
}

func BenchmarkScanEscapedSlashes(b *testing.B) {
	body := []byte(`{"data":[{"index":0,"b64_json":"` + strings.Repeat(`QUJD\/`, 4<<20/6) + `","finish_reason":"stop"}]}`)
	b.SetBytes(int64(len(body)))
	for i := 0; i < b.N; i++ {
		s := newImageResponseScanner(false)
		for c := body; len(c) > 0; {
			n := min(64<<10, len(c))
			s.Feed(c[:n])
			c = c[n:]
		}
	}
}

type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += n
	return n, err
}

// A model-only read (TTS, STT) stops at the model field instead of walking
// the upload behind it; a read for n / size, which keep their last value,
// goes to the end.
func TestMultipartModelOnlyStopsEarly(t *testing.T) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fw, _ := w.CreateFormField("model")
	fmt.Fprint(fw, "whisper-1")
	f, _ := w.CreateFormFile("file", "a.wav")
	_, _ = f.Write(bytes.Repeat([]byte("RIFF"), 1<<18))
	w.Close()
	body := buf.Bytes()

	r := &countingReader{r: bytes.NewReader(body)}
	if got := readMultipartFrom(r, w.Boundary(), multipartFieldLimit, "model")["model"]; got != "whisper-1" {
		t.Errorf("model = %q", got)
	}
	if r.n > len(body)/4 {
		t.Errorf("model-only read consumed %d of %d bytes", r.n, len(body))
	}
	r = &countingReader{r: bytes.NewReader(body)}
	readMultipartFrom(r, w.Boundary(), multipartFieldLimit, "model", "n", "size")
	if r.n != len(body) {
		t.Errorf("image read consumed %d of %d bytes; want all", r.n, len(body))
	}
}

// A numeric error longer than imageScalarCap is judged by its value, as
// json.loads reads it: zero (or a float that underflows) is falsy.
func TestLongNumericErrorTruthiness(t *testing.T) {
	zeros := strings.Repeat("0", 40)
	cases := []struct {
		num    string
		failed bool
	}{
		{"0." + zeros, false},
		{"-0." + zeros, false},
		{"0." + zeros + "e+50", false},
		{"0." + zeros + "1", true},
		{"1" + zeros, true},
		{"0." + zeros + "1e-300", false}, // underflows to 0.0
		{"0." + zeros + "1e-200", true},
		{"0." + zeros + "1e999", true}, // inf
		{"1" + zeros + "e-360", true}, // 1e-320, a subnormal
		{"1" + zeros + "e-400", false},
	}
	for _, c := range cases {
		body := `{"error":` + c.num + `,"data":[]}`
		want := scanResult{failed: c.failed, sawData: true}
		for _, chunk := range []int{0, 1, 7} {
			if got := scan(false, body, chunk); got != want {
				t.Fatalf("%s chunk=%d: got %+v; want %+v", c.num, chunk, got, want)
			}
		}
	}

	// Random long numbers against ParseFloat on the whole text, which
	// rounds as Python's float() does.
	rng := rand.New(rand.NewSource(7))
	digits := func(n int, zeroBias int) string {
		var b strings.Builder
		for i := 0; i < n; i++ {
			if rng.Intn(zeroBias+1) > 0 {
				b.WriteByte('0')
			} else {
				b.WriteByte(byte('1' + rng.Intn(9)))
			}
		}
		return b.String()
	}
	for i := 0; i < 20000; i++ {
		var num strings.Builder
		if rng.Intn(2) == 0 {
			num.WriteByte('-')
		}
		if rng.Intn(3) == 0 {
			num.WriteString(string(byte('1'+rng.Intn(9))) + digits(rng.Intn(60), rng.Intn(20)))
		} else {
			num.WriteByte('0')
		}
		if rng.Intn(4) > 0 {
			num.WriteString("." + digits(1+rng.Intn(80), rng.Intn(80)))
		}
		if rng.Intn(2) == 0 {
			num.WriteString([]string{"e", "E", "e+", "e-", "E-"}[rng.Intn(5)])
			num.WriteString(strconv.Itoa([]int{rng.Intn(10), 250 + rng.Intn(150), rng.Intn(1000)}[rng.Intn(3)]))
		}
		f, _ := strconv.ParseFloat(num.String(), 64)
		body := `{"error":` + num.String() + `}`
		if got := scan(false, body, 1+rng.Intn(9)); got.failed != (f != 0) {
			t.Fatalf("%s: failed=%v; float %v", num.String(), got.failed, f)
		}
	}
}
