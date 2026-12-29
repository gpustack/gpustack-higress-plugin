// gpustack-mcp-provider is the gateway half of MCP server management: it
// injects the upstream credential the platform stores for a server, enforces
// tool-level policy on tools/call, and filters a provider's tools/list down to
// what the caller may use.
//
// It replaces the earlier MCP header transformer, which only injected the
// credential and could not see the request body. Tool policy needs the body
// (`params.name`), so the credential and the verdict live in one plugin: a
// denied request never carries the upstream credential, and an allowed one
// always does.
//
// The plugin reads its configuration from the WasmPlugin CR the control plane
// renders: one match rule per MCP server ingress, carrying the server's auth
// block and its tool table, or -- for a delegated server, the built-in helper
// that authorizes its callers itself -- no table and `delegate_authorization`.
// It owns no policy data of its own.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

const pluginName = "gpustack-mcp-provider"

const (
	accessPolicyPublic            = "public"
	accessPolicyAuthed            = "authed"
	accessPolicyAllowedPrincipals = "allowed_principals"

	headerConsumer = "x-mse-consumer"

	// Metrics headers: authoritative values for the access log and
	// ai-statistics. A client-supplied copy is dropped on every route this
	// plugin owns, so the values cannot be forged. The edge transformer is
	// responsible for stripping them on routes it does not own (see README).
	headerMCPServer   = "x-gpustack-mcp-server"
	headerMCPTool     = "x-gpustack-mcp-tool"
	headerMCPDecision = "x-gpustack-mcp-decision"
	headerMCPSession  = "mcp-session-id"

	// Credentials that must not reach the upstream MCP server by default: the
	// caller's GPUStack key, a cookie session, or an x-api-key. Stripped before
	// the upstream credential is added, in every auth mode including `none`,
	// unless the rule names its own `headers_to_remove`.
	headerAuthorization = "authorization"
	headerXAPIKey       = "x-api-key"
	headerCookie        = "cookie"

	ctxKeyMcpCaller = "gpustack_mcp_caller"
	ctxKeyToolsList = "gpustack_mcp_tools_list"
	ctxKeyMcpHub    = "gpustack_mcp_hub"

	anonymousConsumer = "none"

	detailToolDenied       = "gpustack-mcp-provider.tool_denied"
	detailMethodDenied     = "gpustack-mcp-provider.method_denied"
	detailInvalidRequest   = "gpustack-mcp-provider.invalid_request"
	detailMethodNotAllowed = "gpustack-mcp-provider.method_not_allowed"
	detailUnsupportedBody  = "gpustack-mcp-provider.unsupported_body"

	mcpServerIngressPrefix = "mcp-server-"
	mcpHubIngressPrefix    = "mcp-server-hub-"
)

// defaultHeadersToRemove is what a rule strips when it declares no
// `headers_to_remove`: every header that can carry the caller's GPUStack
// credential. Kept as the plugin's own value rather than resolved at parse
// time so an absent key and an explicit `[]` stay distinguishable.
var defaultHeadersToRemove = []string{headerAuthorization, headerXAPIKey, headerCookie}

// allowedRPCMethods is the closed set of JSON-RPC methods a caller may
// request. MCP's surface is wider than the tool grants the control plane can
// express: resources/* and prompts/* have no per-user policy here and are not
// metered, so a request outside this set is refused before the upstream
// credential is applied. The order is the order the denial message lists.
var allowedRPCMethods = []string{
	"initialize",
	"server/discover",
	"tools/list",
	"tools/call",
	"ping",
}

// defaultMaxBodyBytes bounds the request body the plugin buffers to read the
// JSON-RPC method and tool name. It is deliberately far below the router's
// 100 MiB limit: this plugin needs the first bytes of the body, not a
// multimodal upload, and a copy of a large tool argument is not worth the
// memory. Override with `maxBodyBytes`.
const defaultMaxBodyBytes = 10 * 1024 * 1024

// maxToolsListBodyBytes bounds the response body buffered for tools/list
// filtering. It is an Envoy encoder buffer limit, not a passthrough switch: a
// response past it is not filtered and the stream may fail rather than reach
// the client unfiltered.
const maxToolsListBodyBytes = 4 * 1024 * 1024

