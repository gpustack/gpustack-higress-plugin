package main

import (
	"encoding/binary"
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

// startStream runs only the request header phase, which is where a stream
// turns an armed rebuild into an actual request.
func startStream(t *testing.T, host wasmtest.TestHost) {
	t.Helper()
	host.InitHttp()
	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/embeddings"},
		{"content-type", "application/json"},
	})
}

// rebuildRequested reports whether the host has been asked to rebuild.
func rebuildRequested(host wasmtest.TestHost) bool {
	_, err := host.GetProperty([]string{"wasm_need_rebuild"})
	return err == nil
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

// The body is parked as JSON, not as base64: the report the plugin context
// sends must be byte-identical to the one the stream built.
func TestParkedReportKeepsItsBody(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	callouts := drainPendingReports(t, host)
	if len(callouts) != 1 {
		t.Fatalf("dispatched reports = %d; want 1", len(callouts))
	}
	if !json.Valid(callouts[0].Body) {
		t.Fatalf("dispatched body is not JSON: %q", callouts[0].Body)
	}
	if got := gjson.GetBytes(callouts[0].Body, "model").String(); got != "m" {
		t.Errorf("model = %q; want m (%s)", got, callouts[0].Body)
	}
}

// A rebuild cancels every callout the plugin context still owns, so the
// plugin must not even arm one while a report is in flight.
func TestRebuildIsNotArmedWhileAReportIsInFlight(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()

	drainPendingReports(t, host)
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight = %d; want 1", reportsInFlight)
	}
	if rebuildArmed || rebuildHold {
		t.Fatal("a rebuild was armed while a report was still in flight")
	}
	if rebuildRequested(host) {
		t.Fatal("the host was asked to rebuild while a report was still in flight")
	}

	// Answering the report makes the VM safe to rebuild.
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	host.CallOnHttpCallResponse(callouts[0].CalloutID, [][2]string{{":status", "200"}}, nil, nil)
	if reportsInFlight != 0 {
		t.Fatalf("reportsInFlight after the response = %d; want 0", reportsInFlight)
	}
	tickPastGate(t, host)
	if !rebuildArmed {
		t.Fatal("not armed with the queue drained and nothing in flight")
	}
}

// The host's `Context::setProperty` returns NotFound without stream info, so
// the `wasm_need_rebuild` branch is unreachable from the plugin context: the
// tick may decide, but only a stream may ask. The emulator accepts the
// property from any context, which is exactly why this has to be asserted
// here rather than left to the host.
func TestRebuildIsRequestedFromAStreamContext(t *testing.T) {
	host := newDispatchHost(t)
	armRebuild()

	// Ticks alone must never ask the host.
	host.Tick()
	tickPastGate(t, host)
	if !rebuildArmed {
		t.Fatal("not armed at a safe point")
	}
	if rebuildRequested(host) {
		t.Fatal("the plugin context asked the host for a rebuild; it has no stream info, so the host would ignore it")
	}

	// A stream's header phase is where the ask belongs.
	startStream(t, host)
	if !rebuildRequested(host) {
		t.Fatal("a stream did not ask the host for the rebuild")
	}
	if !rebuildHold {
		t.Fatal("dispatch was not held after the rebuild was requested")
	}
}

// Once the rebuild is requested the host may take this VM at any moment, so
// this VM must stop dispatching: a report it put in flight would be cancelled
// with it. Reports keep being parked, and are sent when the hold ends.
func TestReportsAreHeldWhileARebuildIsPending(t *testing.T) {
	host := newDispatchHost(t)
	armRebuild()
	host.Tick()
	startStream(t, host)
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

	// The host may never rebuild. The hold is bounded so that reporting
	// cannot stop for good, and past the bound this VM does not ask again:
	// the flag is already set and asking changes nothing.
	rebuildHoldSince = time.Now().Add(-rebuildHoldMax - time.Second)
	tickPastGate(t, host)
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 1 {
		t.Fatalf("dispatched %d reports after the hold expired; want 1", got)
	}
	if !rebuildAsked || rebuildArmed {
		t.Fatalf("after the hold expired: asked=%v armed=%v; want asked and not armed", rebuildAsked, rebuildArmed)
	}
}

