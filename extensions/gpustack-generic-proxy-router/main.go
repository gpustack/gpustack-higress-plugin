package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"

	"github.com/gpustack/gpustack-higress-plugins/extensions/gpustack-lb/wire"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	pluginName          = "gpustack-generic-proxy-router"
	defaultPrefix       = "/model/proxy/"
	defaultTargetHeader = "x-higress-llm-model"
	defaultModelKey     = "model"
	autoModelPrefix     = "higress/auto"
	defaultMaxBodyBytes = 100 * 1024 * 1024 // 100 MiB
	// Defaults for the keys GPUStack renders into the mcp block, so a CR
	// that omits one still behaves like the shipped control plane. The
	// control plane is the source of each value (the hub path, the routing
	// header, where public paths live, which Org is spelled without a
	// prefix); the plugin keeps no convention of its own here.
	defaultMcpHubPath          = "/mcp-hub"
	defaultMcpServerHeader     = "x-gpustack-mcp-server"
	defaultMcpPublicPathPrefix = "/mcp/"
	defaultMcpDefaultOwner     = "default"
	mcpToolNamespaceSeparator  = "___"
	// mcpOwnerSeparator joins the owner name to the slug in a hub namespace
	// for a server outside the default Org. A slug may not contain it (the
	// public slug grammar has no underscore), which is what lets the control
	// plane split a namespace back into (owner, slug) on the last one.
	mcpOwnerSeparator = "_"

	mtJSON      = "application/json"
	mtMultipart = "multipart/form-data"

	// Only body-driven mode runs through the body callback. Path-driven
	// is pure header projection and finishes in onHttpRequestHeaders;
	// body rewrite for the path-driven case is intentionally delegated to
	// gpustack-model-mapper (single-responsibility, mirrors higress's
	// router/mapper split).
	ctxKeyBodyDriven   = "gpustack_grp_body_driven"
	ctxKeyContentType  = "gpustack_grp_content_type"
	ctxKeyFallbackPass = "gpustack_grp_fallback_pass"
	ctxKeyMcpHub       = "gpustack_grp_mcp_hub"
)

// AutoRoutingRule defines a regex-based routing rule for `model: higress/auto`
// (mirrors higress model-router's rule shape).
type AutoRoutingRule struct {
	Pattern *regexp.Regexp
	Model   string
}

type PluginConfig struct {
	prefix             string
	targetHeader       string
	modelKey           string
	addProviderHeader  string
	modelToHeader      string
	enableOnPathSuffix []string
	aliasNameMapping   map[string]string
	autoRoutingEnabled bool
	autoRoutingDefault string
	autoRoutingRules   []AutoRoutingRule
	// tokenEstimation: whether and for which targets the request is measured
	// for gpustack-lb's contextTokens / hasImage conditions (measure.go).
	tokenEstimation tokenEstimationConfig

	// maxBodyBytes caps how many bytes envoy will buffer of the request body
	// before returning 413. The body is buffered (not streamed) because the
	// wasm-go wrapper's streaming path resumes header iteration after each
	// chunk's ActionContinue (plugin_wrapper.go:1031), which breaks
	// route re-matching against `x-higress-llm-model`. Pick this value to
	// bound the worst-case memory footprint per concurrent request (envoy
	// keeps one copy in its buffer, the wasm linear memory keeps another
	// when we read it out — so peak ≈ 2× maxBodyBytes per request).
	maxBodyBytes uint32

	// Self-routing video job IDs (see video.go). Rendered by gpustack only
	// on video model routes, together with aliasNameMapping (route id ->
	// model name), which the video branch shares with path-driven mode.
	// Both empty = the video branch never runs.
	videoRegexes           []VideoRegex
	videoRouteNamePrefixes []string

	// -- Naming the instance (see resolveAlias). aliasPattern is the compiled
	// aliasRegex, matched whole against the {id} segment of a path-driven
	// request; nil means {id} is a plain alias, exactly as before the option
	// existed. targetPatterns maps a candidate's service name to the target a
	// pin names, shared with gpustack-lb (wire.TargetPatternsKey).
	aliasPattern *regexp.Regexp
	targetRules  wire.TargetRules

	// mcp is the hub method router (see mcpConfig): discovery methods stay on
	// the hub route; a tools/call is dispatched to its provider route by the
	// server routing header the plugin asserts from the tool namespace.
	mcp mcpConfig
}

// mcpConfig configures the MCP hub method router. The hub is one endpoint
// (hubPath, /mcp-hub unless the CR overrides it) that answers discovery from
// the control plane's own tool catalog; only tools/call has to leave it, for
// the provider that owns the tool.
//
// Dispatch is by a gateway-asserted routing header, exactly the way a
// body-driven model is dispatched by x-higress-llm-model, and the plugin
// keeps no table: the header's value is the hub's namespace for the server,
// which the request itself carries. A hub tools/call names it in
// `params.name` (`{namespace}___{tool}`, split on the first separator); a
// direct request names it in its public path, `/mcp/{owner}/{slug}` under
// publicPathPrefix, rendered as the slug inside the default Org and as
// `{owner}_{slug}` everywhere else. The provider Ingress matches on that
// header, so `:path` is left alone and every later filter -- ext-auth, the
// usage meter, the mcp-provider's own upstream rewrite -- sees the request
// on the path the client sent. A client-supplied copy of the header is
// dropped before anything reads it. Nothing of the client's is ever
// concatenated into a path, so the dispatch needs no grammar check: a
// namespace no Ingress matches selects no route and the hub answers.
//
// The block is an override surface, not an opt-in: absent, every key takes
// the value the shipped control plane renders. The plugin ships inside the
// control plane's own image, so a CR written by an older control plane is
// not a combination to design for.
type mcpConfig struct {
	enabled          bool
	hubPath          string
	serverHeader     string
	publicPathPrefix string
	defaultOwner     string
}

func main() {}

