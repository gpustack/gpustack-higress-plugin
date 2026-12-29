package main

import (
	"bytes"
	"io"
	"math"
	"math/bits"
	"mime"
	"mime/multipart"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Image metering: media_count / media_pixels on the usage report.
//
// The semantics match the GPUStack server's own inference proxy
// (gpustack/api/middlewares.py, gpustack/schemas/images.py), so a request is
// metered the same whichever way it reached the model:
//
//   - media_count is the number of images the upstream delivered: len(data)
//     for a JSON body; for an SSE stream, the distinct indexes that reached
//     a finish_reason plus the images of final frames that carry none (all
//     of `data[]` in a vLLM-Omni `"type": "image"` frame, one per OpenAI
//     `image_*.completed` event). The requested n is used only for a clean
//     2xx response whose body carried no per-image information, or could
//     not be read.
//   - A response whose top-level `error` is truthy is metered only for the
//     images it finished; with none finished it meters nothing. `"error":
//     null` (or false, "", 0, {}, []) is not a failure, as the server's
//     `payload.get("error")`. A non-2xx response, a header-only response, a
//     stream the client abandoned and an upstream reset meter nothing.
//   - media_pixels is media_count * width * height. An explicit
//     `width` / `height` overrides that side of `size` (SGLang renders
//     them); 0 when no concrete width and height are known.
//
// Memory: b64_json responses and multipart uploads run to tens of MB, so
// nothing here buffers an image. The request parameters are read from the
// request body the plugin already holds for the model name; the image and
// mask parts of an upload are skipped unread. The response is observed chunk
// by chunk by imageResponseScanner, whose state is a few fixed-size arrays
// and a set of finished indexes: no base64, URL or other string value is
// retained beyond imageScalarCap bytes.

const (
	// imageScalarCap bounds every captured token (a key, an index, a
	// finish_reason, a multipart text field). Every value read is far
	// shorter; a longer token simply fails to match.
	imageScalarCap = 32
	// imageMaxTrackedIndexes bounds the set of finished image indexes, far
	// above any n a backend accepts. Past it, finishes are still counted
	// but no longer de-duplicated.
	imageMaxTrackedIndexes = 4096
	// imageMaxDepth bounds the container stack. The paths read are at depth
	// <= 3; deeper nesting is tracked by count only.
	imageMaxDepth = 64
)

// imageRequestParams holds the billing-relevant parameters of an
// images/generations or images/edits request.
type imageRequestParams struct {
	N    int64
	Size string
	// Width / Height are explicit `width` / `height`; 0 when absent or
	// unusable.
	Width, Height int64
}

// imageRequestFields are the request fields image metering reads.
var imageRequestFields = []string{"n", "size", "width", "height"}

// parseImageDimension matches the server's _positive_int: an integer (a
// JSON number, truncated, or a numeric string) above 0, else 0. Booleans and
// anything else are 0.
func parseImageDimension(raw gjson.Result) int64 {
	switch raw.Type {
	case gjson.Number:
		f := raw.Float()
		if math.IsNaN(f) || f < 1 || f >= math.MaxInt64 {
			return 0
		}
		return int64(f)
	case gjson.String:
		v, err := strconv.ParseInt(strings.TrimSpace(raw.String()), 10, 64)
		if err != nil || v < 1 {
			return 0
		}
		return v
	}
	return 0
}

// dimensions returns the rendered width and height: `width` / `height` win
// over the matching side of `size`.
func (p imageRequestParams) dimensions() (width, height int64, ok bool) {
	width, height, _ = parseImageSize(p.Size)
	if p.Width > 0 {
		width = p.Width
	}
	if p.Height > 0 {
		height = p.Height
	}
	return width, height, width > 0 && height > 0
}

// parseImageN matches the server's `max(int(params.get("n") or 1), 1)`: a
// missing, false, zero, negative or unparseable n is the OpenAI default of
// 1, and a fractional n is truncated.
func parseImageN(raw gjson.Result) int64 {
	var n int64
	switch raw.Type {
	case gjson.Number:
		f := raw.Float()
		switch {
		case math.IsNaN(f) || f < 1:
			// Also keeps out-of-range negatives away from int64(f).
			return 1
		case f >= math.MaxInt64:
			n = math.MaxInt64
		default:
			n = int64(f)
		}
	case gjson.String:
		v, err := strconv.ParseInt(strings.TrimSpace(raw.String()), 10, 64)
		if err != nil {
			return 1
		}
		n = v
	default:
		return 1
	}
	if n < 1 {
		return 1
	}
	return n
}

// parseImageRequestJSON reads the image parameters from a JSON request body.
func parseImageRequestJSON(body []byte) imageRequestParams {
	res := gjson.GetManyBytes(body, imageRequestFields...)
	p := imageRequestParams{
		N:      parseImageN(res[0]),
		Width:  parseImageDimension(res[2]),
		Height: parseImageDimension(res[3]),
	}
	if res[1].Type == gjson.String {
		p.Size = res[1].String()
	}
	return p
}

// multipartKeepsFirst reports whether a repeated multipart field keeps its
// first value. `model` does, as routing reads it; the image params keep the
// last, as the server's FormData.get() does.
func multipartKeepsFirst(name string) bool {
	return name == "model"
}

// readMultipartFields returns the values of the named fields of a multipart
// body (see multipartKeepsFirst for repeats), capped at limit bytes. Every
// other part (an uploaded image or mask) is skipped without being read:
// NextPart discards an unread part through a fixed-size buffer, so it is
// never copied.
func readMultipartFields(body []byte, contentType string, limit int64, names ...string) map[string]string {
	fields, _ := readMultipartFieldsWithTruncation(body, contentType, limit, names...)
	return fields
}

// readMultipartFieldsWithTruncation behaves like readMultipartFields and also
// reports which captured fields exceeded limit bytes and were clipped.
func readMultipartFieldsWithTruncation(body []byte, contentType string, limit int64, names ...string) (map[string]string, map[string]bool) {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return nil, nil
	}
	boundary, ok := params["boundary"]
	if !ok {
		return nil, nil
	}
	return readMultipartFromWithTruncation(bytes.NewReader(body), boundary, limit, names...)
}

