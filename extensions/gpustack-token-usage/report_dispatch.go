package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
)

// Usage reports are not dispatched from the stream that produced them.
//
// A report is an HTTP callout, and an HTTP callout belongs to the **plugin**
// context: `proxy_http_call` dispatches on `contextOrEffectiveContext() ->
// root_context()`, so a stream context's teardown cannot cancel it -- that
// context's own `http_request_` map is empty and `Context::~Context()` only
// cancels its own map. What does cancel a callout is the plugin context going
// away, and this plugin used to hand the host a reason to take it away every
// 1000 requests (`WithRebuildAfterRequests`): the rebuild replaces the handle,
// the old one is released with its last in-flight stream, and
// `WasmBase::startShutdown` then deletes the plugin context and cancels every
// callout it still owns -- the report that stream had just posted. Mounted
// fail-open, nothing surfaces: an `upstream_rq_cancelled` on the usage cluster
// and a row that never arrives (gpustack/gpustack#7273).
//
// So the report is parked on a **host shared queue** instead. A shared queue is
// process-wide and outlives a VM rebuild, which is what makes the rebuild
// below safe: whatever the old VM was still holding is drained by the new one.
//
// From the queue the plugin context sends **batches**: reports are grouped by
// endpoint and up to `maxReportsPerBatch` of them travel in one callout as a
// JSON array. A batch that fails -- a non-2xx answer, a dispatch the host
// refuses, a callout the host never answers at all -- is put back on the queue
// with its attempt count raised, up to `maxReportAttempts`. That makes
// delivery **at-least-once**. The plugin itself never invents a report and
// never changes a body, so a retry is byte-identical to the first attempt.
// Making that safe is the server's half: it deduplicates on `request_id`
// inside its ingest buffer window (about 10 s), so a retry that lands inside
// the window cannot count a request twice. A fallback pass reports twice under
// the same `request_id`; if both reports land inside the window the second is
// dropped, which is an accepted trade for idempotent retries.
//
// The plugin also owns the rebuild decision rather than handing it to the host
// on a request count. It asks for a rebuild only at a point where losing the
// VM cannot lose a report -- queue drained, nothing in flight -- and then
// stops dispatching until the host has rebuilt, so that a stream still running
// on the old VM cannot put a report in flight as it is torn down.
//
// Asking is a **stream-context** act, not a plugin-context one: the host's
// `Context::setProperty` opens with `getRequestStreamInfo(); if (!stream_info)
// return WasmResult::NotFound;`, and the `wasm_need_rebuild` branch sits below
// that early return, so the flag set from a plugin context (a tick) never
// reaches it. That is why `noteRequestForRebuild` -- called from the request
// header phase -- is what writes it, and why the tick only decides *when* it
// is safe to ask. The tick and the header phase run on the same worker
// thread's VM, so the two never interleave.
const (
	// pendingReportsQueueName is the shared queue the reports are parked on.
	// It must be unique among the plugins sharing this VM id.
	pendingReportsQueueName = "gpustack_token_usage_pending_reports"

	// reportTickPeriodMs is how often the plugin context drains the queue,
	// and therefore the batching window: at moderate rates a fuller batch
	// leaves per tick, so the usage endpoint sees fewer requests. The period
	// only adds latency to a report (up to 500 ms); the payload carries
	// started_at / completed_at, so accounting is unaffected.
	reportTickPeriodMs = 500

	// maxReportsPerTick bounds how many reports one tick takes off the
	// queue. It keeps the drain rate the 256-per-100-ms cap gave (2560
	// reports/s), so a backlog does not drain more slowly on the longer
	// period; the in-flight bound below still limits what one tick can
	// dispatch, so the larger cap adds no concurrency against the usage
	// service. A backlog -- a burst, or the seconds a rebuild hold parks
	// reports for -- is still worked off over several ticks rather than in
	// one.
	maxReportsPerTick = 1280

	// maxReportsPerBatch is how many reports travel in one callout. The
	// request body is a JSON array of the report bodies; the endpoint sees
	// one request per hundred reports instead of one per report.
	maxReportsPerBatch = 100

	// maxCalloutsInFlight bounds the **batches** this VM has outstanding.
	// A backlog would otherwise be dispatched as fast as the tick fires:
	// with a 5 s callout timeout and a slow usage endpoint that is
	// thousands of concurrent requests, which exhausts the host and the
	// usage service and then loses the batches whose `Post` fails. The
	// queue is the buffer instead, so a slow endpoint costs latency, not
	// concurrency. Because callouts are only answered between ticks, this
	// also bounds what a single tick dispatches.
	maxCalloutsInFlight = 64

	// maxReportAttempts is how many times one report is dispatched before
	// it is given up on. Retries are cheap here -- the report is already on
	// the queue, and the server deduplicates on request_id inside its ingest
	// window -- but an endpoint that is down would otherwise be retried for
	// ever.
	maxReportAttempts = 3

	// inFlightGrace is how long past a callout's own timeout its slot is
	// kept. The Go SDK has no proxy_on_http_call_failure, so a callout the
	// host fails rather than answers never runs its callback and would hold
	// a slot for ever -- which, with the bound above, would stop reporting
	// altogether. Past the deadline the slot is released, its reports go
	// back on the queue, and a late answer finds nothing to release.
	inFlightGrace = time.Second

	// rebuildAfterRequests and rebuildMaxMemBytes are the thresholds this
	// plugin used to give the host through WithRebuildAfterRequests /
	// WithRebuildMaxMemBytes. The thresholds are unchanged; only the moment
	// they are acted on is, which is now a point where no report is at risk.
	rebuildAfterRequests = 1000
	rebuildMaxMemBytes   = 200 * 1024 * 1024

	// rebuildArmedMax bounds how long the plugin waits for a stream to turn a
	// safe point into an actual request. Nothing has been asked of the host
	// yet, so giving up is free: the plugin resumes dispatching and asks
	// again when a stream arrives.
	rebuildArmedMax = 5 * time.Second

	// rebuildHoldMax bounds how long the plugin keeps reports parked after a
	// stream has asked the host for a rebuild. The flag cannot be withdrawn
	// and the host rebuilds at the next stream it creates, so for as long as
	// this VM lives the only way to lose nothing is to dispatch nothing --
	// which is what a hold does. The bound exists only for a host that never
	// rebuilds: past it the plugin resumes dispatching, logs an error and
	// stops asking (the flag is already set), accepting that a rebuild
	// landing after that can cancel what is then in flight. Five minutes is
	// far longer than any rebuild takes and still bounds the queue.
	rebuildHoldMax = 5 * time.Minute

	// rebuildHoldWarnAfter is when a pending rebuild is worth a warning: by
	// then the host has had thousands of streams to act on it.
	rebuildHoldWarnAfter = 30 * time.Second

	// rebuildForceAfter bounds how long a due rebuild waits for a safe point.
	// A batch that never comes back would otherwise stop this plugin
	// rebuilding ever again, which is worse than the loss being fixed.
	// Forcing is logged, and costs at most the batches then in flight.
	rebuildForceAfter = 30 * time.Second
)