// PluginConfig is the merged view of the global defaultConfig and the matched
// ingress rule. The global block carries the route gate; each rule carries its
// server's auth block and tool table.
type PluginConfig struct {
	// RouteMatchRegexes is the safety gate: the plugin acts only when Envoy's
	// route_name matches one of these. Empty matches nothing, so a missing or
	// malformed config leaves the plugin inert rather than injecting a
	// credential on an unrelated route.
	RouteMatchRegexes []*regexp.Regexp

	// Auth is the upstream credential the platform stores for this server.
	Auth UpstreamAuth

	// Tools is the server's tool table as the control plane rendered it.
	Tools []ToolRule

	// UpstreamPath is the path the server's endpoint URL names, the one the
	// gateway forwards to (empty for a root endpoint or when the control plane
	// renders none). The plugin owns this rewrite the way ai-proxy owns a
	// provider's path: the provider Ingress is matched on the public path and
	// the asserted server header, and carries no rewrite-target of its own, so
	// every filter up to this one -- ext-auth, the usage meter -- sees the
	// path the client sent.
	UpstreamPath string

	// toolsByName indexes Tools for the per-request lookup. Rebuilt whenever
	// Tools is parsed; never mutated afterwards, so the map header is safe to
	// share across the rule copies the matcher makes.
	toolsByName map[string]ToolRule

	// MaxBodyBytes caps the buffered request body.
	MaxBodyBytes uint32

	// HeadersToRemove is the per-rule `headers_to_remove`: the request headers
	// stripped before the upstream credential is applied, at both the header
	// phase and the start of applyUpstreamAuth. Nil means the key was absent
	// from the global block and the rule alike, and the default applies; an
	// empty slice is an explicit `[]` and removes nothing. Bearer and basic
	// injection still replaces `authorization` whatever the list says.
	HeadersToRemove []string

	// DelegateAuthorization marks a server whose authorization is delegated to
	// the server behind the route: the built-in helper, which authenticates
	// the caller itself and lists and authorizes its own tools per caller. The
	// plugin then makes no tool verdict, filters no tools/list response and
	// writes no decision header, but still applies the header list and the
	// upstream auth block, both of which the server renders for the route.
	DelegateAuthorization bool
}

func main() {}

func init() {
	wrapper.SetCtx(
		pluginName,
		// Two-level config, like gpustack-ext-auth: defaultConfig carries the
		// route gate, and each ingress rule lays its server's auth and tools
		// over it. The rule is also what keeps the plugin off every route the
		// control plane has not rendered a rule for (defaultConfigDisable).
		wrapper.ParseOverrideConfig(parseGlobalConfig, parseOverrideRuleConfig),
		wrapper.ProcessRequestHeaders(onHttpRequestHeaders),
		wrapper.ProcessRequestBody(onHttpRequestBody),
		wrapper.ProcessResponseHeaders(onHttpResponseHeaders),
		wrapper.ProcessResponseBody(onHttpResponseBody),
	)
}

// parseGlobalConfig reads defaultConfig.
func parseGlobalConfig(raw gjson.Result, config *PluginConfig) error {
	return parseInto(raw, config)
}

// parseOverrideRuleConfig layers one ingress rule onto the global config.
// `*config = global` shares the maps and slices, which is safe only because
// nothing writes to them after parsing: parseInto always builds a fresh tool
// table when a rule declares one. See the same invariant in gpustack-ext-auth.
func parseOverrideRuleConfig(raw gjson.Result, global PluginConfig, config *PluginConfig) error {
	*config = global
	return parseInto(raw, config)
}

