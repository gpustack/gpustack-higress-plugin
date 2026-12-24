// GPUStack-local file: no upstream counterpart in the Higress ai-proxy plugin.
// Covers the pure pieces of the modelMapping deny sentinel
// (gpustack/gpustack#6847 phase 2): the gate decision and the OpenAI-style
// error body. The I/O shell (enforceModelDeny) is deliberately thin for the
// same reason as enforceToolCallPairing -- proxytest cannot exercise real
// Envoy local-reply flush, so that part needs a test cluster.

package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestModelDenyDecision(t *testing.T) {
	tests := []struct {
		name       string
		sentinel   string
		finalModel string
		wantDeny   bool
	}{
		{
			name:       "unset_sentinel_never_denies",
			sentinel:   "",
			finalModel: "not-found-model",
			wantDeny:   false,
		},
		{
			name:       "unset_sentinel_empty_final_never_denies",
			sentinel:   "",
			finalModel: "",
			wantDeny:   false,
		},
		{
			name:       "sentinel_match_denies",
			sentinel:   "not-found-model",
			finalModel: "not-found-model",
			wantDeny:   true,
		},
		{
			name:       "declared_identity_passes",
			sentinel:   "not-found-model",
			finalModel: "qwen3-0.6b",
			wantDeny:   false,
		},
		{
			// No mapping recorded a name (protocol original, a transform that
			// bypasses the mapping sites): fail-open, documented in the README.
			name:       "empty_final_with_sentinel_passes",
			sentinel:   "not-found-model",
			finalModel: "",
			wantDeny:   false,
		},
		{
			name:       "match_is_exact_not_substring",
			sentinel:   "not-found-model",
			finalModel: "not-found-model-v2",
			wantDeny:   false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := modelDenyDecision(tt.sentinel, tt.finalModel); got != tt.wantDeny {
				t.Fatalf("modelDenyDecision(%q, %q) = %v, want %v",
					tt.sentinel, tt.finalModel, got, tt.wantDeny)
			}
		})
	}
}

func TestModelDenyErrorBody(t *testing.T) {
	t.Run("openai_envelope_names_requested_model", func(t *testing.T) {
		body := modelDenyErrorBody("qwen3-0.6b")
		if !json.Valid(body) {
			t.Fatalf("body is not valid JSON: %s", body)
		}
		if len(body) == 0 {
			t.Fatal("body must be non-empty (local-reply flush discipline)")
		}
		doc := gjson.ParseBytes(body)
		if got := doc.Get("error.type").String(); got != "invalid_request_error" {
			t.Errorf("error.type = %q, want invalid_request_error", got)
		}
		if got := doc.Get("error.code").String(); got != "model_not_found" {
			t.Errorf("error.code = %q, want model_not_found", got)
		}
		param := doc.Get("error.param")
		if !param.Exists() || param.Type != gjson.Null {
			t.Errorf("error.param must be present and null, got %s", param.Raw)
		}
		wantMsg := "The model `qwen3-0.6b` does not exist or you do not have access to it."
		if got := doc.Get("error.message").String(); got != wantMsg {
			t.Errorf("error.message = %q, want %q", got, wantMsg)
		}
	})

	t.Run("never_names_the_sentinel", func(t *testing.T) {
		// The builder only ever sees the requested model; the sentinel must
		// not leak into the reply even when the requested name resembles it.
		body := modelDenyErrorBody("some-declared-model")
		if strings.Contains(string(body), "not-found-model") {
			t.Errorf("reply leaks the sentinel: %s", body)
		}
	})

	t.Run("hostile_model_name_is_escaped", func(t *testing.T) {
		// Quotes, backslashes and control characters in a request-controlled
		// model name must be escaped by sjson, not break the envelope.
		for _, name := range []string{
			`a"b`,
			`a\b`,
			"a\nb",
			"`x`; DROP",
		} {
			body := modelDenyErrorBody(name)
			if !json.Valid(body) {
				t.Fatalf("model %q produced invalid JSON: %s", name, body)
			}
			msg := gjson.GetBytes(body, "error.message").String()
			if !strings.Contains(msg, name) {
				t.Errorf("message lost the requested model %q: %q", name, msg)
			}
		}
	})

	t.Run("empty_model_gets_unnamed_wording", func(t *testing.T) {
		body := modelDenyErrorBody("")
		if !json.Valid(body) {
			t.Fatalf("body is not valid JSON: %s", body)
		}
		wantMsg := "The model does not exist or you do not have access to it."
		if got := gjson.GetBytes(body, "error.message").String(); got != wantMsg {
			t.Errorf("error.message = %q, want %q", got, wantMsg)
		}
	})
}