// pendingReport is one usage report waiting to be dispatched. It carries its
// own endpoint rather than a client, because the plugin context that drains
// the queue has no per-request config: with rule-level configuration, reports
// from different rules go to different endpoints.
//
// Body is a json.RawMessage: the report body is already JSON (`reportMetrics`
// marshals it), so embedding it as-is avoids the base64 round trip a []byte
// field would cost on both sides. It is never rewritten, so a retry is
// byte-identical to the first attempt.
type pendingReport struct {
	ServiceName string          `json:"service_name"`
	ServicePort int64           `json:"service_port"`
	TimeoutMs   uint32          `json:"timeout_ms"`
	Path        string          `json:"path"`
	Headers     [][2]string     `json:"headers"`
	Body        json.RawMessage `json:"body"`
	Route       string          `json:"route"`
	// Attempts is how many times this report has been dispatched. It rides
	// with the report so the limit survives a requeue, and even a VM
	// rebuild, when the next VM picks the report up off the queue.
	Attempts int `json:"attempts"`
}

// inFlightCallout is one outstanding batch: the reports it carries, and the
// moment its slot is given up if the host never answers it.
type inFlightCallout struct {
	reports  []pendingReport
	deadline time.Time
}

var (
	// pendingReportsQueueID is the shared queue token, registered at config
	// parse, and pendingReportsRegistered says whether it is valid: the
	// token itself is not a usable sentinel, because the host emulator the
	// tests run on hands out 0 for the first queue it creates.
	pendingReportsQueueID    uint32
	pendingReportsRegistered bool

	// tickRegistered says the drain has been registered for this plugin
	// start. parseConfig runs once for the global config and once per rule,
	// and the wrapper keeps every tick function it is handed until the next
	// start, so registering per parse would drain the queue once per rule.
	tickRegistered bool

	// dispatchGeneration identifies the plugin start that dispatched a
	// report. A callout answered after a later start belongs to a plugin
	// context that is gone, and must not touch this one's counters.
	dispatchGeneration uint64

	// clusterClients caches one client per endpoint. A client holds nothing
	// but its cluster, and the endpoints come from the configuration, so the
	// map is bounded by the number of rules.
	clusterClients = map[string]*wrapper.ClusterClient[wrapper.FQDNCluster]{}

	// inFlightCallouts maps each outstanding batch to what it carries and
	// when its slot is given up, and nextCalloutID names them. A batch
	// counts once: it is released by its own callback, by its dispatch
	// error, or by the reaper -- whichever comes first.
	inFlightCallouts = map[uint64]inFlightCallout{}
	nextCalloutID    uint64

	// requeuedThisTick counts the reports a tick put back on the queue --
	// a batch that failed, or a bucket it had no slot for. A tick that
	// requeued anything has not drained the queue, whatever it saw.
	requeuedThisTick int

	// droppedReports counts the reports given up on since the last log, and
	// lastDropReason says why: one line per tick at most, however many
	// reports an endpoint that is down burns through.
	droppedReports int
	lastDropReason string

	// requestsSinceStart drives the request-count rebuild trigger.
	requestsSinceStart uint64

	// rebuildWanted records that a threshold has been crossed and a rebuild
	// is due at the next safe point, and rebuildWantedSince when it was
	// first asked for.
	rebuildWanted      bool
	rebuildWantedSince time.Time

	// rebuildArmed is set at a safe point: this VM has stopped dispatching
	// and the next stream must ask the host for the rebuild.
	rebuildArmed      bool
	rebuildArmedSince time.Time

	// rebuildAsked records that a stream wrote the host's rebuild flag. It
	// stays set for the life of this VM: the flag cannot be withdrawn, and
	// asking again would change nothing.
	rebuildAsked bool

	// rebuildHold is set once a stream has asked: the host takes the VM at
	// the next stream it creates, and until it has, this VM must not put a
	// report in flight. rebuildHoldSince is when the ask landed, and
	// rebuildHoldWarned keeps the standing warning to one line.
	rebuildHold       bool
	rebuildHoldSince  time.Time
	rebuildHoldWarned bool

	// rebuildDeferred is set when a hold expired without the host
	// rebuilding. Dispatch resumes, and the ask is retried only once a
	// stream arrives -- re-arming immediately would pause dispatch again
	// every tick for as long as no stream is there to ask.
	rebuildDeferred bool

	// queueErrorLogged keeps a failing dequeue from logging every tick: the
	// queue being gone is a standing condition, not a per-tick event.
	queueErrorLogged bool
)

