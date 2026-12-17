// GPUStack-local file (no upstream counterpart): engine payload dialects.
//
// `upstreamProtocols` decides between protocol families (OpenAI vs Anthropic);
// `engine` decides inside one family, where vLLM and SGLang both serve an
// OpenAI-shaped path but disagree about the multimodal body of it
// (gpustack/gpustack#7189). A client that learned "this model is vLLM" from
// /v1/models?with_meta sends vLLM's shape; a client that guesses, or a route
// whose targets moved, sends the other one. This file turns one into the
// other, keyed off the active provider's engine:
//
//	/v1/embeddings   vLLM    messages: [[{role, content: [parts]}]]
//	                  SGLang  input:    [{text, image}]
//	/v1/rerank       vLLM    query / documents items wrapped as {content: [parts]}
//	/v2/rerank       SGLang  query / documents items passed as [parts] directly;
//	                  older releases also need return_documents: false
//
// Three rules keep it from being a second parser. (1) Shape decides, never
// the key alone: the plain text shapes both engines accept -- `input` as a
// string or a list of strings, a string `query` / string `documents` -- are
// left byte for byte. (2) A body is only converted when it is representable
// in the target dialect; anything that is not (a part type the other engine
// has no slot for, two images in one SGLang item, an unknown member) leaves
// the whole body alone, so the engine's own 422 says what is wrong instead
// of the gateway dropping data on its way through. (3) Conversion is
// idempotent: the output is in the engine's shape, which the detection for
// the other direction does not match -- so it can run ahead of a pipeline
// that may run it again, and the retry path can re-apply it blind.
//
// Only the two multimodal payloads are covered. Text-only requests need
// nothing, video generation flags differ per release rather than per engine,
// and a wrong guess there would rewrite a body that was correct.

package provider

import (
	"encoding/json"
	"strings"

	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// The second rerank spelling. core routes "/rerank" with versions /v1 and
// /v2 like a model path (gpustack/gpustack gw_utils, openai_model_prefixes),
// and the two share a body; the shared classifier knows /v1 alone. The
// gpustack-model provider claims the name (GetApiName), and main.go's claim
// fallback honors it for a non-original entry -- without an apiName the
// framework never reads the body, and there would be nothing to convert.
const (
	ApiNameCohereV2Rerank ApiName = "cohere/v2/rerank"
	PathCohereV2Rerank            = "/v2/rerank"
)

type payloadDialect int

const (
	dialectNone payloadDialect = iota
	dialectEmbeddings
	dialectRerank
)

// payloadDialectOf names the dialect a request is written in, by apiName.
func payloadDialectOf(apiName ApiName) payloadDialect {
	switch apiName {
	case ApiNameEmbeddings:
		return dialectEmbeddings
	case ApiNameCohereV1Rerank, ApiNameCohereV2Rerank:
		return dialectRerank
	}
	return dialectNone
}

// normalizeEnginePayload converts body into the dialect `engine` reads, for
// the multimodal payload `dialect` names. Returns the input unchanged when
// there is nothing to do; an error is a write failure on a body that did need
// converting, which the caller treats the same way (the engine answers).
func normalizeEnginePayload(engine Engine, dialect payloadDialect, body []byte) ([]byte, error) {
	if engine == EngineNone || dialect == dialectNone || !gjson.ParseBytes(body).IsObject() {
		return body, nil
	}
	switch dialect {
	case dialectEmbeddings:
		return normalizeEmbeddingsDialect(engine, body)
	case dialectRerank:
		return normalizeRerankDialect(engine, body)
	}
	return body, nil
}

// reapplyEngineDialect is the retry path's copy: sendRetryRequest replays
// the body saved before the body phase, which predates the conversion.
func (c *ProviderConfig) reapplyEngineDialect(apiName ApiName, body []byte) []byte {
	out, err := normalizeEnginePayload(c.engine, payloadDialectOf(apiName), body)
	if err != nil {
		log.Warnf("[gpustackModelProvider] could not re-apply the %s payload dialect on retry: %v", c.engine, err)
		return body
	}
	return out
}

// --- embeddings -----------------------------------------------------------

// The vLLM shape is the chat one: a list of conversations, each a list of
// messages with content parts, one embedding per conversation. The SGLang
// shape is a flat list of {text, image} items, one embedding per item; it has
// no role and one image at most.
type vllmContentPart struct {
	Type string `json:"type"`
	// A pointer: an explicitly empty text must survive as `"text":""` --
	// with omitempty on a string it would be dropped and vLLM would reject
	// a text part without its text.
	Text     *string       `json:"text,omitempty"`
	ImageURL *vllmImageURL `json:"image_url,omitempty"`
}

type vllmImageURL struct {
	URL string `json:"url"`
}

type vllmChatMessage struct {
	Role    string            `json:"role"`
	Content []vllmContentPart `json:"content"`
}

func normalizeEmbeddingsDialect(engine Engine, body []byte) ([]byte, error) {
	if engine == EngineVllm {
		return sglangEmbeddingsToVllm(body)
	}
	return vllmEmbeddingsToSglang(body)
}

// textConversation is the vLLM form of a text-only input.
func textConversation(text string) []vllmChatMessage {
	return []vllmChatMessage{{Role: "user", Content: []vllmContentPart{{Type: "text", Text: &text}}}}
}

// sglangEmbeddingsToVllm turns `input: [{text, image}]` into one
// single-message conversation per item, text part before image part (the
// SGLang item has no order of its own; the prompt then the picture is the
// reading order a template expects). A list of strings alone is the plain
// OpenAI shape and stays; strings next to items become text-only
// conversations so one list does not mix two shapes.
func sglangEmbeddingsToVllm(body []byte) ([]byte, error) {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body, nil
	}
	var conversations [][]vllmChatMessage
	sawItem, ok := false, true
	input.ForEach(func(_, item gjson.Result) bool {
		switch {
		case item.IsObject():
			sawItem = true
			text, image := "", ""
			hasText, hasImage := false, false
			item.ForEach(func(k, v gjson.Result) bool {
				switch k.String() {
				case "text":
					text, hasText = v.String(), true
				case "image":
					image, hasImage = v.String(), true
				default:
					ok = false
				}
				return ok
			})
			if !ok {
				return false
			}
			content := make([]vllmContentPart, 0, 2)
			if hasText {
				content = append(content, vllmContentPart{Type: "text", Text: &text})
			}
			if hasImage {
				content = append(content, vllmContentPart{Type: "image_url", ImageURL: &vllmImageURL{URL: image}})
			}
			conversations = append(conversations, []vllmChatMessage{{Role: "user", Content: content}})
		case item.Type == gjson.String:
			// Position is kept: a string ahead of the first item is an input
			// like any other, and dropping it would shift every embedding
			// index after it.
			conversations = append(conversations, textConversation(item.String()))
		default:
			ok = false
			return false
		}
		return true
	})
	if !ok || !sawItem {
		return body, nil
	}
	raw, err := json.Marshal(conversations)
	if err != nil {
		return body, err
	}
	out, err := sjson.SetRawBytes(body, "messages", raw)
	if err != nil {
		return body, err
	}
	return sjson.DeleteBytes(out, "input")
}

