// GPUStack-local file (no upstream counterpart): the provider type GPUStack
// renders for its own model deployments.
//
// GPUStack serves a self-hosted deployment (vLLM, SGLang, ...) as an
// openai-compatible upstream and, until this type existed, rendered it as
// `type: openai` (gpustack gateway/utils.py, ai_proxy_model_provider_config).
// Every GPUStack-local change that deployment needed was therefore made inside
// openai.go -- an upstream file, re-conflicting on every re-sync. This file is
// their home: self-contained, so a re-sync restores openai.go verbatim and
// copies this file over. It deliberately does NOT embed openaiProvider: an
// alias would be coupled to that struct's unexported fields and methods, and
// an upstream change to them would break it. What it does use:
//
//   - the framework on ProviderConfig (handleRequestHeaders,
//     handleRequestBody, defaultTransformRequestBody, setDefaultCapabilities,
//     GetApiTokenInUse) -- the surface every provider is written against;
//   - GPUStack-local helpers: dropRedundantSystemoneAssets (systemone.go),
//     rewriteMaxTokensToMaxCompletionTokens (max_completion_tokens.go),
//     ClassifyPath (path_classifier.go).
//
// Two things are copied from upstream's openai.go rather than referenced, and
// a re-sync reviewer should diff them against it:
//
//   1. DefaultCapabilities -- openai's default set plus the decision
//      contract (/v1/systemone), the same set these deployments got while
//      they rode `type: openai`. Copied so the file stands alone, and so a
//      later upstream addition to openai's set does not silently widen what a
//      self-hosted engine is declared to serve.
//   2. the upstream-credential resolution (upstreamToken): apiTokens, else
//      authHeaderKey, else x-api-key / x-authorization, else Authorization --
//      copied so a request is authenticated exactly as it was on the openai
//      entry.
//
// What is intentionally NOT carried over from openai.go, because core never
// renders it for a model deployment:
//
//   - openaiCustomUrl (custom domain / base path / direct-path handling). A
//     self-hosted upstream is addressed by the Envoy route, never by a URL in
//     the provider entry; the path is rewritten by capability only.
//   - responseJsonSchema.
//   - the Host fallback to api.openai.com. The Host is rewritten only when
//     gpustack-lb selected a cluster (x-higress-target-cluster, sanitized the
//     same way), which is what keeps worker-side traffic attribution
//     accurate; without it the inbound authority is left alone, where openai
//     would have sent a self-hosted request under api.openai.com's name.
//
// The max_tokens -> max_completion_tokens rewrite is applied here too, as it
// was on the openai entry (divergence 5): harmless for an engine that accepts
// max_tokens, and a self-hosted model may carry a restricted family's name.
//
// Rollout is a dependency, not a preference: an older plugin treats an
// unknown type as a config error, so this type has to be in a plugin release
// before GPUStack renders it -- and since the local blocks left openai.go,
// the plugin release and the core change that renders this type must ship
// together. See README, Functional divergence 13.

package provider

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/util"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// TargetClusterHeader mirrors gpustack-lb's targetClusterHeader
// (extensions/gpustack-lb/finisher.go), which selects the upstream via
// Envoy cluster_header routing. Keep the two in sync. Read here for host
// attribution and in retry.go to carry the selection across a retry.
const TargetClusterHeader = "x-higress-target-cluster"

type gpustackModelProviderInitializer struct{}

func (m *gpustackModelProviderInitializer) ValidateConfig(config *ProviderConfig) error {
	return nil
}