// onPluginStartOrReload runs once per plugin start, before the wrapper reads
// the configuration and drops the tick functions it collected from the
// previous one. It is where a new plugin context begins: package state
// survives a reconfigure within one VM, and the callouts of the context that
// just went away are still the host's to answer or cancel. Their reports,
// though, go back on the shared queue first, attempts untouched: the outcome
// of a dispatch this start interrupted is unknown, and the queue is what
// survives the start, so the next plugin context drains them. The generation
// bump below keeps a late answer from releasing a slot or requeueing a second
// time.
func onPluginStartOrReload(wrapper.PluginContext) error {
	returnInFlightReports()
	dispatchGeneration++
	tickRegistered = false
	pendingReportsQueueID = 0
	pendingReportsRegistered = false
	clusterClients = map[string]*wrapper.ClusterClient[wrapper.FQDNCluster]{}
	inFlightCallouts = map[uint64]inFlightCallout{}
	nextCalloutID = 0
	requeuedThisTick = 0
	droppedReports = 0
	lastDropReason = ""
	requestsSinceStart = 0
	rebuildWanted = false
	rebuildWantedSince = time.Time{}
	rebuildArmed = false
	rebuildArmedSince = time.Time{}
	rebuildAsked = false
	rebuildHold = false
	rebuildHoldSince = time.Time{}
	rebuildHoldWarned = false
	rebuildDeferred = false
	queueErrorLogged = false
	return nil
}

