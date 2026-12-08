// This file is forked from the Higress ai-proxy plugin.
// Upstream: https://github.com/alibaba/higress/blob/36f2f1ac5c7305c5a46c296c617b45d1fbacb7d3/plugins/wasm-go/extensions/ai-proxy/provider/openai.go
// Forked into gpustack/gpustack-higress-plugins at higress commit 36f2f1ac5c73.
// Local modifications may diverge from upstream; keep this attribution when editing.

package provider

import (
	"encoding/json"
	"net/http"
	"path"
	"strings"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-ai-proxy/util"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/log"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

// openaiProvider is the provider for OpenAI service.

const (
	defaultOpenaiDomain = "api.openai.com"

	// TargetClusterHeader mirrors gpustack-lb's targetClusterHeader
	// (extensions/gpustack-lb/finisher.go), which selects the upstream via
	// Envoy cluster_header routing. Keep the two in sync.
	TargetClusterHeader = "x-higress-target-cluster"
)

type openaiProviderInitializer struct{}

func (m *openaiProviderInitializer) ValidateConfig(config *ProviderConfig) error {
	return nil
}

func (m *openaiProviderInitializer) DefaultCapabilities() map[string]string {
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
		// The Jev decision contract, for vLLM-style engines riding an
		// openai-compatible entry with a custom base url.
		string(ApiNameSystemone): PathSystemone,
	}
}

// isDirectPath checks if the path is a known standard OpenAI interface path.
func isDirectPath(path string) bool {
	return strings.HasSuffix(path, "/completions") ||
		strings.HasSuffix(path, "/embeddings") ||
		strings.HasSuffix(path, "/audio/speech") ||
		strings.HasSuffix(path, "/audio/transcriptions") ||
		strings.HasSuffix(path, "/audio/translations") ||
		strings.HasSuffix(path, "/images/generations") ||
		strings.HasSuffix(path, "/images/variations") ||
		strings.HasSuffix(path, "/images/edits") ||
		strings.HasSuffix(path, "/models") ||
		strings.HasSuffix(path, "/responses") ||
		strings.HasSuffix(path, "/fine_tuning/jobs") ||
		strings.HasSuffix(path, "/fine_tuning/checkpoints") ||
		strings.HasSuffix(path, "/realtime") ||
		strings.HasSuffix(path, "/videos") ||
		strings.HasSuffix(path, "/systemone")
}

func (m *openaiProviderInitializer) CreateProvider(config ProviderConfig) (Provider, error) {
	if config.openaiCustomUrl == "" {
		config.setDefaultCapabilities(m.DefaultCapabilities())
		return &openaiProvider{
			config:       config,
			contextCache: createContextCache(&config),
		}, nil
	}
	customUrl := strings.TrimPrefix(strings.TrimPrefix(config.openaiCustomUrl, "http://"), "https://")
	pairs := strings.SplitN(customUrl, "/", 2)
	customPath := "/"
	if len(pairs) == 2 {
		customPath += pairs[1]
	}
	isDirectCustomPath := isDirectPath(customPath)
	capabilities := m.DefaultCapabilities()
	if !isDirectCustomPath {
		for key, mapPath := range capabilities {
			capabilities[key] = path.Join(customPath, strings.TrimPrefix(mapPath, "/v1"))
		}
	}
	config.setDefaultCapabilities(capabilities)
	log.Debugf("ai-proxy: openai provider customDomain:%s, customPath:%s, isDirectCustomPath:%v, capabilities:%v",
		pairs[0], customPath, isDirectCustomPath, capabilities)
	return &openaiProvider{
		config:             config,
		customDomain:       pairs[0],
		customPath:         customPath,
		isDirectCustomPath: isDirectCustomPath,
		contextCache:       createContextCache(&config),
	}, nil
}

type openaiProvider struct {
	config             ProviderConfig
	customDomain       string
	customPath         string
	isDirectCustomPath bool
	contextCache       *contextCache
}

func (m *openaiProvider) GetProviderType() string {
	return providerTypeOpenAI
}

func (m *openaiProvider) OnRequestHeaders(ctx wrapper.HttpContext, apiName ApiName) error {
	m.config.handleRequestHeaders(m, ctx, apiName)
	return nil
}

