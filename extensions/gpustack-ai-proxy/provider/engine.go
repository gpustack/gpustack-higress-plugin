// GPUStack-local file (no upstream counterpart): the `engine` setting.
//
// `engine` names the self-hosted inference engine behind a provider, for
// what follows from the engine itself rather than from a protocol family
// (that is `upstreamProtocols`) or from how the engine happens to be started
// (that is `requestPriority`: an SGLang can be made to schedule the small
// value first, and stays engine sglang).
//
// GPUStack renders it from the model's backend. It is read by requestPriority
// `auto`, which derives the direction from it (request_priority.go), and it
// is the key for an engine-specific payload normalisation, where vLLM and
// SGLang disagree inside one protocol (multimodal embeddings, rerank).
//
// An unknown value is not a config error (the toolCallValidation rule: a
// config problem must never take the proxy down); it is reported so the
// caller can log it and behaves as unset.

package provider

import (
	"fmt"
	"strings"
)

// Engine names the inference engine behind a provider. Empty means none is
// declared: nothing that needs the engine applies.
type Engine string

const (
	EngineNone   Engine = ""
	EngineVllm   Engine = "vllm"
	EngineSglang Engine = "sglang"
)

// normalizeEngine canonicalises the configured spelling.
func normalizeEngine(raw string) (Engine, string) {
	canonical := Engine(strings.ToLower(strings.TrimSpace(raw)))
	switch canonical {
	case EngineNone, EngineVllm, EngineSglang:
		return canonical, ""
	}
	return EngineNone, fmt.Sprintf("invalid engine %q, expected one of: vllm, sglang; treated as unset", raw)
}
