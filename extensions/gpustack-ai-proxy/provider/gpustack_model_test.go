// GPUStack-local tests (no upstream counterpart) for gpustack_model.go.
//
// The end-to-end behaviour on the in-process wasm host lives in the
// package-main gpustack_model_integration_test.go; what is pinned here is
// everything reachable without one.

package provider

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmhost "github.com/higress-group/wasm-go/pkg/test"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

// createForTest parses and builds the provider the way the plugin does.
func createForTest(t *testing.T, typ string, extra string) Provider {
	t.Helper()
	c := &ProviderConfig{}
	c.FromJson(gjson.Parse(`{"id":"p","type":"` + typ + `","apiTokens":["sk-x"]` + extra + `}`))
	if err := c.Validate(); err != nil {
		t.Fatalf("%s: config rejected: %v", typ, err)
	}
	p, err := CreateProvider(*c)
	if err != nil {
		t.Fatalf("%s: CreateProvider: %v", typ, err)
	}
	return p
}

// baseOf returns the base provider behind either gpustack-model shape.
func baseOf(p Provider) *gpustackModelProvider {
	switch v := p.(type) {
	case *gpustackModelProvider:
		return v
	case *gpustackModelAnthropicProvider:
		return v.gpustackModelProvider
	}
	return nil
}

// gpustackModelForTest builds the provider the way the plugin does and
// returns its base half, which carries the config; the shape (translating or
// not) is asserted separately.
func gpustackModelForTest(t *testing.T, extra string) *gpustackModelProvider {
	t.Helper()
	p := createForTest(t, providerTypeGpustackModel, extra)
	base := baseOf(p)
	require.NotNil(t, base, "CreateProvider returned %T, want a gpustack-model provider", p)
	return base
}

func TestGpustackModelCreateProvider(t *testing.T) {
	got := gpustackModelForTest(t, "")
	assert.Equal(t, providerTypeGpustackModel, got.GetProviderType())
	// The context cache is nil unless the entry configures a context file,
	// exactly as on the openai entry (createContextCache).
	assert.Equal(t, PathSystemone, got.config.capabilities[string(ApiNameSystemone)])
}

// The capability set with upstreamProtocols absent is openai's default set
// plus both Anthropic surfaces and the decision contract -- what a
// both-protocols deployment had while it rode `type: openai` with core's
// Anthropic top-up. The OpenAI part is a copy (see the file comment), so a
// drift in either direction is a surprise worth a test failure: a key missing
// here removes an API a self-hosted engine serves, an extra one declares
// something it does not.
func TestGpustackModelCapabilitiesAreOpenAIPlusSystemone(t *testing.T) {
	want := (&openaiProviderInitializer{}).DefaultCapabilities()
	want[string(ApiNameSystemone)] = PathSystemone
	want[string(ApiNameAnthropicMessages)] = PathAnthropicMessages
	want[string(ApiNameAnthropicCountTokens)] = PathAnthropicMessagesCountTokens
	assert.Equal(t, want, gpustackModelForTest(t, "").config.capabilities)
}

// upstreamProtocols picks the families whose defaults are loaded; explicit
// capabilities are honoured on top and never removed.
func TestGpustackModelCapabilitiesFollowUpstreamProtocols(t *testing.T) {
	openaiOnly := gpustackModelForTest(t, `,"upstreamProtocols":["openai"]`).config.capabilities
	assert.Equal(t, PathOpenAIChatCompletions, openaiOnly[string(ApiNameChatCompletion)])
	assert.Equal(t, PathSystemone, openaiOnly[string(ApiNameSystemone)])
	assert.NotContains(t, openaiOnly, string(ApiNameAnthropicMessages))

	anthropicOnly := gpustackModelForTest(t, `,"upstreamProtocols":["anthropic"]`)
	assert.Equal(t, map[string]string{
		string(ApiNameAnthropicMessages):    PathAnthropicMessages,
		string(ApiNameAnthropicCountTokens): PathAnthropicMessagesCountTokens,
		string(ApiNameSystemone):            PathSystemone,
	}, anthropicOnly.config.capabilities)
	assert.True(t, anthropicOnly.config.translatesOpenAIToClaude())

	// An explicit entry survives: here it also turns translation off, since
	// declaring chat completions native is the more specific statement.
	explicit := gpustackModelForTest(t,
		`,"upstreamProtocols":["anthropic"],"capabilities":{"openai/v1/chatcompletions":"/v1/chat/completions"}`)
	assert.Equal(t, "/v1/chat/completions", explicit.config.capabilities[string(ApiNameChatCompletion)])
	assert.False(t, explicit.config.translatesOpenAIToClaude())
}