func init() {
	wrapper.SetCtx(
		pluginName,
		wrapper.ParseConfig(parseConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeaders),
		// IMPORTANT: ProcessRequestBody (buffered), NOT
		// ProcessStreamingRequestBody. The wasm-go wrapper returns
		// ActionContinue per chunk in streaming mode, which resumes the
		// envoy header iteration after the first chunk — by the time we
		// finally write `x-higress-llm-model` in a later chunk callback,
		// envoy has already matched the route against the original
		// headers (no `x-higress-llm-model`), so the AI-route ingress
		// never picks the request up. The buffered variant returns
		// ActionPause for every non-final chunk and the callback's
		// return value only at end-of-stream, which is the contract
		// model-router (the plugin we replace) was designed for.
		wrapper.ProcessRequestBody(onHttpRequestBody),
		// Response side is video-only: the body callback buffers nothing
		// unless the header callback armed a video ID rewrite (see
		// onHttpResponseHeaders in video.go).
		wrapper.ProcessResponseHeaders(onHttpResponseHeaders),
		wrapper.ProcessResponseBody(onHttpResponseBody),
		wrapper.WithRebuildAfterRequests[PluginConfig](1000),
		wrapper.WithRebuildMaxMemBytes[PluginConfig](200*1024*1024),
	)
}

func parseConfig(json gjson.Result, config *PluginConfig) error {
	// **Reset the destination first.** rule_matcher re-runs the parse on the
	// *same* &rule.config when the first attempt fails, with a backup JSON.
	// Whatever the failed attempt wrote would survive into the retry -- the
	// slice fields would be appended to twice, and aliasRegex /
	// targetPatterns / videoRegexes of the rejected config would stay in
	// force for a backup that omits them. Zeroing the whole struct rather
	// than resetting fields one by one is deliberate: a per-field list is
	// only correct until the next field is added.
	*config = PluginConfig{}

	config.prefix = json.Get("prefix").String()
	if config.prefix == "" {
		config.prefix = defaultPrefix
	}
	if !strings.HasSuffix(config.prefix, "/") {
		config.prefix += "/"
	}

	config.targetHeader = json.Get("targetHeader").String()
	if config.targetHeader == "" {
		config.targetHeader = defaultTargetHeader
	}

	config.modelKey = json.Get("modelKey").String()
	if config.modelKey == "" {
		config.modelKey = defaultModelKey
	}

	config.addProviderHeader = json.Get("addProviderHeader").String()
	config.modelToHeader = json.Get("modelToHeader").String()

	// maxBodyBytes is the envoy decoder buffer limit. Default 100 MiB to
	// cover the largest realistic AI request (a 25 MiB Whisper audio upload
	// with ample headroom). The host call takes uint32 so the JSON value is
	// also treated as uint32 — anything over 4 GiB is silently clamped to
	// the uint32 max (operators with such requests have bigger problems).
	if mbb := json.Get("maxBodyBytes"); mbb.Exists() {
		v := mbb.Int()
		if v <= 0 {
			return errors.New("maxBodyBytes must be a positive integer")
		}
		if v > int64(^uint32(0)) {
			v = int64(^uint32(0))
		}
		config.maxBodyBytes = uint32(v)
	} else {
		config.maxBodyBytes = defaultMaxBodyBytes
	}

	te, err := parseTokenEstimation(json)
	if err != nil {
		return err
	}
	config.tokenEstimation = te
	warmTokenEstimation(te)
	config.mcp = parseMcpConfig(json.Get("mcp"))

	enableOnPathSuffix := json.Get("enableOnPathSuffix")
	if enableOnPathSuffix.Exists() {
		if !enableOnPathSuffix.IsArray() {
			return errors.New("enableOnPathSuffix must be an array")
		}
		for _, item := range enableOnPathSuffix.Array() {
			if s := item.String(); s != "" {
				config.enableOnPathSuffix = append(config.enableOnPathSuffix, s)
			}
		}
	} else {
		config.enableOnPathSuffix = defaultEnableOnPathSuffix()
	}

	config.aliasNameMapping = make(map[string]string)
	for k, v := range json.Get("aliasNameMapping").Map() {
		if k == "" {
			continue
		}
		config.aliasNameMapping[k] = v.String()
	}

	if autoRouting := json.Get("autoRouting"); autoRouting.Exists() {
		config.autoRoutingEnabled = autoRouting.Get("enable").Bool()
		config.autoRoutingDefault = autoRouting.Get("defaultModel").String()
		for _, rule := range autoRouting.Get("rules").Array() {
			patternStr := rule.Get("pattern").String()
			model := rule.Get("model").String()
			if patternStr == "" || model == "" {
				proxywasm.LogWarnf("%s: skipping invalid autoRouting rule: pattern=%q model=%q",
					pluginName, patternStr, model)
				continue
			}
			compiled, err := regexp.Compile(patternStr)
			if err != nil {
				proxywasm.LogWarnf("%s: failed to compile autoRouting pattern %q: %v",
					pluginName, patternStr, err)
				continue
			}
			config.autoRoutingRules = append(config.autoRoutingRules, AutoRoutingRule{
				Pattern: compiled,
				Model:   model,
			})
		}
	}
	// NOTE: a "config loaded" log line would be ideal here, but LogInfof
	// requires a live wasm host (panics from `go test`). The same config
	// shape is emitted at the head of every onHttpRequestHeaders so the
	// first request gives the same visibility without breaking tests.
	if err := parseVideoConfig(json, config); err != nil {
		return err
	}
	return parseTargetConfig(json, config)
}

// parseMcpConfig reads the optional `mcp` block. Absent keeps the defaults;
// `enabled: false` switches the hub method router off and leaves every MCP
// request on its original route.
func parseMcpConfig(block gjson.Result) mcpConfig {
	config := mcpConfig{
		enabled:          true,
		hubPath:          defaultMcpHubPath,
		serverHeader:     defaultMcpServerHeader,
		publicPathPrefix: defaultMcpPublicPathPrefix,
		defaultOwner:     defaultMcpDefaultOwner,
	}
	if !block.Exists() || block.Type != gjson.JSON {
		return config
	}
	if v := block.Get("enabled"); v.Exists() {
		config.enabled = v.Bool()
	}
	if v := block.Get("hubPath"); v.Exists() && v.String() != "" {
		config.hubPath = v.String()
	}
	if v := block.Get("serverHeader"); v.Exists() && v.String() != "" {
		config.serverHeader = v.String()
	}
	if v := block.Get("publicPathPrefix"); v.Exists() && v.String() != "" {
		config.publicPathPrefix = v.String()
		if !strings.HasSuffix(config.publicPathPrefix, "/") {
			config.publicPathPrefix += "/"
		}
	}
	if v := block.Get("defaultOwner"); v.Exists() && v.String() != "" {
		config.defaultOwner = v.String()
	}
	return config
}

