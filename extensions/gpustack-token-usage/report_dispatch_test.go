package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/proxytest"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

// These cover the report path itself: where a report is parked, how it is
// batched, who sends it, what happens when a batch fails, and when the plugin
// is willing to have its VM rebuilt.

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

// dispatchConfig is an endpoint for reports a test parks directly.
func dispatchConfig(serviceName, path string) PluginConfig {
	return PluginConfig{Endpoint: &EndpointConfig{
		ServiceName: serviceName,
		ServicePort: 80,
		Path:        path,
		TimeoutMs:   5000,
	}}
}

// parkReports puts n reports on the queue for one endpoint, each with a body
// only a test would send.
func parkReports(t *testing.T, config PluginConfig, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		enqueueReport(config, config.Endpoint.Path, nil, []byte(`{"total_token":1}`), "route")
	}
}

// takeQueuedReports reads every report parked on the queue, in queue order,
// and puts them back as they were. The emulator exposes only the queue's
// size, so a test that asserts on the reports themselves has to take them
// off; parking them again keeps their order and their attempts.
func takeQueuedReports(t *testing.T) []pendingReport {
	t.Helper()
	var reports []pendingReport
	for {
		data, err := proxywasm.DequeueSharedQueue(pendingReportsQueueID)
		if err != nil {
			if errors.Is(err, types.ErrorStatusEmpty) {
				break
			}
			t.Fatalf("dequeue parked report: %v", err)
		}
		var report pendingReport
		if err := json.Unmarshal(data, &report); err != nil {
			t.Fatalf("decode parked report: %v", err)
		}
		reports = append(reports, report)
	}
	for _, report := range reports {
		parkPendingReport(report)
	}
	return reports
}

// batchReports parses a callout body, which is a JSON array of report bodies.
func batchReports(t *testing.T, callout proxytest.HttpCalloutAttribute) []gjson.Result {
	t.Helper()
	if !gjson.ValidBytes(callout.Body) {
		t.Fatalf("batch body is not JSON: %q", callout.Body)
	}
	parsed := gjson.ParseBytes(callout.Body)
	if !parsed.IsArray() {
		t.Fatalf("batch body is not a JSON array: %s", callout.Body)
	}
	return parsed.Array()
}

// answerBatch answers one callout with a status.
func answerBatch(host wasmtest.TestHost, id uint32, status string) {
	host.CallOnHttpCallResponse(id, [][2]string{{":status", status}}, nil, nil)
}

// The bug this fixes is a report cancelled by a teardown. A report that has
// not been dispatched when its stream context is destroyed must still be
// delivered -- in a batch -- and only once the server has taken it.
func TestReportIsDeliveredAfterTheStreamContextIsGone(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)

	if got := host.GetQueueSize(pendingReportsQueueID); got != 1 {
		t.Fatalf("parked reports after stream done = %d; want 1", got)
	}
	if got := len(drainPendingReports(t, host)); got != 1 {
		t.Fatalf("dispatched batches = %d; want 1", got)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the tick = %d; want 0", got)
	}

	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	reports := batchReports(t, callouts[0])
	if len(reports) != 1 {
		t.Fatalf("batch carries %d reports; want 1", len(reports))
	}
	if got := reports[0].Get("total_token").Int(); got != 3 {
		t.Errorf("total_token = %d; want 3 (%s)", got, callouts[0].Body)
	}

	// A second tick must not send it again while the batch is unanswered.
	tickPastGate(t, host)
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 1 {
		t.Fatalf("got %d batches after a second tick; want 1", got)
	}
}

// The body is parked as JSON, not as base64: the report the plugin context
// sends must be the one the stream built, inside a JSON array.
func TestParkedReportKeepsItsBody(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	callouts := drainPendingReports(t, host)
	if len(callouts) != 1 {
		t.Fatalf("dispatched batches = %d; want 1", len(callouts))
	}
	reports := batchReports(t, callouts[0])
	if got := reports[0].Get("model").String(); got != "m" {
		t.Errorf("model = %q; want m (%s)", got, callouts[0].Body)
	}
}

