package tokenizer

// Text extraction from the JSON bodies of the common LLM APIs. Pure gjson
// walks, no host calls.
//
// Request shapes, in priority order (the user's "chat / messages / responses
// first, embeddings / rerank nice to have"):
//
//   - OpenAI Chat Completions: messages[].content (string, or parts with
//     type text), tools[] (function.name / description / parameters)
//   - Anthropic Messages:      messages[].content (text / thinking / tool_use
//     / tool_result blocks), top-level system, tools[] (name / description /
//     input_schema)
//   - OpenAI Responses:        input (string, or items with content /
//     arguments / output), instructions, tools[]
//   - OpenAI Completions:      prompt (string, array of strings, token ids)
//   - Embeddings:              input (string, array of strings, token ids)
//   - Rerank (vLLM / Cohere / Jina): query, documents[] (string or {text})
//
// Response shapes:
//
//   - streaming deltas: choices[].delta.{content, reasoning_content,
//     reasoning, tool_calls[].function.arguments}; Anthropic content_block_delta
//     delta.{text, partial_json, thinking}; Responses *.delta events
//   - non-streaming: choices[].message.*, Anthropic content[] blocks,
//     Responses output[].content[].text and output[].arguments
//
// What is deliberately NOT counted as text: image / audio / file parts (their
// base64 bytes bear no relation to their token cost, which is model-specific
// -- a fixed per-image allowance would be a guess). They are counted as
// image blocks instead, which is what the `hasImage` routing condition needs.
// The chat template's own framing tokens (role markers, tool-call wrappers)
// are also not reproduced: that is part of the per-model error the ratio
// absorbs.

import "github.com/tidwall/gjson"

// Request is what RequestText found in a request body.
type Request struct {
	// Text is every text-bearing field, concatenated.
	Text string
	// Images is the number of image content parts.
	Images int
	// TokenIDs is the number of input tokens the client supplied directly as
	// token ids (pre-tokenized completions / embeddings input). Those are
	// exact, so they are kept apart from the text instead of being rendered
	// into it.
	TokenIDs int
	// OK reports whether a recognised text endpoint shape was found. False
	// for a non-JSON body (multipart audio, a binary upload) and for JSON
	// with none of the known fields; callers treat that as "no measurement",
	// which is different from zero tokens.
	OK bool
	// Truncated reports that the collected text hit MaxTextBytes and was
	// cut. The text is then a prefix, and a prefix count is a lower bound:
	// fine for a min comparison, wrong for a max one (a prefix under max
	// says nothing about the whole), so EstimateRequest refuses it instead
	// of publishing a number a `contextTokens` rule could act on.
	Truncated bool
	// Bounds are the end offsets in Text of the separately added string
	// fields (batch items, message contents, system, tool names ...). Text
	// is their concatenation for the cap's sake only; the count is taken
	// per field and summed, because BPE over the concatenation would merge
	// across a boundary the model never sees merged: batched `input:
	// ["a", "b"]` is two tokens, not the one "ab" costs.
	Bounds []int
}

// RequestText extracts the request's text. The text is capped at MaxTextBytes
// while it is collected, so a huge body never costs more than that here;
// Request.Truncated says when that happened.
func RequestText(body []byte) Request {
	var req Request
	if !gjson.ValidBytes(body) {
		return req
	}
	// One conversion of the body; gjson has no parsed tree, every Get is a
	// scan of this string.
	res := gjson.ParseBytes(body)
	c := newCollector(nil, MaxTextBytes)
	c.parts = true
	add := c.add

	switch m := res.Get("messages"); {
	case m.IsArray():
		req.OK = true
		m.ForEach(func(_, msg gjson.Result) bool {
			req.Images += c.content(msg.Get("content"))
			// assistant history: the tool calls it made are context too
			c.toolCalls(msg.Get("tool_calls"))
			// ... including legacy function_call.arguments
			c.add(msg.Get("function_call.arguments"))
			return true
		})
	}

	switch sys := res.Get("system"); {
	case sys.Type == gjson.String:
		req.OK = true
		add(sys)
	case sys.IsArray():
		req.OK = true
		req.Images += c.content(sys)
	}

	if ins := res.Get("instructions"); ins.Type == gjson.String {
		req.OK = true
		add(ins)
	}

	switch in := res.Get("input"); {
	case in.Type == gjson.String:
		req.OK = true
		add(in)
	case in.IsArray():
		req.OK = true
		in.ForEach(func(_, item gjson.Result) bool {
			switch {
			case item.Type == gjson.String:
				add(item)
			case item.Type == gjson.Number:
				// a flat token-id array: {"input":[1,2,3]}
				req.TokenIDs++
			case item.IsArray():
				req.TokenIDs += len(item.Array())
			case item.IsObject():
				req.Images += c.content(item.Get("content"))
				add(item.Get("arguments"))
				add(item.Get("output"))
			}
			return true
		})
	}

	switch p := res.Get("prompt"); {
	case p.Type == gjson.String:
		req.OK = true
		add(p)
	case p.IsArray():
		req.OK = true
		p.ForEach(func(_, item gjson.Result) bool {
			switch {
			case item.Type == gjson.String:
				add(item)
			case item.Type == gjson.Number:
				req.TokenIDs++
			case item.IsArray():
				req.TokenIDs += len(item.Array())
			}
			return true
		})
	}

	if tools := res.Get("tools"); tools.IsArray() {
		req.OK = true
		tools.ForEach(func(_, tool gjson.Result) bool {
			if fn := tool.Get("function"); fn.Exists() {
				add(fn.Get("name"))
				add(fn.Get("description"))
				c.addRaw(fn.Get("parameters"))
			} else {
				add(tool.Get("name"))
				add(tool.Get("description"))
				c.addRaw(tool.Get("input_schema"))
				c.addRaw(tool.Get("parameters"))
			}
			return true
		})
	}

	if q := res.Get("query"); q.Type == gjson.String {
		req.OK = true
		add(q)
	}
	if docs := res.Get("documents"); docs.IsArray() {
		req.OK = true
		docs.ForEach(func(_, doc gjson.Result) bool {
			if doc.Type == gjson.String {
				add(doc)
			} else {
				add(doc.Get("text"))
			}
			return true
		})
	}

	req.Text, req.Truncated, req.Bounds = c.String(), c.budget.exhausted, c.bounds
	return req
}