func readMultipartFrom(r io.Reader, boundary string, limit int64, names ...string) map[string]string {
	fields, _ := readMultipartFromWithTruncation(r, boundary, limit, names...)
	return fields
}

func readMultipartFromWithTruncation(r io.Reader, boundary string, limit int64, names ...string) (map[string]string, map[string]bool) {
	want := make(map[string]bool, len(names))
	// A last-value field can still change after every field has been
	// seen, so the parts after it have to be walked too. A keep-first
	// read (model only, i.e. a non-image multipart request) stops at the
	// last field instead of draining the upload behind it.
	keepScanning := false
	for _, name := range names {
		want[name] = true
		keepScanning = keepScanning || !multipartKeepsFirst(name)
	}
	fields := make(map[string]string, len(names))
	var truncated map[string]bool
	mr := multipart.NewReader(r, boundary)
	for {
		part, err := mr.NextPart()
		if err != nil {
			break
		}
		name := part.FormName()
		if !want[name] {
			continue
		}
		if _, seen := fields[name]; seen && multipartKeepsFirst(name) {
			continue
		}
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(io.LimitReader(part, limit+1))
		if int64(buf.Len()) > limit {
			buf.Truncate(int(limit))
			if truncated == nil {
				truncated = make(map[string]bool)
			}
			truncated[name] = true
		} else if truncated != nil {
			delete(truncated, name)
		}
		fields[name] = strings.TrimSpace(buf.String())
		if !keepScanning && len(fields) == len(want) {
			break
		}
	}
	return fields, truncated
}

// imageRequestFromMultipart builds the parameters of a multipart
// images/edits request from its text fields.
func imageRequestFromMultipart(fields map[string]string) imageRequestParams {
	p := imageRequestParams{N: 1}
	if v, ok := fields["n"]; ok {
		p.N = parseImageN(gjson.Result{Type: gjson.String, Str: v})
	}
	p.Size = fields["size"]
	for name, dim := range map[string]*int64{"width": &p.Width, "height": &p.Height} {
		if v, ok := fields[name]; ok {
			*dim = parseImageDimension(gjson.Result{Type: gjson.String, Str: v})
		}
	}
	return p
}

// parseImageSize matches the server's
// `^\s*(\d{1,6})\s*[xX*]\s*(\d{1,6})\s*$`. ok is false for a symbolic
// (`auto`), absent or non-positive size.
func parseImageSize(size string) (width, height int64, ok bool) {
	s := strings.TrimSpace(size)
	sep := strings.IndexAny(s, "xX*")
	if sep < 0 {
		return 0, 0, false
	}
	w, okW := parseSizeDimension(strings.TrimSpace(s[:sep]))
	h, okH := parseSizeDimension(strings.TrimSpace(s[sep+1:]))
	if !okW || !okH || w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

func parseSizeDimension(s string) (int64, bool) {
	if len(s) == 0 || len(s) > 6 {
		return 0, false
	}
	var v int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		v = v*10 + int64(s[i]-'0')
	}
	return v, true
}