// returnInFlightReports parks the reports of every batch the previous plugin
// context still had in flight. It must run before pendingReportsQueueID is
// reset: the re-park goes through the queue the previous start registered.
func returnInFlightReports() {
	if len(inFlightCallouts) == 0 {
		return
	}
	batches := len(inFlightCallouts)
	reports := 0
	for _, callout := range inFlightCallouts {
		for _, report := range callout.reports {
			reports++
			parkPendingReport(report)
		}
	}
	proxywasm.LogWarnf("onPluginStartOrReload: returned %d report(s) from %d in-flight batch(es) to the shared queue",
		reports, batches)
}

// registerSharedQueue is proxywasm.RegisterSharedQueue behind a variable so
// tests can make the registration fail without a host that does.
var registerSharedQueue = proxywasm.RegisterSharedQueue

// initReportDispatch is called from parseConfig, so it runs on the plugin
// context, once for the global config and once per rule when the config
// carries `_rules_`. It registers the shared queue and the tick that drains
// it, at most once per plugin start. A registration failure is returned:
// the plugin would otherwise run with reporting configured and drop every
// report it produced, because enqueueReport has no queue to park on.
//
// A rule without an endpoint returns early without touching the plugin-wide
// state: the queue is shared by every rule, and a rule that reports nothing
// must not take it away from the rules that do.
func initReportDispatch(config PluginConfig) error {
	if config.ReportClient == nil || config.Endpoint == nil {
		return nil
	}
	if tickRegistered {
		return nil
	}
	id, err := registerSharedQueue(pendingReportsQueueName)
	if err != nil {
		return fmt.Errorf("register shared queue %q: %w", pendingReportsQueueName, err)
	}
	pendingReportsQueueID = id
	pendingReportsRegistered = true
	tickRegistered = true
	wrapper.RegisterTickFunc(reportTickPeriodMs, dispatchPendingReports)
	return nil
}

// enqueueReport parks one report for the plugin context to dispatch.
func enqueueReport(config PluginConfig, path string, headers [][2]string, body []byte, route string) {
	if !pendingReportsRegistered {
		proxywasm.LogErrorf("reportMetrics: no pending-report queue, dropping report for route %s", route)
		return
	}
	parkPendingReport(pendingReport{
		ServiceName: config.Endpoint.ServiceName,
		ServicePort: config.Endpoint.ServicePort,
		TimeoutMs:   config.Endpoint.TimeoutMs,
		Path:        path,
		Headers:     headers,
		Body:        json.RawMessage(body),
		Route:       route,
	})
}

// parkPendingReport puts a report on the shared queue, body untouched. A
// requeue and a first park are the same operation: the body is what the
// server sees, and it is never rewritten.
func parkPendingReport(report pendingReport) {
	data, err := json.Marshal(report)
	if err != nil {
		proxywasm.LogErrorf("reportMetrics: failed to encode report for route %s: %v", report.Route, err)
		return
	}
	if err := proxywasm.EnqueueSharedQueue(pendingReportsQueueID, data); err != nil {
		proxywasm.LogErrorf("reportMetrics: enqueue failed for route %s: %v", report.Route, err)
	}
}

// endpointKey groups reports that can travel in one callout: same cluster,
// same path, same headers, same timeout. The timeout belongs in the key
// because a batch is sent with the longest timeout of its reports: merging
// two rules that differ only in timeout_ms would stretch the shorter rule's
// configured timeout and hold its slot for the longer one. The headers are
// sorted when they are built (buildReportHeaders), so map iteration order
// cannot split one endpoint into several batches.
func endpointKey(report pendingReport) string {
	endpoint := report.ServiceName + ":" + strconv.FormatInt(report.ServicePort, 10) + ":" + report.Path +
		":" + strconv.FormatUint(uint64(report.TimeoutMs), 10)
	headers, err := json.Marshal(report.Headers)
	if err != nil {
		// [][2]string always marshals; fall back to a key of its own so a
		// surprise cannot merge two endpoints.
		return endpoint + ":unencodable"
	}
	return endpoint + ":" + string(headers)
}