// imageURL reads an image_url part, which the chat shape allows as either a
// string or {url}. An object carrying more than the url (detail, for one)
// has no slot in the SGLang item and is not representable.
func imageURL(part gjson.Result) (string, bool) {
	u := part.Get("image_url")
	switch {
	case u.Type == gjson.String:
		return u.String(), true
	case u.IsObject() && onlyMembers(u, "url"):
		return u.Get("url").String(), true
	}
	return "", false
}

// onlyMembers reports whether the object has no member outside allowed.
func onlyMembers(object gjson.Result, allowed ...string) bool {
	ok := true
	object.ForEach(func(k, _ gjson.Result) bool {
		for _, a := range allowed {
			if k.String() == a {
				return true
			}
		}
		ok = false
		return false
	})
	return ok
}

// vllmEmbeddingsToSglang turns `messages: [[...]]` into one item per
// conversation: the text parts joined with newlines, the single image. A
// conversation with two images, a part of another type, or anything the item
// has no slot for -- a message member other than role and content, a part
// member beyond its own two, an image_url object carrying more than the
// url -- is not representable and leaves the body alone, since deleting
// `messages` would take those members with it. A plain chat `messages` (a
// list of objects) is not this dialect at all and is left alone too.
func vllmEmbeddingsToSglang(body []byte) ([]byte, error) {
	messages := gjson.GetBytes(body, "messages")
	if !messages.IsArray() {
		return body, nil
	}
	items := make([]map[string]string, 0)
	sawConversation := false
	ok := true
	messages.ForEach(func(_, conversation gjson.Result) bool {
		if !conversation.IsArray() {
			ok = false
			return false
		}
		sawConversation = true
		texts := make([]string, 0)
		image, images := "", 0
		conversation.ForEach(func(_, message gjson.Result) bool {
			if !message.IsObject() || !onlyMembers(message, "role", "content") {
				ok = false
				return false
			}
			content := message.Get("content")
			if content.IsArray() {
				content.ForEach(func(_, part gjson.Result) bool {
					if !part.IsObject() {
						ok = false
						return false
					}
					switch part.Get("type").String() {
					case "text":
						if !onlyMembers(part, "type", "text") {
							ok = false
							return false
						}
						texts = append(texts, part.Get("text").String())
					case "image_url":
						if !onlyMembers(part, "type", "image_url") {
							ok = false
							return false
						}
						var representable bool
						if image, representable = imageURL(part); !representable {
							ok = false
							return false
						}
						images++
					default:
						ok = false
						return false
					}
					return true
				})
			} else if content.Type == gjson.String {
				texts = append(texts, content.String())
			} else {
				ok = false
			}
			return ok
		})
		if !ok || images > 1 {
			ok = false
			return false
		}
		item := map[string]string{}
		if len(texts) > 0 {
			item["text"] = strings.Join(texts, "\n")
		}
		if images == 1 {
			item["image"] = image
		}
		if len(item) == 0 {
			ok = false
			return false
		}
		items = append(items, item)
		return true
	})
	if !ok || !sawConversation {
		return body, nil
	}
	raw, err := json.Marshal(items)
	if err != nil {
		return body, err
	}
	out, err := sjson.SetRawBytes(body, "input", raw)
	if err != nil {
		return body, err
	}
	return sjson.DeleteBytes(out, "messages")
}