// isHubPath reports whether a request-path (query already stripped) is the
// MCP hub. A trailing slash is accepted: an ingress prefix route matches both
// spellings, and a client that adds one is still asking for the hub.
func (c mcpConfig) isHubPath(path string) bool {
	if !c.enabled {
		return false
	}
	return strings.TrimSuffix(path, "/") == c.hubPath
}

// mcpNamespace is the hub's spelling of a server: the bare slug inside the
// default Org, the owner name and the slug joined by mcpOwnerSeparator
// everywhere else. The control plane advertises the same spelling in
// tools/list, and /token-auth splits it back on the last separator, so a
// slug may never contain one.
func (c mcpConfig) mcpNamespace(owner, slug string) string {
	if owner == c.defaultOwner {
		return slug
	}
	return owner + mcpOwnerSeparator + slug
}

// mcpNamespaceForPath derives the namespace a direct request names: the two
// segments under publicPathPrefix, `/mcp/{owner}/{slug}` (either slash
// spelling), rendered the hub's way. Only that exact shape resolves. A
// request below the path, beside it or outside the prefix names no server,
// so no header is asserted and it keeps its original route -- the mirror's
// 404 -- exactly as an Ingress Exact path behaves.
func (c mcpConfig) mcpNamespaceForPath(path string) (string, bool) {
	if !c.enabled {
		return "", false
	}
	rest, ok := strings.CutPrefix(path, c.publicPathPrefix)
	if !ok || strings.Contains(rest, "//") {
		// A doubled slash is not a spelling of the public path; the Ingress's
		// Exact paths do not match it either.
		return "", false
	}
	owner, remainder, found := strings.Cut(strings.TrimSuffix(rest, "/"), "/")
	slug, below, _ := strings.Cut(remainder, "/")
	if !found || owner == "" || slug == "" || below != "" {
		return "", false
	}
	return c.mcpNamespace(owner, slug), true
}

// splitMcpToolName splits the hub's `provider___tool` namespace on its first
// separator. The first occurrence is the split point: a provider slug may not
// contain the separator (it is a DNS label), while an upstream tool name can,
// and the prefix is what the router has to remove.
func splitMcpToolName(name string) (slug, tool string, ok bool) {
	slug, tool, found := strings.Cut(name, mcpToolNamespaceSeparator)
	if !found || slug == "" || tool == "" {
		return "", "", false
	}
	return slug, tool, true
}

// mcpHubCall is a hub tools/call whose namespaced name resolved to a provider
// segment and a bare tool name. `slug` is the namespace segment as the client
// sent it: it is asserted verbatim and the provider Ingresses decide whether
// it names one.
type mcpHubCall struct {
	slug string
	tool string
}

// parseMcpHubCall reads the JSON-RPC request and reports whether it is a
// tools/call addressed to a provider through the hub namespace. Discovery
// methods (server/discover, initialize, tools/list, ping) are deliberately not
// calls: they are answered by the hub itself and must keep their route.
//
// Anything that does not parse -- invalid JSON, a batch array, a missing
// method or name, or a name without a namespace -- is not a call. The caller
// then forwards the request unchanged, which is the plugin's FAIL_OPEN
// direction. Whether the namespace names a provider is not the parser's to
// decide: in the header dispatch an unknown one matches no Ingress and stays
// on the hub, where the hub's own answer is the verdict.
func parseMcpHubCall(body []byte) (mcpHubCall, bool) {
	if !gjson.ValidBytes(body) {
		return mcpHubCall{}, false
	}
	if gjson.GetBytes(body, "method").String() != "tools/call" {
		return mcpHubCall{}, false
	}
	name := gjson.GetBytes(body, "params.name").String()
	slug, tool, ok := splitMcpToolName(name)
	if !ok {
		return mcpHubCall{}, false
	}
	return mcpHubCall{slug: slug, tool: tool}, true
}

// rewriteMcpToolName replaces the namespaced `params.name` with the bare tool
// name the provider expects. sjson edits the one value in place, so the rest
// of the request -- arguments included -- is preserved byte for byte.
func rewriteMcpToolName(body []byte, tool string) ([]byte, error) {
	return sjson.SetBytes(body, "params.name", tool)
}

// defaultEnableOnPathSuffix is the body-driven gate when the CR renders no
// `enableOnPathSuffix`: the standard OpenAI AI endpoints, plus the custom
// inference endpoints a Generic Proxy route exposes with the model named in
// the JSON body only. A path outside this list is never read for its
// `model`, so the request keeps whatever route Envoy matched first -- on a
// Generic Proxy route that is the default service, which answers 404
// (gpustack/gpustack#7200: /tokenize, /detokenize and
// /v1/chat/completions/batch worked with the X-GPUStack-Model header or the
// route id in the URL, and only failed with the model in the body).
//
// `/chat/completions/batch` is listed separately because the suffix is
// `/batch`, not `/completions`. A fresh slice per call, so no config can
// grow the default for another.
func defaultEnableOnPathSuffix() []string {
	return []string{
		"/completions",
		"/embeddings",
		"/images/generations",
		"/images/edits",
		"/audio/speech",
		"/audio/transcriptions",
		"/audio/translations",
		"/fine_tuning/jobs",
		"/moderations",
		"/image-synthesis",
		"/video-synthesis",
		"/rerank",
		"/messages",
		"/responses",
		"/tokenize",
		"/detokenize",
		"/chat/completions/batch",
	}
}

