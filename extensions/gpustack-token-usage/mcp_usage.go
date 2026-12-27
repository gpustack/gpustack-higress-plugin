package main

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

// reportMcpUsage builds and parks one MCP tool-call report. It is the MCP
// counterpart of reportMetrics: same endpoint, same batch queue, same
// best-effort delivery, but none of the token fields.
//
// Local replies are skipped by the upstream.address guard below, as on the
// model path: a request that never reached an upstream has no provider answer
// to account for. A tool denied by gpustack-mcp-provider (115) does run this
// filter's response phase, but it has no upstream connection, so the same
// guard suppresses its row.
func reportMcpUsage(ctx wrapper.HttpContext, config PluginConfig) {
	if config.ReportClient == nil || ctx.GetBoolContext(MetricsReportedKey, false) {
		return
	}
	if addr, err := proxywasm.GetProperty([]string{"upstream", "address"}); err != nil || len(addr) == 0 {
		proxywasm.LogDebugf("reportMcpUsage: skipping local-reply (no upstream connection)")
		return
	}
	ctx.SetContext(MetricsReportedKey, true)

	headers, _ := ctx.GetContext(RequestHeadersKey).([][2]string)
	base := buildBaseMetrics(ctx, config, headers)
	path := ctx.GetStringContext(RequestPathKey, "")
	slug := mcpServerSlugFromPath(path)
	tool := ctx.GetStringContext(McpToolKey, "")
	serverID, _ := ctx.GetContext(McpServerIDKey).(int64)

	// model carries the MCP server snapshot: the slug when the path named
	// one, else the server id. The server can resolve the display name from
	// mcp_server_id at ingest.
	model := slug
	if model == "" && serverID > 0 {
		model = "mcp-server-" + strconv.FormatInt(serverID, 10)
	}

	inputBytes := int64Context(ctx, McpInputBytesKey)
	outputBytes := int64Context(ctx, McpOutputBytesKey)
	rpcError := ctx.GetBoolContext(McpErrorKey, false)
	status, hasStatus := ctx.GetContext(ResponseStatusCodeKey).(int)

	metrics := ModelUsageMetrics{
		Model:               model,
		RequestCount:        1,
		Completed:           ctx.GetBoolContext(ResponseCompletedKey, false),
		StartedAt:           int64Context(ctx, McpStartedAtKey),
		CompletedAt:         time.Now().UnixMilli(),
		StatusCode:          mcpOutcomeStatus(status, hasStatus, rpcError),
		RequestID:           optionalString(ctx.GetStringContext(RequestIDKey, "")),
		RequestPath:         optionalString(path),
		RequestMethod:       optionalString(ctx.GetStringContext(RequestMethodKey, "")),
		UserID:              base.UserID,
		AccessKey:           base.AccessKey,
		ApiKeyID:            base.ApiKeyID,
		ApiKeyName:          base.ApiKeyName,
		ApiKeyIsCustom:      base.ApiKeyIsCustom,
		ConsumerPrincipalID: base.ConsumerPrincipalID,
		OrganizationID:      base.OrganizationID,
		Attributes:          base.Attributes,
		CallType:            "mcp_tool",
		ToolName:            mcpToolName(slug, tool),
		McpSessionID:        ctx.GetStringContext(McpSessionIDKey, ""),
		InputBytes:          &inputBytes,
		OutputBytes:         &outputBytes,
		McpError:            rpcError,
	}
	if serverID > 0 {
		id := serverID
		metrics.McpServerID = &id
	}

	body, err := json.Marshal(metrics)
	if err != nil {
		proxywasm.LogErrorf("reportMcpUsage: failed to marshal metrics: %v", err)
		return
	}

	route := ""
	if routeName, err := proxywasm.GetProperty([]string{"route_name"}); err == nil {
		route = string(routeName)
	}
	if route == "" {
		route = "mcp"
	}
	endpointPath := config.Endpoint.Path
	if endpointPath == "" {
		endpointPath = "/"
	}
	enqueueReport(config, endpointPath, buildReportHeaders(config.HeaderAdd), body, route)
}