// EstimateRequest is Options.Estimate for an extracted request: the text
// count plus the exact token-id count, then the ratio -- the same
// estimator the router routes on and gpustack-token-usage reports, so the
// two cannot disagree on one request. A truncated request is refused
// (ErrTextTooLarge) rather than counted from its prefix.
func (o Options) EstimateRequest(r Request) (int64, error) {
	if !r.OK {
		return 0, nil
	}
	if r.Truncated {
		return 0, ErrTextTooLarge
	}
	n, err := countParts(o.Encoding, r.Text, r.Bounds)
	if err != nil {
		return 0, err
	}
	return ApplyRatio(n+r.TokenIDs, o.Ratio), nil
}

// countParts is Count over text split at the given end offsets (each part
// on its own, summed); no offsets is one Count over the whole text.
func countParts(enc Encoding, text string, bounds []int) (int, error) {
	if len(bounds) == 0 {
		return Count(enc, text)
	}
	total, start := 0, 0
	for _, end := range bounds {
		if end < start {
			continue
		}
		n, err := Count(enc, text[start:end])
		if err != nil {
			return 0, err
		}
		total += n
		start = end
	}
	if start < len(text) {
		n, err := Count(enc, text[start:])
		return total + n, err
	}
	return total, nil
}

// ResponseText returns the generated text of a non-streaming response body
// as one string. Empty for a body with no text (embeddings, TTS, an error
// envelope). Single-answer flavour of ResponseTextEach: with n > 1 the
// answers are concatenated here, so use ResponseTextEach to count them.
func ResponseText(body []byte) string {
	acc, _ := ResponseTextEach(body)
	var out []byte
	// Choices in index order, then anything filed under other keys.
	for i := 0; ; i++ {
		_, ok := acc[i]
		if !ok {
			break
		}
		out = append(out, acc[i]...)
	}
	for k, b := range acc {
		if k < 0 {
			out = append(out, b...)
		}
	}
	return string(out)
}

// ResponseTextEach is ResponseText per choice: choices[i]'s generated text
// goes to acc[index] (positional when `index` is absent) and everything
// that is not a choice (top-level function_call, Anthropic content blocks,
// Responses output items) to acc[-1] -- the shapes a single-answer body
// has, kept apart from the choices so a merge at the boundary cannot
// change the count. truncated reports that the MaxTextBytes cap was hit
// while collecting, so the buffers hold a prefix and must not be taken for
// the whole output. The buffers together are capped at MaxTextBytes.
func ResponseTextEach(body []byte) (acc map[int][]byte, truncated bool) {
	if !gjson.ValidBytes(body) {
		return nil, false
	}
	acc = map[int][]byte{}
	res := gjson.ParseBytes(body)
	budget := &budget{remaining: MaxTextBytes}
	if choices := res.Get("choices"); choices.IsArray() {
		pos := 0
		choices.ForEach(func(_, ch gjson.Result) bool {
			idx := ch.Get("index").Int()
			if idx == 0 && !ch.Get("index").Exists() {
				idx = int64(pos)
			}
			pos++
			c := &collector{budget: budget, buf: acc[int(idx)]}
			c.delta(ch.Get("message"))
			c.add(ch.Get("text"))
			acc[int(idx)] = c.buf
			return true
		})
	}
	c := &collector{budget: budget, buf: acc[-1]}
	if fc := res.Get("function_call"); fc.Exists() {
		c.add(fc.Get("arguments"))
	}
	// Anthropic: text / thinking / tool_use blocks at the top level.
	c.content(res.Get("content"))
	// Responses API: output[].content[].text, output[].arguments
	if output := res.Get("output"); output.IsArray() {
		output.ForEach(func(_, item gjson.Result) bool {
			c.content(item.Get("content"))
			c.add(item.Get("arguments"))
			c.add(item.Get("refusal"))
			return true
		})
	}
	if len(c.buf) > 0 {
		acc[-1] = c.buf
	}
	return acc, budget.exhausted
}