// parseInto applies whatever raw declares, leaving everything else inherited.
func parseInto(raw gjson.Result, config *PluginConfig) error {
	if v := raw.Get("route_match_regexes"); v.IsArray() {
		compiled := make([]*regexp.Regexp, 0, len(v.Array()))
		for i, entry := range v.Array() {
			pattern := entry.String()
			if pattern == "" {
				continue
			}
			re, err := regexp.Compile(pattern)
			if err != nil {
				return fmt.Errorf("route_match_regexes[%d]: %w", i, err)
			}
			compiled = append(compiled, re)
		}
		config.RouteMatchRegexes = compiled
	}
	if v := raw.Get("auth"); v.IsObject() {
		config.Auth = parseUpstreamAuth(v)
	}
	if v := raw.Get("tools"); v.IsArray() {
		tools, err := parseToolRules(v)
		if err != nil {
			return err
		}
		config.Tools = tools
		config.toolsByName = indexToolRules(tools)
	}
	if v := raw.Get("headers_to_remove"); v.IsArray() {
		// Rebuilt rather than appended to, so a rule narrows the list without
		// mutating the global slice it inherited. Lower-cased because Envoy
		// hands header names down lower-cased; blanks dropped.
		entries := v.Array()
		names := make([]string, 0, len(entries))
		for _, entry := range entries {
			if name := strings.ToLower(strings.TrimSpace(entry.String())); name != "" {
				names = append(names, name)
			}
		}
		config.HeadersToRemove = names
	}
	if v := raw.Get("delegate_authorization"); v.Exists() {
		config.DelegateAuthorization = v.Bool()
	}
	if v := raw.Get("maxBodyBytes"); v.Exists() {
		if n := v.Int(); n > 0 {
			config.MaxBodyBytes = uint32(n)
		}
	}
	// Only an absolute path is honoured: anything else (a full URL, a bare
	// name, a query or fragment) is not a path to forward to and would misroute
	// the request, so the control plane's mistake degrades to "no rewrite".
	if v := raw.Get("upstream_path"); v.Exists() {
		path := v.String()
		if strings.HasPrefix(path, "/") && !strings.ContainsAny(path, "?#") {
			config.UpstreamPath = path
		}
	}
	if config.MaxBodyBytes == 0 {
		config.MaxBodyBytes = defaultMaxBodyBytes
	}
	return nil
}

// UpstreamAuth is the platform-stored credential for one MCP server. It maps
// one-to-one onto the server's `auth` column.
type UpstreamAuth struct {
	Type     string // none | bearer | basic | headers
	Token    string
	Username string
	Password string
	// HasUsername distinguishes an absent basic username from an empty one,
	// the same distinction the server makes (`username is not None`).
	HasUsername bool
	Headers     map[string]string
}

// parseUpstreamAuth reads the auth block. An unknown type yields no
// credential at all rather than a guess: the caller's credential is stripped
// regardless, so the upstream answers 401 instead of receiving a secret it was
// never meant to see.
func parseUpstreamAuth(raw gjson.Result) UpstreamAuth {
	auth := UpstreamAuth{Type: strings.ToLower(raw.Get("type").String())}
	if auth.Type == "" {
		auth.Type = "none"
	}
	auth.Token = raw.Get("token").String()
	if u := raw.Get("username"); u.Exists() {
		auth.Username = u.String()
		auth.HasUsername = true
	}
	auth.Password = raw.Get("password").String()
	if h := raw.Get("headers"); h.IsObject() {
		headers := make(map[string]string, len(h.Map()))
		for k, v := range h.Map() {
			if k == "" {
				continue
			}
			headers[k] = v.String()
		}
		auth.Headers = headers
	}
	return auth
}

// ToolRule is one row of the server's tool table as rendered into the CR.
// `enabled` and `policy` are the control plane's verdict; `users` is the
// per-user grant list, already expanded from groups and orgs by the server.
type ToolRule struct {
	Name    string
	Enabled bool
	Policy  string
	Users   map[int64]struct{}
}

// parseToolRules reads the tool table. A duplicate name is rejected: two rows
// for one tool would make the policy depend on map iteration order.
func parseToolRules(raw gjson.Result) ([]ToolRule, error) {
	arr := raw.Array()
	tools := make([]ToolRule, 0, len(arr))
	seen := make(map[string]struct{}, len(arr))
	for i, entry := range arr {
		name := entry.Get("name").String()
		if name == "" {
			return nil, fmt.Errorf("tools[%d]: name must not be empty", i)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("tools[%d]: duplicate tool %q", i, name)
		}
		seen[name] = struct{}{}
		tool := ToolRule{
			Name:    name,
			Enabled: entry.Get("enabled").Bool(),
			Policy:  strings.ToLower(entry.Get("policy").String()),
		}
		if users := entry.Get("users"); users.IsArray() {
			tool.Users = make(map[int64]struct{}, len(users.Array()))
			for _, id := range users.Array() {
				if n, err := strconv.ParseInt(id.String(), 10, 64); err == nil && n > 0 {
					tool.Users[n] = struct{}{}
				}
			}
		}
		tools = append(tools, tool)
	}
	return tools, nil
}

func indexToolRules(tools []ToolRule) map[string]ToolRule {
	index := make(map[string]ToolRule, len(tools))
	for _, tool := range tools {
		index[tool.Name] = tool
	}
	return index
}