// openAIFamilyCapabilities is the OpenAI family: openai's default set, the
// same keys and paths these deployments had while they rode `type: openai`.
// A copy (see the file comment), pinned by
// TestGpustackModelCapabilitiesAreOpenAIPlusSystemone.
func openAIFamilyCapabilities() map[string]string {
	return map[string]string{
		string(ApiNameCompletion):                           PathOpenAICompletions,
		string(ApiNameChatCompletion):                       PathOpenAIChatCompletions,
		string(ApiNameEmbeddings):                           PathOpenAIEmbeddings,
		string(ApiNameImageGeneration):                      PathOpenAIImageGeneration,
		string(ApiNameImageEdit):                            PathOpenAIImageEdit,
		string(ApiNameImageVariation):                       PathOpenAIImageVariation,
		string(ApiNameAudioSpeech):                          PathOpenAIAudioSpeech,
		string(ApiNameAudioTranscription):                   PathOpenAIAudioTranscriptions,
		string(ApiNameAudioTranslation):                     PathOpenAIAudioTranslations,
		string(ApiNameRealtime):                             PathOpenAIRealtime,
		string(ApiNameModels):                               PathOpenAIModels,
		string(ApiNameFiles):                                PathOpenAIFiles,
		string(ApiNameRetrieveFile):                         PathOpenAIRetrieveFile,
		string(ApiNameRetrieveFileContent):                  PathOpenAIRetrieveFileContent,
		string(ApiNameBatches):                              PathOpenAIBatches,
		string(ApiNameRetrieveBatch):                        PathOpenAIRetrieveBatch,
		string(ApiNameCancelBatch):                          PathOpenAICancelBatch,
		string(ApiNameResponses):                            PathOpenAIResponses,
		string(ApiNameFineTuningJobs):                       PathOpenAIFineTuningJobs,
		string(ApiNameRetrieveFineTuningJob):                PathOpenAIRetrieveFineTuningJob,
		string(ApiNameFineTuningJobEvents):                  PathOpenAIFineTuningJobEvents,
		string(ApiNameFineTuningJobCheckpoints):             PathOpenAIFineTuningJobCheckpoints,
		string(ApiNameCancelFineTuningJob):                  PathOpenAICancelFineTuningJob,
		string(ApiNameResumeFineTuningJob):                  PathOpenAIResumeFineTuningJob,
		string(ApiNamePauseFineTuningJob):                   PathOpenAIPauseFineTuningJob,
		string(ApiNameFineTuningCheckpointPermissions):      PathOpenAIFineTuningCheckpointPermissions,
		string(ApiNameDeleteFineTuningCheckpointPermission): PathOpenAIFineDeleteTuningCheckpointPermission,
		string(ApiNameVideos):                               PathOpenAIVideos,
		string(ApiNameRetrieveVideo):                        PathOpenAIRetrieveVideo,
		string(ApiNameVideoRemix):                           PathOpenAIVideoRemix,
		string(ApiNameRetrieveVideoContent):                 PathOpenAIRetrieveVideoContent,
	}
}

// anthropicFamilyCapabilities is the Anthropic family: the two surfaces core
// used to top up for a native_anthropic_api deployment.
func anthropicFamilyCapabilities() map[string]string {
	return map[string]string{
		string(ApiNameAnthropicMessages):    PathAnthropicMessages,
		string(ApiNameAnthropicCountTokens): PathAnthropicMessagesCountTokens,
	}
}

// systemoneCapability rides every mode: the decision deployment shares the
// entry, whichever protocol family the engine speaks.
func systemoneCapability() map[string]string {
	return map[string]string{string(ApiNameSystemone): PathSystemone}
}

// DefaultCapabilities is both families plus the decision contract: the
// `upstreamProtocols`-absent case.
func (m *gpustackModelProviderInitializer) DefaultCapabilities() map[string]string {
	return m.capabilitiesFor(bothUpstreamProtocols())
}

// capabilitiesFor is what `upstreamProtocols` controls: the default sets of
// the listed families. Explicit `capabilities` entries are merged over it by
// setDefaultCapabilities and are never removed.
func (m *gpustackModelProviderInitializer) capabilitiesFor(p UpstreamProtocols) map[string]string {
	capabilities := systemoneCapability()
	if p.OpenAI() {
		for k, v := range openAIFamilyCapabilities() {
			capabilities[k] = v
		}
	}
	if p.Anthropic() {
		for k, v := range anthropicFamilyCapabilities() {
			capabilities[k] = v
		}
	}
	return capabilities
}