// dispatchPendingReports runs on the plugin context, from the tick. It drains
// the shared queue into batches and dispatches them, then decides whether
// asking for a rebuild is safe. It never asks the host itself: see the file
// comment.
func dispatchPendingReports() {
	if !pendingReportsRegistered {
		return
	}
	if rebuildArmed {
		if time.Since(rebuildArmedSince) < rebuildArmedMax {
			// Waiting for a stream to ask. Nothing has been asked of the
			// host, so reports are safe either way; they keep piling up on
			// the shared queue, where the next VM will find them.
			logDroppedReports()
			return
		}
		proxywasm.LogWarnf("dispatchPendingReports: no stream within %s, resuming dispatch", rebuildArmedMax)
		rebuildArmed = false
		rebuildDeferred = true
	}
	if rebuildHold {
		if time.Since(rebuildHoldSince) < rebuildHoldMax {
			if !rebuildHoldWarned && time.Since(rebuildHoldSince) >= rebuildHoldWarnAfter {
				rebuildHoldWarned = true
				proxywasm.LogWarnf("dispatchPendingReports: rebuild requested %s ago and the host has not acted; reports stay parked",
					rebuildHoldWarnAfter)
			}
			// The host rebuilds at the next stream it creates; until it
			// has, anything this VM dispatched could be cancelled with it.
			logDroppedReports()
			return
		}
		proxywasm.LogErrorf("dispatchPendingReports: no rebuild %s after the request, resuming dispatch; a rebuild landing now can cancel what is in flight",
			rebuildHoldMax)
		rebuildHold = false
	}

	drained := drainQueuedReports()

	// The queue is drained and nothing is in flight: a rebuild here cannot
	// lose a report, because from this point this VM dispatches nothing more
	// and anything a still-running stream produces stays on the shared
	// queue.
	if rebuildWanted && !rebuildAsked {
		switch {
		case drained && len(inFlightCallouts) == 0:
			armRebuildForStream()
		case time.Since(rebuildWantedSince) >= rebuildForceAfter:
			proxywasm.LogWarnf("dispatchPendingReports: %d batches still in flight after %s, asking for the rebuild anyway",
				len(inFlightCallouts), rebuildForceAfter)
			armRebuildForStream()
		}
	}

	logDroppedReports()
}

// drainQueuedReports takes up to maxReportsPerTick reports off the queue,
// groups them by endpoint, and dispatches each group in batches of at most
// maxReportsPerBatch while this VM has a free callout slot. It says whether
// the queue is empty and nothing is owed back to it. A dispatch that fails
// synchronously stops the drain for the rest of the tick -- see the loop --
// so the answer is false then as well. An empty queue is the common case and
// is not an error; anything else is logged, because a queue the host no
// longer knows would otherwise stop dispatching silently.
func drainQueuedReports() bool {
	requeuedThisTick = 0
	reapExpiredCallouts()

	buckets := map[string][]pendingReport{}
	var order []string
	queueEmpty := false
	stopped := false

	for dequeued := 0; dequeued < maxReportsPerTick && len(inFlightCallouts) < maxCalloutsInFlight; dequeued++ {
		data, err := proxywasm.DequeueSharedQueue(pendingReportsQueueID)
		if err != nil {
			if errors.Is(err, types.ErrorStatusEmpty) {
				queueEmpty = true
				queueErrorLogged = false
			} else if !queueErrorLogged {
				proxywasm.LogErrorf("dispatchPendingReports: dequeue failed, reports will not be dispatched: %v", err)
				queueErrorLogged = true
			}
			break
		}
		var report pendingReport
		if err := json.Unmarshal(data, &report); err != nil {
			proxywasm.LogErrorf("dispatchPendingReports: dropping undecodable report: %v", err)
			continue
		}
		key := endpointKey(report)
		if _, seen := buckets[key]; !seen {
			order = append(order, key)
		}
		buckets[key] = append(buckets[key], report)
		if len(buckets[key]) >= maxReportsPerBatch {
			if dispatchBatch(buckets[key]) {
				// The dispatch failed synchronously, so the host refused it
				// and its reports are already back on this queue. Taking them
				// again now would spend the retry budget inside one tick,
				// before the endpoint gets a tick to recover; the backlog
				// waits for the next tick instead. The reaper's requeues are
				// not stopped for: those reports already waited out their
				// timeout plus grace.
				stopped = true
			}
			buckets[key] = nil
			if stopped {
				break
			}
		}
	}

	// The partial buckets left by the loop, in the order their endpoints
	// first showed up -- including any already dequeued when a dispatch
	// failure stopped it: they have not been attempted this tick, so they get
	// their first attempt now. A bucket that finds no free slot goes back on
	// the queue untouched: it has not been dispatched, so it is not an
	// attempt.
	left := 0
	for _, key := range order {
		batch := buckets[key]
		if len(batch) == 0 {
			continue
		}
		if len(inFlightCallouts) < maxCalloutsInFlight {
			dispatchBatch(batch)
			continue
		}
		for _, report := range batch {
			parkPendingReport(report)
			requeuedThisTick++
			left++
		}
	}
	if left > 0 {
		proxywasm.LogDebugf("dispatchPendingReports: %d reports left queued, %d batches in flight", left, len(inFlightCallouts))
	}

	return queueEmpty && !stopped && requeuedThisTick == 0
}