// headersToRemove is the list this rule strips from the request: its own when
// it declares one, including an explicit `[]`, and the default otherwise.
func (c PluginConfig) headersToRemove() []string {
	if c.HeadersToRemove != nil {
		return c.HeadersToRemove
	}
	return defaultHeadersToRemove
}

func onHttpRequestHeaders(ctx wrapper.HttpContext, config PluginConfig) types.Action {
	routeName := currentRouteName()
	if !matchesRoute(config.RouteMatchRegexes, routeName) {
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}

	// Pin the route before any header is rewritten. Envoy re-matches the route
	// whenever a filter changes headers and continues, and the public path plus
	// the router's asserted server header are what selected this Ingress: once
	// :path points at the upstream endpoint and the header below carries the
	// server id, neither matches it any more, and the re-match drops the request
	// onto the mirror ingress -- the control plane, answering for a path it does
	// not serve with a 401 or 404 of its own. The property is per plugin
	// instance, so ext-auth's own DisableReroute does not cover this filter.
	ctx.DisableReroute()

	// Drop any client-supplied metrics header before this plugin writes an
	// authoritative value. On a route this plugin owns, the value below is
	// always the one the gateway derived.
	for _, header := range []string{headerMCPServer, headerMCPTool, headerMCPDecision} {
		_ = proxywasm.RemoveHttpRequestHeader(header)
	}
	caller := callerFromConsumer(requestHeader(headerConsumer))
	ctx.SetContext(ctxKeyMcpCaller, caller)
	if serverID, ok := mcpServerIDFromRouteName(routeName); ok {
		_ = proxywasm.ReplaceHttpRequestHeader(headerMCPServer, strconv.FormatInt(serverID, 10))
	}

	hub := isMcpHubRoute(routeName)
	if hub {
		// The hub is the control plane and authenticates the caller itself, so
		// the caller's credential must survive; there is no platform upstream
		// credential for the hub. A session id has no meaning on this
		// stateless route and is dropped so a stray value cannot be used for
		// routing or auth.
		ctx.SetContext(ctxKeyMcpHub, true)
		_ = proxywasm.RemoveHttpRequestHeader(headerMCPSession)
		// POST is the only verb that reaches the method allowlist. OPTIONS is
		// left for the CORS filter, which runs earlier in AUTHZ when CORS is
		// enabled; without that exemption a preflight would never reach it.
		// Every other verb has no meaning on the stateless hub and is refused.
		if method := requestMethod(); method != "POST" && method != "OPTIONS" {
			// Nothing is forwarded, so the refusal carries no credential of
			// either kind.
			removeHeaders(config.headersToRemove())
			sendMethodNotAllowed(method)
			return types.ActionPause
		}
	} else {
		// Strip the caller's credential in the header phase, before any body
		// decision. wasm-go disables body reading for a compressed or binary
		// body, and the body callback is where injection and the tool verdict
		// live; without this, such a request would travel with the caller's
		// GPUStack key intact. A delegated server names `[]` here, so the
		// credential the server behind the route authenticates with stays.
		removeHeaders(config.headersToRemove())
		// The provider's own endpoint path, applied in the same phase so a
		// bodyless GET stream or session DELETE is rewritten too. The route is
		// the one the router's asserted header selected before this plugin ran
		// and is pinned above, so changing :path here only changes what the
		// upstream receives.
		rewriteUpstreamPath(config)
	}

	contentType, _ := proxywasm.GetHttpRequestHeader("content-type")
	if !ctx.HasRequestBody() {
		// No body to read: a GET event stream or a session DELETE. On a
		// provider route the credential is applied now and no tool verdict is
		// possible; on the hub there is no credential to apply.
		if !hub {
			applyUpstreamAuth(config)
		}
		ctx.DontReadRequestBody()
		return types.ActionContinue
	}
	if baseMediaType(contentType) != "application/json" || ctx.IsBinaryRequestBody() {
		// A body this plugin cannot read as JSON-RPC cannot be evaluated
		// against the tool policy. Deny it rather than forward a credential
		// past an unevaluated policy. The wrapper treats any non-empty
		// content-encoding as a binary body and never hands it to the plugin,
		// so this covers a compressed JSON body and a non-JSON content type
		// alike.
		_ = proxywasm.ReplaceHttpRequestHeader(headerMCPDecision, "denied")
		sendJSONRPCError(http.StatusUnsupportedMediaType, detailUnsupportedBody,
			-32600, "unsupported request body", nil)
		return types.ActionPause
	}

	// The body decides the tool verdict, so pause until it is buffered. No
	// other filter sees the request before the credential is in place, which is
	// what keeps a denied request from travelling with one.
	ctx.BufferRequestBody()
	ctx.SetRequestBodyBufferLimit(config.MaxBodyBytes)
	return types.HeaderStopIteration
}