func (m *gpustackModelProviderInitializer) CreateProvider(config ProviderConfig) (Provider, error) {
	config.setDefaultCapabilities(m.capabilitiesFor(config.upstreamProtocols))
	base := &gpustackModelProvider{
		config:       config,
		contextCache: createContextCache(&config),
	}
	// The translating shape is chosen for every anthropic-only entry, not
	// only for a translating one: the refusal of the OpenAI endpoints the
	// engine has no route for lives on it, and declaring chat completions
	// native turns off the translation alone, not that refusal. Which
	// requests are translated is decided per request (translating).
	if !config.upstreamProtocols.AnthropicOnly() {
		return base, nil
	}
	// Anthropic-only: the OpenAI-to-Claude direction has no generic framework
	// path; it is the claude provider's converter, composed here through its
	// handler interfaces only (no unexported state is touched). Built from
	// the same config so model mapping and the Anthropic version agree --
	// minus the capability map: the claude initializer fills its own defaults
	// into whatever map the config carries, and a map is a reference, so
	// handing it ours would declare chat completions "native" (as /v1/messages,
	// claude's path) and silently switch translation off. The delegate's
	// capabilities are never consulted: its header transform is not used.
	claudeConfig := config
	claudeConfig.capabilities = nil
	claude, err := (&claudeProviderInitializer{}).CreateProvider(claudeConfig)
	if err != nil {
		return nil, err
	}
	return &gpustackModelAnthropicProvider{gpustackModelProvider: base, claude: claude}, nil
}

type gpustackModelProvider struct {
	config       ProviderConfig
	contextCache *contextCache
}

func (m *gpustackModelProvider) GetProviderType() string {
	return providerTypeGpustackModel
}

func (m *gpustackModelProvider) OnRequestHeaders(ctx wrapper.HttpContext, apiName ApiName) error {
	m.config.handleRequestHeaders(m, ctx, apiName)
	return nil
}

// GetApiName claims the Jev decision contract's own path: without a claimed
// API name the framework treats the path as unrecognized and never reads the
// body, which would disable the dialect normalization in OnRequestBody. Every
// other path keeps the shared classification -- an empty claim would disable
// body processing (duplicate-model rejection, strict tool-call validation).
func (m *gpustackModelProvider) GetApiName(path string) ApiName {
	if strings.HasSuffix(path, PathSystemone) {
		return ApiNameSystemone
	}
	// /v2/rerank: the spelling the shared classifier does not know. Both
	// entry kinds need this -- an original entry's apiName comes from here
	// alone, and a non-original one's from main.go's claim fallback, without
	// which the framework never reads the body (normalizeEnginePayload).
	if strings.HasSuffix(path, PathCohereV2Rerank) {
		return ApiNameCohereV2Rerank
	}
	return ClassifyPath(path)
}

// normalizeEnginePayload rewrites the body into the active engine's dialect
// when it arrives in the other engine's shape (payload_dialect.go), and
// pushes the result to the host when it changed. It runs here, ahead of
// handleRequestBody, rather than in TransformRequestBody because it has to
// hold on the paths the transform never sees: an original entry's early
// return, and the rerank paths, which handleRequestBody does not process at
// all. The conversion is idempotent by shape, so a later transform finding
// the converted body is harmless. Nothing happens without a declared engine,
// or for a body already in the engine's shape or in the plain text shape
// both engines accept.
func (m *gpustackModelProvider) normalizeEnginePayload(apiName ApiName, body []byte) ([]byte, error) {
	if m.config.engine == EngineNone {
		return body, nil
	}
	dialect := payloadDialectOf(apiName)
	out, err := normalizeEnginePayload(m.config.engine, dialect, body)
	if err != nil {
		// The body needed converting and could not be written; the engine's
		// own 422 on the unconverted shape is the better answer.
		log.Warnf("[gpustackModelProvider] could not convert the payload to the %s dialect for %s: %v", m.config.engine, apiName, err)
		return body, nil
	}
	if bytes.Equal(out, body) {
		return body, nil
	}
	return out, replaceRequestBody(out)
}