// Reports are grouped by endpoint and cut into batches of at most
// maxReportsPerBatch, each batch one callout whose body is a JSON array.
func TestReportsAreGroupedAndBatched(t *testing.T) {
	host := newDispatchHost(t)
	parkReports(t, dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics"), 250)
	parkReports(t, dispatchConfig("other.static", "/v2/usage/gateway-metrics"), 3)
	parkReports(t, dispatchConfig("gpustack.static", "/other"), 1)

	callouts := drainPendingReports(t, host)
	byEndpoint := map[string]int{}
	for _, callout := range callouts {
		reports := batchReports(t, callout)
		if len(reports) == 0 || len(reports) > maxReportsPerBatch {
			t.Fatalf("batch carries %d reports; want 1..%d", len(reports), maxReportsPerBatch)
		}
		path := ""
		for _, header := range callout.Headers {
			if header[0] == ":path" {
				path = header[1]
			}
		}
		byEndpoint[callout.Upstream+" "+path] += len(reports)
	}
	total := 0
	for _, n := range byEndpoint {
		total += n
	}
	if total != 254 {
		t.Fatalf("dispatched %d reports; want 254", total)
	}
	// Three endpoints, so at least three batches, and the big one needs
	// three on its own: 250 reports at 100 per batch.
	if len(callouts) < 5 {
		t.Fatalf("got %d batches; want at least 5", len(callouts))
	}
	if len(byEndpoint) != 3 {
		t.Fatalf("reports went to %d endpoints; want 3 (%v)", len(byEndpoint), byEndpoint)
	}
}

// header_add is a map, so its iteration order is random. The grouping key
// marshals the header slice as-is, so reports for one endpoint must build the
// same slice regardless of iteration order or they land in separate batches.
func TestReportHeadersAreStableAcrossMapIterationOrder(t *testing.T) {
	host := newDispatchHost(t)
	config := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics")
	first := buildReportHeaders(map[string]string{
		"x-api-key": "secret",
		"x-org":     "org",
		"x-tenant":  "tenant",
		"x-user":    "user",
		"x-version": "1",
	})
	second := buildReportHeaders(map[string]string{
		"x-version": "1",
		"x-user":    "user",
		"x-tenant":  "tenant",
		"x-org":     "org",
		"x-api-key": "secret",
	})
	want := [][2]string{
		{"content-type", "application/json"},
		{"x-api-key", "secret"},
		{"x-org", "org"},
		{"x-tenant", "tenant"},
		{"x-user", "user"},
		{"x-version", "1"},
	}
	if !reflect.DeepEqual(first, want) {
		t.Fatalf("headers are not sorted by key then value: %v", first)
	}
	if !reflect.DeepEqual(first, second) {
		t.Fatalf("header order follows map iteration: %v vs %v", first, second)
	}

	for _, headers := range [][][2]string{first, second} {
		enqueueReport(config, config.Endpoint.Path, headers, []byte(`{"total_token":1}`), "route")
	}
	callouts := drainPendingReports(t, host)
	if len(callouts) != 1 {
		t.Fatalf("reports with the same header set were split into %d batches; want 1", len(callouts))
	}
	if got := len(batchReports(t, callouts[0])); got != 2 {
		t.Fatalf("the batch carries %d reports; want 2", got)
	}
}

// Two rules can share service, port, path and headers and differ only in
// timeout_ms. A batch is sent with the longest timeout of its reports, so
// merging them would stretch the shorter rule's timeout and hold its slot for
// the longer one; the timeout is part of the batching identity instead.
func TestDifferentTimeoutsAreNotBatchedTogether(t *testing.T) {
	host := newDispatchHost(t)
	short := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics")
	short.Endpoint.TimeoutMs = 1000
	long := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics")
	long.Endpoint.TimeoutMs = 5000
	parkReports(t, short, 1)
	parkReports(t, long, 1)

	callouts := drainPendingReports(t, host)
	if len(callouts) != 2 {
		t.Fatalf("reports with different timeouts landed in %d batches; want 2", len(callouts))
	}
	for _, callout := range callouts {
		if got := len(batchReports(t, callout)); got != 1 {
			t.Fatalf("a batch carries %d reports; want 1", got)
		}
	}
	if len(inFlightCallouts) != 2 {
		t.Fatalf("batches in flight = %d; want 2", len(inFlightCallouts))
	}

	// The emulator's callout attribute carries no timeout, but each slot's
	// deadline is its own timeout plus the grace.
	remaining := map[uint32]time.Duration{}
	for _, callout := range inFlightCallouts {
		if len(callout.reports) != 1 {
			t.Fatalf("a batch carries %d reports; want 1", len(callout.reports))
		}
		remaining[callout.reports[0].TimeoutMs] = time.Until(callout.deadline)
	}
	if len(remaining) != 2 {
		t.Fatalf("saw %d distinct timeouts; want 2 (%v)", len(remaining), remaining)
	}
	for timeoutMs, got := range remaining {
		want := time.Duration(timeoutMs)*time.Millisecond + inFlightGrace
		if got > want || want-got > 500*time.Millisecond {
			t.Fatalf("timeout %d ms: slot deadline in %s; want about %s", timeoutMs, got, want)
		}
	}
}

// One tick takes at most maxReportsPerTick reports off the queue; the rest
// waits for the next tick.
func TestDrainIsCappedPerTick(t *testing.T) {
	host := newDispatchHost(t)
	config := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics")
	const total = maxReportsPerTick + 44
	parkReports(t, config, total)

	host.Tick()
	if got := host.GetQueueSize(pendingReportsQueueID); got != total-maxReportsPerTick {
		t.Fatalf("parked reports after one tick = %d; want %d", got, total-maxReportsPerTick)
	}
	dispatched := 0
	for _, callout := range host.GetCalloutAttributesFromContext(proxytest.PluginContextID) {
		dispatched += len(batchReports(t, callout))
	}
	if dispatched != maxReportsPerTick {
		t.Fatalf("dispatched in one tick = %d; want %d", dispatched, maxReportsPerTick)
	}
}

// The bound is on batches, not reports: a VM with every callout slot taken
// leaves what it cannot send on the queue, and sends it once a slot frees.
func TestDispatchIsBoundedByCalloutsInFlight(t *testing.T) {
	host := newDispatchHost(t)

	// One report per endpoint makes one batch per slot: maxCalloutsInFlight
	// batches fill every slot, and the last endpoint's two reports stay.
	for i := 0; i < maxCalloutsInFlight; i++ {
		config := dispatchConfig("gpustack.static", fmt.Sprintf("/v2/usage/gateway-metrics/%d", i))
		parkReports(t, config, 1)
	}
	tail := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics/tail")
	parkReports(t, tail, 2)

	host.Tick()
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != maxCalloutsInFlight {
		t.Fatalf("dispatched %d batches; want %d (one per slot)", len(callouts), maxCalloutsInFlight)
	}
	if len(inFlightCallouts) != maxCalloutsInFlight {
		t.Fatalf("batches in flight = %d; want %d", len(inFlightCallouts), maxCalloutsInFlight)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 2 {
		t.Fatalf("parked reports = %d; want 2 (nothing may be dropped for want of a slot)", got)
	}

	// Answering the outstanding batches frees their slots; the next tick
	// sends the rest.
	// The emulator shifts the context's callout list on every answer, so the
	// ids are taken before the first one.
	ids := make([]uint32, 0, len(callouts))
	for _, callout := range callouts {
		ids = append(ids, callout.CalloutID)
	}
	for _, id := range ids {
		answerBatch(host, id, "200")
	}
	if len(inFlightCallouts) != 0 {
		t.Fatalf("batches in flight after the answers = %d; want 0", len(inFlightCallouts))
	}
	tickPastGate(t, host)

	callouts = host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != 1 {
		t.Fatalf("batches after the slots freed = %d; want 1", len(callouts))
	}
	if got := len(batchReports(t, callouts[0])); got != 2 {
		t.Fatalf("the released batch carries %d reports; want 2", got)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the slots freed = %d; want 0", got)
	}
}

// A batch the endpoint refuses goes back on the queue, attempts raised, and
// the retry carries the same body.
func TestNon2xxRetriesTheBatch(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)

	callouts := drainPendingReports(t, host)
	if len(callouts) != 1 {
		t.Fatalf("dispatched batches = %d; want 1", len(callouts))
	}
	first := string(callouts[0].Body)
	answerBatch(host, callouts[0].CalloutID, "500")

	// A failed batch is back on the queue at once, not held in the VM: the
	// next tick is what sends it again.
	if got := host.GetQueueSize(pendingReportsQueueID); got != 1 {
		t.Fatalf("parked reports after the failure = %d; want 1", got)
	}
	tickPastGate(t, host)
	retried := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(retried) != 1 {
		t.Fatalf("batches after the retry = %d; want 1", len(retried))
	}
	if got := string(retried[0].Body); got != first {
		t.Fatalf("the retry changed the batch body: %s", got)
	}
}

// A batch the host refuses to dispatch is requeued the same way a non-2xx
// answer is. The wrapper returns an error for a path url.Parse rejects,
// which is the nearest thing to a dispatch failure the emulator offers.
func TestDispatchFailureRequeuesTheBatch(t *testing.T) {
	host := newDispatchHost(t)
	reports := []pendingReport{{
		ServiceName: "gpustack.static",
		ServicePort: 80,
		Path:        "/v2/usage/\x7fbad",
		TimeoutMs:   5000,
		Body:        json.RawMessage(`{"total_token":1}`),
		Route:       "route",
	}}
	dispatchBatch(reports)
	if len(inFlightCallouts) != 0 {
		t.Fatalf("batches in flight after a dispatch failure = %d; want 0", len(inFlightCallouts))
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 1 {
		t.Fatalf("parked reports after a dispatch failure = %d; want 1", got)
	}
	if reports[0].Attempts != 1 {
		t.Fatalf("attempts = %d; want 1", reports[0].Attempts)
	}
}

// A dispatch the host refuses fails synchronously and requeues its reports on
// the queue the tick is still draining. Taking them again in the same tick
// would spend the retry budget before the endpoint gets a tick to recover, so
// the drain stops for the rest of the tick: one batch is attempted, and the
// backlog -- including the requeued batch -- waits for the next tick.
func TestSynchronousDispatchFailureStopsTheTick(t *testing.T) {
	host := newDispatchHost(t)
	config := dispatchConfig("gpustack.static", "/v2/usage/\x7fbad")
	parkReports(t, config, 150)

	host.Tick()

	// The emulator records no callout for a Post it refuses, so the one
	// attempted batch is read off the queue: its 100 reports came back with
	// their attempts raised, and the 50 the tick never reached are untouched.
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 0 {
		t.Fatalf("a dispatch the host refused produced %d callouts; want 0", got)
	}
	if len(inFlightCallouts) != 0 {
		t.Fatalf("batches in flight after a dispatch failure = %d; want 0", len(inFlightCallouts))
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 150 {
		t.Fatalf("parked reports after the tick = %d; want 150 (nothing dropped)", got)
	}
	if got := requeuedThisTick; got != maxReportsPerBatch {
		t.Fatalf("requeued %d report(s) in the tick; want %d (one batch)", got, maxReportsPerBatch)
	}
	if droppedReports != 0 {
		t.Fatalf("dropped %d report(s) in the first tick; want 0", droppedReports)
	}

	// The attempted batch is back on the queue with its attempts raised; the
	// 50 reports the tick never reached are untouched.
	attempts := map[int]int{}
	for _, report := range takeQueuedReports(t) {
		attempts[report.Attempts]++
	}
	if attempts[1] != maxReportsPerBatch || attempts[0] != 150-maxReportsPerBatch {
		t.Fatalf("attempts after the tick = %v; want %d at 1 and %d at 0",
			attempts, maxReportsPerBatch, 150-maxReportsPerBatch)
	}

	// A drain that stopped early has not drained the queue, and says so.
	if drainQueuedReports() {
		t.Fatal("the drain reported the queue drained after stopping early")
	}
}

// The retry budget is spent across ticks, not inside one: a report is given
// up on only after maxReportAttempts failed dispatches, and with one batch per
// tick that is three ticks of failure. Nothing is dropped before the third.
func TestRetryBudgetIsSpentAcrossTicks(t *testing.T) {
	host := newDispatchHost(t)
	config := dispatchConfig("gpustack.static", "/v2/usage/\x7fbad")
	parkReports(t, config, maxReportsPerBatch)

	for attempt := 1; attempt < maxReportAttempts; attempt++ {
		tickPastGate(t, host)
		if got := host.GetQueueSize(pendingReportsQueueID); got != maxReportsPerBatch {
			t.Fatalf("after failed tick %d: parked reports = %d; want %d (nothing dropped before the budget is spent)",
				attempt, got, maxReportsPerBatch)
		}
		attempts := map[int]int{}
		for _, report := range takeQueuedReports(t) {
			attempts[report.Attempts]++
		}
		if attempts[attempt] != maxReportsPerBatch {
			t.Fatalf("after failed tick %d: attempts = %v; want all %d", attempt, attempts, attempt)
		}
	}

	tickPastGate(t, host)
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the last failed tick = %d; want 0 (all dropped)", got)
	}
	if len(inFlightCallouts) != 0 {
		t.Fatalf("batches in flight after the last failed tick = %d; want 0", len(inFlightCallouts))
	}
}

// A batch the host never answers is reaped past its deadline: its slot is
// freed and its reports go back on the queue, which the same tick sends
// again. Nothing is lost with the slot.
func TestReapedBatchIsRequeued(t *testing.T) {
	host := newDispatchHost(t)
	config := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics")
	config.Endpoint.TimeoutMs = 1
	parkReports(t, config, 2)

	host.Tick()
	if len(inFlightCallouts) != 1 {
		t.Fatalf("batches in flight = %d; want 1", len(inFlightCallouts))
	}

	time.Sleep(time.Duration(config.Endpoint.TimeoutMs)*time.Millisecond + inFlightGrace + 100*time.Millisecond)
	tickPastGate(t, host)

	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != 2 {
		t.Fatalf("batches = %d; want 2 (the original and its retry)", len(callouts))
	}
	if got := len(batchReports(t, callouts[1])); got != 2 {
		t.Fatalf("the retry carries %d reports; want 2", got)
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the retry = %d; want 0", got)
	}
	if len(inFlightCallouts) != 1 {
		t.Fatalf("batches in flight after the retry = %d; want 1", len(inFlightCallouts))
	}

	// The reaper freed the original's slot and the retry took it. A late
	// answer to the original must not release the retry's slot, nor put its
	// reports back on the queue a second time.
	originalID, retryID := callouts[0].CalloutID, callouts[1].CalloutID
	answerBatch(host, originalID, "500")
	if len(inFlightCallouts) != 1 {
		t.Fatalf("batches in flight after a late answer = %d; want 1 (the retry's slot)", len(inFlightCallouts))
	}
	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("a late answer requeued %d report(s); want 0", got)
	}

	// The retry's own answer is what releases its slot.
	answerBatch(host, retryID, "200")
	if len(inFlightCallouts) != 0 {
		t.Fatalf("batches in flight after the retry was answered = %d; want 0", len(inFlightCallouts))
	}
}

// A report is dispatched at most maxReportAttempts times; after that it is
// given up on rather than retried for ever.
func TestAttemptsAreCapped(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)

	for attempt := 1; attempt < maxReportAttempts; attempt++ {
		callouts := drainPendingReports(t, host)
		if len(callouts) != 1 {
			t.Fatalf("attempt %d: batches = %d; want 1", attempt, len(callouts))
		}
		answerBatch(host, callouts[0].CalloutID, "500")
		tickPastGate(t, host)
	}

	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	if len(callouts) != 1 {
		t.Fatalf("final attempt: batches = %d; want 1", len(callouts))
	}
	answerBatch(host, callouts[0].CalloutID, "500")
	tickPastGate(t, host)

	if got := host.GetQueueSize(pendingReportsQueueID); got != 0 {
		t.Fatalf("parked reports after the last attempt = %d; want 0", got)
	}
	if droppedReports != 0 {
		t.Fatalf("the drop was not logged and cleared at the end of the tick (%d left)", droppedReports)
	}
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 0 {
		t.Fatalf("batches after the report was dropped = %d; want 0", got)
	}
}

