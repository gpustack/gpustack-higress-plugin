package main

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"mime"
	"net/textproto"
	"strings"
)

// multipartFieldScanner reads named text fields out of a multipart/form-data
// body as it streams past, without holding the body. An images/edits upload
// carries an image and a mask of tens of MB; the plugin only needs `model`,
// `n` and `size`, so file parts are walked over and dropped.
//
// Memory is bounded by the boundary length (the carry kept between chunks to
// find a delimiter split across them), multipartHeaderCap for one part's
// headers, and multipartFieldLimit for each captured value.
//
// Delimiters follow mime/multipart: "\r\n--boundary" counts only when the
// next byte is a space, tab, CR, LF or "--"; any other match is part content.
// Line endings must be CRLF. mime/multipart also accepts bare LF, but real
// clients send CRLF, and an LF-only body reads as having no fields.
//
// A part with Content-Transfer-Encoding: quoted-printable is decoded as
// mime/multipart's NextPart does, line by line as it arrives, so the field
// limit applies to decoded bytes. One difference: after a decode error
// NextPart loses its place in the body and drops the parts that follow; the
// scanner keeps reading them.
//
// It never rejects input. A malformed body stops the scan and keeps whatever
// fields were complete; the request itself is forwarded untouched.
type multipartFieldScanner struct {
	delim     []byte // "\r\n--" + boundary
	want      map[string]bool
	limit     int
	fields    map[string]string
	truncated map[string]bool

	state     int
	carry     []byte
	headers   []byte
	capture   string // field being captured, "" when skipping the part
	value     []byte
	valueOver bool
	// qp: the part is quoted-printable. Its value is decoded line by line
	// as it arrives (qpLine holds the pending line), so the limit applies
	// to decoded bytes, as when readMultipartFields reads through NextPart.
	qp     bool
	qpLine []byte
	padded bool // padding seen after a candidate delimiter
	// updates counts stored fields, so a caller can tell when to republish.
	updates int

	// After a delimiter: the state it was found in and how far its
	// validation got.
	from int
	sub  int
	// fake counts the CRLF put in front of a part body, so "--boundary"
	// right at its start is a delimiter (as in mime/multipart); those bytes
	// are never content.
	fake      int
	delimFake int
}

// Validation steps after a candidate delimiter.
const (
	subFirst     = iota // body: first byte decides, as in mime/multipart
	subFirstDash        // body: saw "-", a second "-" ends the body
	subLine             // padding, then CRLF (new part) or "--" (end)
	subLineCR
	subLineDash
	subFinal // preamble: after "--boundary--", padding then CRLF
	subFinalCR
)

const (
	mpPreamble   = iota // before the first delimiter
	mpAfterDelim        // just past a candidate delimiter, validating it
	mpHeaders           // inside a part's headers
	mpBody              // inside a part's content
	mpDone
)

// multipartHeaderCap bounds one part's header block. Real ones are a few
// hundred bytes; past this the body is not one we can read.
const multipartHeaderCap = 8 << 10

func newMultipartFieldScanner(contentType string, limit int, names ...string) *multipartFieldScanner {
	_, params, err := mime.ParseMediaType(contentType)
	boundary := params["boundary"]
	if err != nil || boundary == "" || len(boundary) > 70 {
		// RFC 2046 caps a boundary at 70 characters.
		return &multipartFieldScanner{state: mpDone, fields: map[string]string{}}
	}
	want := make(map[string]bool, len(names))
	for _, n := range names {
		want[n] = true
	}
	return &multipartFieldScanner{
		delim:  []byte("\r\n--" + boundary),
		want:   want,
		limit:  limit,
		fields: make(map[string]string, len(names)),
		// The first delimiter has no leading CRLF; pretend it does so every
		// delimiter looks the same.
		carry: []byte("\r\n"),
	}
}

// Feed scans one chunk of the body.
func (s *multipartFieldScanner) Feed(chunk []byte) {
	if s.state == mpDone || len(chunk) == 0 {
		return
	}
	buf := chunk
	if len(s.carry) > 0 {
		buf = s.joinCarry(chunk)
	}
	for len(buf) > 0 && s.state != mpDone {
		buf = s.step(buf)
	}
}