// saturatingMul multiplies two non-negative quantities, saturating at the
// int64 range the server's BIGINT columns hold.
func saturatingMul(a, b int64) int64 {
	if a <= 0 || b <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi != 0 || lo > math.MaxInt64 {
		return math.MaxInt64
	}
	return int64(lo)
}

// imageResponseOutcome is what an image response told us, independent of
// its framing.
type imageResponseOutcome struct {
	// Status is the upstream HTTP status; 0 when none was captured.
	Status int
	// Completed is true when the response reached end-of-stream.
	Completed bool
	// EmptyBody is true for a header-only response.
	EmptyBody bool
	// Scanned is true when the body was observed. It is false for a body
	// the upstream compressed anyway, which the plugin does not decode.
	Scanned bool
	// Failed is true when the body carried a truthy top-level `error`.
	Failed bool
	// SawData is true when a JSON body carried a top-level `data`, or a
	// stream finished at least one image.
	SawData bool
	// Images is len(data) for a JSON body; for an SSE stream, the distinct
	// indexes that reached a finish_reason plus the images of final frames.
	Images int64
	// Unterminated is true for an SSE stream that ended without [DONE] or a
	// usage event.
	Unterminated bool
}

// computeImageUsage turns a request and the outcome of its response into
// the reported (media_count, media_pixels).
func computeImageUsage(p imageRequestParams, o imageResponseOutcome) (count, pixels int64) {
	if o.Status < 200 || o.Status >= 300 || !o.Completed || o.EmptyBody {
		return 0, 0
	}
	switch {
	case !o.Scanned:
		count = p.N
	case o.SawData:
		count = o.Images
	case o.Failed, o.Unterminated:
		// Failed, or cut off before [DONE]: n was never delivered.
		count = 0
	default:
		// A clean response without per-image information, e.g. a stream
		// carrying only a usage event.
		count = p.N
	}
	if count <= 0 {
		return 0, 0
	}
	if w, h, ok := p.dimensions(); ok {
		pixels = saturatingMul(saturatingMul(count, w), h)
	}
	return count, pixels
}

// imageResponseScanner extracts the metering facts of an images response as
// it streams past, in constant memory. It is a minimal JSON tokenizer that
// tracks container nesting and the current key of the top-level object and
// of each `data[]` element, and captures only the short scalar values of
// `data[].index` and `data[].finish_reason`. String contents are skipped
// byte by byte and kept only up to imageScalarCap.
//
// In SSE mode the payload of `data:` lines is fed to the tokenizer, one JSON
// document per event; every other field (event:, id:, comments) is ignored.
// It never rejects input: malformed JSON yields whatever it could match, and
// the response itself is forwarded untouched by the caller.
type imageResponseScanner struct {
	sse bool

	failed   bool
	sawData  bool
	elements int64 // data[] elements of a JSON body
	finished map[int64]struct{}
	overflow int64 // finishes past imageMaxTrackedIndexes
	// delivered counts images of final frames that carry no finish_reason
	// (see endSSEEvent).
	delivered int64
	// errPending is the kind of a top-level `error` value still being read,
	// whose truthiness is not known yet; errDepth is the depth of its
	// container.
	errPending int
	errDepth   int

	// SSE line framing.
	lineStart  bool
	afterCR    bool    // the last byte was a "\r": a "\n" now completes it
	field      [5]byte // enough to recognise "data:"
	fieldLen   int
	inDataLine bool
	skipLine   bool
	skipSpace  bool
	dataLines  int
	head       [6]byte // start of the event payload, to spot [DONE]
	headLen    int
	done       bool
	sawUsage   bool
	// Facts of the SSE event being read, committed by endSSEEvent only if
	// its payload was one complete JSON object.
	doc        int
	evFailed   bool
	evUsage    bool
	evFinished []int64
	// evType is the event's top-level `type` (cut at imageScalarCap) and
	// evObjects the objects in its `data[]`: a final image frame is told
	// apart only once the whole event is read, as `type` may follow `data`.
	evType    [imageScalarCap]byte
	evTypeLen int
	evObjects int64

	// JSON tokenizer.
	stack     [imageMaxDepth]byte // '{' or '['
	expectKey [imageMaxDepth]bool
	depth     int
	inString  bool
	escape    bool
	uLeft     int // hex digits still due in a \uXXXX escape
	uVal      rune
	inScalar  bool
	tok       [imageScalarCap]byte
	tokLen    int
	tokOver   bool
	tokIsKey  bool
	// num is the value of a numeric `error`, kept as it is read: the token
	// itself is cut at imageScalarCap, and a long number can still be zero.
	num        errNumber
	topKey     [imageScalarCap]byte
	topKeyLen  int
	inDataArr  bool // the top-level `data` array is open
	elemKey    [imageScalarCap]byte
	elemKeyLen int
	elemIndex  int64
	elemDone   bool
}

