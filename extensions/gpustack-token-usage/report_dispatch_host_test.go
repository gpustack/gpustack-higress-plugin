package main

import (
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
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