// A rebuild cancels every callout the plugin context still owns, so the
// plugin must not even arm one while a batch is in flight.
func TestRebuildIsNotArmedWhileABatchIsInFlight(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()

	drainPendingReports(t, host)
	if len(inFlightCallouts) != 1 {
		t.Fatalf("batches in flight = %d; want 1", len(inFlightCallouts))
	}
	if rebuildArmed || rebuildHold {
		t.Fatal("a rebuild was armed while a batch was still in flight")
	}
	if rebuildRequested(host) {
		t.Fatal("the host was asked to rebuild while a batch was still in flight")
	}

	// Answering the batch makes the VM safe to rebuild.
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	answerBatch(host, callouts[0].CalloutID, "200")
	if len(inFlightCallouts) != 0 {
		t.Fatalf("batches in flight after the response = %d; want 0", len(inFlightCallouts))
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
// this VM must stop dispatching: a batch it put in flight would be cancelled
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
		t.Fatalf("dispatched %d batches during the hold; want 0", got)
	}

	// The host may never rebuild. The hold is bounded so that reporting
	// cannot stop for good, and past the bound this VM does not ask again:
	// the flag is already set and asking changes nothing.
	rebuildHoldSince = time.Now().Add(-rebuildHoldMax - time.Second)
	tickPastGate(t, host)
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 1 {
		t.Fatalf("dispatched %d batches after the hold expired; want 1", got)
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
	// a request: the stream that re-arms it has a batch of its own in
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

// A batch that never comes back would stop this plugin rebuilding for good;
// the force path is what stops that, at the cost of the batches in flight.
func TestForcePathArmsTheRebuildWithABatchInFlight(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()
	drainPendingReports(t, host)
	if len(inFlightCallouts) != 1 {
		t.Fatalf("batches in flight = %d; want 1", len(inFlightCallouts))
	}

	// Not forced yet: the batch is still in flight and the wait is short.
	tickPastGate(t, host)
	if rebuildArmed {
		t.Fatal("armed before the force deadline with a batch in flight")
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
		t.Fatalf("dispatched batches = %d; want 1", got)
	}
}

// A plugin start is a new plugin context: what the previous one was counting
// is the host's to cancel, and the wrapper drops the tick functions it
// collected, so the drain has to be registered again. The reports of a batch
// that was in flight are not lost with it: they go back on the shared queue
// before the per-start state is cleared, and the next start drains them.
func TestPluginStartResetsDispatchState(t *testing.T) {
	host := newDispatchHost(t)
	runDispatchExchange(t, host)
	armRebuild()
	drainPendingReports(t, host)
	if len(inFlightCallouts) != 1 {
		t.Fatalf("batches in flight = %d; want 1", len(inFlightCallouts))
	}
	if rebuildRequested(host) {
		t.Fatal("rebuild requested while a batch was still in flight")
	}

	// The harness can hold only one host at a time, so the next plugin start
	// is driven directly. That it runs on every real start is what makes
	// each host in this package begin from clean state.
	queueID := pendingReportsQueueID
	if err := onPluginStartOrReload(nil); err != nil {
		t.Fatalf("plugin start: %v", err)
	}
	if len(inFlightCallouts) != 0 || rebuildWanted || rebuildArmed || rebuildHold || rebuildAsked || pendingReportsRegistered {
		t.Fatalf("state carried into the next plugin start: inFlight=%d wanted=%v armed=%v hold=%v asked=%v registered=%v",
			len(inFlightCallouts), rebuildWanted, rebuildArmed, rebuildHold, rebuildAsked, pendingReportsRegistered)
	}

	// The interrupted batch is back on the queue with its attempts
	// untouched: its outcome is unknown, and it was dispatched, not failed.
	if got := host.GetQueueSize(queueID); got != 1 {
		t.Fatalf("parked reports after the start = %d; want 1 (the in-flight batch)", got)
	}
	reports := takeQueuedReports(t)
	if len(reports) != 1 || reports[0].Attempts != 0 {
		t.Fatalf("parked report after the start = %+v; want one report with attempts 0", reports)
	}

	// The previous context's batch is answered late, with a failure; it
	// belongs to a plugin context that is gone and must not be requeued into
	// this one a second time.
	callouts := host.GetCalloutAttributesFromContext(proxytest.PluginContextID)
	answerBatch(host, callouts[0].CalloutID, "500")
	if got := host.GetQueueSize(queueID); got != 1 {
		t.Fatalf("a stale answer left %d report(s) parked; want 1 (no second copy)", got)
	}

	// The next start registers the queue under the same name and drains what
	// the previous one returned.
	config := dispatchConfig("gpustack.static", "/v2/usage/gateway-metrics")
	config.ReportClient = wrapper.NewClusterClient(wrapper.FQDNCluster{
		FQDN: config.Endpoint.ServiceName,
		Port: config.Endpoint.ServicePort,
	})
	if err := initReportDispatch(config); err != nil {
		t.Fatalf("register dispatch: %v", err)
	}
	tickPastGate(t, host)
	if got := host.GetQueueSize(queueID); got != 0 {
		t.Fatalf("parked reports after the tick = %d; want 0", got)
	}
	if got := len(host.GetCalloutAttributesFromContext(proxytest.PluginContextID)); got != 1 {
		t.Fatalf("batches after the tick = %d; want 1 (the returned report, sent once)", got)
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

// A shared-queue registration failure must fail the plugin start: logging
// and continuing would leave a plugin with reporting configured that drops
// every report, because enqueueReport has no queue to park on.
func TestSharedQueueRegistrationFailureFailsTheStart(t *testing.T) {
	original := registerSharedQueue
	t.Cleanup(func() { registerSharedQueue = original })
	registerSharedQueue = func(string) (uint32, error) {
		return 0, errors.New("no shared queue available")
	}

	host, status := wasmtest.NewTestHost(dispatchHostConfig)
	// The emulator hands out a process-wide mock-host lock that only Reset
	// releases, so a failed start has to be reset like any other.
	t.Cleanup(host.Reset)
	if status != types.OnPluginStartStatusFailed {
		t.Fatalf("plugin start status = %v; want Failed", status)
	}
	if pendingReportsRegistered || tickRegistered {
		t.Fatalf("registered after a failed registration: registered=%v tick=%v", pendingReportsRegistered, tickRegistered)
	}

	// The same configuration starts normally once registration works again.
	registerSharedQueue = original
	if status := host.StartPlugin(); status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start after restoring registration = %v; want OK", status)
	}
	if !pendingReportsRegistered || !tickRegistered {
		t.Fatalf("not registered after a successful start: registered=%v tick=%v", pendingReportsRegistered, tickRegistered)
	}
}