// parseTargetConfig reads aliasRegex and targetPatterns.
//
// aliasRegex is matched whole against the {id} segment of a path-driven
// URL. It must name a `route` group, which is looked up in aliasNameMapping
// exactly as a plain alias is; an optional `target` group is the instance or
// provider the client names within that route. Absent, {id} is the alias --
// the behaviour before the option existed. The recommended shape keeps
// named aliases working: a lazy route group, so that `qwen-alias` is one
// alias while `2-7` is route 2, instance 7.
//
// targetPatterns must be the same list gpustack-lb carries. Each rule is a
// pair of regexes whose capture groups correspond by position: `target`
// says what a target looks like, `cluster` the service names it stands
// for, and the n-th group of one is the n-th group of the other. Both the
// router (the cluster that served a create -> the target written into the
// wrapped ID) and the LB (each candidate -> the target compared with the
// pin) read a rule through the same wire.TargetOf. Absent, both use
// wire.DefaultTargetPatterns.
func parseTargetConfig(j gjson.Result, config *PluginConfig) error {
	if s := j.Get("aliasRegex").String(); s != "" {
		// Anchored here, whatever the operator wrote: the {id} segment is
		// matched as a whole, so "12-extra" never resolves as route 12.
		compiled, err := regexp.Compile("^(?:" + s + ")$")
		if err != nil {
			return fmt.Errorf("aliasRegex: invalid regex %q: %w", s, err)
		}
		if compiled.SubexpIndex("route") < 0 {
			return fmt.Errorf("aliasRegex: %q must name a capture group (?P<route>...)", s)
		}
		config.aliasPattern = compiled
	}

	rules := j.Get(wire.TargetPatternsKey)
	if rules.Exists() && !rules.IsArray() {
		return fmt.Errorf("%s must be an array of {target, cluster} rules", wire.TargetPatternsKey)
	}
	var parsed []wire.TargetRule
	for _, r := range rules.Array() {
		parsed = append(parsed, wire.TargetRule{Target: r.Get("target").String(), Cluster: r.Get("cluster").String()})
	}
	var err error
	config.targetRules, err = wire.CompileTargetRules(parsed)
	return err
}

// resolveAlias splits the {id} segment of a path-driven URL into the route
// and, when the client names one, the target. False when aliasRegex is
// configured and the segment does not match it: such a segment is no alias
// at all.
func (c *PluginConfig) resolveAlias(id string) (route, target string, ok bool) {
	if c.aliasPattern == nil {
		return id, "", true
	}
	m := c.aliasPattern.FindStringSubmatch(id)
	if m == nil {
		return "", "", false
	}
	route = m[c.aliasPattern.SubexpIndex("route")]
	if route == "" {
		return "", "", false
	}
	if i := c.aliasPattern.SubexpIndex("target"); i > 0 {
		target = m[i]
	}
	return route, target, true
}

// extractID returns the {id} segment of path after the configured prefix.
// Returns an empty string if path does not match the prefix or the id is empty.
func extractID(path, prefix string) string {
	if idx := strings.Index(path, "?"); idx != -1 {
		path = path[:idx]
	}
	if !strings.HasPrefix(path, prefix) {
		return ""
	}
	id, _, _ := strings.Cut(path[len(prefix):], "/")
	return id
}

// matchPathSuffix reports whether `path` (query already stripped) ends with
// any of the configured suffixes. The wildcard "*" matches everything.
func matchPathSuffix(path string, suffixes []string) bool {
	for _, s := range suffixes {
		if s == "*" || strings.HasSuffix(path, s) {
			return true
		}
	}
	return false
}

// splitProviderModel returns (provider, model, ok) when target is "provider/model".
// Returns ("", target, false) otherwise.
func splitProviderModel(target string) (string, string, bool) {
	i := strings.Index(target, "/")
	if i <= 0 || i == len(target)-1 {
		return "", target, false
	}
	return target[:i], target[i+1:], true
}

func baseMediaType(contentType string) string {
	mt, _, err := mime.ParseMediaType(contentType)
	if err != nil {
		return contentType
	}
	return mt
}

// multipartBoundary returns the boundary parameter from a multipart
// content-type, or "" if it can't be parsed.
func multipartBoundary(contentType string) string {
	_, params, err := mime.ParseMediaType(contentType)
	if err != nil {
		return ""
	}
	return params["boundary"]
}

