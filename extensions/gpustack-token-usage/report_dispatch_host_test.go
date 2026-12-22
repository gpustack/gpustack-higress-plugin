package main

import (
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// drainPendingReports drives the plugin context's tick and returns the usage
// reports it dispatched.
//
// Reports are no longer sent from the stream context: `reportMetrics` parks
// them on a shared queue and the plugin context's tick sends them, so that a
// VM rebuild cannot cancel one mid-flight (see report_dispatch.go). A host
// test therefore has to tick before it can assert on a report, and the
// callouts land on the plugin context rather than on the stream that produced
// them.
func drainPendingReports(t *testing.T, host wasmtest.TestHost) []proxytest.HttpCalloutAttribute {
	t.Helper()
	host.Tick()
	return host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
}

// firstReport returns the single report in a dispatched batch. Reports travel
// as a JSON array -- one callout per batch (see report_dispatch.go) -- so a
// host test asserting on a report reads the batch's only element.
func firstReport(t *testing.T, body []byte) gjson.Result {
	t.Helper()
	parsed := gjson.ParseBytes(body)
	if !parsed.IsArray() {
		t.Fatalf("batch body is not a JSON array: %s", body)
	}
	reports := parsed.Array()
	if len(reports) != 1 {
		t.Fatalf("batch carries %d reports; want 1 (%s)", len(reports), body)
	}
	return reports[0]
}
