package main

import (
	"encoding/binary"
	"encoding/json"
	"net/http"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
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
const (
	// pendingReportsQueueName is the shared queue the reports are parked on.
	// It must be unique among the plugins sharing this VM id.
	pendingReportsQueueName = "gpustack_token_usage_pending_reports"

	// reportTickPeriodMs is how often the plugin context drains the queue.
	// 100 ms is the finest period the wrapper accepts; it only delays the
	// report, and the payload carries started_at / completed_at, so
	// accounting is unaffected.
	reportTickPeriodMs = 100

	// rebuildAfterRequests and rebuildMaxMemBytes are the thresholds this
	// plugin used to give the host through WithRebuildAfterRequests /
	// WithRebuildMaxMemBytes. The thresholds are unchanged; only the moment
	// they are acted on is, which is now a point where no report is at risk.
	rebuildAfterRequests = 1000
	rebuildMaxMemBytes   = 200 * 1024 * 1024

	// rebuildHoldMax bounds how long the plugin keeps reports parked while it
	// waits for the host to rebuild. The host may defer a rebuild (it
	// enforces a minimum interval and skips while the previous handle is
	// still referenced), and a hold that never ends would stop reporting
	// altogether -- a worse failure than the one being fixed. On expiry the
	// plugin resumes dispatching and asks again at the next safe point.
	rebuildHoldMax = 5 * time.Second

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
type pendingReport struct {
	ServiceName string      `json:"service_name"`
	ServicePort int64       `json:"service_port"`
	TimeoutMs   uint32      `json:"timeout_ms"`
	Path        string      `json:"path"`
	Headers     [][2]string `json:"headers"`
	Body        []byte      `json:"body"`
	Route       string      `json:"route"`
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

	// reportsInFlight counts callouts this VM has dispatched and not yet had
	// answered. A report is at risk exactly while it is counted here.
	reportsInFlight int

	// requestsSinceStart drives the request-count rebuild trigger.
	requestsSinceStart uint64

	// rebuildWanted records that a threshold has been crossed and a rebuild
	// is due at the next safe point, and rebuildWantedSince when it was
	// first asked for.
	rebuildWanted      bool
	rebuildWantedSince time.Time

	// rebuildHold is set once the rebuild has been requested: the host takes
	// the VM at the next stream, and until it has, this VM must not put a
	// report in flight.
	rebuildHold      bool
	rebuildHoldSince time.Time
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
	reportsInFlight = 0
	requestsSinceStart = 0
	rebuildWanted = false
	rebuildWantedSince = time.Time{}
	rebuildHold = false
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
		Body:        body,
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
// the shared queue and dispatches what it took, then asks for a rebuild if one
// is due and nothing is at risk.
func dispatchPendingReports() {
	if !pendingReportsRegistered {
		return
	}
	if rebuildHold {
		if time.Since(rebuildHoldSince) < rebuildHoldMax {
			// Waiting for the host to take this VM. Reports keep piling up
			// on the shared queue, where the next VM will find them.
			return
		}
		proxywasm.LogWarnf("dispatchPendingReports: no rebuild within %s, resuming dispatch", rebuildHoldMax)
		rebuildHold = false
		armRebuild()
	}

	for {
		data, err := proxywasm.DequeueSharedQueue(pendingReportsQueueID)
		if err != nil {
			// Empty (the common case), or the queue is gone.
			break
		}
		var report pendingReport
		if err := json.Unmarshal(data, &report); err != nil {
			proxywasm.LogErrorf("dispatchPendingReports: dropping undecodable report: %v", err)
			continue
		}
		dispatchReport(report)
	}

	// The queue is drained and nothing is in flight: a rebuild here cannot
	// lose a report, because from this point this VM dispatches nothing more
	// and anything a still-running stream produces stays on the shared queue.
	if rebuildWanted {
		switch {
		case reportsInFlight == 0:
			requestRebuild()
		case time.Since(rebuildWantedSince) >= rebuildForceAfter:
			proxywasm.LogWarnf("dispatchPendingReports: %d reports still in flight after %s, forcing the rebuild",
				reportsInFlight, rebuildForceAfter)
			requestRebuild()
		}
	}
}

// dispatchReport sends one report and accounts for it until it is answered.
func dispatchReport(report pendingReport) {
	client := wrapper.NewClusterClient(wrapper.FQDNCluster{
		FQDN: report.ServiceName,
		Port: report.ServicePort,
	})
	route := report.Route
	generation := dispatchGeneration
	reportsInFlight++
	err := client.Post(
		report.Path,
		report.Headers,
		report.Body,
		func(statusCode int, _ http.Header, _ []byte) {
			// A callout the host answered after a later plugin start belongs
			// to a plugin context that is gone; counting it here would take
			// this context's own reports off the books.
			if generation == dispatchGeneration {
				reportsInFlight--
			}
			if statusCode/100 != 2 {
				proxywasm.LogWarnf("reportMetrics: unexpected status %d for route %s", statusCode, route)
			} else {
				proxywasm.LogDebugf("reportMetrics: reported for route %s, status=%d", route, statusCode)
			}
		},
		report.TimeoutMs,
	)
	if err != nil {
		reportsInFlight--
		proxywasm.LogErrorf("reportMetrics: dispatch failed for route %s: %v", route, err)
	}
}

// requestRebuild asks the host to rebuild this VM at the next stream, and
// holds dispatch until it has. The flag cannot be withdrawn once set -- the
// host's setProperty handler always marks the VM -- which is why the caller
// only sets it when nothing is at risk.
func requestRebuild() {
	if err := proxywasm.SetProperty([]string{"wasm_need_rebuild"}, []byte("true")); err != nil {
		proxywasm.LogWarnf("dispatchPendingReports: setting the rebuild flag failed: %v", err)
		return
	}
	rebuildWanted = false
	rebuildHold = true
	rebuildHoldSince = time.Now()
	proxywasm.LogInfof("dispatchPendingReports: requested a VM rebuild, holding dispatch for up to %s", rebuildHoldMax)
}

// armRebuild records that a rebuild is due, keeping the moment it was first
// asked for so the wait for a safe point stays bounded.
func armRebuild() {
	if !rebuildWanted {
		rebuildWanted = true
		rebuildWantedSince = time.Now()
	}
}

// noteRequestForRebuild is called on every request and crosses the two
// thresholds that used to be the host's business: a request count, and the
// VM's linear memory, which never shrinks and is therefore a ceiling rather
// than a leak indicator.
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
}