// A configured entry may top up or override capabilities (core adds the
// Anthropic surfaces for native_anthropic_api); the defaults fill the rest.
func TestGpustackModelConfiguredCapabilitiesTopUp(t *testing.T) {
	got := gpustackModelForTest(t, `,"capabilities":{"anthropic/v1/messages":"/v1/messages","cohere/v2/rerank":"/v1/rerank"}`).config.capabilities
	assert.Equal(t, "/v1/messages", got["anthropic/v1/messages"])
	// The second rerank spelling is in the parser's allowlist, so an
	// explicit mapping for it survives the parse.
	assert.Equal(t, "/v1/rerank", got[string(ApiNameCohereV2Rerank)])
	assert.Equal(t, PathOpenAIEmbeddings, got[string(ApiNameEmbeddings)])
}

// Anthropic-only is the one state that gets the translating shape: it carries
// both the OpenAI-to-Claude direction and the refusal of the endpoints the
// engine has no route for. Declaring chat completions native turns off the
// translation alone -- the shape stays, since the refusal must not -- and so
// does protocol original; everything else is the base.
func TestGpustackModelCreateProviderPicksTheTranslatingType(t *testing.T) {
	cases := map[string]struct {
		extra      string
		wrapper    bool
		translates bool
	}{
		"absent":                   {``, false, false},
		"openai only":              {`,"upstreamProtocols":["openai"]`, false, false},
		"both":                     {`,"upstreamProtocols":["openai","anthropic"]`, false, false},
		"anthropic only":           {`,"upstreamProtocols":["anthropic"]`, true, true},
		"anthropic, chat declared": {`,"upstreamProtocols":["anthropic"],"capabilities":{"openai/v1/chatcompletions":"/v1/chat/completions"}`, true, false},
		// protocol original returns from the body phase before any transform;
		// translating there would rewrite the path and leave the body OpenAI.
		"anthropic, protocol original": {`,"upstreamProtocols":["anthropic"],"protocol":"original"`, true, false},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			p := createForTest(t, providerTypeGpustackModel, c.extra)
			m, wrapper := p.(*gpustackModelAnthropicProvider)
			assert.Equal(t, c.wrapper, wrapper, "%T", p)
			assert.Equal(t, c.translates, baseOf(p).config.translatesOpenAIToClaude())
			if wrapper {
				// The refusal rides the shape whatever the translation does.
				assert.True(t, m.refuses(ApiNameModels))
				assert.False(t, m.refuses(ApiNameChatCompletion))
				assert.False(t, m.refuses(ApiNameAnthropicMessages))
			}
			// The name is the type's, whichever mode it is in.
			assert.Equal(t, providerTypeGpustackModel, p.GetProviderType())
		})
	}
}

// The translating provider implements the response handlers -- that is what
// makes the framework read the response body for the reverse conversion --
// and the base one does not, so an OpenAI-native deployment never pays for
// response buffering.
func TestGpustackModelResponseHandlersOnlyWhenTranslating(t *testing.T) {
	base := Provider(gpustackModelForTest(t, ""))
	_, baseBody := base.(TransformResponseBodyHandler)
	_, baseStream := base.(StreamingResponseBodyHandler)
	assert.False(t, baseBody || baseStream)

	translating := createForTest(t, providerTypeGpustackModel, `,"upstreamProtocols":["anthropic"]`)
	_, body := translating.(TransformResponseBodyHandler)
	_, stream := translating.(StreamingResponseBodyHandler)
	assert.True(t, body && stream)
}