// A safe point that no stream turns into a request is free to give up:
// nothing has been asked of the host, so dispatch simply resumes and the
// ask waits for a stream.
func TestArmedRebuildIsGivenUpWhenNoStreamArrives(t *testing.T) {
	host := newDispatchHost(t)
	armRebuild()
	host.Tick()
	if !rebuildArmed {
		t.Fatal("not armed at a safe point")
	}

	rebuildArmedSince = time.Now().Add(-rebuildArmedMax - time.Second)
	tickPastGate(t, host)
	if rebuildArmed {
		t.Fatal("still armed after the armed window expired")
	}
	if !rebuildDeferred {
		t.Fatal("the ask was not deferred to the next stream")
	}
	if rebuildRequested(host) {
		t.Fatal("the host was asked for a rebuild without a stream")
	}

	// The deferred ask is retried when a stream arrives -- as a want, not as
	// a request: the stream that re-arms it has a report of its own in
	// flight, so the next safe point is what turns it into an ask.
	runDispatchExchange(t, host)
	if !rebuildWanted {
		t.Fatal("the deferred ask was not re-armed by the stream")
	}
	if rebuildRequested(host) {
		t.Fatal("the host was asked for a rebuild outside a safe point")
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

// The memory ceiling is the other one, and it is read in the header phase
// like the wrapper read it.
func TestMemoryThresholdArmsTheRebuild(t *testing.T) {
	host := newDispatchHost(t)
	requestsSinceStart = 0
	rebuildWanted = false
	rebuildWantedSince = time.Time{}

	below := make([]byte, 8)
	binary.LittleEndian.PutUint64(below, rebuildMaxMemBytes-1)
	if err := host.SetProperty([]string{"plugin_vm_memory"}, below); err != nil {
		t.Fatal(err)
	}
	noteRequestForRebuild()
	if rebuildWanted {
		t.Fatal("rebuild armed below the memory threshold")
	}

	at := make([]byte, 8)
	binary.LittleEndian.PutUint64(at, rebuildMaxMemBytes)
	if err := host.SetProperty([]string{"plugin_vm_memory"}, at); err != nil {
		t.Fatal(err)
	}
	noteRequestForRebuild()
	if !rebuildWanted {
		t.Fatal("rebuild not armed at the memory threshold")
	}
}

// A report the host fails rather than answers never runs its callback, so a
// rebuild waiting for a safe point would wait forever. The force path is what
// stops that, at the cost of the reports then in flight.
func TestForcePathArmsTheRebuildWithAReportInFlight(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()
	drainPendingReports(t, host)
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight = %d; want 1", reportsInFlight)
	}

	// Not forced yet: the report is still in flight and the wait is short.
	tickPastGate(t, host)
	if rebuildArmed {
		t.Fatal("armed before the force deadline with a report in flight")
	}

	rebuildWantedSince = time.Now().Add(-rebuildForceAfter - time.Second)
	tickPastGate(t, host)
	if !rebuildArmed {
		t.Fatal("the force path did not arm the rebuild")
	}
	if rebuildRequested(host) {
		t.Fatal("the plugin context asked the host; only a stream may")
	}
}

// A backlog must not become unbounded concurrency: reports wait on the
// queue until this VM has a free callout slot, and a tick dispatches no more
// than the slots it has.
func TestDispatchIsBoundedByReportsInFlight(t *testing.T) {
	host := newDispatchHost(t)
	config := PluginConfig{Endpoint: &EndpointConfig{
		ServiceName: "gpustack.static",
		ServicePort: 80,
		Path:        "/v2/usage/gateway-metrics",
		TimeoutMs:   5000,
	}}
	const extra = 2
	for i := 0; i < maxReportsInFlight+extra; i++ {
		enqueueReport(config, config.Endpoint.Path, nil, []byte(`{"total_token":1}`), "route")
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != maxReportsInFlight+extra {
		t.Fatalf("parked reports = %d; want %d", got, maxReportsInFlight+extra)
	}

	host.Tick()
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != maxReportsInFlight {
		t.Fatalf("dispatched in one tick = %d; want %d", len(callouts), maxReportsInFlight)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != extra {
		t.Fatalf("parked reports after the bounded tick = %d; want %d", got, extra)
	}
	// The emulator shifts the slice it hands out as callouts are answered,
	// so the ids are taken now rather than read back later.
	ids := make([]uint32, 0, len(callouts))
	for _, callout := range callouts {
		ids = append(ids, callout.CalloutID)
	}

	// A second tick with every slot still taken dispatches nothing: the
	// queue is the buffer, not the callout count.
	tickPastGate(t, host)
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != maxReportsInFlight {
		t.Fatalf("dispatched with no free slot = %d; want %d", got, maxReportsInFlight)
	}

	// Answering the callouts frees the slots, and the rest goes out.
	for _, id := range ids {
		host.CallOnHttpCallResponse(id, [][2]string{{":status", "200"}}, nil, nil)
	}
	if reportsInFlight != 0 {
		t.Fatalf("reportsInFlight after the responses = %d; want 0", reportsInFlight)
	}
	tickPastGate(t, host)
	// Answered callouts leave the emulator's list, so what is left is what
	// this tick dispatched.
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != extra {
		t.Fatalf("dispatched after the slots freed = %d; want %d", got, extra)
	}
	if reportsInFlight != extra {
		t.Fatalf("reportsInFlight after the slots freed = %d; want %d", reportsInFlight, extra)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the slots freed = %d; want 0", got)
	}
}

// The Go SDK has no proxy_on_http_call_failure, so a callout the host fails
// rather than answers never runs its callback. Its slot is given up once the
// callout is past its own timeout, or enough of them would stop reporting
// altogether -- and a late answer must not take a second slot with it.
func TestExpiredCalloutsReleaseTheirSlot(t *testing.T) {
	host := newDispatchHost(t)
	config := PluginConfig{Endpoint: &EndpointConfig{
		ServiceName: "gpustack.static",
		ServicePort: 80,
		Path:        "/v2/usage/gateway-metrics",
		TimeoutMs:   1,
	}}
	enqueueReport(config, config.Endpoint.Path, nil, []byte(`{"total_token":1}`), "route")
	host.Tick()
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight = %d; want 1", reportsInFlight)
	}

	time.Sleep(time.Duration(config.Endpoint.TimeoutMs)*time.Millisecond + inFlightGrace + 100*time.Millisecond)
	enqueueReport(config, config.Endpoint.Path, nil, []byte(`{"total_token":2}`), "route")
	tickPastGate(t, host)
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight after the reaper = %d; want 1", reportsInFlight)
	}
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != 2 {
		t.Fatalf("dispatched reports = %d; want 2 (the reaped slot was reused)", len(callouts))
	}

	// The reaped callout is answered late; it must not release the slot the
	// second report is using.
	host.CallOnHttpCallResponse(callouts[0].CalloutID, [][2]string{{":status", "200"}}, nil, nil)
	if reportsInFlight != 1 {
		t.Fatalf("reportsInFlight after the late answer = %d; want 1", reportsInFlight)
	}
}

// The queue and its drain are plugin-wide. parseConfig runs once for the
// global config and once per rule, so a rule that reports nothing is parsed
// after the ones that do -- and must not take the queue away from them.
func TestRuleWithoutAnEndpointDoesNotDisableReporting(t *testing.T) {
	cfg := json.RawMessage(`{
		"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"},
		"_rules_": [
			{"_match_domain_": ["reporting.invalid"], "endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"}},
			{"_match_domain_": ["silent.invalid"]}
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
	if rebuildRequested(host) {
		t.Fatal("rebuild requested while a report was still in flight")
	}

	// The harness can hold only one host at a time, so the next plugin start
	// is driven directly. That it runs on every real start is what makes
	// each host in this package begin from clean state.
	if err := onPluginStartOrReload(nil); err != nil {
		t.Fatalf("plugin start: %v", err)
	}
	if reportsInFlight != 0 || rebuildWanted || rebuildArmed || rebuildHold || rebuildAsked || pendingReportsRegistered {
		t.Fatalf("state carried into the next plugin start: inFlight=%d wanted=%v armed=%v hold=%v asked=%v registered=%v",
			reportsInFlight, rebuildWanted, rebuildArmed, rebuildHold, rebuildAsked, pendingReportsRegistered)
	}

	// The previous context's report is answered late; it belongs to a plugin
	// context that is gone and must not take this one's count negative.
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	host.CallOnHttpCallResponse(callouts[0].CalloutID, [][2]string{{":status", "200"}}, nil, nil)
	if reportsInFlight != 0 {
		t.Fatalf("reportsInFlight after a stale response = %d; want 0", reportsInFlight)
	}
}

// A configuration parseConfig rejects must not leave a queue and a drain
// registered: no request will ever use that configuration.
func TestRejectedConfigDoesNotRegisterTheQueue(t *testing.T) {
	cfg := json.RawMessage(`{
		"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"},
		"additionalClusterNameRegexps": ["("]
	}`)
	host, status := wasmtest.NewTestHost(cfg)
	// The emulator hands out a process-wide mock-host lock that only Reset
	// releases, so a rejected start has to be reset like any other.
	t.Cleanup(host.Reset)
	if status == types.OnPluginStartStatusOK {
		t.Fatal("plugin start succeeded with an invalid cluster_name regexp")
	}
	if pendingReportsRegistered || tickRegistered {
		t.Fatalf("registered for a rejected config: registered=%v tick=%v", pendingReportsRegistered, tickRegistered)
	}
}