// dispatchBatch sends one batch: the report bodies as a JSON array, in one
// callout. A batch that fails goes back on the queue with its attempt counts
// raised; the bodies are never touched, so a retry is byte-identical to the
// first attempt. It reports whether the dispatch failed synchronously -- the
// host refused it -- which is what stops the drain for the rest of the tick.
func dispatchBatch(reports []pendingReport) bool {
	bodies := make([]json.RawMessage, 0, len(reports))
	timeoutMs := uint32(0)
	for _, report := range reports {
		bodies = append(bodies, report.Body)
		if report.TimeoutMs > timeoutMs {
			timeoutMs = report.TimeoutMs
		}
	}
	payload, err := json.Marshal(bodies)
	if err != nil {
		requeueReports(reports, fmt.Sprintf("encoding the batch failed: %v", err))
		return true
	}

	first := reports[0]
	generation := dispatchGeneration
	id := nextCalloutID
	nextCalloutID++
	inFlightCallouts[id] = inFlightCallout{
		reports:  reports,
		deadline: time.Now().Add(time.Duration(timeoutMs)*time.Millisecond + inFlightGrace),
	}
	err = clusterClient(first.ServiceName, first.ServicePort).Post(
		first.Path,
		first.Headers,
		payload,
		func(statusCode int, _ http.Header, _ []byte) {
			released := releaseInFlight(id, generation)
			if statusCode/100 != 2 {
				proxywasm.LogWarnf("reportMetrics: unexpected status %d for route %s", statusCode, first.Route)
				// Only a batch this plugin start still owns is retried; one
				// the reaper already gave up on has been requeued.
				if released {
					requeueReports(reports, fmt.Sprintf("status %d", statusCode))
				}
				return
			}
			proxywasm.LogDebugf("reportMetrics: reported %d report(s) for route %s, status=%d", len(reports), first.Route, statusCode)
		},
		timeoutMs,
	)
	if err != nil {
		proxywasm.LogErrorf("reportMetrics: dispatch failed for route %s: %v", first.Route, err)
		if releaseInFlight(id, generation) {
			requeueReports(reports, fmt.Sprintf("dispatch failed: %v", err))
			return true
		}
	}
	return false
}

// reapExpiredCallouts gives up the slots of batches the host never answered
// and puts their reports back on the queue. Without it one such callout would
// hold a slot for the life of the VM, and enough of them would stop reporting
// altogether.
func reapExpiredCallouts() {
	now := time.Now()
	for id, callout := range inFlightCallouts {
		if now.Before(callout.deadline) {
			continue
		}
		delete(inFlightCallouts, id)
		proxywasm.LogWarnf("reportMetrics: a batch of %d report(s) was never answered; requeueing", len(callout.reports))
		requeueReports(callout.reports, "the host never answered")
	}
}