// The Claude response conversion reached through the composition: a Claude
// message comes back as an OpenAI chat completion, a Claude SSE stream as
// OpenAI chunks, and anything but the translated direction is returned as is.
// claude.go makes no proxywasm calls, so this runs without a VM.
func TestGpustackModelAnthropicResponseConversion(t *testing.T) {
	p := createForTest(t, providerTypeGpustackModel, `,"upstreamProtocols":["anthropic"]`).(*gpustackModelAnthropicProvider)
	ctx := newMockMultipartHttpContext()

	claude := `{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[{"type":"text","text":"Hello"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":7,"output_tokens":2}}`
	out, err := p.TransformResponseBody(ctx, ApiNameChatCompletion, []byte(claude))
	assert.NoError(t, err)
	assert.Equal(t, "chat.completion", gjson.GetBytes(out, "object").String(), "%s", out)
	assert.Equal(t, "Hello", gjson.GetBytes(out, "choices.0.message.content").String(), "%s", out)
	assert.Equal(t, int64(7), gjson.GetBytes(out, "usage.prompt_tokens").Int(), "%s", out)
	assert.Equal(t, "stop", gjson.GetBytes(out, "choices.0.finish_reason").String(), "%s", out)

	// Native Claude response: untouched.
	same, err := p.TransformResponseBody(ctx, ApiNameAnthropicMessages, []byte(claude))
	assert.NoError(t, err)
	assert.Equal(t, claude, string(same))

	// Stream: message_start, a text delta, the usage-bearing message_delta,
	// message_stop -> OpenAI chunks carrying the content, the finish reason
	// and the terminal marker.
	events := "event: message_start\n" +
		`data: {"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"m","content":[],"stop_reason":null,"usage":{"input_tokens":7,"output_tokens":1}}}` + "\n\n" +
		"event: content_block_start\n" +
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}` + "\n\n" +
		"event: content_block_delta\n" +
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello"}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":2}}` + "\n\n" +
		"event: message_stop\n" +
		`data: {"type":"message_stop"}` + "\n\n"
	chunk, err := p.OnStreamingResponseBody(ctx, ApiNameChatCompletion, []byte(events), true)
	assert.NoError(t, err)
	assert.Contains(t, string(chunk), `"content":"Hello"`, "%s", chunk)
	assert.Contains(t, string(chunk), `"finish_reason":"stop"`, "%s", chunk)
	assert.Contains(t, string(chunk), `"prompt_tokens":7`, "%s", chunk)
	// The terminal marker is the wrapper's, appended once on the last
	// chunk: the claude converter does not emit it (Anthropic SSE ends with
	// message_stop) and main.go's handler branch returns its output as is.
	assert.Equal(t, 1, strings.Count(string(chunk), "data: [DONE]"), "%s", chunk)

	// A native Claude stream is passed through byte for byte.
	same, err = p.OnStreamingResponseBody(ctx, ApiNameAnthropicMessages, []byte(events), true)
	assert.NoError(t, err)
	assert.Equal(t, events, string(same))
}

func TestGpustackModelGetApiNameClaimsSystemone(t *testing.T) {
	p := gpustackModelForTest(t, "")

	assert.Equal(t, ApiNameSystemone, p.GetApiName("/v1/systemone"))
	// Standard OpenAI paths keep the shared classification instead of an
	// empty claim, so body processing (duplicate-model rejection, strict
	// tool-call validation) stays on.
	assert.Equal(t, ApiNameChatCompletion, p.GetApiName("/v1/chat/completions"))
	assert.Equal(t, ApiNameModels, p.GetApiName("/v1/models"))
	assert.Equal(t, ApiNameGeminiGenerateContent, p.GetApiName("/v1beta/models/x:generateContent"))
	assert.Equal(t, ApiName(""), p.GetApiName("/v1/unknown"))
}

// An unknown type is still a config error: the type must not be registered
// through anything more permissive than the shared initializer map.
func TestGpustackModelUnknownTypeStillRejected(t *testing.T) {
	c := &ProviderConfig{}
	c.FromJson(gjson.Parse(`{"id":"p","type":"gpustack-modelx"}`))
	assert.Error(t, c.Validate())
}

