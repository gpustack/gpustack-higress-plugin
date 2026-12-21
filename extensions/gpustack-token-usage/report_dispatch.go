package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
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

	// reportTickPeriodMs is how often the plugin context drains the queue.
	// 100 ms is the finest period the wrapper accepts; it only delays the
	// report, and the payload carries started_at / completed_at, so
	// accounting is unaffected.
	reportTickPeriodMs = 100

	// maxReportsInFlight bounds the callouts this VM has outstanding. A
	// backlog -- a burst, or the seconds a rebuild hold parks reports for --
	// would otherwise be dispatched as fast as the tick fires: with a 5 s
	// callout timeout and a slow usage endpoint that is thousands of
	// concurrent requests, which exhausts the host and the usage service
	// and then loses the reports whose `Post` fails. The queue is the buffer
	// instead: reports stay parked until a slot frees, so a slow endpoint
	// costs latency, not concurrency. Because callouts are only answered
	// between ticks, this also bounds what a single tick dispatches.
	maxReportsInFlight = 64

	// inFlightGrace is how long past a callout's own timeout its slot is
	// kept. The Go SDK has no proxy_on_http_call_failure, so a callout the
	// host fails rather than answers never runs its callback and would hold
	// a slot for ever -- which, with the bound above, would stop reporting
	// altogether. Past the deadline the slot is released and logged; a late
	// answer then finds nothing to release.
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
	// The Go SDK has no proxy_on_http_call_failure, so a report the host
	// fails rather than answers never runs its callback and never leaves
	// reportsInFlight -- without a bound, one such report would stop this
	// plugin rebuilding ever again, which is worse than the loss being fixed.
	// Forcing is logged, and costs at most the reports in flight.
	rebuildForceAfter = 30 * time.Second
)

