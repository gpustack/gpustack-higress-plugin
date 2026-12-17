// GPUStack-local tests (no upstream counterpart) for payload_dialect.go.

package provider

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const (
	sglangEmbeddings = `{"model":"m","input":[{"text":"what is this","image":"http://i/1.png"},{"image":"http://i/2.png"}],"dimensions":4}`
	vllmEmbeddings   = `{"model":"m","messages":[[{"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"http://i/1.png"}}]}],[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://i/2.png"}}]}]],"dimensions":4}`
)

func convert(t *testing.T, engine Engine, apiName ApiName, body string) string {
	t.Helper()
	out, err := normalizeEnginePayload(engine, payloadDialectOf(apiName), []byte(body))
	require.NoError(t, err)
	return string(out)
}

func TestEmbeddingsDialect(t *testing.T) {
	t.Run("SGLang input becomes vLLM conversations", func(t *testing.T) {
		got := convert(t, EngineVllm, ApiNameEmbeddings, sglangEmbeddings)
		require.JSONEq(t, vllmEmbeddings, got)
		// And back: the round trip is the shape each engine declares, with
		// the text parts joined rather than kept apart.
		back := convert(t, EngineSglang, ApiNameEmbeddings, got)
		require.JSONEq(t, sglangEmbeddings, back)
	})

	t.Run("already in the engine's shape: byte for byte", func(t *testing.T) {
		require.Equal(t, sglangEmbeddings, convert(t, EngineSglang, ApiNameEmbeddings, sglangEmbeddings))
		require.Equal(t, vllmEmbeddings, convert(t, EngineVllm, ApiNameEmbeddings, vllmEmbeddings))
	})

	t.Run("the plain text shapes both engines accept are left alone", func(t *testing.T) {
		for _, engine := range []Engine{EngineVllm, EngineSglang} {
			for _, body := range []string{
				`{"model":"m","input":"a"}`,
				`{"model":"m","input":["a","b"]}`,
				// A chat messages list is not the embeddings dialect.
				`{"model":"m","messages":[{"role":"user","content":"a"}]}`,
				`{"model":"m","input":[]}`,
				`{"model":"m","messages":[]}`,
			} {
				require.Equal(t, body, convert(t, engine, ApiNameEmbeddings, body), "%s on %s", body, engine)
			}
		}
	})

	t.Run("text parts are joined, a string image_url is read", func(t *testing.T) {
		got := convert(t, EngineSglang, ApiNameEmbeddings,
			`{"model":"m","messages":[[{"role":"user","content":[{"type":"text","text":"a"},{"type":"text","text":"b"},{"type":"image_url","image_url":"http://i/1.png"}]},{"role":"assistant","content":"c"}]]}`)
		require.JSONEq(t, `{"model":"m","input":[{"text":"a\nb\nc","image":"http://i/1.png"}]}`, got)
	})

	t.Run("an explicitly empty text survives as \"text\":\"\"", func(t *testing.T) {
		got := convert(t, EngineVllm, ApiNameEmbeddings, `{"model":"m","input":[{"text":"","image":"http://i/1.png"}]}`)
		require.True(t, gjson.Get(got, "messages.0.0.content.0.text").Exists(), got)
		require.Equal(t, "", gjson.Get(got, "messages.0.0.content.0.text").String(), got)
		require.Equal(t, "http://i/1.png", gjson.Get(got, "messages.0.0.content.1.image_url.url").String(), got)
	})

	// Not representable: the whole body stays, so the engine's own 422 names
	// the problem instead of the gateway dropping a part on the way through.
	t.Run("not representable: the body is left alone", func(t *testing.T) {
		for _, body := range []string{
			// Two images in one conversation: an SGLang item carries one.
			`{"model":"m","messages":[[{"role":"user","content":[{"type":"image_url","image_url":{"url":"a"}},{"type":"image_url","image_url":{"url":"b"}}]}]]}`,
			// A part type SGLang's item has no slot for.
			`{"model":"m","messages":[[{"role":"user","content":[{"type":"video_url","video_url":"v"}]}]]}`,
		} {
			require.Equal(t, body, convert(t, EngineSglang, ApiNameEmbeddings, body), body)
		}
		for _, body := range []string{
			// A member of the message, the part or the image_url object that
			// the SGLang item has no slot for: deleting `messages` would
			// take it with it.
			`{"model":"m","messages":[[{"role":"user","name":"n","content":[{"type":"text","text":"a"}]}]]}`,
			`{"model":"m","messages":[[{"role":"user","content":[{"type":"text","text":"a","cache_control":{}}]}]]}`,
			`{"model":"m","messages":[[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://i/1.png","detail":"high"}}]}]]}`,
			// A member vLLM's message has no place for.
			`{"model":"m","input":[{"text":"a","weight":2}]}`,
			`{"model":"m","input":[{"text":"a"},3]}`,
			`{"model":"m","input":{}}`,
		} {
			require.Equal(t, body, convert(t, EngineVllm, ApiNameEmbeddings, body), body)
		}
	})

	// Position is kept on both sides of the first item: a dropped leading
	// string would shift every embedding index after it.
	t.Run("strings next to items become text-only conversations, in place", func(t *testing.T) {
		got := convert(t, EngineVllm, ApiNameEmbeddings, `{"model":"m","input":["lead",{"text":"a","image":"i"},"tail"]}`)
		require.Equal(t, int64(3), gjson.Get(got, "messages.#").Int(), got)
		require.Equal(t, "lead", gjson.Get(got, "messages.0.0.content.0.text").String(), got)
		require.Equal(t, "i", gjson.Get(got, "messages.1.0.content.1.image_url.url").String(), got)
		require.Equal(t, "tail", gjson.Get(got, "messages.2.0.content.0.text").String(), got)
		require.False(t, gjson.Get(got, "input").Exists(), got)
	})
}