func onHttpRequestBody(ctx wrapper.HttpContext, config PluginConfig, body []byte) types.Action {
	caller, _ := ctx.GetContext(ctxKeyMcpCaller).(mcpCaller)
	hub := ctx.GetBoolContext(ctxKeyMcpHub, false)

	// A duplicate object key is a parser differential: gjson reads the first
	// value, while the provider's JSON parser (Python, JavaScript, Go's
	// encoding/json) reads the last. Deciding the tool policy on the first and
	// letting the provider act on the second is a complete bypass, so the
	// body is refused before any policy evaluation. Legitimate MCP clients do
	// not send duplicate keys.
	if hasDuplicateKeys(body) {
		_ = proxywasm.ReplaceHttpRequestHeader(headerMCPDecision, "denied")
		sendJSONRPCError(http.StatusBadRequest, detailInvalidRequest,
			-32600, "duplicate object keys are not supported", body)
		return types.ActionPause
	}

	method, tool, isMessage, hasID := readRPCRequest(body)

	if isMessage && method == "" {
		// A JSON-RPC batch, or an object with no method. No single tool can
		// be attributed, so the request is denied rather than forwarded with
		// the upstream credential and no policy verdict. Batching is not
		// part of MCP's Streamable HTTP transport, but a provider may still
		// accept one; an unevaluated batch is exactly the bypass this
		// plugin exists to close.
		_ = proxywasm.ReplaceHttpRequestHeader(headerMCPDecision, "denied")
		sendJSONRPCError(http.StatusBadRequest, detailInvalidRequest,
			-32600, "batch requests are not supported", body)
		return types.ActionPause
	}

	// A lifecycle notification (a JSON-RPC message with no id) is not a
	// capability call. MCP's handshake sends notifications/initialized right
	// after initialize, and JSON-RPC forbids a response to a notification, so
	// refusing it would break clients on both route families. Other id-less
	// messages are still judged by the allowlist and the tool policy below:
	// an id-less tools/call is still a capability call and must not slip past
	// the tool policy.
	if isMessage && !hasID && strings.HasPrefix(method, "notifications/") {
		if !hub {
			applyUpstreamAuth(config)
		}
		return types.ActionContinue
	}

	if isMessage && !methodAllowed(method) {
		_ = proxywasm.ReplaceHttpRequestHeader(headerMCPDecision, "denied")
		proxywasm.LogInfof("%s: method %q denied (route policy)", pluginName, method)
		sendMethodDenied(body, method)
		return types.ActionPause
	}

	if isMessage && method == "tools/call" {
		_ = proxywasm.ReplaceHttpRequestHeader(headerMCPTool, tool)
		if hub {
			// The hub is the control plane and applies its own per-caller
			// gate (mcp_hub.py:98-155). The hub route's global config has no
			// tool table because the hub has no server row, so a gateway
			// check would deny every hub call, including the built-in
			// gpustack_helper___* tools. Forward the call and let the hub's
			// own response be the verdict. The gateway makes no tool decision
			// here, so the decision header is left unset.
			return types.ActionContinue
		}
		// A delegated server authorizes its own tools per caller, and the
		// server renders no tool table for it: a verdict here would deny every
		// call. The server's own response is the verdict, so the decision
		// header is left unset, as on the hub.
		if !config.DelegateAuthorization {
			if !config.toolAllowed(tool, caller) {
				_ = proxywasm.ReplaceHttpRequestHeader(headerMCPDecision, "denied")
				proxywasm.LogInfof("%s: tools/call %q denied (route policy)", pluginName, tool)
				sendToolDenied(body)
				return types.ActionPause
			}
			_ = proxywasm.ReplaceHttpRequestHeader(headerMCPDecision, "allowed")
		}
		applyUpstreamAuth(config)
		return types.ActionContinue
	}
	if isMessage && method == "tools/list" {
		// The hub answers discovery from the caller's governed catalog, so
		// filtering its response with the hub route's empty tool table would
		// empty it. A delegated server lists its own tools per caller and has
		// no table to filter by either. Governed provider routes are filtered
		// below.
		if !hub && !config.DelegateAuthorization {
			ctx.SetContext(ctxKeyToolsList, true)
			_ = proxywasm.RemoveHttpRequestHeader("accept-encoding")
		}
	}
	if !hub {
		applyUpstreamAuth(config)
	}
	return types.ActionContinue
}

