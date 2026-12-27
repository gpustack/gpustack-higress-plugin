package main

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
)

func TestApplyAPIKeyIdentityHeaders(t *testing.T) {
	m := &ModelUsageMetrics{}
	applyAPIKeyIdentityHeaders(m, [][2]string{
		{"X-GPUStack-Api-Key-Id", "42"},
		{"X-GPUStack-Api-Key-Name", url.PathEscape("org-key / 测试")},
		{"X-GPUStack-Api-Key-Is-Custom", "true"},
		{"X-GPUStack-Consumer-Principal-Id", "100"},
	})
	if m.ApiKeyID == nil || *m.ApiKeyID != 42 {
		t.Fatalf("ApiKeyID = %v, want 42", m.ApiKeyID)
	}
	if m.ApiKeyName == nil || *m.ApiKeyName != "org-key / 测试" {
		t.Fatalf("ApiKeyName = %v, want org-key / 测试", m.ApiKeyName)
	}
	if m.ApiKeyIsCustom == nil || !*m.ApiKeyIsCustom {
		t.Fatalf("ApiKeyIsCustom = %v, want true", m.ApiKeyIsCustom)
	}
	if m.ConsumerPrincipalID == nil || *m.ConsumerPrincipalID != 100 {
		t.Fatalf("ConsumerPrincipalID = %v, want 100", m.ConsumerPrincipalID)
	}

	body, err := json.Marshal(m)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, needle := range []string{
		`"api_key_id":42`,
		`"api_key_name":"org-key / 测试"`,
		`"api_key_is_custom":true`,
		`"consumer_principal_id":100`,
	} {
		if !strings.Contains(string(body), needle) {
			t.Errorf("serialized payload missing %s: %s", needle, body)
		}
	}
}

func TestApplyAPIKeyIdentityHeadersIgnoresMalformedValues(t *testing.T) {
	m := &ModelUsageMetrics{}
	applyAPIKeyIdentityHeaders(m, [][2]string{
		{apiKeyIDHeader, "0"},
		{apiKeyNameHeader, "   "},
		{apiKeyIsCustomHeader, "maybe"},
		{consumerPrincipalIDHeader, "-5"},
	})
	if m.ApiKeyID != nil || m.ApiKeyName != nil || m.ApiKeyIsCustom != nil || m.ConsumerPrincipalID != nil {
		t.Fatalf("malformed headers populated fields: %+v", m)
	}
}

// Host-emulated E2E verification: verified API-key identity headers stamped by
// gpustack-ext-auth land on the JSON report posted to /v2/usage/gateway-metrics
// AND are stripped from the upstream request heading to the model provider.
func TestHostPropagatesAPIKeyIdentityAndStripsInternalHeaders(t *testing.T) {
	host, status := wasmtest.NewTestHost(imageHostConfig)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	defer host.Reset()
	host.InitHttp()
	if err := host.SetClusterName("outbound|80||model-7-qwen.static"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80")); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream")); err != nil {
		t.Fatal(err)
	}

	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"},
		{":method", "POST"},
		{":path", "/v1/chat/completions"},
		{"content-type", "application/json"},
		{"x-mse-consumer", "ak_org_1.gpustack-7"},
		{apiKeyIDHeader, "42"},
		{apiKeyNameHeader, url.PathEscape("org-key / 测试")},
		{apiKeyIsCustomHeader, "false"},
		{consumerPrincipalIDHeader, "100"},
	})
	host.CallOnHttpRequestBody([]byte(`{"model":"qwen","messages":[{"role":"user","content":"hi"}]}`))

	// Internal verified key-identity headers must be stripped before reaching
	// the upstream model provider.
	upstreamHeaders := host.GetRequestHeaders()
	for _, h := range upstreamHeaders {
		if isAPIKeyIdentityHeader(h[0]) {
			t.Errorf("upstream request leaked internal header %s=%q", h[0], h[1])
		}
	}

	host.CallOnHttpResponseHeaders([][2]string{
		{":status", "200"},
		{"content-type", "application/json"},
	}, wasmtest.WithEndOfStream(false))
	host.CallOnHttpStreamingResponseBody(
		[]byte(`{"id":"chatcmpl-1","model":"qwen","usage":{"prompt_tokens":10,"completion_tokens":5,"total_tokens":15}}`),
		true,
	)
	host.CompleteHttp()

	callouts := drainPendingReports(t, host)
	if len(callouts) != 1 {
		t.Fatalf("got %d usage reports; want 1", len(callouts))
	}
	report := firstReport(t, callouts[0].Body)
	if report.Get("api_key_id").Int() != 42 {
		t.Errorf("report api_key_id = %s, want 42", report.Get("api_key_id").Raw)
	}
	if report.Get("api_key_name").String() != "org-key / 测试" {
		t.Errorf("report api_key_name = %q, want org-key / 测试", report.Get("api_key_name").String())
	}
	if !report.Get("api_key_is_custom").Exists() || report.Get("api_key_is_custom").Bool() {
		t.Errorf("report api_key_is_custom = %s, want false", report.Get("api_key_is_custom").Raw)
	}
	if report.Get("consumer_principal_id").Int() != 100 {
		t.Errorf("report consumer_principal_id = %s, want 100", report.Get("consumer_principal_id").Raw)
	}
}