func TestRerankDialect(t *testing.T) {
	sglangRerank := `{"model":"m","query":[{"type":"text","text":"q"}],"documents":[[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"http://i/1.png"}}],"plain doc"],"top_n":2}`
	vllmRerank := `{"model":"m","query":{"content":[{"type":"text","text":"q"}]},"documents":[{"content":[{"type":"text","text":"a"},{"type":"image_url","image_url":{"url":"http://i/1.png"}}]},"plain doc"],"top_n":2}`

	t.Run("SGLang items become vLLM wrappers; the explicit return_documents stays", func(t *testing.T) {
		got := convert(t, EngineVllm, ApiNameCohereV1Rerank, sglangRerank)
		require.JSONEq(t, vllmRerank, got)
		// And back, minus the member SGLang older releases need.
		back := convert(t, EngineSglang, ApiNameCohereV1Rerank, got)
		require.JSONEq(t, sglangRerank[:len(sglangRerank)-1]+`,"return_documents":false}`, back)
	})

	t.Run("the text shape is left alone, return_documents included", func(t *testing.T) {
		for _, engine := range []Engine{EngineVllm, EngineSglang} {
			for _, api := range []ApiName{ApiNameCohereV1Rerank, ApiNameCohereV2Rerank} {
				for _, body := range []string{
					`{"model":"m","query":"q","documents":["a","b"]}`,
					`{"model":"m","query":"q","documents":[]}`,
					`{"model":"m","query":{"content":"not an array"},"documents":[{"content":"x"}]}`,
				} {
					require.Equal(t, body, convert(t, engine, api, body), "%s on %s", body, engine)
				}
			}
		}
		// Already in the engine's shape: nothing added -- except the SGLang
		// default, which is about the body being multimodal, not about this
		// pass having converted it: a native multimodal body gets it too, or
		// an older SGLang fails serializing the echoed documents.
		require.Equal(t, vllmRerank, convert(t, EngineVllm, ApiNameCohereV1Rerank, vllmRerank))
		require.JSONEq(t, strings.TrimSuffix(sglangRerank, "}")+`,"return_documents":false}`,
			convert(t, EngineSglang, ApiNameCohereV2Rerank, sglangRerank))
		// Native multimodal by the query alone is enough; text-only is not.
		require.Equal(t, `{"model":"m","query":"q","documents":[{"content":"x"}],"return_documents":true}`,
			convert(t, EngineSglang, ApiNameCohereV1Rerank, `{"model":"m","query":"q","documents":[{"content":"x"}],"return_documents":true}`))
		require.JSONEq(t, `{"model":"m","query":[{"type":"text","text":"q"}],"return_documents":false}`,
			convert(t, EngineSglang, ApiNameCohereV1Rerank, `{"model":"m","query":[{"type":"text","text":"q"}]}`))
	})

	t.Run("a wrapper carrying more than content leaves the whole body alone", func(t *testing.T) {
		// Checked before anything is rewritten: the good document is not
		// unwrapped either.
		body := `{"model":"m","query":{"content":[{"type":"text","text":"q"}]},"documents":[{"content":[{"type":"text","text":"a"}]},{"content":[{"type":"text","text":"b"}],"score":1}]}`
		require.Equal(t, body, convert(t, EngineSglang, ApiNameCohereV1Rerank, body))
	})

	t.Run("an explicit return_documents is the client's decision", func(t *testing.T) {
		got := convert(t, EngineSglang, ApiNameCohereV1Rerank, `{"model":"m","query":{"content":[{"type":"text","text":"q"}]},"return_documents":true}`)
		require.True(t, gjson.Get(got, "return_documents").Bool(), got)
		require.Equal(t, `["q"]`[:0]+`[{"type":"text","text":"q"}]`, gjson.Get(got, "query").Raw, got)
	})
}