// readRPCRequest reads the JSON-RPC method, params.name and whether the
// message carried an id. A body that is a JSON array is reported as a message
// with an empty method: JSON-RPC batches are not part of MCP's Streamable
// HTTP transport, and a batch could carry a tools/call the gateway cannot
// attribute, so the caller denies it rather than forwarding credentials for
// it. An object with no method is reported the same way and denied for the
// same reason. hasID is false for a notification, which is a message without
// an id member; `id: null` still counts as an id because the member exists.
func readRPCRequest(body []byte) (method, tool string, isMessage, hasID bool) {
	if !gjson.ValidBytes(body) {
		return "", "", false, false
	}
	parsed := gjson.ParseBytes(body)
	if parsed.IsArray() {
		return "", "", true, false
	}
	if !parsed.IsObject() {
		return "", "", false, false
	}
	return parsed.Get("method").String(), parsed.Get("params.name").String(),
		true, parsed.Get("id").Exists()
}

// hasDuplicateKeys reports whether a JSON document repeats an object key at
// any depth. It walks encoding/json's token stream and keeps one key set per
// open object, so a repeated key is caught even when the two values have
// different types, and even inside an array element. Invalid JSON returns
// false: the caller's existing fail-open path handles bodies it cannot parse.
//
// The token stream is what makes this reliable. Decoding into a map would
// already have applied Go's last-key-wins rule and lost the duplicate, which
// is the same ambiguity this function exists to refuse.
func hasDuplicateKeys(body []byte) bool {
	type frame struct {
		keys      map[string]struct{}
		expectKey bool
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	var stack []*frame
	for {
		token, err := decoder.Token()
		if err == io.EOF {
			return false
		}
		if err != nil {
			return false
		}
		switch token.(type) {
		case json.Delim:
			switch token {
			case json.Delim('{'):
				stack = append(stack, &frame{keys: make(map[string]struct{}), expectKey: true})
			case json.Delim('}'):
				if len(stack) == 0 {
					return false
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					stack[len(stack)-1].expectKey = true
				}
			case json.Delim('['):
				stack = append(stack, &frame{})
			case json.Delim(']'):
				if len(stack) == 0 {
					return false
				}
				stack = stack[:len(stack)-1]
				if len(stack) > 0 {
					stack[len(stack)-1].expectKey = true
				}
			}
		case string:
			if len(stack) == 0 {
				continue
			}
			top := stack[len(stack)-1]
			if top.keys != nil && top.expectKey {
				if _, dup := top.keys[token.(string)]; dup {
					return true
				}
				top.keys[token.(string)] = struct{}{}
				top.expectKey = false
			} else {
				top.expectKey = true
			}
		default:
			if len(stack) > 0 {
				stack[len(stack)-1].expectKey = true
			}
		}
	}
}

// applyUpstreamAuth strips the configured headers and adds the configured
// upstream one. Order matters: removals first, so a `headers` auth that names
// `authorization` replaces the caller's value rather than racing it, and an
// auth of `none` never forwards the caller's GPUStack key to an external
// server unless the rule explicitly kept it.
func applyUpstreamAuth(config PluginConfig) {
	removeHeaders(config.headersToRemove())
	switch config.Auth.Type {
	case "bearer":
		if config.Auth.Token != "" {
			_ = proxywasm.ReplaceHttpRequestHeader(headerAuthorization, "Bearer "+config.Auth.Token)
		}
	case "basic":
		if config.Auth.HasUsername {
			raw := config.Auth.Username + ":" + config.Auth.Password
			_ = proxywasm.ReplaceHttpRequestHeader(headerAuthorization,
				"Basic "+base64.StdEncoding.EncodeToString([]byte(raw)))
		}
	case "headers":
		for name, value := range config.Auth.Headers {
			_ = proxywasm.ReplaceHttpRequestHeader(name, value)
		}
	}
}

// removeHeaders removes exactly the named request headers. Called with the
// rule's list in the header phase on every route this plugin owns, so a
// request never travels with a stripped header even on a path whose body the
// plugin cannot read.
func removeHeaders(headers []string) {
	for _, header := range headers {
		_ = proxywasm.RemoveHttpRequestHeader(header)
	}
}

// rewriteUpstreamPath points :path at the server's own endpoint path, keeping
// the request's query string: MCP clients may put protocol parameters there,
// and the query is not part of the endpoint path. A rule without an upstream
// path leaves :path alone.
func rewriteUpstreamPath(config PluginConfig) {
	if config.UpstreamPath == "" {
		return
	}
	current, err := proxywasm.GetHttpRequestHeader(":path")
	if err != nil {
		// Without the live path the query cannot be carried over; the
		// endpoint path alone is still the right upstream path.
		current = ""
	}
	if err := proxywasm.ReplaceHttpRequestHeader(":path", upstreamRequestPath(config.UpstreamPath, current)); err != nil {
		proxywasm.LogWarnf("%s: failed to rewrite :path to %q: %v — path left as-is", pluginName, config.UpstreamPath, err)
	}
}

// upstreamRequestPath is the :path the upstream receives: the endpoint path
// with the request's query string re-attached. A value that already carries
// a query is passed through untouched rather than given a second one.
func upstreamRequestPath(upstreamPath, currentPath string) string {
	if strings.Contains(upstreamPath, "?") {
		return upstreamPath
	}
	if i := strings.Index(currentPath, "?"); i >= 0 {
		return upstreamPath + currentPath[i:]
	}
	return upstreamPath
}

// sendToolDenied answers a denied tools/call locally with a JSON-RPC error,
// so an MCP client sees a protocol error rather than a bare 403. The request
// id is echoed when the body carried one.
func sendToolDenied(body []byte) {
	sendJSONRPCError(http.StatusForbidden, detailToolDenied, -32001, "tool not allowed", body)
}

// sendMethodDenied answers a JSON-RPC method outside the allowlist locally.
// The message names the rejected method and the full allowed set, so a client
// integrator can correct the call without reading the gateway's logs.
func sendMethodDenied(body []byte, method string) {
	sendJSONRPCError(http.StatusForbidden, detailMethodDenied, -32601,
		fmt.Sprintf("method %q is not allowed; allowed methods: %s", method, strings.Join(allowedRPCMethods, ", ")),
		body)
}

// methodAllowed reports whether a JSON-RPC method is in the closed set.
func methodAllowed(method string) bool {
	for _, allowed := range allowedRPCMethods {
		if method == allowed {
			return true
		}
	}
	return false
}

// sendMethodNotAllowed answers a non-POST request on the hub route. The hub
// is stateless and offers no standalone GET stream or DELETE termination, so
// there is nothing for those verbs to do; the spec permits 405 here. The body
// and the Allow header both name POST as the only accepted verb.
func sendMethodNotAllowed(method string) {
	payload, err := json.Marshal(map[string]interface{}{
		"error":           "method not allowed",
		"allowed_methods": []string{"POST"},
		"received":        method,
	})
	if err != nil {
		payload = []byte(`{"error":"method not allowed","allowed_methods":["POST"]}`)
	}
	_ = proxywasm.SendHttpResponseWithDetail(
		http.StatusMethodNotAllowed,
		detailMethodNotAllowed,
		[][2]string{
			{"content-type", "application/json"},
			{"allow", "POST"},
		},
		payload,
		-1,
	)
}

// sendJSONRPCError is the one local-reply shape: a JSON-RPC error object with
// the request id when the body carried one, so a client can correlate the
// refusal with its call.
func sendJSONRPCError(status uint32, detail string, code int, message string, body []byte) {
	id := json.RawMessage("null")
	if len(body) > 0 && gjson.ValidBytes(body) {
		if v := gjson.GetBytes(body, "id"); v.Exists() {
			id = json.RawMessage(v.Raw)
		}
	}
	payload := map[string]interface{}{
		"jsonrpc": "2.0",
		"id":      id,
		"error": map[string]interface{}{
			"code":    code,
			"message": message,
		},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		encoded = []byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":null,"error":{"code":%d,"message":%q}}`, code, message))
	}
	_ = proxywasm.SendHttpResponseWithDetail(
		status,
		detail,
		[][2]string{{"content-type", "application/json"}},
		encoded,
		-1,
	)
}

func onHttpResponseHeaders(ctx wrapper.HttpContext, config PluginConfig) types.Action {
	if ctx.GetBoolContext(ctxKeyMcpHub, false) {
		// The hub is stateless: even if the control plane ever emitted a
		// session id, it must not reach the client and imply a session.
		_ = proxywasm.RemoveHttpResponseHeader(headerMCPSession)
	}
	if !ctx.GetBoolContext(ctxKeyToolsList, false) || !ctx.HasResponseBody() {
		ctx.DontReadResponseBody()
		return types.ActionContinue
	}
	if status, err := proxywasm.GetHttpResponseHeader(":status"); err != nil || !is2xx(status) {
		// Nothing to filter on an error response; its body is the upstream's
		// own explanation and the client should see it.
		ctx.DontReadResponseBody()
		return types.ActionContinue
	}
	ctx.BufferResponseBody()
	ctx.SetResponseBodyBufferLimit(maxToolsListBodyBytes)
	return types.HeaderStopIteration
}

func onHttpResponseBody(ctx wrapper.HttpContext, config PluginConfig, body []byte) types.Action {
	if !ctx.GetBoolContext(ctxKeyToolsList, false) {
		return types.ActionContinue
	}
	caller, _ := ctx.GetContext(ctxKeyMcpCaller).(mcpCaller)
	allowed := func(name string) bool { return config.toolAllowed(name, caller) }

	contentType, _ := proxywasm.GetHttpResponseHeader("content-type")
	var (
		out     []byte
		changed bool
	)
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		out, changed = filterToolsListSSE(body, allowed)
	} else {
		var err error
		out, changed, err = filterToolsListJSON(body, allowed)
		if err != nil {
			proxywasm.LogWarnf("%s: tools/list response could not be filtered: %v; forwarding unchanged", pluginName, err)
			return types.ActionContinue
		}
	}
	if !changed {
		return types.ActionContinue
	}
	// The body length changed; Envoy re-chunks from the new body.
	_ = proxywasm.RemoveHttpResponseHeader("content-length")
	if err := proxywasm.ReplaceHttpResponseBody(out); err != nil {
		proxywasm.LogWarnf("%s: failed to replace the filtered tools/list body: %v", pluginName, err)
		return types.ActionContinue
	}
	return types.ActionContinue
}