func newImageResponseScanner(sse bool) *imageResponseScanner {
	return &imageResponseScanner{sse: sse, lineStart: true}
}

// Feed observes one chunk of the response body.
func (s *imageResponseScanner) Feed(chunk []byte) {
	stops := newStopFinder(chunk, s.sse)
	for i := 0; i < len(chunk); {
		if n := s.skippable(&stops, i); n > 0 {
			i += n
			continue
		}
		if s.sse {
			s.sseByte(chunk[i])
		} else {
			s.jsonByte(chunk[i])
		}
		i++
	}
}

// skippable returns how many bytes from chunk[i] are string content past
// imageScalarCap, which the byte loop would only discard. Skipping them with
// IndexByte keeps a 20 MB base64 string off the per-byte state machine.
func (s *imageResponseScanner) skippable(stops *stopFinder, i int) int {
	if !s.inString || s.escape || s.uLeft > 0 || !s.tokOver || (s.sse && !s.inDataLine) {
		return 0
	}
	return stops.next(i) - i
}

// stopFinder finds the next byte the string fast path must stop at: a quote,
// a backslash, or in SSE a line ending. Each kind's next position is cached
// and only searched again once passed, so a chunk is scanned at most once per
// kind however many escapes (`\/` in base64) a string holds.
type stopFinder struct {
	chunk []byte
	stop  [4]byte
	n     int
	at    [4]int
}

func newStopFinder(chunk []byte, sse bool) stopFinder {
	f := stopFinder{chunk: chunk, stop: [4]byte{'"', '\\', '\n', '\r'}, n: 2, at: [4]int{-1, -1, -1, -1}}
	if sse {
		// A line ending ends the data line, string or not.
		f.n = 4
	}
	return f
}

func (f *stopFinder) next(i int) int {
	end := len(f.chunk)
	for k, c := range f.stop[:f.n] {
		if f.at[k] < i {
			f.at[k] = len(f.chunk)
			if j := bytes.IndexByte(f.chunk[i:], c); j >= 0 {
				f.at[k] = i + j
			}
		}
		end = min(end, f.at[k])
	}
	return end
}

// Finish closes a trailing event or value the body ended on.
func (s *imageResponseScanner) Finish() {
	if s.sse {
		s.endSSEEvent()
		return
	}
	s.endScalar()
}

// Outcome reports what the observed body carried.
func (s *imageResponseScanner) Outcome() (failed, sawData bool, images int64) {
	if s.sse {
		// A stream "has data" only once an image finishes, so a clean
		// progress-only stream falls back to n, as on the server.
		images = int64(len(s.finished)) + s.overflow + s.delivered
		return s.failed, images > 0, images
	}
	if s.doc != docClosed {
		// Not one complete JSON object (cut short, not an object, or
		// trailing bytes): the server's json.loads raises and it meters
		// nothing, so neither are the elements seen before the cut.
		return true, false, 0
	}
	return s.failed, s.sawData, s.elements
}

// Terminated reports whether a stream saw [DONE] or a usage event; a JSON
// body always has.
func (s *imageResponseScanner) Terminated() bool {
	return !s.sse || s.done || s.sawUsage
}