// AppendDelta appends the text carried by one streaming delta payload to dst
// and returns the result. dst may be nil. Once dst holds MaxTextBytes the
// payload is ignored, which bounds the accumulator for a very long stream.
//
// The payload is one decoded SSE `data:` JSON object. Deltas are appended
// and counted once at the end of the stream rather than tokenised piece by
// piece: BPE merges across the boundaries a stream happens to cut at, so
// summing per-chunk counts over-reports by roughly one token per chunk.
//
// Single choice only: with n > 1 the choices interleave in one buffer and
// the count describes neither answer; AppendDeltaEach keeps them apart.
func AppendDelta(dst []byte, payload []byte) []byte {
	if len(dst) >= MaxTextBytes || !gjson.ValidBytes(payload) {
		return dst
	}
	c := newCollector(dst, MaxTextBytes-len(dst))
	appendPayload(c, gjson.ParseBytes(payload), true)
	return c.buf
}

// AppendDeltaEach is AppendDelta per choice: the text of choices[i] goes to
// acc[index] (-1 for payloads without a choice index -- Anthropic and
// Responses events), so each answer is counted on its own by CountEach.
// Every buffer draws from one budget: the buffers together are capped at
// MaxTextBytes like a single one, however many choices there are.
// acc may be nil; the (possibly new) map is returned.
func AppendDeltaEach(acc map[int][]byte, payload []byte) map[int][]byte {
	if !gjson.ValidBytes(payload) {
		return acc
	}
	if acc == nil {
		acc = map[int][]byte{}
	}
	// One budget across every choice buffer, so n choices share the single
	// MaxTextBytes cap instead of getting one each.
	b := &budget{remaining: MaxTextBytes - TotalBytes(acc)}
	if b.remaining <= 0 {
		return acc
	}
	res := gjson.ParseBytes(payload)
	if choices := res.Get("choices"); choices.IsArray() {
		// Per-choice text only: with choices present the payload carries
		// nothing textual at the top level.
		choices.ForEach(func(_, ch gjson.Result) bool {
			idx := int(ch.Get("index").Int())
			c := &collector{buf: acc[idx], budget: b}
			c.delta(ch.Get("delta"))
			c.add(ch.Get("text"))
			acc[idx] = c.buf
			return true
		})
		return acc
	}
	// No choice index (Anthropic / Responses events): a single answer, kept
	// under its own key so it never merges into a choice buffer.
	c := &collector{buf: acc[-1], budget: b}
	appendPayload(c, res, false)
	if len(c.buf) > 0 {
		acc[-1] = c.buf
	}
	return acc
}

// TotalBytes is the size of every accumulated buffer together.
func TotalBytes(acc map[int][]byte) int {
	n := 0
	for _, b := range acc {
		n += len(b)
	}
	return n
}

// CountEach is Count over every accumulated choice, summed.
func CountEach(enc Encoding, acc map[int][]byte) (int, error) {
	total := 0
	for _, text := range acc {
		n, err := Count(enc, string(text))
		if err != nil {
			return 0, err
		}
		total += n
	}
	return total, nil
}

// appendPayload collects every text field of one delta payload; choices
// says whether choices[].delta / choices[].text are looked at.
func appendPayload(c *collector, res gjson.Result, choices bool) {
	if choices {
		if arr := res.Get("choices"); arr.IsArray() {
			arr.ForEach(func(_, ch gjson.Result) bool {
				c.delta(ch.Get("delta"))
				// legacy completions: the text sits beside delta
				c.add(ch.Get("text"))
				return true
			})
		}
	}
	if fc := res.Get("function_call"); fc.Exists() {
		c.add(fc.Get("arguments"))
	}
	switch t := res.Get("type").String(); {
	case t == "content_block_delta":
		// Anthropic: delta.text / delta.partial_json / delta.thinking
		c.delta(res.Get("delta"))
	case len(t) > 6 && t[len(t)-6:] == ".delta":
		// Responses API: response.output_text.delta,
		// response.reasoning_summary_text.delta,
		// response.function_call_arguments.delta, ... carry a string `delta`.
		c.add(res.Get("delta"))
	}
}