// provider.context on the translating entry: the cache inserts after the
// transform, so the body is a Claude request and the insertion has to be
// Claude-shaped -- the top-level `system`, never a `system`-role message.
// Same host-emulator pattern as TestContextInsertionKeepsSglangPriority.
func TestGpustackModelAnthropicContextInsertion(t *testing.T) {
	proxywasm.SetVMContext(&hostVMContext{})
	host, status := wasmhost.NewTestHost(json.RawMessage(`{}`))
	defer host.Reset()
	require.Equal(t, types.OnPluginStartStatusOK, status)
	host.InitHttp()
	host.CallOnHttpRequestHeaders([][2]string{{":path", "/v1/chat/completions"}, {"content-type", "application/json"}})

	wasmhost.RunGoTest(t, func(t *testing.T) {
		p := createForTest(t, providerTypeGpustackModel, `,"upstreamProtocols":["anthropic"]`)
		m, ok := p.(*gpustackModelAnthropicProvider)
		require.True(t, ok, "CreateProvider returned %T", p)
		cache := &contextCache{loaded: true, content: "file context", config: &m.config}
		ctx := createHttpContext()

		insert := func(body string) []byte {
			cache.insertContext(ctx, p, cache.content, nil, []byte(body))
			got, err := proxywasm.GetHttpRequestBody(0, 1<<20)
			require.NoError(t, err)
			return got
		}

		// No system prompt: one is added at the top level, the message list
		// is untouched.
		got := insert(`{"model":"m","max_tokens":8,"messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, "file context", gjson.GetBytes(got, "system").String(), "%s", got)
		require.Equal(t, int64(1), gjson.GetBytes(got, "messages.#").Int(), "%s", got)
		require.Equal(t, "user", gjson.GetBytes(got, "messages.0.role").String(), "%s", got)
		require.Equal(t, int64(8), gjson.GetBytes(got, "max_tokens").Int(), "%s", got)

		// A string system prompt is kept, after the context.
		got = insert(`{"model":"m","system":"client","messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, "file context\nclient", gjson.GetBytes(got, "system").String(), "%s", got)

		// An array system prompt keeps its shape: a block is prepended.
		got = insert(`{"model":"m","system":[{"type":"text","text":"client"}],"messages":[{"role":"user","content":"hi"}]}`)
		require.Equal(t, int64(2), gjson.GetBytes(got, "system.#").Int(), "%s", got)
		require.Equal(t, "file context", gjson.GetBytes(got, "system.0.text").String(), "%s", got)
		require.Equal(t, "client", gjson.GetBytes(got, "system.1.text").String(), "%s", got)
	})

	// Chat declared native on the entry: the body is an OpenAI chat request
	// and gets the default insertion -- a system-role message, never a
	// Claude top-level system the OpenAI endpoint would not read.
	t.Run("with chat declared native the insertion is the OpenAI one", func(t *testing.T) {
		p := createForTest(t, providerTypeGpustackModel,
			`,"upstreamProtocols":["anthropic"],"capabilities":{"openai/v1/chatcompletions":"/v1/chat/completions"}`)
		m := p.(*gpustackModelAnthropicProvider)
		cache := &contextCache{loaded: true, content: "file context", config: &m.config}
		ctx := createHttpContext()
		cache.insertContext(ctx, p, cache.content, nil, []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`))
		got, err := proxywasm.GetHttpRequestBody(0, 1<<20)
		require.NoError(t, err)
		require.False(t, gjson.GetBytes(got, "system").Exists(), "%s", got)
		require.Equal(t, "system", gjson.GetBytes(got, "messages.0.role").String(), "%s", got)
		require.Equal(t, "user", gjson.GetBytes(got, "messages.1.role").String(), "%s", got)
	})
}

// Under protocol original the customSettings mapping is keyed by the
// protocol family: the type name has no mapping of its own, and keying by it
// dropped every setting silently.
func TestGpustackModelOriginalCustomSettingsResolveToTheFamily(t *testing.T) {
	settings := `,"protocol":"original","customSettings":[{"name":"max_tokens","value":50},{"name":"seed","value":7}]`
	apply := func(extra string) []byte {
		c := &ProviderConfig{}
		c.FromJson(gjson.Parse(`{"type":"gpustack-model"` + settings + extra + `}`))
		out, err := c.ReplaceByCustomSettings([]byte(`{"model":"m","messages":[]}`))
		require.NoError(t, err)
		return out
	}

	// OpenAI family: both settings apply (seed exists in OpenAI alone).
	got := apply("")
	require.Equal(t, int64(50), gjson.GetBytes(got, "max_tokens").Int(), "%s", got)
	require.Equal(t, int64(7), gjson.GetBytes(got, "seed").Int(), "%s", got)

	// Anthropic family: max_tokens maps, seed has no Claude counterpart.
	got = apply(`,"upstreamProtocols":["anthropic"]`)
	require.Equal(t, int64(50), gjson.GetBytes(got, "max_tokens").Int(), "%s", got)
	require.False(t, gjson.GetBytes(got, "seed").Exists(), "%s", got)
}

// The claude provider keeps stream state on its receiver, so the translating
// entry hands every request its own delegate and reuses it across that
// request's chunks. Two interleaved streams must not see each other's id.
func TestGpustackModelAnthropicStreamDelegatePerRequest(t *testing.T) {
	p := createForTest(t, providerTypeGpustackModel, `,"upstreamProtocols":["anthropic"]`)
	m, ok := p.(*gpustackModelAnthropicProvider)
	require.True(t, ok, "CreateProvider returned %T", p)

	ctxA, ctxB := createHttpContext(), createHttpContext()
	a, b := m.claudeFor(ctxA), m.claudeFor(ctxB)
	require.NotSame(t, a, b)
	require.Same(t, a, m.claudeFor(ctxA), "the delegate is reused across one request's chunks")

	start := func(id string) []byte {
		return []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"" + id + "\",\"type\":\"message\",\"role\":\"assistant\",\"usage\":{\"input_tokens\":5,\"output_tokens\":1}}}\n\n")
	}
	// A opens, B opens, A continues: A's chunks carry A's id throughout.
	_, err := m.OnStreamingResponseBody(ctxA, ApiNameChatCompletion, start("msg_a"), false)
	require.NoError(t, err)
	_, err = m.OnStreamingResponseBody(ctxB, ApiNameChatCompletion, start("msg_b"), false)
	require.NoError(t, err)
	out, err := m.OnStreamingResponseBody(ctxA, ApiNameChatCompletion,
		[]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":3}}\n\n"), true)
	require.NoError(t, err)
	require.Contains(t, string(out), "msg_a", "%s", out)
	require.NotContains(t, string(out), "msg_b", "%s", out)
}