// upstreamToken resolves the credential the engine receives, in the same
// order as the openai entry did; see the file comment.
func (m *gpustackModelProvider) upstreamToken(ctx wrapper.HttpContext) string {
	if len(m.config.apiTokens) > 0 {
		token := m.config.GetApiTokenInUse(ctx)
		if token == "" {
			log.Warnf("[gpustackModelProvider.TransformRequestHeaders] apiTokens count > 0 but GetApiTokenInUse returned empty")
		}
		return token
	}
	if m.config.authHeaderKey != "" {
		if apiKey, err := proxywasm.GetHttpRequestHeader(m.config.authHeaderKey); err == nil && apiKey != "" {
			return apiKey
		}
	}
	for _, name := range []string{"x-api-key", "x-authorization"} {
		if apiKey, err := proxywasm.GetHttpRequestHeader(name); err == nil && apiKey != "" {
			return apiKey
		}
	}
	if auth, err := proxywasm.GetHttpRequestHeader("Authorization"); err == nil && auth != "" {
		return strings.TrimPrefix(auth, "Bearer ")
	}
	return ""
}

// normalizeTokenizePath maps GPUStack's /v1-prefixed tokenize and detokenize
// paths to the root spelling self-hosted engines serve: vLLM exposes
// /tokenize and /detokenize only, with no /v1 prefix (upstream ai-proxy has
// no counterpart for either). The match is exact, so a sub-path or a trailing
// slash passes through, and the query string is kept; the bare spelling is
// already what the engine wants, which makes the rewrite idempotent.
func normalizeTokenizePath(headers http.Header) {
	if headers == nil {
		return
	}
	path := headers.Get(":path")
	if path == "" {
		return
	}
	pathPart, query := path, ""
	if idx := strings.Index(path, "?"); idx != -1 {
		pathPart, query = path[:idx], path[idx:]
	}
	var normalized string
	switch pathPart {
	case "/v1/tokenize":
		normalized = "/tokenize"
	case "/v1/detokenize":
		normalized = "/detokenize"
	default:
		return
	}
	headers.Set(":path", normalized+query)
}

// RestoreRequestPath writes the basePath-stripped original path back for
// protocol "original" and then re-applies the tokenize normalization: the
// shared restoration exists to undo a provider's path mapping, but it must
// not undo this provider's own rewrite.
func (m *gpustackModelProvider) RestoreRequestPath(headers http.Header, strippedPath string) {
	headers.Set(":path", strippedPath)
	normalizeTokenizePath(headers)
}

func (m *gpustackModelProvider) TransformRequestHeaders(ctx wrapper.HttpContext, apiName ApiName, headers http.Header) {
	normalizeTokenizePath(headers)

	if apiName != "" {
		util.OverwriteRequestPathHeaderByCapability(headers, string(apiName), m.config.capabilities)
	}

	// gpustack-lb selects the upstream via Envoy cluster_header, so the Host
	// plays no role in routing; it is set to the chosen cluster so worker-side
	// traffic attribution is accurate. Without a selection the inbound
	// authority is left alone (see the file comment).
	if cluster := headers.Get(TargetClusterHeader); cluster != "" {
		sanitizedCluster := strings.ReplaceAll(cluster, "|", "-")
		util.OverwriteRequestHostHeader(headers, sanitizedCluster)
		log.Debugf("[gpustackModelProvider.TransformRequestHeaders] Set host to target cluster: %s", sanitizedCluster)
	}

	if token := m.upstreamToken(ctx); token != "" {
		if !strings.HasPrefix(token, "Bearer ") {
			token = "Bearer " + token
		}
		util.OverwriteRequestAuthorizationHeader(headers, token)
	} else if len(m.config.apiTokens) > 0 {
		log.Warnf("[gpustackModelProvider.TransformRequestHeaders] No auth token available - neither configured in apiTokens nor in request headers")
	}

	// The body may be rewritten below.
	headers.Del("Content-Length")
}