func onHttpRequestHeaders(ctx wrapper.HttpContext, config PluginConfig) types.Action {
	// The MCP server routing header is gateway-asserted. A client-supplied
	// copy is dropped on every request before anything reads it, so only the
	// two derivations below -- the public path, or a hub call's tool
	// namespace -- can select a provider Ingress. This runs first on purpose:
	// a later filter (ext-auth, the usage meter) must never see the client's
	// own value.
	_ = proxywasm.RemoveHttpRequestHeader(config.mcp.serverHeader)

	// A fallback (internal-redirect) re-entry pass: the request is here
	// because its previous target failed, and gpustack-lb's finisher has
	// already rewritten the body's `model` field to that failed target's
	// backend name. Re-deriving the routing model from the body here would
	// overwrite x-higress-llm-model with the backend name — breaking the
	// route match keyed on the public alias and the next target's
	// modelMappers resolution. So the routing header always survives.
	// Whether the body needs re-buffering is decided by the conditions
	// below (LB re-entry AND a rewrite-dropped Content-Length).
	if v, err := proxywasm.GetHttpRequestHeader("x-higress-fallback-from"); err == nil && v != "" {
		// A re-entry is recognised by the original path its first pass
		// left, never by the live :path. Video replay guard and follow-ups
		// need the video branch; a client-selected request gets its pin
		// back either way.
		method, _ := proxywasm.GetHttpRequestHeader(":method")
		if action, handled := videoReentry(ctx, config, method); handled {
			return action
		}
		// The length-only body pass applies ONLY to an LB re-selection
		// re-entry, identified by a surviving x-higress-target-cluster.
		// A legacy fallback deployment (marker without a target header)
		// bypassed buffering on its FIRST pass — a path-driven upload
		// went straight through — so buffering here would 413 bodies
		// the first upstream already accepted. Keep those header-only.
		// Even on an LB re-entry, buffering is needed only when the
		// first pass actually REWROTE the body (its Content-Length
		// removal is the tell): an intact Content-Length means the first
		// pass went through unbuffered, so the length rules' CL fallback
		// still works and re-imposing the buffer limit here would 413 a
		// large upload the first upstream already accepted.
		if t, terr := proxywasm.GetHttpRequestHeader("x-higress-target-cluster"); terr == nil && t != "" {
			if cl, clerr := proxywasm.GetHttpRequestHeader("content-length"); clerr != nil || cl == "" {
				proxywasm.LogInfof("%s: LB fallback re-entry pass (%s), length-only body pass (measures the body when configured)", pluginName, v)
				ctx.SetContext(ctxKeyFallbackPass, true)
				if !ctx.HasRequestBody() {
					ctx.DontReadRequestBody()
					return types.ActionContinue
				}
				ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
				return types.HeaderStopIteration
			}
			proxywasm.LogInfof("%s: LB fallback re-entry pass (%s), intact Content-Length, passing through", pluginName, v)
			// The finisher removed the pass-1 measurement headers and filter
			// state does not survive the redirect, so a token/image condition
			// on the fallback tier would see nothing. Re-measure when the
			// body is bounded by Content-Length within the gate (the gate is
			// what keeps the buffer limit off larger uploads).
			path, _ := proxywasm.GetHttpRequestHeader(":path")
			if idx := strings.Index(path, "?"); idx != -1 {
				path = path[:idx]
			}
			ct, _ := proxywasm.GetHttpRequestHeader("content-type")
			if shouldBufferForMeasurement(config, matchPathSuffix(path, config.enableOnPathSuffix), baseMediaType(ct), ctx.HasRequestBody(), false) {
				proxywasm.LogInfof("%s: LB fallback re-entry pass (%s), buffering to measure the body", pluginName, v)
				return armMeasurementOnly(ctx, config)
			}
		} else {
			proxywasm.LogInfof("%s: legacy fallback pass (%s), passing through", pluginName, v)
		}
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}
	path, err := proxywasm.GetHttpRequestHeader(":path")
	if err != nil {
		proxywasm.LogWarnf("%s: failed to read :path header: %v — passing through", pluginName, err)
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}
	cleanPath := path
	if idx := strings.Index(cleanPath, "?"); idx != -1 {
		cleanPath = cleanPath[:idx]
	}

	// A direct request names its server by the public path the client
	// connected to; the hub's spelling of that path is asserted as the same
	// routing header a hub call gets. Only the exact public path resolves:
	// anything below it keeps its original route.
	if namespace, ok := config.mcp.mcpNamespaceForPath(cleanPath); ok {
		_ = proxywasm.ReplaceHttpRequestHeader(config.mcp.serverHeader, namespace)
	}

	contentType, _ := proxywasm.GetHttpRequestHeader("content-type")
	mediaType := baseMediaType(contentType)
	hasBody := ctx.HasRequestBody()
	bodyCapable := (mediaType == mtJSON || mediaType == mtMultipart) && hasBody

	method, _ := proxywasm.GetHttpRequestHeader(":method")

	proxywasm.LogInfof("%s: onRequestHeaders method=%s path=%q contentType=%q mediaType=%q hasBody=%v prefix=%q aliasCount=%d",
		pluginName, method, cleanPath, contentType, mediaType, hasBody, config.prefix, len(config.aliasNameMapping))

	// Self-routing video follow-up (GET/DELETE /v1/videos/gpustack_...): the
	// URL is the only thing the OpenAI SDK sends, so it is the strongest
	// intent signal there is -- ahead of the path-driven alias, since a
	// `/model/proxy/{id}/v1/videos/...` form is matched by the regexes too.
	//
	// The original-path header is cleared first: it is this plugin's own
	// marker for a redirect re-entry (see videoReentry), never something a
	// client may seed on a first pass -- with or without the video branch,
	// since a client-selected request leaves it too.
	_ = proxywasm.RemoveHttpRequestHeader(videoOriginalPathHeader)
	if config.videoEnabled() {
		if action, handled := routeVideo(ctx, config, method, cleanPath, path); handled {
			return action
		}
	}

	// A create is recognised and armed before any of the early returns
	// below (alias-hit, body-not-capable, suffix miss): whichever way it is
	// routed, it must never keep Envoy retries or return a native ID. The
	// alias prefix and a trailing slash are normalised away so the request
	// also reaches the body-driven branch and the model route's path match.
	// suffixPath is what the body-driven suffix match below runs against:
	// cleanPath, unless a create was normalised. The alias has to stay in
	// cleanPath for the path-driven lookup -- it outranks the body's model,
	// /model/proxy/2/v1/videos/ routes as alias 2 exactly like any other
	// path-driven request -- but the alias-bearing spelling itself matches
	// no suffix, so the body-driven fallback (alias miss) needs the
	// normalised one.
	suffixPath := cleanPath
	if config.videoEnabled() && method == "POST" {
		if create, ok := normalizeVideoCreatePath(cleanPath, config.prefix); ok {
			armVideoCreate(ctx, path)
			if create != cleanPath {
				query := ""
				if idx := strings.Index(path, "?"); idx != -1 {
					query = path[idx:]
				}
				_ = proxywasm.ReplaceHttpRequestHeader(":path", create+query)
				suffixPath = create
			}
		}
	}

	// MCP hub: the one place this plugin reads a body for a path outside the
	// model/alias families. Discovery methods are forwarded untouched; only a
	// tools/call carries the provider in its name and has to move to that
	// provider's route (see handleMcpHubBody). Arming the body buffer here,
	// rather than deciding from the header, keeps the method read on the same
	// buffered copy every other mode uses and leaves non-JSON and bodyless
	// requests (a GET event stream, an initialize with no body) on the hub.
	if config.mcp.isHubPath(cleanPath) && method == http.MethodPost && mediaType == mtJSON && hasBody {
		proxywasm.RemoveHttpRequestHeader("content-length")
		ctx.SetRequestBodyBufferLimit(config.maxBodyBytes)
		ctx.SetContext(ctxKeyMcpHub, true)
		proxywasm.LogInfof("%s: MCP hub request armed for the body (path=%q)", pluginName, cleanPath)
		return types.HeaderStopIteration
	}

	// the operator's strongest intent signal, outranks body's `model`).
	// On a hit we ONLY write the routing headers and return — body is not
	// read or modified. Rationale: body-level model rewrite is the
	// responsibility of gpustack-model-mapper, mirroring higress's
	// router/mapper split. Multi-model upstreams that need the body's
	// `model` field rewritten to the alias target should chain mapper
	// after this plugin.
	//
	// Miss (id present in URL but not in aliasNameMapping) deliberately
	// falls through to the body-driven branch below: the body's `model`
	// field is a valid backup, and falling through keeps requests flowing
	// while mapping config is being rolled out — the WARN log surfaces the
	// miss for operators to fix.
	if id := extractID(cleanPath, config.prefix); id != "" {
		// route, and the target when the client names one
		// (/model/proxy/{route}-{instance}/...).
		route, target, matched := config.resolveAlias(id)
		if matched && target != "" {
			if action, handled := routePinnedProxy(ctx, config, route, target, cleanPath, suffixPath, path); handled {
				return action
			}
		}
		if t := config.aliasNameMapping[route]; matched && t != "" {
			proxywasm.LogInfof("%s: path-driven HIT id=%q → %q (headers only)", pluginName, id, t)
			writeRoutingHeaders(config, t)
			if shouldBufferForMeasurement(config, matchPathSuffix(suffixPath, config.enableOnPathSuffix), mediaType, hasBody, true) {
				// Opt-in measurement of a path-driven request (measure.go):
				// pause for the body only to count it; nothing is rewritten.
				return armMeasurementOnly(ctx, config)
			}
			ctx.DontReadRequestBody()
			return types.ActionContinue
		}
		proxywasm.LogWarnf("%s: path-driven miss id=%q (aliasRegex=%v, aliasNameMapping size=%d); falling through to body-driven",
			pluginName, id, matched, len(config.aliasNameMapping))
	}

	if !bodyCapable {
		proxywasm.LogInfof("%s: body-driven skip — body not capable (mediaType=%q hasBody=%v); passing through",
			pluginName, mediaType, hasBody)
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}
	if !matchPathSuffix(suffixPath, config.enableOnPathSuffix) {
		proxywasm.LogInfof("%s: body-driven skip — path %q does not match enableOnPathSuffix (%d entries); passing through",
			pluginName, suffixPath, len(config.enableOnPathSuffix))
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}
	armBodyProcessing(ctx, contentType, config.maxBodyBytes)
	proxywasm.LogInfof("%s: body-driven activated: mediaType=%q", pluginName, mediaType)
	return types.HeaderStopIteration
}