// joinCarry resolves the bytes held back from the previous chunk and returns
// what of chunk is left to scan. A delimiter that starts in the carry ends
// within len(delim) bytes of chunk, so only that small window is joined;
// the chunk itself is not copied.
func (s *multipartFieldScanner) joinCarry(chunk []byte) []byte {
	// Only content states keep a carry: the tail that may start a
	// delimiter, shorter than one.
	carry := s.carry
	s.carry = nil
	if len(chunk) < len(s.delim) {
		// A tiny chunk: both sides are shorter than a delimiter.
		return append(carry, chunk...)
	}
	window := append(carry, chunk[:len(s.delim)]...)
	if i := bytes.Index(window, s.delim); i >= 0 && i < len(carry) {
		s.content(window[:i])
		s.atDelim()
		return chunk[i+len(s.delim)-len(carry):]
	}
	// No delimiter starts in the carry, so all of it is content.
	s.content(carry)
	return chunk
}

// Fields returns the complete fields seen so far. A field whose part never
// closed is not included.
func (s *multipartFieldScanner) Fields() map[string]string {
	return s.fields
}

// step consumes a prefix of buf and returns the rest. When it needs more
// input it stashes buf in carry and returns nil.
func (s *multipartFieldScanner) step(buf []byte) []byte {
	switch s.state {
	case mpPreamble, mpBody:
		i := bytes.Index(buf, s.delim)
		if i < 0 {
			// Keep the tail that could be the start of a delimiter.
			keep := min(len(buf), len(s.delim)-1)
			s.content(buf[:len(buf)-keep])
			s.carry = append(s.carry, buf[len(buf)-keep:]...)
			return nil
		}
		s.content(buf[:i])
		s.atDelim()
		return buf[i+len(s.delim):]
	case mpAfterDelim:
		return s.afterDelim(buf)
	case mpHeaders:
		// Append no more than the cap allows, so the part content that
		// follows the headers in the same chunk is never copied here.
		// s.headers starts with a fake CRLF, so an empty header block
		// (CRLF right after the delimiter line) is found like any other.
		const max = multipartHeaderCap + 6
		prev := len(s.headers)
		take := min(len(buf), max-prev)
		// A terminator that straddles the chunk boundary ends within 3
		// bytes of buf; find it there too, or take runs to the cap and
		// copies the part content behind it into s.headers.
		if tail := s.headers[prev-min(3, prev):]; len(tail) > 0 {
			var join [6]byte
			n := copy(join[:], tail)
			n += copy(join[n:], buf[:min(3, take)])
			if k := bytes.Index(join[:n], []byte("\r\n\r\n")); k >= 0 {
				take = k + 4 - len(tail)
			}
		}
		if k := bytes.Index(buf[:take], []byte("\r\n\r\n")); k >= 0 {
			take = k + 4 // copy the header block, not the content after it
		}
		s.headers = append(s.headers, buf[:take]...)
		i := bytes.Index(s.headers, []byte("\r\n\r\n"))
		if i < 0 {
			if len(s.headers) >= max {
				s.state = mpDone
			}
			return buf[take:]
		}
		s.state = mpBody
		s.startPart(s.headers[2 : i+4])
		if s.state == mpDone {
			return nil
		}
		s.carry = append(s.carry[:0], '\r', '\n')
		s.fake = 2
		return s.joinCarry(buf[i+4-prev:])
	}
	return nil
}

// atDelim enters validation of a candidate delimiter. The part it would
// close stays open until the delimiter is confirmed.
func (s *multipartFieldScanner) atDelim() {
	s.delimFake, s.fake = s.fake, 0
	s.padded = false
	s.from = s.state
	s.sub = subLine
	if s.state == mpBody {
		s.sub = subFirst
	}
	s.state = mpAfterDelim
}