func currentRouteName() string {
	name, err := proxywasm.GetProperty([]string{"route_name"})
	if err != nil {
		return ""
	}
	return string(name)
}

// matchesRoute reports whether this route is one the plugin owns. An empty
// list matches nothing on purpose.
func matchesRoute(patterns []*regexp.Regexp, routeName string) bool {
	if routeName == "" {
		return false
	}
	for _, pattern := range patterns {
		if pattern.MatchString(routeName) {
			return true
		}
	}
	return false
}

func requestHeader(name string) string {
	value, err := proxywasm.GetHttpRequestHeader(name)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(value)
}

// requestMethod returns the request's HTTP method, upper-cased. An absent
// method header is not POST, which is the fail-closed direction for the hub's
// verb gate.
func requestMethod() string {
	return strings.ToUpper(requestHeader(":method"))
}

// routeLeaf strips the namespace prefix Higress puts on a route name when the
// ingress lives outside the gateway's own namespace.
func routeLeaf(routeName string) string {
	if i := strings.LastIndex(routeName, "/"); i >= 0 {
		return routeName[i+1:]
	}
	return routeName
}

func baseMediaType(contentType string) string {
	if i := strings.Index(contentType, ";"); i >= 0 {
		contentType = contentType[:i]
	}
	return strings.ToLower(strings.TrimSpace(contentType))
}

func is2xx(status string) bool {
	code, err := strconv.Atoi(status)
	return err == nil && code >= 200 && code < 300
}

// mcpServerIDFromRouteName recovers the server id from the ingress name the
// control plane renders (`mcp-server-<id>`, optionally under a namespace).
func mcpServerIDFromRouteName(routeName string) (int64, bool) {
	name := routeLeaf(routeName)
	id, ok := strings.CutPrefix(name, mcpServerIngressPrefix)
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// isMcpHubRoute reports whether the route is the aggregate MCP hub. The
// control plane names its ingress `mcp-server-hub-mcp`, inside the
// `mcp-server-` prefix the route gate already covers; the hub has no server
// row and therefore no per-ingress rule, so it runs on the global config.
func isMcpHubRoute(routeName string) bool {
	return strings.HasPrefix(routeLeaf(routeName), mcpHubIngressPrefix)
}