// armBodyProcessing primes ctx + headers for the buffered body callback.
// Only the body-driven branch calls this — path-driven hit short-circuits
// after writing routing headers and never enters the body callback.
//
// IMPORTANT: this plugin is a model-router replacement, so it must NOT call
// ctx.DisableReroute() — envoy needs to re-match the route AFTER we write
// `x-higress-llm-model` so the AI-route ingress (which matches on that
// header) can pick the right upstream cluster. wasm-go's DisableReroute()
// sets the proxy property `clear_route_cache=off`, which freezes envoy on
// whatever route was matched at initial header parsing (typically a default
// fallback route, since the routing header doesn't exist yet at that
// point). Setting the header without re-routing yields HTTP 500 / wrong
// upstream.
//
// model-mapper-style plugins that run AFTER routing (and only rewrite body
// for upstream visibility) SHOULD DisableReroute — see gpustack-model-mapper.
func armBodyProcessing(ctx wrapper.HttpContext, contentType string, maxBodyBytes uint32) {
	proxywasm.RemoveHttpRequestHeader("content-length")
	ctx.SetRequestBodyBufferLimit(maxBodyBytes)
	ctx.SetContext(ctxKeyBodyDriven, true)
	ctx.SetContext(ctxKeyContentType, contentType)
}

// writeRoutingHeaders writes targetHeader / addProviderHeader / modelToHeader
// based on `target` and returns the value that should be substituted into the
// request body (the post-split model half).
func writeRoutingHeaders(config PluginConfig, target string) string {
	if err := proxywasm.ReplaceHttpRequestHeader(config.targetHeader, target); err != nil {
		proxywasm.LogWarnf("%s: failed to set header %s: %v", pluginName, config.targetHeader, err)
	} else {
		proxywasm.LogInfof("%s: header set %s=%q", pluginName, config.targetHeader, target)
	}
	bodyModel := target
	if config.addProviderHeader != "" {
		if provider, model, split := splitProviderModel(target); split {
			if err := proxywasm.ReplaceHttpRequestHeader(config.addProviderHeader, provider); err != nil {
				proxywasm.LogWarnf("%s: failed to set provider header %s: %v", pluginName, config.addProviderHeader, err)
			} else {
				proxywasm.LogInfof("%s: header set %s=%q (split from %q)", pluginName, config.addProviderHeader, provider, target)
			}
			bodyModel = model
		}
	}
	if config.modelToHeader != "" {
		if err := proxywasm.ReplaceHttpRequestHeader(config.modelToHeader, bodyModel); err != nil {
			proxywasm.LogWarnf("%s: failed to set header %s: %v", pluginName, config.modelToHeader, err)
		} else {
			proxywasm.LogInfof("%s: header set %s=%q", pluginName, config.modelToHeader, bodyModel)
		}
	}
	return bodyModel
}