// afterDelim validates a candidate delimiter one byte at a time, so no
// carry is needed however the bytes are split across chunks.
func (s *multipartFieldScanner) afterDelim(buf []byte) []byte {
	for i := 0; i < len(buf); i++ {
		c := buf[i]
		switch s.sub {
		case subFirst:
			switch c {
			case '-':
				s.sub = subFirstDash
			case ' ', '\t', '\r', '\n':
				s.endPart()
				s.sub = subLine
				i-- // the line check reads this byte again
			default:
				return s.notDelim(buf[i:], nil)
			}
		case subFirstDash:
			if c != '-' {
				return s.notDelim(buf[i:], []byte{'-'})
			}
			s.endPart()
			s.state = mpDone
			return nil
		case subLine:
			switch c {
			case ' ', '\t': // transport padding
				s.padded = true
			case '\r':
				s.sub = subLineCR
			case '-':
				if s.padded {
					// "--" closes the body only right after the boundary.
					return s.notDelim(buf[i:], nil)
				}
				s.sub = subLineDash
			default:
				return s.notDelim(buf[i:], nil)
			}
		case subLineCR:
			if c != '\n' {
				return s.notDelim(buf[i:], nil)
			}
			s.state = mpHeaders
			s.headers = append(s.headers[:0], '\r', '\n')
			return buf[i+1:]
		case subLineDash:
			if c != '-' {
				return s.notDelim(buf[i:], nil)
			}
			if s.from != mpPreamble {
				s.state = mpDone
				return nil
			}
			// In the preamble mime/multipart takes "--boundary--" as the
			// end only when padding and CRLF follow; any other line is
			// skipped.
			s.sub = subFinal
		case subFinal:
			switch c {
			case ' ', '\t':
			case '\r':
				s.sub = subFinalCR
			default:
				return s.notDelim(buf[i:], nil)
			}
		case subFinalCR:
			if c != '\n' {
				return s.notDelim(buf[i:], nil)
			}
			s.state = mpDone
			return nil
		}
	}
	return nil
}

// notDelim handles a candidate that is not a delimiter line. In the
// preamble, mime/multipart skips such a line; in a part, a match rejected by
// its first byte is content, and a bad line after a confirmed one ends the
// body. buf is the input from the byte that failed; consumed holds the bytes
// already read past the delimiter that belong to the content.
func (s *multipartFieldScanner) notDelim(buf, consumed []byte) []byte {
	switch {
	case s.from == mpPreamble:
		s.state = mpPreamble
	case s.sub == subFirst || s.sub == subFirstDash:
		s.state = mpBody
		s.content(s.delim[s.delimFake:])
		s.content(consumed)
	default:
		s.state = mpDone
		return nil
	}
	return buf
}

// startPart reads a part's header block, ending in its blank line, with
// textproto as mime/multipart does: a malformed block ends the body there,
// and only a form-data disposition names a field.
func (s *multipartFieldScanner) startPart(block []byte) {
	s.capture = ""
	s.value = s.value[:0]
	s.valueOver = false
	s.qp = false
	s.qpLine = s.qpLine[:0]
	r := textproto.NewReader(bufio.NewReaderSize(bytes.NewReader(block), len(block)))
	h, err := r.ReadMIMEHeader()
	if err != nil {
		s.state = mpDone
		return
	}
	disposition, params, err := mime.ParseMediaType(h.Get("Content-Disposition"))
	if err != nil || disposition != "form-data" {
		return
	}
	// NextPart decodes quoted-printable parts; content does the same.
	s.qp = strings.EqualFold(h.Get("Content-Transfer-Encoding"), "quoted-printable")
	field := params["name"]
	// Repeats follow readMultipartFields: see multipartKeepsFirst.
	if _, seen := s.fields[field]; s.want[field] && (!seen || !multipartKeepsFirst(field)) {
		s.capture = field
	}
}

func (s *multipartFieldScanner) content(b []byte) {
	if s.fake > 0 {
		k := min(s.fake, len(b))
		b, s.fake = b[k:], s.fake-k
	}
	if s.state != mpBody || s.capture == "" || s.valueOver {
		return
	}
	if s.qp {
		s.qpContent(b)
		return
	}
	room := s.limit - len(s.value)
	if len(b) > room {
		b = b[:room]
		s.valueOver = true
	}
	s.value = append(s.value, b...)
}

