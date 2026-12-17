// GPUStack-local file (no upstream counterpart): the `upstreamProtocols` field
// of the gpustack-model provider -- which protocol families the engine behind
// the entry implements natively, so the gateway knows what to pass through and
// what to translate.
//
//   upstreamProtocols: [openai]              OpenAI only. A Claude request is
//                                            translated to chat completions
//                                            (the framework's existing path).
//   upstreamProtocols: [anthropic]           Anthropic only. An OpenAI chat
//                                            request is translated to
//                                            /v1/messages through the claude
//                                            provider's converter; the other
//                                            OpenAI endpoints are refused with
//                                            a 400 rather than forwarded to an
//                                            engine that has no such route.
//   upstreamProtocols: [openai, anthropic]   Both. Everything passes through.
//   upstreamProtocols absent / null / []     Both. The common case for a
//                                            current engine needs no field; the
//                                            default lives here so core writes
//                                            the field only when a deployment
//                                            departs from it. Core MUST render
//                                            [openai] for a deployment whose
//                                            engine does not serve /v1/messages
//                                            (Model.native_anthropic_api=false
//                                            before the migration): with the
//                                            field absent such a deployment
//                                            would have its Claude requests
//                                            passed through to a missing route.
//
// What the field controls is exactly two things: which families' default
// capability sets are loaded for the entry, and whether a request in a family
// the entry does not list is translated instead of passed through. It never
// removes a capability: an explicit `capabilities` entry is a path override
// and a more specific statement, and is honoured on top of the family
// defaults (see gpustack_model.go). The field is compiled into the capability
// map the framework already reads -- isSupportedAPI, the path rewrite and
// main.go's Claude-to-OpenAI decision -- so nothing else learns about it,
// except the one thing a capability cannot express: the OpenAI-to-Claude
// direction, which the framework has no generic path for.

package provider

import (
	"sort"
	"strings"

	"github.com/tidwall/gjson"
)

const (
	upstreamProtocolOpenAI    = "openai"
	upstreamProtocolAnthropic = "anthropic"
)

// UpstreamProtocols is the parsed `upstreamProtocols`. The zero value means
// "not configured" and reads as both families, which is also what an explicit
// list naming both produces.
type UpstreamProtocols struct {
	openai    bool
	anthropic bool
}

func bothUpstreamProtocols() UpstreamProtocols {
	return UpstreamProtocols{openai: true, anthropic: true}
}

func (p UpstreamProtocols) OpenAI() bool    { return p.openai }
func (p UpstreamProtocols) Anthropic() bool { return p.anthropic }

// GetUpstreamProtocols reports the parsed `upstreamProtocols` of the entry;
// GetUpstreamProtocolsWarning is non-empty when entries were dropped.
func (c *ProviderConfig) GetUpstreamProtocols() UpstreamProtocols { return c.upstreamProtocols }
func (c *ProviderConfig) GetUpstreamProtocolsWarning() string     { return c.upstreamProtocolsWarning }

// translatesOpenAIToClaude reports whether this entry turns an OpenAI chat
// request into a Claude one: an anthropic-only upstream, unless the operator
// explicitly declared the chat completions capability (an explicit entry is
// the more specific statement and means pass-through).
func (c *ProviderConfig) translatesOpenAIToClaude() bool {
	// Not under protocol original: there the body phase returns before any
	// transform, so the header rewrite alone would send an OpenAI body to
	// the Anthropic route. An original entry is the operator saying the
	// client speaks the engine's protocol; translation is not offered.
	return c.upstreamProtocols.AnthropicOnly() && !c.IsOriginal() && !c.isSupportedAPI(ApiNameChatCompletion)
}

// translatesAPI reports whether this apiName is the request the entry
// translates, an OpenAI chat completion. The exclusion built on it is per
// API for that reason: the same entry passes an explicitly declared OpenAI
// endpoint (embeddings, rerank) through natively, and that one still takes
// whatever the framework writes into a native body.
func (c *ProviderConfig) translatesAPI(apiName ApiName) bool {
	return apiName == ApiNameChatCompletion && c.translatesOpenAIToClaude()
}

// AnthropicOnly reports the one state that needs the OpenAI-to-Claude
// translation.
func (p UpstreamProtocols) AnthropicOnly() bool { return p.anthropic && !p.openai }

// parseUpstreamProtocols reads the field. Absent, null, an empty list or a
// list whose entries were all unrecognised means both. An unrecognised entry
// is dropped and reported -- never a config error, by the package rule that a
// config problem must not take the proxy down -- but it is reported loudly
// (the caller logs it once at load), because a misspelt family silently
// changes what gets translated. Duplicates are harmless. The returned
// warning is empty when nothing was dropped.
func parseUpstreamProtocols(json gjson.Result) (UpstreamProtocols, string) {
	if !json.Exists() || !json.IsArray() {
		return bothUpstreamProtocols(), ""
	}
	entries := json.Array()
	if len(entries) == 0 {
		return bothUpstreamProtocols(), ""
	}
	var p UpstreamProtocols
	var dropped []string
	for _, entry := range entries {
		switch strings.ToLower(strings.TrimSpace(entry.String())) {
		case upstreamProtocolOpenAI:
			p.openai = true
		case upstreamProtocolAnthropic:
			p.anthropic = true
		default:
			dropped = append(dropped, entry.String())
		}
	}
	if len(dropped) > 0 {
		sort.Strings(dropped)
		// Repeated so the reader does not have to know the absent-field rule.
		warning := "invalid upstreamProtocols entries dropped: " + strings.Join(dropped, ", ") +
			" (expected one of: openai, anthropic)"
		if !p.openai && !p.anthropic {
			p = bothUpstreamProtocols()
			warning += "; no valid entry left, treating the provider as serving both openai and anthropic"
		}
		return p, warning
	}
	return p, ""
}