// onHttpRequestBody is the buffered body callback. wasm-go invokes us once,
// at end-of-stream, with the complete request body. Only body-driven
// requests reach this point (path-driven hits short-circuit with
// DontReadRequestBody in the header phase). We dispatch by media type,
// read the body's `model` field, optionally rewrite it, and return
// ActionContinue — which resumes envoy's header iteration and triggers
// route re-matching against the `x-higress-llm-model` header we wrote.
func onHttpRequestBody(ctx wrapper.HttpContext, config PluginConfig, body []byte) types.Action {
	// The fallback re-entry length-only pass: republish the measurement
	// (filter state is recreated per redirect pass; the header was dropped
	// by the pass-1 rewrite) and touch nothing else — no model extraction,
	// no rewrite, no routing headers. The finisher rewrites the body for
	// whichever candidate it re-selects.
	if fb, _ := ctx.GetContext(ctxKeyFallbackPass).(bool); fb {
		// No BodyModel: the previous pass may have rewritten the body. The
		// measurement is retaken: filter state does not survive the redirect.
		publishRequestContext(config, body, nil, "", measureRequest(config, body))
		return types.ActionContinue
	}
	if mcp, _ := ctx.GetContext(ctxKeyMcpHub).(bool); mcp {
		return handleMcpHubBody(ctx, config, body)
	}
	if mo, _ := ctx.GetContext(ctxKeyMeasureOnly).(bool); mo {
		// Paused for the body only to measure it (path-driven opt-in, or a
		// fallback pass with an intact Content-Length): publish and count,
		// touch nothing else. The routing header is already written.
		publishRequestContext(config, body, nil, bodyModelOf(config, body), measureRequest(config, body))
		return types.ActionContinue
	}
	if armed, _ := ctx.GetContext(ctxKeyBodyDriven).(bool); !armed {
		// Body callback fired without header-phase arming — should not
		// happen, but bail safely.
		proxywasm.LogDebugf("%s: body callback fired without body-driven arming; len=%d", pluginName, len(body))
		return types.ActionContinue
	}
	contentType, _ := ctx.GetContext(ctxKeyContentType).(string)
	mediaType := baseMediaType(contentType)
	proxywasm.LogInfof("%s: body assembled: mediaType=%s len=%d modelKey=%q",
		pluginName, mediaType, len(body), config.modelKey)

	var out []byte
	if mediaType == mtMultipart {
		out = handleMultipartBody(config, body, contentType)
	} else {
		out = processBodyDrivenJSON(body, config)
	}
	if out != nil && !bytes.Equal(out, body) {
		if err := proxywasm.ReplaceHttpRequestBody(out); err != nil {
			proxywasm.LogWarnf("%s: ReplaceHttpRequestBody failed: %v", pluginName, err)
			// The upstream body stays as-is, so the length to publish is
			// the original one.
			out = nil
		}
	}
	final := body
	if out != nil {
		final = out
	}
	publishRequestContext(config, body, out, bodyModelOf(config, final), measureRequest(config, final))
	return types.ActionContinue
}

// handleMcpHubBody moves a hub tools/call onto its provider route by
// asserting the server routing header the provider Ingress matches on --
// the route Envoy selects when the header iteration resumes, exactly as it
// does for a body-driven model's `x-higress-llm-model`. `:path` stays
// `/mcp-hub`: the provider route is keyed on the header, not the path, so
// the usage meter and every other later filter still see the path the
// client sent. The namespaced `params.name` is rewritten to the bare tool
// name the provider expects.
//
// Everything that is not a dispatchable tools/call is forwarded unchanged:
// discovery methods (server/discover, initialize, tools/list, ping) belong to
// the hub, a namespace no provider Ingress matches is the hub's to answer,
// and a malformed request is the hub's too. That is the plugin's FAIL_OPEN
// direction and it is deliberate: a body this build cannot read must never be
// swallowed by the router.
func handleMcpHubBody(ctx wrapper.HttpContext, config PluginConfig, body []byte) types.Action {
	call, ok := parseMcpHubCall(body)
	if !ok {
		proxywasm.LogInfof("%s: MCP hub request is not a namespaced tools/call; forwarding unchanged", pluginName)
		return types.ActionContinue
	}

	// The namespace is asserted verbatim: it is the hub's own spelling of
	// the server and what the provider Ingress matches on. One that names
	// no provider matches no Ingress and the request stays on the hub
	// route, where the hub's own answer is the verdict. The header is
	// asserted only once the body is in the provider's shape: a call that
	// still carries the namespace must not reach the provider route, where
	// the tool policy would refuse it as an unknown tool.
	out, err := rewriteMcpToolName(body, call.tool)
	if err != nil {
		proxywasm.LogWarnf("%s: failed to strip the provider namespace from params.name: %v — body forwarded as-is", pluginName, err)
		return types.ActionContinue
	}
	if err := proxywasm.ReplaceHttpRequestBody(out); err != nil {
		proxywasm.LogWarnf("%s: failed to replace the MCP request body: %v — body forwarded as-is", pluginName, err)
		return types.ActionContinue
	}
	if err := proxywasm.ReplaceHttpRequestHeader(config.mcp.serverHeader, call.slug); err != nil {
		proxywasm.LogWarnf("%s: failed to assert %s=%q: %v — request left on the hub", pluginName, config.mcp.serverHeader, call.slug, err)
		return types.ActionContinue
	}
	proxywasm.LogInfof("%s: MCP hub tools/call %q -> provider %q, route by %s",
		pluginName, call.slug+mcpToolNamespaceSeparator+call.tool, call.slug, config.mcp.serverHeader)
	return types.ActionContinue
}

// publishRequestLength writes the final request-body length into the
// filter state under wire.FilterStateRequestContext, for consumers below
// (gpustack-lb's context role at AUTHN/340). This runs **after** any body
// rewrite: rewriting the body makes Envoy drop `Content-Length`, and this
// plugin is then the only participant that still knows the length. The
// header-phase pause above guarantees no consumer's header callback has
// run yet, so the property is always visible to them.
//
// final is nil when no rewrite happened (or the rewrite failed): the
// length is then the assembled body we received. bodyModel is the model name
// the final body carries (JSON only, empty otherwise): the finisher reads it
// to skip its own body copy when its rewrite would change nothing. m is the
// token / image measurement for gpustack-lb's context role (measure.go); its
// absent parts stay unset so "not measured" survives the round trip.
func publishRequestContext(config PluginConfig, body, final []byte, bodyModel string, m measurement) {
	n := int64(len(body))
	if final != nil {
		n = int64(len(final))
	}
	rc := wire.RequestContext{LengthBytes: &n, BodyModel: bodyModel}
	if bodyModel != "" {
		rc.BodyModelKey = config.modelKey
	}
	if m.hasTokens {
		rc.EstimatedTokens = &m.tokens
	}
	if m.hasImage {
		rc.HasImage = &m.image
	}
	data, err := json.Marshal(rc)
	if err != nil {
		proxywasm.LogWarnf("%s: marshal request context failed: %v", pluginName, err)
		return
	}
	if err := proxywasm.SetProperty([]string{wire.FilterStateRequestContext}, data); err != nil {
		proxywasm.LogDebugf("%s: publish request length failed: %v", pluginName, err)
	}
}