// int64Context reads an int64 the plugin stored, zero when absent.
func int64Context(ctx wrapper.HttpContext, key string) int64 {
	v, _ := ctx.GetContext(key).(int64)
	return v
}

// mcpOutcomeStatus is the two-valued outcome stored on the audit row. A
// JSON-RPC error on an HTTP 200 is a failed call, so it maps to 500 even
// though the transport succeeded; without it the server's existing
// two-valued column would file the call as a success.
func mcpOutcomeStatus(status int, hasStatus, rpcError bool) *int {
	if rpcError {
		code := 500
		return &code
	}
	if !hasStatus {
		return nil
	}
	if status >= 200 && status < 300 {
		code := 200
		return &code
	}
	code := 500
	return &code
}

// mcpToolName namespaces a bare tool name with the provider slug from the
// path. A name that already carries a namespace (a client that called the
// provider with one) is left alone: the hub's spelling is already the
// canonical one.
func mcpToolName(slug, tool string) string {
	if tool == "" {
		return ""
	}
	if slug == "" || strings.Contains(tool, "___") {
		return tool
	}
	return slug + "___" + tool
}

// mcpServerSlugFromPath reads the slug out of `/mcp/{owner}/{slug}`. The
// default org is fixed, and an enterprise deployment uses the same shape;
// either way the second segment is the slug.
func mcpServerSlugFromPath(path string) string {
	rest, ok := strings.CutPrefix(path, "/mcp/")
	if !ok {
		return ""
	}
	owner, remainder, found := strings.Cut(rest, "/")
	slug, _, _ := strings.Cut(remainder, "/")
	if !found || owner == "" || slug == "" {
		return ""
	}
	return slug
}

// mcpServerIDFromRouteName recovers the server id from the ingress name the
// control plane renders (`mcp-server-<id>`, optionally under a namespace).
func mcpServerIDFromRouteName(routeName string) (int64, bool) {
	name := routeName
	if i := strings.LastIndex(name, "/"); i >= 0 {
		name = name[i+1:]
	}
	id, ok := strings.CutPrefix(name, "mcp-server-")
	if !ok {
		return 0, false
	}
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// mcpResponseHasError reports whether a JSON-RPC response carries an error
// object. Both transports are read: a Streamable HTTP server may answer with
// one JSON body or with an event stream whose data payloads are messages.
func mcpResponseHasError(body []byte, contentType string) bool {
	if len(body) == 0 {
		return false
	}
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return sseHasRPCError(body)
	}
	return jsonHasRPCError(body)
}

// jsonHasRPCError checks one JSON document, or every message of a batch.
func jsonHasRPCError(body []byte) bool {
	if !gjson.ValidBytes(body) {
		return false
	}
	root := gjson.ParseBytes(body)
	if root.IsArray() {
		for _, message := range root.Array() {
			if rpcErrorIn(message) {
				return true
			}
		}
		return false
	}
	return rpcErrorIn(root)
}

func rpcErrorIn(message gjson.Result) bool {
	err := message.Get("error")
	if err.Exists() && err.Type != gjson.Null {
		return true
	}
	// A tool reports its own failure inside result.isError rather than as a
	// JSON-RPC error; the call still failed.
	return message.Get("result.isError").Bool()
}

// sseHasRPCError checks every event's data payload. Lines are joined with
// newlines, as the SSE spec prescribes for a multi-line data field.
func sseHasRPCError(body []byte) bool {
	normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	var data []string
	check := func() bool {
		if len(data) == 0 {
			return false
		}
		payload := []byte(strings.Join(data, "\n"))
		data = nil
		return jsonHasRPCError(payload)
	}
	for _, line := range strings.Split(string(normalized), "\n") {
		if line == "" {
			if check() {
				return true
			}
			continue
		}
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(payload, " "))
		}
	}
	return check()
}