func (m *gpustackModelProvider) OnRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) (types.Action, error) {
	if apiName == ApiNameSystemone {
		// vLLM-style engines read images only from the top-level array and
		// their extra=forbid schema rejects the assets field; keep the array,
		// drop the redundant map.
		newBody, err := dropRedundantSystemoneAssets(body)
		if err != nil {
			return types.ActionContinue, err
		}
		// Model mapping for non-original entries: without this a public alias
		// would be forwarded verbatim instead of being remapped to the
		// backend's model.
		if !m.config.IsOriginal() {
			if newBody, err = m.config.defaultTransformRequestBody(ctx, apiName, newBody); err != nil {
				return types.ActionContinue, err
			}
		}
		return types.ActionContinue, replaceRequestBody(newBody)
	}
	body, err := m.normalizeEnginePayload(apiName, body)
	if err != nil {
		return types.ActionContinue, err
	}
	if !m.config.needToProcessRequestBody(apiName) {
		return types.ActionContinue, nil
	}
	return m.config.handleRequestBody(m, m.contextCache, ctx, apiName, body)
}

func (m *gpustackModelProvider) TransformRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) ([]byte, error) {
	body, err := m.config.defaultTransformRequestBody(ctx, apiName, body)
	if err != nil {
		return nil, err
	}
	// Judged on the mapped model name, after the default transformation; see
	// divergence 5 and max_completion_tokens.go.
	if apiName == ApiNameChatCompletion {
		if body, err = rewriteMaxTokensToMaxCompletionTokens(body, openaiMaxCompletionTokenModels); err != nil {
			return nil, err
		}
	}
	return body, nil
}

// gpustackModelAnthropicProvider is the gpustack-model provider for an
// anthropic-only upstream (`upstreamProtocols: [anthropic]`). Everything that
// is not protocol translation is the base provider's, embedded unchanged:
// the cluster Host, the credential, the systemone claim, the model mapping.
// What changes is one direction -- an OpenAI chat completion request goes to
// the engine as a Claude request and the Claude response comes back as an
// OpenAI one -- and that conversion is the claude provider's, reached only
// through the framework's handler interfaces (TransformRequestBodyHandler,
// TransformResponseBodyHandler, StreamingResponseBodyHandler), so an upstream
// change to claude.go that keeps those interfaces is inherited rather than
// re-applied. A Claude request is native here and passes through.
type gpustackModelAnthropicProvider struct {
	*gpustackModelProvider
	claude Provider
}

// translating reports whether this apiName is the translated direction: an
// OpenAI chat completion on an entry that does not declare it native.
func (m *gpustackModelAnthropicProvider) translating(apiName ApiName) bool {
	return apiName == ApiNameChatCompletion && m.config.translatesOpenAIToClaude()
}

func (m *gpustackModelAnthropicProvider) TransformRequestHeaders(ctx wrapper.HttpContext, apiName ApiName, headers http.Header) {
	m.gpustackModelProvider.TransformRequestHeaders(ctx, apiName, headers)
	if !m.translating(apiName) {
		return
	}
	// The entry has no chat completions capability, so the capability rewrite
	// above left the OpenAI path in place. The destination is the entry's
	// Anthropic capability path -- an explicit one included, which a native
	// Claude request already uses -- rather than a constant: a translated
	// request has to land on the same route or it 404s where the native one
	// works. MapRequestPathByCapability keeps the query string.
	if mapped := util.MapRequestPathByCapability(string(ApiNameAnthropicMessages), util.GetOriginalRequestPath(), m.config.capabilities); mapped != "" {
		headers.Set(":path", mapped)
	} else if p := headers.Get(":path"); p != "" && strings.Contains(p, PathOpenAIChatCompletions) {
		headers.Set(":path", strings.Replace(p, PathOpenAIChatCompletions, PathAnthropicMessages, 1))
	} else {
		headers.Set(":path", PathAnthropicMessages)
	}
	// The one Claude-specific header; the version the claude provider sends
	// by default. Engines treat it as optional, clients never see it.
	version := m.config.apiVersion
	if version == "" {
		version = claudeDefaultVersion
	}
	headers.Set("anthropic-version", version)
}