// handleMultipartBody walks the multipart body via the stdlib
// mime/multipart reader. The buffered-body model means we have everything
// in memory, so we can scan past file parts and locate the `model`
// form-field regardless of where the client placed it. Non-target parts
// (including file uploads) are passed through to the writer unchanged.
//
// Body-driven only: the value found in the `model` form-field drives the
// header writes (and the optional provider/model split). Multipart never
// triggers autoRouting — no `messages` array to match against.
func handleMultipartBody(config PluginConfig, body []byte, contentType string) []byte {
	boundary := multipartBoundary(contentType)
	if boundary == "" {
		proxywasm.LogWarnf("%s: multipart boundary missing/unparseable; emitting body unchanged", pluginName)
		return body
	}

	reader := multipart.NewReader(bytes.NewReader(body), boundary)
	var out bytes.Buffer
	out.Grow(len(body))
	writer := multipart.NewWriter(&out)
	if err := writer.SetBoundary(boundary); err != nil {
		proxywasm.LogWarnf("%s: SetBoundary failed: %v; emitting body unchanged", pluginName, err)
		return body
	}

	rewrote := false
	for {
		part, err := reader.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			proxywasm.LogWarnf("%s: multipart parse failed (%v); emitting body unchanged", pluginName, err)
			return body
		}
		pw, err := writer.CreatePart(part.Header)
		if err != nil {
			proxywasm.LogWarnf("%s: multipart create-part failed (%v); emitting body unchanged", pluginName, err)
			return body
		}

		// Only the non-file part whose form name matches modelKey is the
		// routing input. A binary file upload that happens to be named
		// "model" must be treated as a file (passed through unchanged).
		if part.FormName() == config.modelKey && part.FileName() == "" {
			rawVal, err := io.ReadAll(part)
			if err != nil {
				proxywasm.LogWarnf("%s: read model part failed (%v); emitting body unchanged", pluginName, err)
				return body
			}
			original := string(rawVal)
			newValue := writeRoutingHeaders(config, original)
			if newValue == "" {
				newValue = original
			}
			if _, err := pw.Write([]byte(newValue)); err != nil {
				proxywasm.LogWarnf("%s: write model part failed (%v); emitting body unchanged", pluginName, err)
				return body
			}
			if newValue != original {
				rewrote = true
				proxywasm.LogInfof("%s: multipart field %q rewritten: %q → %q",
					pluginName, config.modelKey, original, newValue)
			} else {
				proxywasm.LogInfof("%s: multipart field %q found, no rewrite", pluginName, config.modelKey)
			}
			continue
		}

		if _, err := io.Copy(pw, part); err != nil {
			proxywasm.LogWarnf("%s: copy part failed (%v); emitting body unchanged", pluginName, err)
			return body
		}
	}
	if err := writer.Close(); err != nil {
		proxywasm.LogWarnf("%s: writer close failed (%v); emitting body unchanged", pluginName, err)
		return body
	}

	if !rewrote {
		// Nothing changed — return the original body so envoy doesn't see
		// a byte-level diff (e.g. header case canonicalisation by the
		// stdlib writer) when there was no semantic change.
		return body
	}
	return out.Bytes()
}

// processBodyDrivenJSON mirrors higress model-router's handleJsonBody but
// keeps the gpustack convention: targetHeader always carries the *unsplit*
// model value, addProviderHeader / modelToHeader carry the post-split halves
// when configured.
func processBodyDrivenJSON(body []byte, config PluginConfig) []byte {
	if len(body) == 0 {
		proxywasm.LogInfof("%s: body-driven JSON skipped — empty body", pluginName)
		return body
	}
	if !gjson.ValidBytes(body) {
		proxywasm.LogWarnf("%s: body-driven JSON skipped — invalid JSON (len=%d)", pluginName, len(body))
		return body
	}
	original := gjson.GetBytes(body, config.modelKey).String()
	if original == "" {
		proxywasm.LogInfof("%s: body-driven JSON skipped — modelKey %q missing or empty in body", pluginName, config.modelKey)
		return body
	}
	proxywasm.LogInfof("%s: body-driven JSON model read: %q (modelKey=%q)", pluginName, original, config.modelKey)

	resolved := original
	if config.autoRoutingEnabled && original == autoModelPrefix {
		matched := ""
		userMessage := extractLastUserMessage(body)
		if userMessage != "" {
			if m, ok := matchAutoRoutingRule(config.autoRoutingRules, userMessage); ok {
				matched = m
				proxywasm.LogInfof("%s: autoRouting matched rule, last user message=%q → %q",
					pluginName, userMessage, matched)
			}
		}
		if matched == "" {
			matched = config.autoRoutingDefault
			if matched != "" {
				proxywasm.LogInfof("%s: autoRouting fell back to defaultModel=%q", pluginName, matched)
			}
		}
		if matched == "" {
			proxywasm.LogWarnf("%s: autoRouting hit but no rule matched and no defaultModel configured", pluginName)
			return body
		}
		resolved = matched
	}

	bodyModel := writeRoutingHeaders(config, resolved)
	if bodyModel == original {
		proxywasm.LogInfof("%s: body-driven JSON no rewrite needed (resolved=%q == original)", pluginName, bodyModel)
		return body
	}
	out, err := sjson.SetBytes(body, config.modelKey, bodyModel)
	if err != nil {
		proxywasm.LogWarnf("%s: rewrite json body failed: %v", pluginName, err)
		return body
	}
	proxywasm.LogInfof("%s: body-driven JSON model rewritten: %q → %q", pluginName, original, bodyModel)
	return out
}

// extractLastUserMessage returns the text content of the last `role:"user"`
// message in `body.messages`. Multimodal contents (array of {type,text}) are
// flattened by picking the last `text` entry — mirrors model-router.
func extractLastUserMessage(body []byte) string {
	messages := gjson.GetBytes(body, "messages")
	if !messages.Exists() || !messages.IsArray() {
		return ""
	}
	var last string
	for _, msg := range messages.Array() {
		if msg.Get("role").String() != "user" {
			continue
		}
		content := msg.Get("content")
		if content.IsArray() {
			for _, item := range content.Array() {
				if item.Get("type").String() == "text" {
					last = item.Get("text").String()
				}
			}
		} else {
			last = content.String()
		}
	}
	return last
}

func matchAutoRoutingRule(rules []AutoRoutingRule, message string) (string, bool) {
	for _, rule := range rules {
		if rule.Pattern.MatchString(message) {
			return rule.Model, true
		}
	}
	return "", false
}