func (s *imageResponseScanner) sseByte(c byte) {
	if c == '\n' && s.afterCR {
		// "\r\n" is one line ending, not a line and a blank line.
		s.afterCR = false
		return
	}
	s.afterCR = c == '\r'
	if c == '\n' || c == '\r' {
		if s.lineStart && s.fieldLen == 0 {
			// A blank line ends the event.
			s.endSSEEvent()
		}
		s.lineStart = true
		s.fieldLen = 0
		s.inDataLine = false
		s.skipLine = false
		return
	}
	switch {
	case s.inDataLine:
		if s.skipSpace {
			s.skipSpace = false
			if c == ' ' {
				return
			}
		}
		if s.dataLines == 1 && s.headLen < len(s.head) {
			s.head[s.headLen] = c
			s.headLen++
		}
		s.jsonByte(c)
	case s.skipLine:
	default:
		s.lineStart = false
		s.field[s.fieldLen] = c
		s.fieldLen++
		if c != ':' && s.fieldLen < len(s.field) {
			return
		}
		if string(s.field[:s.fieldLen]) != "data:" {
			s.skipLine = true
			return
		}
		if s.dataLines > 0 {
			// The data lines of one event are joined by "\n".
			s.jsonByte('\n')
		}
		s.dataLines++
		s.inDataLine = true
		s.skipSpace = true
	}
}

const (
	docNone = iota
	docOpen
	docClosed
	docBad
)

func (s *imageResponseScanner) endSSEEvent() {
	if s.dataLines == 1 && string(s.head[:s.headLen]) == "[DONE]" {
		s.done = true
	}
	s.headLen = 0
	s.endScalar()
	if s.doc == docClosed {
		s.failed = s.failed || s.evFailed
		s.sawUsage = s.sawUsage || s.evUsage
		// A final frame counts its images and nothing else, as the
		// server's terminal_image_count does.
		if n := s.finalFrameImages(); n > 0 {
			s.delivered += n
		} else {
			for _, index := range s.evFinished {
				s.markFinished(index)
			}
		}
	}
	s.doc = docNone
	s.evFailed, s.evUsage = false, false
	s.evFinished = s.evFinished[:0]
	s.evTypeLen, s.evObjects = 0, 0
	s.errPending = errNone
	s.uLeft = 0
	s.depth = 0
	s.inString = false
	s.escape = false
	s.topKeyLen = 0
	s.inDataArr = false
	s.elemKeyLen = 0
	s.dataLines = 0
}

func (s *imageResponseScanner) jsonByte(c byte) {
	if s.inString {
		switch {
		case s.uLeft > 0:
			s.uVal = s.uVal<<4 | rune(hexVal(c))
			if s.uLeft--; s.uLeft == 0 {
				var buf [utf8.UTFMax]byte
				for _, b := range buf[:utf8.EncodeRune(buf[:], s.uVal)] {
					s.tokByte(b)
				}
			}
		case s.escape:
			s.escape = false
			if c == 'u' {
				s.uLeft, s.uVal = 4, 0
			} else {
				s.tokByte(unescape(c))
			}
		case c == '\\':
			s.escape = true
		case c == '"':
			s.inString = false
			s.endString()
		default:
			s.tokByte(c)
		}
		return
	}
	if s.inScalar {
		if isScalarByte(c) {
			s.tokByte(c)
			if s.errPending == errScalar {
				s.num.add(c)
			}
			return
		}
		s.endScalar()
	}
	if s.errPending == errContainer && c != ' ' && c != '\t' && c != '\n' && c != '\r' {
		// The first byte inside the error's container: anything but its
		// closing bracket makes it non-empty.
		s.errPending = errNone
		if !((c == '}' || c == ']') && s.depth == s.errDepth) {
			s.setFailed()
		}
	}
	if s.depth == 0 {
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
		case s.doc == docNone && c == '{':
			s.doc = docOpen
		default:
			s.doc = docBad
		}
	}
	switch c {
	case ' ', '\t', '\n', '\r':
	case '{', '[':
		s.valueStart(c)
		if s.depth < imageMaxDepth {
			s.stack[s.depth] = c
			s.expectKey[s.depth] = c == '{'
		}
		s.depth++
	case '}', ']':
		if s.depth == 0 {
			return
		}
		if c == '}' && s.inElement() && s.elemDone {
			s.finish(s.elemIndex)
		}
		s.depth--
		if s.depth == 0 && s.doc == docOpen {
			s.doc = docClosed
		}
		if s.depth == 1 {
			s.inDataArr = false
		}
	case ':':
		if s.depth > 0 && s.depth <= imageMaxDepth {
			s.expectKey[s.depth-1] = false
		}
	case ',':
		if s.top() == '{' {
			s.expectKey[s.depth-1] = true
		}
	case '"':
		s.inString = true
		s.resetTok()
		s.tokIsKey = s.top() == '{' && s.expectKey[s.depth-1]
		if !s.tokIsKey {
			s.valueStart(c)
		}
	default:
		s.valueStart(c)
		s.inScalar = true
		s.resetTok()
		s.tokIsKey = false
		s.tokByte(c)
		if s.errPending == errScalar {
			s.num = errNumber{}
			s.num.add(c)
		}
	}
}