func (m *openaiProvider) TransformRequestHeaders(ctx wrapper.HttpContext, apiName ApiName, headers http.Header) {
	if m.isDirectCustomPath {
		util.OverwriteRequestPathHeader(headers, m.customPath)
	} else if apiName != "" {
		util.OverwriteRequestPathHeaderByCapability(headers, string(apiName), m.config.capabilities)
	}

	if m.customDomain != "" {
		util.OverwriteRequestHostHeader(headers, m.customDomain)
	} else if cluster := headers.Get(TargetClusterHeader); cluster != "" {
		// GPUStack-local: gpustack-lb selects the upstream via Envoy
		// cluster_header (x-higress-target-cluster), so the Host header plays no
		// role in routing here. Attributing the request to the chosen cluster
		// keeps worker-side traffic attribution accurate.
		sanitizedCluster := strings.ReplaceAll(cluster, "|", "-")
		util.OverwriteRequestHostHeader(headers, sanitizedCluster)
		log.Debugf("[openaiProvider.TransformRequestHeaders] Set host to target cluster: %s", sanitizedCluster)
	} else {
		util.OverwriteRequestHostHeader(headers, defaultOpenaiDomain)
	}

	var token string

	// 1. If apiTokens is configured, use it first
	if len(m.config.apiTokens) > 0 {
		token = m.config.GetApiTokenInUse(ctx)
		if token == "" {
			log.Warnf("[openaiProvider.TransformRequestHeaders] apiTokens count > 0 but GetApiTokenInUse returned empty")
		}
	} else {
		// If no apiToken is configured, try to extract from original request headers

		// 2. If authHeaderKey is configured, use the specified header
		if m.config.authHeaderKey != "" {
			if apiKey, err := proxywasm.GetHttpRequestHeader(m.config.authHeaderKey); err == nil && apiKey != "" {
				token = apiKey
				log.Debugf("[openaiProvider.TransformRequestHeaders] Using token from configured header: %s", m.config.authHeaderKey)
			}
		}

		// 3. If authHeaderKey is not configured, check default headers in priority order
		if token == "" {
			defaultHeaders := []string{"x-api-key", "x-authorization"}
			for _, headerName := range defaultHeaders {
				if apiKey, err := proxywasm.GetHttpRequestHeader(headerName); err == nil && apiKey != "" {
					token = apiKey
					log.Debugf("[openaiProvider.TransformRequestHeaders] Using token from %s header", headerName)
					break
				}
			}
		}

		// 4. Finally check Authorization header
		if token == "" {
			if auth, err := proxywasm.GetHttpRequestHeader("Authorization"); err == nil && auth != "" {
				// Extract token from "Bearer <token>" format
				if strings.HasPrefix(auth, "Bearer ") {
					token = strings.TrimPrefix(auth, "Bearer ")
					log.Debugf("[openaiProvider.TransformRequestHeaders] Using token from Authorization header (Bearer format)")
				} else {
					token = auth
					log.Debugf("[openaiProvider.TransformRequestHeaders] Using token from Authorization header (no Bearer prefix)")
				}
			}
		}
	}

	// 5. Set Authorization header (avoid duplicate Bearer prefix)
	if token != "" {
		// Check if token already contains Bearer prefix
		if !strings.HasPrefix(token, "Bearer ") {
			token = "Bearer " + token
		}
		util.OverwriteRequestAuthorizationHeader(headers, token)
		log.Debugf("[openaiProvider.TransformRequestHeaders] Set Authorization header successfully")
	} else {
		log.Warnf("[openaiProvider.TransformRequestHeaders] No auth token available - neither configured in apiTokens nor in request headers")
	}
	headers.Del("Content-Length")
}

// GetApiName claims the Jev decision contract's own path on behalf of
// openai-compatible entries: a vLLM/llama.cpp deployment serving
// /v1/systemone rides an openai-type entry, and without a claimed API name
// the framework treats the path as unrecognized and never reads the body,
// which would disable the dialect normalization in OnRequestBody. Every
// other path stays unclaimed (""), preserving today's behavior.
func (m *openaiProvider) GetApiName(path string) ApiName {
	if strings.HasSuffix(path, PathSystemone) {
		return ApiNameSystemone
	}
	// Preserve the shared, deterministic inbound classification for every
	// other path. Under protocol original this handler's result replaces
	// the shared one outright, so re-implementing the lookup against
	// capability paths would diverge for custom base urls and templated
	// routes, and an empty claim would disable body processing
	// (duplicate-model rejection, strict tool-call validation) for
	// openai-compatible entries.
	return ClassifyPath(path)
}

func (m *openaiProvider) OnRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) (types.Action, error) {
	if apiName == ApiNameSystemone {
		// vLLM-style engines behind openai-compatible entries read images
		// only from the top-level array and their extra=forbid schema
		// rejects the assets field; keep the array, drop the redundant map.
		newBody, err := dropRedundantSystemoneAssets(body)
		if err != nil {
			return types.ActionContinue, err
		}
		// Apply the default model mapping for non-original entries, matching
		// the vLLM path: without this a public alias would be forwarded
		// verbatim instead of being remapped to the backend's model.
		if !m.config.IsOriginal() {
			if newBody, err = m.config.defaultTransformRequestBody(ctx, apiName, newBody); err != nil {
				return types.ActionContinue, err
			}
		}
		return types.ActionContinue, replaceRequestBody(newBody)
	}
	if !m.config.needToProcessRequestBody(apiName) {
		// We don't need to process the request body for other APIs.
		return types.ActionContinue, nil
	}
	return m.config.handleRequestBody(m, m.contextCache, ctx, apiName, body)
}

func (m *openaiProvider) TransformRequestBody(ctx wrapper.HttpContext, apiName ApiName, body []byte) ([]byte, error) {
	if m.config.responseJsonSchema != nil {
		request := &chatCompletionRequest{}
		if err := decodeChatCompletionRequest(body, request); err != nil {
			return nil, err
		}
		log.Debugf("[ai-proxy] set response format to %s", m.config.responseJsonSchema)
		request.ResponseFormat = m.config.responseJsonSchema
		body, _ = json.Marshal(request)
	}
	body, err := m.config.defaultTransformRequestBody(ctx, apiName, body)
	if err != nil {
		return nil, err
	}
	// GPUStack-local: normalize the deprecated max_tokens parameter per the
	// OpenAI Chat Completions spec for reasoning models that only accept
	// max_completion_tokens. Helpers live in max_completion_tokens.go so other
	// providers can reuse them with their own model pattern.
	// See gpustack/gpustack#6505 and gpustack/gpustack#7040.
	if apiName == ApiNameChatCompletion {
		if body, err = rewriteMaxTokensToMaxCompletionTokens(body, openaiMaxCompletionTokenModels); err != nil {
			return nil, err
		}
	}
	return body, nil
}