// pendingReport is one usage report waiting to be dispatched. It carries its
// own endpoint rather than a client, because the plugin context that drains
// the queue has no per-request config: with rule-level configuration, reports
// from different rules go to different endpoints.
//
// Body is a json.RawMessage: the report body is already JSON (`reportMetrics`
// marshals it), so embedding it as-is avoids the base64 round trip a []byte
// field would cost on both sides.
type pendingReport struct {
	ServiceName string          `json:"service_name"`
	ServicePort int64           `json:"service_port"`
	TimeoutMs   uint32          `json:"timeout_ms"`
	Path        string          `json:"path"`
	Headers     [][2]string     `json:"headers"`
	Body        json.RawMessage `json:"body"`
	Route       string          `json:"route"`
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

	// reportsInFlight counts callouts this VM has dispatched and not yet had
	// answered. A report is at risk exactly while it is counted here.
	reportsInFlight int

	// inFlightCallouts maps each outstanding callout to the moment its slot
	// is given up if the host never answers it, and nextCalloutID names
	// them. A report counts once: it is released by its own callback, by its
	// dispatch error, or by the reaper -- whichever comes first.
	inFlightCallouts = map[uint64]time.Time{}
	nextCalloutID    uint64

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
// just went away are the host's to cancel, so nothing it was counting may be
// carried into this one.
func onPluginStartOrReload(wrapper.PluginContext) error {
	dispatchGeneration++
	tickRegistered = false
	pendingReportsQueueID = 0
	pendingReportsRegistered = false
	clusterClients = map[string]*wrapper.ClusterClient[wrapper.FQDNCluster]{}
	reportsInFlight = 0
	inFlightCallouts = map[uint64]time.Time{}
	nextCalloutID = 0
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

// initReportDispatch is called from parseConfig, so it runs on the plugin
// context, once for the global config and once per rule when the config
// carries `_rules_`. It registers the shared queue and the tick that drains
// it, at most once per plugin start.
//
// A rule without an endpoint returns early without touching the plugin-wide
// state: the queue is shared by every rule, and a rule that reports nothing
// must not take it away from the rules that do.
func initReportDispatch(config PluginConfig) {
	if config.ReportClient == nil || config.Endpoint == nil {
		return
	}
	if tickRegistered {
		return
	}
	id, err := proxywasm.RegisterSharedQueue(pendingReportsQueueName)
	if err != nil {
		proxywasm.LogErrorf("initReportDispatch: register shared queue failed: %v", err)
		return
	}
	pendingReportsQueueID = id
	pendingReportsRegistered = true
	tickRegistered = true
	wrapper.RegisterTickFunc(reportTickPeriodMs, dispatchPendingReports)
}

// enqueueReport parks one report for the plugin context to dispatch.
//
// Never retried, deliberately: the report endpoint has no dedup key, so a
// retry that lands after a report that did get through would count the same
// request twice. A report is dispatched once; a dispatch the host refuses is
// logged and dropped, as it always was.
func enqueueReport(config PluginConfig, path string, headers [][2]string, body []byte, route string) {
	if !pendingReportsRegistered {
		proxywasm.LogErrorf("reportMetrics: no pending-report queue, dropping report for route %s", route)
		return
	}
	data, err := json.Marshal(pendingReport{
		ServiceName: config.Endpoint.ServiceName,
		ServicePort: config.Endpoint.ServicePort,
		TimeoutMs:   config.Endpoint.TimeoutMs,
		Path:        path,
		Headers:     headers,
		Body:        json.RawMessage(body),
		Route:       route,
	})
	if err != nil {
		proxywasm.LogErrorf("reportMetrics: failed to encode report for route %s: %v", route, err)
		return
	}
	if err := proxywasm.EnqueueSharedQueue(pendingReportsQueueID, data); err != nil {
		proxywasm.LogErrorf("reportMetrics: enqueue failed for route %s: %v", route, err)
	}
}

// dispatchPendingReports runs on the plugin context, from the tick. It drains
// the shared queue and dispatches what it took, then decides whether asking
// for a rebuild is safe. It never asks the host itself: see the file comment.
func dispatchPendingReports() {
	if !pendingReportsRegistered {
		return
	}
	if rebuildArmed {
		if time.Since(rebuildArmedSince) < rebuildArmedMax {
			// Waiting for a stream to ask. Nothing has been asked of the
			// host, so reports are safe either way; they keep piling up on
			// the shared queue, where the next VM will find them.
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
		case drained && reportsInFlight <= 0:
			armRebuildForStream()
		case time.Since(rebuildWantedSince) >= rebuildForceAfter:
			proxywasm.LogWarnf("dispatchPendingReports: %d reports still in flight after %s, asking for the rebuild anyway",
				reportsInFlight, rebuildForceAfter)
			armRebuildForStream()
		}
	}
}

// drainQueuedReports dispatches what is parked while this VM has a free
// callout slot, and says whether the queue is empty now. An empty queue is
// the common case and is not an error; anything else is logged, because a
// queue the host no longer knows would otherwise stop dispatching silently.
func drainQueuedReports() bool {
	reapExpiredCallouts()
	for reportsInFlight < maxReportsInFlight {
		data, err := proxywasm.DequeueSharedQueue(pendingReportsQueueID)
		if err != nil {
			if errors.Is(err, types.ErrorStatusEmpty) {
				queueErrorLogged = false
				return true
			}
			if !queueErrorLogged {
				proxywasm.LogErrorf("dispatchPendingReports: dequeue failed, reports will not be dispatched: %v", err)
				queueErrorLogged = true
			}
			return false
		}
		var report pendingReport
		if err := json.Unmarshal(data, &report); err != nil {
			proxywasm.LogErrorf("dispatchPendingReports: dropping undecodable report: %v", err)
			continue
		}
		dispatchReport(report)
	}
	proxywasm.LogDebugf("dispatchPendingReports: %d reports in flight, leaving the rest queued", reportsInFlight)
	return false
}

// reapExpiredCallouts gives up the slots of callouts the host never answered.
// Without it one such callout would hold a slot for the life of the VM, and
// enough of them would stop reporting altogether.
func reapExpiredCallouts() {
	now := time.Now()
	for id, deadline := range inFlightCallouts {
		if now.Before(deadline) {
			continue
		}
		delete(inFlightCallouts, id)
		reportsInFlight--
		proxywasm.LogWarnf("dispatchPendingReports: a usage report was never answered; releasing its slot")
	}
}

// releaseInFlight gives a callout's slot back, once. A callout that was
// already reaped, or that belongs to a plugin context that is gone, finds
// nothing to release.
func releaseInFlight(id uint64, generation uint64) {
	if generation != dispatchGeneration {
		return
	}
	if _, ok := inFlightCallouts[id]; !ok {
		return
	}
	delete(inFlightCallouts, id)
	reportsInFlight--
}

// dispatchReport sends one report and accounts for it until it is answered.
func dispatchReport(report pendingReport) {
	route := report.Route
	generation := dispatchGeneration
	id := nextCalloutID
	nextCalloutID++
	inFlightCallouts[id] = time.Now().Add(time.Duration(report.TimeoutMs)*time.Millisecond + inFlightGrace)
	reportsInFlight++
	err := clusterClient(report.ServiceName, report.ServicePort).Post(
		report.Path,
		report.Headers,
		report.Body,
		func(statusCode int, _ http.Header, _ []byte) {
			releaseInFlight(id, generation)
			if statusCode/100 != 2 {
				proxywasm.LogWarnf("reportMetrics: unexpected status %d for route %s", statusCode, route)
			} else {
				proxywasm.LogDebugf("reportMetrics: reported for route %s, status=%d", route, statusCode)
			}
		},
		report.TimeoutMs,
	)
	if err != nil {
		releaseInFlight(id, generation)
		proxywasm.LogErrorf("reportMetrics: dispatch failed for route %s: %v", route, err)
	}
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