// insertHttpContextMessage keeps `provider.context` Claude-shaped on this
// entry. By the time the cache inserts, the body is a Claude request (the
// transform ran first), and the default inserter rebuilds it from the OpenAI
// schema -- dropping the top-level `system` and adding a `system`-role
// message Claude rejects. Written here rather than borrowed from the claude
// provider, whose inserter flattens an array `system` into a string: a
// block is prepended instead, so nothing of the client's is re-encoded.
func (m *gpustackModelAnthropicProvider) insertHttpContextMessage(body []byte, content string, onlyOneSystemBeforeFile bool) ([]byte, error) {
	// Chat declared native on this entry: the body is an OpenAI chat request
	// when this runs, and the default inserter is the right one.
	if !m.config.translatesOpenAIToClaude() {
		return defaultInsertHttpContextMessage(body, content)
	}
	system := gjson.GetBytes(body, "system")
	switch {
	case !gjson.ParseBytes(body).IsObject():
		return defaultInsertHttpContextMessage(body, content)
	case !system.Exists():
		return sjson.SetBytes(body, "system", content)
	case system.Type == gjson.String:
		return sjson.SetBytes(body, "system", content+"\n"+system.String())
	case system.IsArray():
		block, err := json.Marshal(map[string]string{"type": "text", "text": content})
		if err != nil {
			return body, err
		}
		// Prepended by hand: sjson's `-1` appends, and the context is meant
		// to come first.
		raw := system.Raw
		if raw == "" || raw == "[]" {
			return sjson.SetRawBytes(body, "system", append(append([]byte("["), block...), ']'))
		}
		prepended := append([]byte("["), block...)
		prepended = append(prepended, ',')
		return sjson.SetRawBytes(body, "system", append(prepended, raw[1:]...))
	}
	return body, fmt.Errorf("claude system prompt of unexpected shape: %s", system.Raw)
}

// OnRequestHeaders dispatches with the OUTER provider. The embedded base's
// own method hands `handleRequestHeaders` the base receiver, and that
// dispatches the transform hooks by interface assertion on what it is given
// -- so delegating to it would resolve every hook to the base's and never
// reach the override (TransformRequestHeaders). Go embedding does not pass
// the outer value through.
//
// An OpenAI endpoint the engine has no route for is refused here already,
// not only in OnRequestBody: a bodyless request (GET /v1/models) never
// reaches the body phase, and would be forwarded to a 404 the client cannot
// attribute. The reply is queued the way the framework's own rejections do
// it, and main.go pauses the stream on HasQueuedLocalReply.
func (m *gpustackModelAnthropicProvider) OnRequestHeaders(ctx wrapper.HttpContext, apiName ApiName) error {
	if m.refuses(apiName) {
		m.refuse(ctx, apiName)
		return nil
	}
	m.config.handleRequestHeaders(m, ctx, apiName)
	return nil
}

// refuses reports whether this OpenAI endpoint exists on an anthropic-only
// engine: everything classified but the translated chat completions and the
// systemone contract. An unclassified path is not this provider's to judge
// and passes as before.
func (m *gpustackModelAnthropicProvider) refuses(apiName ApiName) bool {
	return apiName != "" && apiName != ApiNameSystemone && apiName != ApiNameChatCompletion && !m.config.isSupportedAPI(apiName)
}

// refuse sends the gateway 400 and records that it was queued, so that the
// caller stops the stream instead of letting a second reply be queued.
func (m *gpustackModelAnthropicProvider) refuse(ctx wrapper.HttpContext, apiName ApiName) {
	message := fmt.Sprintf("the model's inference server implements the Anthropic API only; %s is not available on it", apiName)
	_ = proxywasm.SendHttpResponseWithDetail(
		http.StatusBadRequest,
		"upstream_protocol_anthropic_only",
		util.CreateHeaders(util.HeaderContentType, util.MimeTypeTextPlain),
		[]byte(message),
		-1,
	)
	ctx.SetContext(ctxKeyQueuedLocalReply, true)
}