func (s *multipartFieldScanner) endPart() {
	if s.capture != "" {
		if s.qp && !s.valueOver {
			// The part's last line has no newline: it ends at EOF.
			s.qpDecode(s.qpLine, io.EOF)
		}
		s.fields[s.capture] = strings.TrimSpace(string(s.value))
		if s.valueOver {
			if s.truncated == nil {
				s.truncated = map[string]bool{}
			}
			s.truncated[s.capture] = true
		} else if s.truncated != nil {
			delete(s.truncated, s.capture)
		}
		s.updates++
	}
	s.capture = ""
}

// Truncated reports whether the stored value for name exceeded the scanner's
// byte limit and was clipped to a prefix.
func (s *multipartFieldScanner) Truncated(name string) bool {
	return s.truncated[name]
}

// qpLineMax is the bufio buffer quotedprintable.Reader reads lines into: a
// longer line comes back cut at this size with an error, which ends the read.
const qpLineMax = 4096

// qpContent feeds quoted-printable content one line at a time, holding at
// most qpLineMax bytes of a line that has not ended yet.
func (s *multipartFieldScanner) qpContent(b []byte) {
	for len(b) > 0 && !s.valueOver {
		room := qpLineMax - len(s.qpLine)
		k := bytes.IndexByte(b, '\n')
		if k >= 0 && k < room {
			s.qpLine = append(s.qpLine, b[:k+1]...)
			b = b[k+1:]
			s.qpDecode(s.qpLine, nil)
			s.qpLine = s.qpLine[:0]
			continue
		}
		if len(b) < room {
			s.qpLine = append(s.qpLine, b...)
			return
		}
		// No newline within the buffer: decode what fits, then stop.
		s.qpLine = append(s.qpLine, b[:room]...)
		s.qpDecode(s.qpLine, bufio.ErrBufferFull)
		s.valueOver = true
		return
	}
}

// qpDecode decodes one line the way quotedprintable.Reader does (see its
// Read), appending to the value until the limit. rerr is what ReadSlice
// returned with the line: nil, io.EOF for the last one, or ErrBufferFull.
// An invalid line ends decoding, keeping what came before it, as
// readMultipartFields ignores the read error.
func (s *multipartFieldScanner) qpDecode(whole []byte, rerr error) {
	line := bytes.TrimRight(whole, " \t\r\n")
	var tail []byte
	if bytes.HasSuffix(line, []byte("=")) {
		right := bytes.TrimLeft(whole[len(line):], " \t")
		line = line[:len(line)-1]
		if !bytes.HasPrefix(right, []byte("\n")) && !bytes.HasPrefix(right, []byte("\r\n")) &&
			!(len(right) == 0 && len(line) > 0 && rerr == io.EOF) {
			rerr = errQPSoftBreak
		}
	} else if bytes.HasSuffix(whole, []byte("\r\n")) {
		tail = []byte("\r\n")
	} else if bytes.HasSuffix(whole, []byte("\n")) {
		tail = []byte("\n")
	}
	n := len(line) + len(tail)
	at := func(i int) byte {
		if i < len(line) {
			return line[i]
		}
		return tail[i-len(line)]
	}
	for i := 0; i < n; i++ {
		if len(s.value) >= s.limit {
			s.valueOver = true
			return
		}
		c := at(i)
		switch {
		case c == '=':
			if i+2 < n && isHex(at(i+1)) && isHex(at(i+2)) {
				c = unhex(at(i+1))<<4 | unhex(at(i+2))
				i += 2
			} else if !(n-i >= 2 && at(i+1) != '\r' && at(i+1) != '\n') {
				s.valueOver = true // not an escape: decoding stops here
				return
			} // else a literal '='
		case c == '\t' || c == '\r' || c == '\n' || c >= 0x80:
		case c < ' ' || c > '~':
			s.valueOver = true
			return
		}
		s.value = append(s.value, c)
	}
	if rerr != nil && rerr != io.EOF {
		s.valueOver = true
	}
}

var errQPSoftBreak = errors.New("quotedprintable: invalid bytes after =")

// isHex and unhex accept what quotedprintable's fromHex does, lowercase
// included.
func isHex(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'A' && c <= 'F' || c >= 'a' && c <= 'f'
}

func unhex(c byte) byte {
	switch {
	case c >= 'a':
		return c - 'a' + 10
	case c >= 'A':
		return c - 'A' + 10
	}
	return c - '0'
}