// imageBlockTypes are the content-part types that carry an image across the
// three APIs.
var imageBlockTypes = map[string]bool{
	"image_url":   true, // OpenAI chat
	"input_image": true, // OpenAI responses
	"image":       true, // Anthropic
}

// budget is the shared remaining-room counter behind one collector group: all
// buffers of a multi-choice extraction or stream draw from the same budget,
// so n choices do not get n caps. exhausted is set once text was dropped.
type budget struct {
	remaining int
	exhausted bool
}

// collector gathers text up to its budget (MaxTextBytes when nil). Every add
// is a no-op once the budget is spent, and a single field longer than the
// remaining room is cut, so the buffer never holds more than the budget
// however large the body is.
type collector struct {
	buf    []byte
	budget *budget
	// parts records a boundary after every add (see Request.Bounds); set
	// for request extraction only -- streaming deltas must stay one
	// contiguous text, since per-chunk counting over-reports.
	parts  bool
	bounds []int
}

// newCollector returns a collector over dst with room room left.
func newCollector(dst []byte, room int) *collector {
	return &collector{buf: dst, budget: &budget{remaining: room}}
}

func (c *collector) add(r gjson.Result) {
	if c.budget.exhausted || r.Type != gjson.String {
		return
	}
	before := len(c.buf)
	c.append(r.Str)
	// A boundary only where text actually landed: an empty field or a
	// spent budget would otherwise pile up offsets that count nothing.
	if c.parts && len(c.buf) > before {
		c.bounds = append(c.bounds, len(c.buf))
	}
}

// addRaw appends a JSON sub-document (a tool's parameter schema) as its
// text. Only objects: the schema is what the model is shown, and a non-object
// there is nothing to count.
func (c *collector) addRaw(r gjson.Result) {
	if !r.IsObject() {
		return
	}
	before := len(c.buf)
	c.append(r.Raw)
	if c.parts && len(c.buf) > before {
		c.bounds = append(c.bounds, len(c.buf))
	}
}

func (c *collector) append(s string) {
	if c.budget.exhausted || len(s) == 0 {
		return
	}
	if c.budget.remaining <= 0 {
		c.budget.exhausted = true
		return
	}
	if len(s) > c.budget.remaining {
		s = s[:c.budget.remaining]
		c.budget.exhausted = true
	}
	c.budget.remaining -= len(s)
	c.buf = append(c.buf, s...)
}

func (c *collector) String() string { return string(c.buf) }

// content handles a `content` field in either shape: a plain string, or an
// array of typed blocks. Returns the number of image blocks seen.
func (c *collector) content(r gjson.Result) int {
	if !r.Exists() {
		return 0
	}
	if r.Type == gjson.String {
		c.add(r)
		return 0
	}
	images := 0
	if r.IsArray() {
		r.ForEach(func(_, block gjson.Result) bool {
			switch {
			case block.Type == gjson.String:
				c.add(block)
				return true
			case !block.IsObject():
				return true
			}
			typ := block.Get("type").String()
			if imageBlockTypes[typ] {
				images++
				return true
			}
			switch typ {
			case "text", "", "input_text", "output_text":
				c.add(block.Get("text"))
			case "thinking":
				c.add(block.Get("thinking"))
			case "refusal":
				// Responses API output block: {"type":"refusal","refusal":...}
				c.add(block.Get("refusal"))
			case "tool_use", "function_call":
				c.addRaw(block.Get("input"))
				c.add(block.Get("arguments"))
			case "tool_result", "function_call_output":
				images += c.content(block.Get("content"))
				c.add(block.Get("output"))
			}
			return true
		})
	}
	return images
}

// delta handles a streaming delta object (OpenAI delta / Anthropic delta) or
// a full message object: the text fields of every flavour either may carry.
func (c *collector) delta(r gjson.Result) {
	if !r.Exists() {
		return
	}
	if r.Type == gjson.String {
		c.add(r)
		return
	}
	c.content(r.Get("content"))
	c.add(r.Get("text"))
	c.add(r.Get("reasoning_content"))
	c.add(r.Get("reasoning"))
	c.add(r.Get("thinking"))
	// OpenAI refusal: message.refusal / delta.refusal (content is null then)
	c.add(r.Get("refusal"))
	c.add(r.Get("partial_json"))
	c.toolCalls(r.Get("tool_calls"))
	// legacy function calls: arguments sit under function_call
	c.add(r.Get("function_call.arguments"))
}

// toolCalls collects the serialized arguments of every tool call in an
// array (OpenAI nesting under function, Responses flat).
func (c *collector) toolCalls(tcs gjson.Result) {
	if !tcs.IsArray() {
		return
	}
	tcs.ForEach(func(_, tc gjson.Result) bool {
		c.add(tc.Get("function.arguments"))
		c.add(tc.Get("arguments"))
		return true
	})
}