// unescape maps the byte after a backslash to what it stands for.
func unescape(c byte) byte {
	switch c {
	case 'b':
		return '\b'
	case 'f':
		return '\f'
	case 'n':
		return '\n'
	case 'r':
		return '\r'
	case 't':
		return '\t'
	}
	return c // '"', '\\', '/'
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10
	}
	return 0
}

func isScalarByte(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') ||
		c == '-' || c == '+' || c == '.'
}

func (s *imageResponseScanner) top() byte {
	if s.depth == 0 || s.depth > imageMaxDepth {
		return 0
	}
	return s.stack[s.depth-1]
}

func (s *imageResponseScanner) inElement() bool {
	return s.depth == 3 && s.inDataArr && s.top() == '{'
}

func (s *imageResponseScanner) resetTok() {
	s.tokLen = 0
	s.tokOver = false
}

func (s *imageResponseScanner) tokByte(c byte) {
	if s.tokLen < len(s.tok) {
		s.tok[s.tokLen] = c
		s.tokLen++
		return
	}
	s.tokOver = true
}

// valueStart is called as a value begins, before a container is pushed for
// it.
func (s *imageResponseScanner) valueStart(c byte) {
	switch {
	case s.depth == 1 && s.top() == '{':
		switch string(s.topKey[:s.topKeyLen]) {
		case "error":
			// Truthiness is known once the value is read.
			switch c {
			case '"':
				s.errPending = errString
			case '{', '[':
				s.errPending, s.errDepth = errContainer, s.depth+1
			default:
				s.errPending = errScalar
			}
		case "usage":
			// A usage event ends a stream as [DONE] does: some backends
			// close right after it. Marked in endString, on the first key
			// inside the object: the server's `if chunk.usage` is falsy
			// for an empty dict, so `"usage": {}` is not a usage event.
		case "data":
			// Only an array counts. `"data": null` falls back to n, as on
			// the server (`if data is not None`).
			if c == '[' {
				s.sawData = true
				s.inDataArr = true
			}
		}
	case s.depth == 2 && s.inDataArr && s.top() == '[':
		if c == '{' {
			s.evObjects++
		}
		s.elements++
		s.elemKeyLen = 0
		s.elemIndex = 0
		s.elemDone = false
	}
}

// endString handles a closed string: a key is remembered, a value is
// inspected.
func (s *imageResponseScanner) endString() {
	if !s.tokIsKey {
		if s.errPending == errString {
			s.errPending = errNone
			if s.tokLen > 0 || s.tokOver {
				s.setFailed()
			}
		}
		if s.depth == 1 && string(s.topKey[:s.topKeyLen]) == "type" {
			s.evTypeLen = copy(s.evType[:], s.tok[:s.tokLen])
		}
		s.elementValue(true)
		return
	}
	switch {
	case s.depth == 1:
		s.topKeyLen = 0
		if !s.tokOver {
			s.topKeyLen = copy(s.topKey[:], s.tok[:s.tokLen])
		}
	case s.depth == 2 && string(s.topKey[:s.topKeyLen]) == "usage":
		s.evUsage = true
	case s.inElement():
		s.elemKeyLen = 0
		if !s.tokOver {
			s.elemKeyLen = copy(s.elemKey[:], s.tok[:s.tokLen])
		}
	}
}

func (s *imageResponseScanner) endScalar() {
	if !s.inScalar {
		return
	}
	s.inScalar = false
	if s.errPending == errScalar {
		s.errPending = errNone
		if scalarTruthy(s.tok[:s.tokLen], s.tokOver, &s.num) {
			s.setFailed()
		}
	}
	s.elementValue(false)
}

const (
	errNone = iota
	errString
	errContainer
	errScalar
)

func (s *imageResponseScanner) setFailed() {
	if s.sse {
		s.evFailed = true
	} else {
		s.failed = true
	}
}