// releaseInFlight gives a batch's slot back, once, and says whether it did.
// A batch that was already reaped, or that belongs to a plugin context that is
// gone, finds nothing to release -- and must not be requeued a second time.
func releaseInFlight(id uint64, generation uint64) bool {
	if generation != dispatchGeneration {
		return false
	}
	if _, ok := inFlightCallouts[id]; !ok {
		return false
	}
	delete(inFlightCallouts, id)
	return true
}

// requeueReports puts a failed batch back on the queue, or gives up on the
// reports that have used up their attempts. Parking happens here, not at the
// end of the tick: a report a callback requeues must be back on the host
// queue before this VM can be torn down, and the next tick is what sends it.
func requeueReports(reports []pendingReport, reason string) {
	for i := range reports {
		reports[i].Attempts++
		if reports[i].Attempts >= maxReportAttempts {
			droppedReports++
			lastDropReason = reason
			continue
		}
		parkPendingReport(reports[i])
		requeuedThisTick++
	}
}

// logDroppedReports reports what was given up on -- once per tick however
// many reports an endpoint that is down burns through.
func logDroppedReports() {
	if droppedReports == 0 {
		return
	}
	proxywasm.LogErrorf("reportMetrics: dropped %d report(s) after %d attempts (%s)", droppedReports, maxReportAttempts, lastDropReason)
	droppedReports = 0
	lastDropReason = ""
}

// clusterClient returns the client for an endpoint, building it on first use.
func clusterClient(serviceName string, servicePort int64) *wrapper.ClusterClient[wrapper.FQDNCluster] {
	key := serviceName + ":" + strconv.FormatInt(servicePort, 10)
	if client, ok := clusterClients[key]; ok {
		return client
	}
	client := wrapper.NewClusterClient(wrapper.FQDNCluster{FQDN: serviceName, Port: servicePort})
	clusterClients[key] = client
	return client
}

// armRebuildForStream is called from the tick at a safe point: it stops this
// VM dispatching and leaves the ask itself to the next stream, which is the
// only context the host accepts it from.
func armRebuildForStream() {
	rebuildWanted = false
	rebuildArmed = true
	rebuildArmedSince = time.Now()
	proxywasm.LogInfof("dispatchPendingReports: rebuild is safe, waiting for a stream to request it")
}

// armRebuild records that a rebuild is due, keeping the moment it was first
// asked for so the wait for a safe point stays bounded.
func armRebuild() {
	if !rebuildWanted {
		rebuildWanted = true
		rebuildWantedSince = time.Now()
	}
}

// noteRequestForRebuild is called on every request, in the header phase, and
// does two things: it crosses the two thresholds that used to be the host's
// business (a request count, and the VM's linear memory, which never shrinks
// and is therefore a ceiling rather than a leak indicator), and it is where a
// safe point is turned into an actual request.
func noteRequestForRebuild() {
	requestsSinceStart++
	if requestsSinceStart >= rebuildAfterRequests {
		requestsSinceStart = 0
		armRebuild()
	}
	if data, err := proxywasm.GetProperty([]string{"plugin_vm_memory"}); err == nil && len(data) == 8 {
		if binary.LittleEndian.Uint64(data) >= rebuildMaxMemBytes {
			armRebuild()
		}
	}
	if rebuildDeferred {
		// A hold expired without the host rebuilding; a stream is here now,
		// so it is worth asking again.
		rebuildDeferred = false
		armRebuild()
	}
	if rebuildArmed && !rebuildAsked {
		requestRebuild()
	}
}

// requestRebuild asks the host to rebuild this VM at the next stream it
// creates, and holds dispatch until it has. It must run on a stream context:
// the host's setProperty returns NotFound without stream info, so the same
// call from a plugin context silently does nothing.
func requestRebuild() {
	rebuildArmed = false
	if err := proxywasm.SetProperty([]string{"wasm_need_rebuild"}, []byte("true")); err != nil {
		proxywasm.LogWarnf("noteRequestForRebuild: setting the rebuild flag failed: %v", err)
		// Nothing was asked of the host, so resume dispatching and ask again
		// at the next safe point.
		armRebuild()
		return
	}
	rebuildAsked = true
	rebuildHold = true
	rebuildHoldSince = time.Now()
	rebuildHoldWarned = false
	proxywasm.LogInfof("noteRequestForRebuild: requested a VM rebuild, holding dispatch until the host rebuilds (at most %s)", rebuildHoldMax)
}