// --- rerank ---------------------------------------------------------------

// isContentWrapper reports the vLLM item shape: an object whose only member
// is the content array. A wrapper carrying anything else is not
// representable -- see rerankWrappersRepresentable.
func isContentWrapper(item gjson.Result) bool {
	return item.IsObject() && onlyMembers(item, "content") && item.Get("content").IsArray()
}

// rerankWrappersRepresentable reports whether every object item of the
// rerank body can be unwrapped without loss, for the direction that drops
// the envelope: a wrapper with members besides `content` would lose them.
// Checked over the whole body before anything is rewritten, so a single bad
// item leaves the body as received instead of a half-converted one.
func rerankWrappersRepresentable(body []byte) bool {
	representable := true
	check := func(item gjson.Result) bool {
		if item.IsObject() && item.Get("content").IsArray() && !onlyMembers(item, "content") {
			representable = false
		}
		return representable
	}
	if !check(gjson.GetBytes(body, "query")) {
		return false
	}
	gjson.GetBytes(body, "documents").ForEach(func(_, document gjson.Result) bool {
		return check(document)
	})
	return representable
}

func wrapContent(parts []byte) []byte {
	wrapped := make([]byte, 0, len(parts)+12)
	wrapped = append(wrapped, `{"content":`...)
	wrapped = append(wrapped, parts...)
	return append(wrapped, '}')
}

// normalizeRerankDialect wraps or unwraps query and each document. The parts
// themselves are opaque: both engines take the same content parts, they only
// disagree about the envelope. A string query or string documents are the
// text shape and stay. For SGLang, a multimodal body without an explicit
// return_documents gets false -- whether this pass converted it or it
// arrived native: older releases fail to serialize the echoed documents in
// the response; an explicit value is the client's decision.
func normalizeRerankDialect(engine Engine, body []byte) ([]byte, error) {
	if engine == EngineSglang && !rerankWrappersRepresentable(body) {
		return body, nil
	}
	out := body
	multimodal := false
	var err error

	query := gjson.GetBytes(out, "query")
	switch {
	case engine == EngineVllm && query.IsArray():
		out, err = sjson.SetRawBytes(out, "query", wrapContent([]byte(query.Raw)))
		multimodal = true
	case engine == EngineSglang && isContentWrapper(query):
		out, err = sjson.SetRawBytes(out, "query", []byte(query.Get("content").Raw))
		multimodal = true
	case engine == EngineSglang && query.IsArray():
		// Already native: nothing to unwrap, but it is a multimodal body,
		// and the return_documents default below is about the body, not
		// about whether this pass converted it.
		multimodal = true
	}
	if err != nil {
		return body, err
	}

	if documents := gjson.GetBytes(out, "documents"); documents.IsArray() {
		converted := make([]json.RawMessage, 0)
		changed := false
		documents.ForEach(func(_, document gjson.Result) bool {
			switch {
			case engine == EngineVllm && document.IsArray():
				converted = append(converted, json.RawMessage(wrapContent([]byte(document.Raw))))
				changed, multimodal = true, true
			case engine == EngineSglang && isContentWrapper(document):
				converted = append(converted, json.RawMessage(document.Get("content").Raw))
				changed, multimodal = true, true
			case engine == EngineSglang && document.IsArray():
				converted = append(converted, json.RawMessage(document.Raw))
				multimodal = true
			default:
				converted = append(converted, json.RawMessage(document.Raw))
			}
			return true
		})
		if changed {
			raw, err := json.Marshal(converted)
			if err != nil {
				return body, err
			}
			if out, err = sjson.SetRawBytes(out, "documents", raw); err != nil {
				return body, err
			}
		}
	}

	if engine == EngineSglang && multimodal && !gjson.GetBytes(out, "return_documents").Exists() {
		out, err = sjson.SetBytes(out, "return_documents", false)
	}
	return out, err
}