func TestPayloadDialectOf(t *testing.T) {
	require.Equal(t, dialectEmbeddings, payloadDialectOf(ApiNameEmbeddings))
	require.Equal(t, dialectRerank, payloadDialectOf(ApiNameCohereV1Rerank))
	require.Equal(t, dialectRerank, payloadDialectOf(ApiNameCohereV2Rerank))
	// /v2/rerank reaches a non-original entry with no apiName: the path says
	// what it is. Nothing else is guessed from a path.
	// Nothing is guessed from a path: an unclaimed path has no dialect.
	require.Equal(t, dialectNone, payloadDialectOf(""))
	require.Equal(t, dialectNone, payloadDialectOf(ApiNameChatCompletion))
}

func TestEnginePayloadGates(t *testing.T) {
	for _, body := range []string{sglangEmbeddings, vllmEmbeddings, `not json`, `[1]`, ``} {
		for _, dialect := range []payloadDialect{dialectEmbeddings, dialectRerank} {
			// No engine, no dialect: untouched, whatever the body.
			for _, engine := range []Engine{EngineNone, EngineVllm, EngineSglang} {
				out, err := normalizeEnginePayload(engine, dialectNone, []byte(body))
				require.NoError(t, err)
				require.Equal(t, body, string(out))
			}
			out, err := normalizeEnginePayload(EngineNone, dialect, []byte(body))
			require.NoError(t, err)
			require.Equal(t, body, string(out))
			// A body that is not a JSON object is not a member carrier.
			if body != sglangEmbeddings && body != vllmEmbeddings {
				out, err = normalizeEnginePayload(EngineVllm, dialect, []byte(body))
				require.NoError(t, err)
				require.Equal(t, body, string(out))
			}
		}
	}
}

// The retry replays the body saved before the body phase; the conversion is
// re-applied there by shape, so an already-converted body is left as is.
func TestReapplyEngineDialect(t *testing.T) {
	vllmRerank := `{"model":"m","query":{"content":[{"type":"text","text":"q"}]},"documents":[{"content":[{"type":"text","text":"a"}]}]}`
	c := &ProviderConfig{engine: EngineSglang}
	out := c.reapplyEngineDialect(ApiNameCohereV1Rerank, []byte(vllmRerank))
	require.Equal(t, "q", gjson.GetBytes(out, "query.0.text").String(), "%s", out)
	require.Equal(t, "a", gjson.GetBytes(out, "documents.0.0.text").String(), "%s", out)
	out = c.reapplyEngineDialect(ApiNameCohereV2Rerank, []byte(vllmRerank))
	require.Equal(t, "q", gjson.GetBytes(out, "query.0.text").String(), "%s", out)
	// Blind re-application: the converted body is already in the shape.
	require.Equal(t, string(out), string(c.reapplyEngineDialect(ApiNameCohereV2Rerank, out)))
	// A provider without an engine has nothing to re-apply.
	require.Equal(t, vllmRerank, string((&ProviderConfig{}).reapplyEngineDialect(ApiNameCohereV1Rerank, []byte(vllmRerank))))
}