// OnRequestBody keeps the same refusal for a request that reaches the body
// phase with an unsupported endpoint -- the headers-phase one above is what
// normally answers; this is where a stream is stopped that got this far.
// Chat completions is the translated one and goes on; everything native
// goes on.
func (m *gpustackModelAnthropicProvider) OnRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) (types.Action, error) {
	if m.refuses(apiName) {
		m.refuse(ctx, apiName)
		return types.ActionPause, nil
	}
	if apiName == ApiNameSystemone {
		// No transform dispatch on this branch; the base's is the whole of it.
		return m.gpustackModelProvider.OnRequestBody(ctx, apiName, body)
	}
	// The engine payload dialect applies here as on the base: an endpoint
	// the operator declared explicitly (cohere/v1/rerank on an entry with
	// engine sglang) is passed through natively, and still arrives in the
	// engine's shape or not at all.
	body, err := m.gpustackModelProvider.normalizeEnginePayload(apiName, body)
	if err != nil {
		return types.ActionContinue, err
	}
	if !m.config.needToProcessRequestBody(apiName) {
		return types.ActionContinue, nil
	}
	return m.config.handleRequestBody(m, m.contextCache, ctx, apiName, body)
}

// claudeFor resolves the per-request claude delegate. The claude provider
// keeps stream state -- the message id, the running usage, the service tier
// -- on its receiver (claude.go, streamResponseClaude2OpenAI), so a delegate
// shared by every request on this provider would let two interleaved streams
// overwrite each other: A would emit B's id and usage. One delegate per
// request context, reused across that request's chunks; built the way
// CreateProvider builds the shared one (see there for the nil capability
// map), which is a struct allocation, not a host call.
func (m *gpustackModelAnthropicProvider) claudeFor(ctx wrapper.HttpContext) Provider {
	if delegate, ok := ctx.GetContext(ctxKeyClaudeDelegate).(Provider); ok {
		return delegate
	}
	config := m.config
	config.capabilities = nil
	delegate, err := (&claudeProviderInitializer{}).CreateProvider(config)
	if err != nil {
		log.Warnf("[gpustackModelProvider] could not build the per-request claude converter: %v; using the shared one", err)
		return m.claude
	}
	ctx.SetContext(ctxKeyClaudeDelegate, delegate)
	return delegate
}

const ctxKeyClaudeDelegate = "gpustack_claude_delegate"

func (m *gpustackModelAnthropicProvider) TransformRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) ([]byte, error) {
	if m.translating(apiName) {
		if handler, ok := m.claudeFor(ctx).(TransformRequestBodyHandler); ok {
			return handler.TransformRequestBody(ctx, apiName, body)
		}
	}
	return m.gpustackModelProvider.TransformRequestBody(ctx, apiName, body)
}

// The response handlers exist on this type for the translated direction
// alone, which is what makes the framework read the response body here
// (onHttpResponseHeaders asserts the handler interfaces). Every other
// response -- a native Claude one, systemone, an error -- is returned as is.
func (m *gpustackModelAnthropicProvider) TransformResponseBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) ([]byte, error) {
	if !m.translating(apiName) {
		return body, nil
	}
	if handler, ok := m.claudeFor(ctx).(TransformResponseBodyHandler); ok {
		return handler.TransformResponseBody(ctx, apiName, body)
	}
	return body, nil
}

func (m *gpustackModelAnthropicProvider) OnStreamingResponseBody(ctx wrapper.HttpContext, apiName ApiName, chunk []byte, isLastChunk bool) ([]byte, error) {
	if !m.translating(apiName) {
		return chunk, nil
	}
	if handler, ok := m.claudeFor(ctx).(StreamingResponseBodyHandler); ok {
		out, err := handler.OnStreamingResponseBody(ctx, apiName, chunk, isLastChunk)
		if err != nil {
			return out, err
		}
		// The OpenAI terminal marker. The claude converter does not emit
		// it (its client is the Anthropic SSE protocol, which ends with
		// message_stop), and main.go's handler branch returns this output
		// as is -- so without this a translated stream ends on the usage
		// chunk and a client waiting for [DONE] hangs. Once, on the last
		// chunk, unconditionally: the converter never emits one, and a
		// substring check would be fooled by a model whose text contains
		// "[DONE]".
		if isLastChunk {
			out = append(out, fmt.Sprintf("%s %s\n\n", streamDataItemKey, streamEndDataValue)...)
		}
		return out, nil
	}
	return chunk, nil
}