// scalarTruthy is Python's truthiness of a JSON literal or number: null,
// false and zero are falsy.
func scalarTruthy(tok []byte, over bool, num *errNumber) bool {
	if over {
		// Too long to have kept: a number is judged by its value, any
		// other token (not a literal) by being there.
		if len(tok) > 0 && (tok[0] == '-' || (tok[0] >= '0' && tok[0] <= '9')) {
			return !num.zero()
		}
		return true
	}
	switch string(tok) {
	case "null", "false":
		return false
	}
	f, err := strconv.ParseFloat(string(tok), 64)
	return err != nil || f != 0
}

// finalFrameImages is the number of images a final frame without
// finish_reason delivers: the objects of a vLLM-Omni `"type": "image"`
// frame's `data[]`, or 1 for an OpenAI `image_*.completed` event. 0 for any
// other event.
func (s *imageResponseScanner) finalFrameImages() int64 {
	switch string(s.evType[:s.evTypeLen]) {
	case "image":
		return s.evObjects
	case "image_generation.completed", "image_edit.completed":
		return 1
	}
	return 0
}

// elementValue records data[].index / data[].finish_reason from the value
// just closed.
func (s *imageResponseScanner) elementValue(isString bool) {
	if !s.inElement() {
		return
	}
	switch string(s.elemKey[:s.elemKeyLen]) {
	case "index":
		if !isString && !s.tokOver {
			if v, err := strconv.ParseInt(string(s.tok[:s.tokLen]), 10, 64); err == nil {
				s.elemIndex = v
			}
		}
	case "finish_reason":
		// The server's truthiness test: a non-empty string marks the image
		// finished; null, false and "" do not.
		s.elemDone = isString && (s.tokLen > 0 || s.tokOver)
	}
}

// finish records a finished image: at once for a JSON body, at the end of
// its event for SSE.
func (s *imageResponseScanner) finish(index int64) {
	if !s.sse {
		s.markFinished(index)
		return
	}
	if len(s.evFinished) <= imageMaxTrackedIndexes {
		s.evFinished = append(s.evFinished, index)
	}
}

func (s *imageResponseScanner) markFinished(index int64) {
	if s.finished == nil {
		s.finished = make(map[int64]struct{})
	}
	if _, ok := s.finished[index]; ok {
		return
	}
	if len(s.finished) >= imageMaxTrackedIndexes {
		s.overflow++
		return
	}
	s.finished[index] = struct{}{}
}

// errNumber keeps what decides whether a JSON number of any length is zero
// as Python reads it: its first significant digits and its decimal
// exponent. json.loads turns a number with a fraction or an exponent into a
// float, so one past the float range rounds to 0.0 (falsy) or inf (truthy).
type errNumber struct {
	sig    [24]byte // significant digits, from the first non-zero one
	sigLen int
	sticky bool // a non-zero digit past sig, for rounding
	intSig int  // integer-part digits from the first non-zero one
	fracLZ int  // fraction zeros before the first non-zero digit
	frac   bool // past the decimal point
	exp    bool // in the exponent
	expNeg bool
	expVal int64 // capped: past the cap the float is 0 or inf anyway
}

func (n *errNumber) add(c byte) {
	switch {
	case n.exp:
		switch {
		case c == '-':
			n.expNeg = true
		case c >= '0' && c <= '9' && n.expVal < 1e9:
			n.expVal = n.expVal*10 + int64(c-'0')
		}
	case c == 'e' || c == 'E':
		n.exp = true
	case c == '.':
		n.frac = true
	case c >= '0' && c <= '9':
		if n.sigLen == 0 && !n.sticky && c == '0' {
			if n.frac {
				n.fracLZ++
			}
			return
		}
		if !n.frac {
			n.intSig++
		}
		if n.sigLen < len(n.sig) {
			n.sig[n.sigLen] = c
			n.sigLen++
		} else if c != '0' {
			n.sticky = true
		}
	}
}

// zero reports whether the number reads as 0 (0.0, -0.0, or a float that
// underflows).
func (n *errNumber) zero() bool {
	if n.sigLen == 0 {
		return true
	}
	mant := string(n.sig[:n.sigLen])
	if n.sticky {
		mant += "1"
	}
	e := n.expVal
	if n.expNeg {
		e = -e
	}
	if n.intSig > 0 {
		e += int64(n.intSig)
	} else {
		e -= int64(n.fracLZ)
	}
	f, _ := strconv.ParseFloat("0."+mant+"e"+strconv.FormatInt(e, 10), 64)
	return f == 0
}
