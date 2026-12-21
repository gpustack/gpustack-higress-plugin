package main

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// These cover the report path itself: where a report is parked, who sends it,
// and when the plugin is willing to have its VM rebuilt.

var dispatchHostConfig = json.RawMessage(`{
	"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"}
}`)

// runDispatchExchange drives one embeddings request to stream done and
// returns the host, with the stream context already gone.
func runDispatchExchange(t *testing.T, host wasmtest.TestHost) {
	t.Helper()
	host.InitHttp()
	if err := host.SetClusterName("outbound|80||model-7-flux.static"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80")); err != nil {
		t.Fatal(err)
	}
	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/embeddings"},
		{"content-type", "application/json"},
	})
	host.CallOnHttpRequestBody([]byte(`{"model":"m","input":"hi"}`))
	host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "application/json"}})
	host.CallOnHttpResponseBody([]byte(`{"model":"m","usage":{"prompt_tokens":1,"completion_tokens":2,"total_tokens":3}}`))
	host.CompleteHttp()
}

// tickPastGate drives the plugin context's tick after waiting out the
// wrapper's period gate: it only runs a tick function once per period, so two
// ticks inside one period would make the second a no-op and quietly test
// nothing.
func tickPastGate(t *testing.T, host wasmtest.TestHost) {
	t.Helper()
	time.Sleep(reportTickPeriodMs * time.Millisecond)
	host.Tick()
}

func newDispatchHost(t *testing.T) wasmtest.TestHost {
	t.Helper()
	host, status := wasmtest.NewTestHost(dispatchHostConfig)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	t.Cleanup(host.Reset)
	return host
}

// The bug this fixes is a report cancelled by a teardown. A report that has
// not been dispatched when its stream context is destroyed must still be
// delivered, and must be delivered exactly once however often the tick runs.
func TestReportIsDeliveredAfterTheStreamContextIsGone(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)

	if got := host.GetQueueSize(pendingReportsQueueID); got != 1 {
		t.Fatalf("parked reports after stream done = %d; want 1", got)
	}
	if got := len(drainPendingReports(t, host)); got != 1 {
		t.Fatalf("dispatched reports = %d; want 1", got)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the tick = %d; want 0", got)
	}

	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != 1 {
		t.Fatalf("got %d usage reports; want 1", len(callouts))
	}
	if got := gjson.GetBytes(callouts[0].Body, "total_token").Int(); got != 3 {
		t.Errorf("total_token = %d; want 3 (%s)", got, callouts[0].Body)
	}

	// A second tick must not send it again: the report endpoint has no dedup
	// key, so a duplicate would count the request twice.
	tickPastGate(t, host)
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 1 {
		t.Fatalf("got %d usage reports after a second tick; want 1", got)
	}
}

// A rebuild cancels every callout the plugin context still owns, so the
// plugin must not ask for one while a report is in flight.
func TestRebuildIsNotRequestedWhileAReportIsInFlight(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()

	drainPendingReports(t, host)
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight = %d; want 1", reportsInFlight)
	}
	if _, err := host.GetProperty([]string{"wasm_need_rebuild"}); err == nil {
		t.Fatal("rebuild requested while a report was still in flight")
	}

	// Answering the report makes the VM safe to rebuild.
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	host.CallOnHttpCallResponse(callouts[0].CalloutID, [][2]string{{":status", "200"}}, nil, nil)
	if reportsInFlight != 0 {
		t.Fatalf("reportsInFlight after the response = %d; want 0", reportsInFlight)
	}
	tickPastGate(t, host)
	if _, err := host.GetProperty([]string{"wasm_need_rebuild"}); err != nil {
		t.Fatalf("rebuild not requested with nothing in flight: %v", err)
	}
}

// Once the rebuild is requested the host may take this VM at any moment, so
// this VM must stop dispatching: a report it put in flight would be cancelled
// with it. Reports keep being parked, and are sent when the hold ends.
func TestReportsAreHeldWhileARebuildIsPending(t *testing.T) {
	host := newDispatchHost(t)
	armRebuild()
	host.Tick()
	if !rebuildHold {
		t.Fatal("rebuild not requested with an empty queue")
	}

	runDispatchExchange(t, host)
	tickPastGate(t, host)
	if got := host.GetQueueSize(pendingReportsQueueID); got != 1 {
		t.Fatalf("parked reports during the hold = %d; want 1", got)
	}
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 0 {
		t.Fatalf("dispatched %d reports during the hold; want 0", got)
	}

	// The host may defer a rebuild; a hold that never ends would stop
	// reporting altogether, so it expires.
	rebuildHoldSince = time.Now().Add(-rebuildHoldMax - time.Second)
	tickPastGate(t, host)
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 1 {
		t.Fatalf("dispatched %d reports after the hold expired; want 1", got)
	}
}

// The request count is one of the two thresholds that used to be the host's.
func TestRequestCountArmsTheRebuild(t *testing.T) {
	newDispatchHost(t)
	requestsSinceStart = 0
	rebuildWanted = false
	rebuildWantedSince = time.Time{}
	for i := 0; i < rebuildAfterRequests-1; i++ {
		noteRequestForRebuild()
	}
	if rebuildWanted {
		t.Fatalf("rebuild armed after %d requests; want %d", rebuildAfterRequests-1, rebuildAfterRequests)
	}
	noteRequestForRebuild()
	if !rebuildWanted {
		t.Fatalf("rebuild not armed after %d requests", rebuildAfterRequests)
	}
}

// The queue and its drain are plugin-wide. parseConfig runs once per rule, so
// a rule that reports nothing is parsed after the ones that do -- and must not
// take the queue away from them.
func TestRuleWithoutAnEndpointDoesNotDisableReporting(t *testing.T) {
	cfg := json.RawMessage(`{
		"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"},
		"_rules_": [
			{"_match_domain_": ["never.invalid"]}
		]
	}`)
	host, status := wasmtest.NewTestHost(cfg)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	t.Cleanup(host.Reset)
	if !pendingReportsRegistered {
		t.Fatal("the endpoint-less rule unregistered the report queue")
	}

	runDispatchExchange(t, host)
	if got := len(drainPendingReports(t, host)); got != 1 {
		t.Fatalf("dispatched reports = %d; want 1", got)
	}
}

// A plugin start is a new plugin context: what the previous one was counting
// is the host's to cancel, and the wrapper drops the tick functions it
// collected, so the drain has to be registered again.
func TestPluginStartResetsDispatchState(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()
	drainPendingReports(t, host)
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight = %d; want 1", reportsInFlight)
	}
	if _, err := host.GetProperty([]string{"wasm_need_rebuild"}); err == nil {
		t.Fatal("rebuild requested while a report was still in flight")
	}

	// The harness can hold only one host at a time, so the next plugin start
	// is driven directly. That it runs on every real start is what makes
	// each host in this package begin from clean state.
	if err := onPluginStartOrReload(nil); err != nil {
		t.Fatalf("plugin start: %v", err)
	}
	if reportsInFlight != 0 || rebuildWanted || rebuildHold || pendingReportsRegistered {
		t.Fatalf("state carried into the next plugin start: inFlight=%d wanted=%v hold=%v registered=%v",
			reportsInFlight, rebuildWanted, rebuildHold, pendingReportsRegistered)
	}

	// The previous context's report is answered late; it belongs to a plugin
	// context that is gone and must not take this one's count negative.
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	host.CallOnHttpCallResponse(callouts[0].CalloutID, [][2]string{{":status", "200"}}, nil, nil)
	if reportsInFlight != 0 {
		t.Fatalf("reportsInFlight after a stale response = %d; want 0", reportsInFlight)
	}
}
