# gpustack-token-usage Plugin

## Overview

`gpustack-token-usage` is a Higress Proxy-Wasm plugin that:

1. Injects token usage timing statistics (`time_to_first_token_ms`, `time_per_output_token_ms`, `tokens_per_second`) into AI API responses
2. Reports usage metrics to a configurable HTTP endpoint for routes matching the GPUStack naming convention (`model-<id>-<instance-id>` or `provider-<id>`)
3. Injects the real client IP and a forwarding trust token into requests destined for GPUStack-trusted clusters; plugin-generated metrics reports use separate `report_header_add` credentials, which the backend validates independently

It supports both streaming (SSE) and non-streaming responses, OpenAI-compatible and Anthropic-compatible APIs, and multipart/form-data requests (e.g. image edits, video generation, TTS, and STT).

## Configuration

```yaml
# Optional: path suffixes that trigger metrics tracking and response body reading
# Defaults: /chat/completions, /completions, /responses, /messages
enableOnPathSuffix:
  - "/chat/completions"
  - "/messages"

# Optional: path suffixes that also inject stream_options.include_usage (OpenAI-compatible APIs only)
# Defaults: /chat/completions, /completions
# Note: /messages (Anthropic) and /responses (OpenAI Responses API) are excluded by default as they include usage natively
enableUsageOnPathSuffix:
  - "/chat/completions"
  - "/completions"

# Optional: path suffixes of image generation endpoints whose reports carry
# media_count / media_pixels (see "Image metering"). Added to the defaults.
# An image path is metered by its images even if enableOnPathSuffix also lists
# it: the text path (stream_options injection, usage parsing) is skipped for it.
# Defaults: /images/generations, /images/edits
imageOnPathSuffix:
  - "/images/generations"
  - "/images/edits"

# Optional: path suffixes of video generation endpoints whose reports carry
# media_count / output_duration_ms / media_width / media_height (plus async job
# creation and supplementary completion events). Added to the defaults; skips
# stream_options and token estimation. Defaults: /videos/sync, /videos
videoOnPathSuffix:
  - "/videos/sync"
  - "/videos"

# Optional: path suffixes of audio endpoints whose reports carry
# input_characters (TTS) or input_duration_ms (STT). Added to the defaults;
# skips stream_options and token estimation.
# Defaults: /audio/speech, /audio/transcriptions, /audio/translations
audioOnPathSuffix:
  - "/audio/speech"
  - "/audio/transcriptions"
  - "/audio/translations"

# Optional: metrics reporting endpoint
endpoint:
  service_name: gpustack-server.gpustack.svc.cluster.local  # K8s FQDN
  service_port: 80
  path: /v2/usage/gateway-metrics
  timeout_ms: 5000  # Optional, default 5000ms

# Optional: header that receives the real client IP. Injected into upstream
# requests only when cluster_name matches a trust regexp (see below).
realIPHeader: x-gpustack-real-ip

# Optional: static headers injected into forwarded requests to trusted clusters.
header_add:
  X-GPUStack-Auth-Token: "forwarding-token"

# Optional: headers attached ONLY to plugin-generated metrics-report POSTs.
# Required when the report endpoint requires authentication.
report_header_add:
  X-GPUStack-Auth-Token: "dedicated-reporting-token"

# Optional: static headers for requests to the entry of a deployment without
# running instances (`model-<id>-0`), and for nothing else. `header_add` is not
# on these requests.
entry_header_add:
  x-gpustack-entry-token: "entry-secret"

# Optional: extra regular expressions matched against the cluster_name FQDN.
# Added to the built-in defaults; does not replace them.
additionalClusterNameRegexps:
  - "^my-internal-svc(\\.|$)"

# Optional: request header carrying the caller's organization id. When the
# inbound request has this header, the value is forwarded as
# `organization_id` on the metrics-report payload. The header is treated as
# optional — if absent, `organization_id` is omitted from the payload.
# Default: X-Organization-Id
organizationIDHeader: X-Organization-Id

# Optional: additional usage-attribution dimensions (gpustack#6738). Each
# entry maps an inbound request header to an attribute name on the
# metrics-report payload (`attributes` object). `attribute` is optional:
# absent, the value is reported under the header's own lower-cased name
# (`user-agent` → `attributes["user-agent"]`), which is the common case.
# Headers are matched case-insensitively; an absent header simply contributes
# no attribute — metering fails open and never blocks traffic.
attributionHeaders:
  - header: user-agent
  - header: x-app-id
    attribute: app_id
  - header: x-end-user
    attribute: end_user
  - header: x-gpustack-tier      # injected by gpustack-ext-auth (AUTHN/360);
    attribute: tier              # client copies are stripped at 810

# Optional: response header carrying the reported `request_id` back to the
# caller, so there is something to quote when asking about a request. Envoy
# does not return `x-request-id` downstream on its own (the HCM's
# always_set_request_id_in_response defaults to false), and this plugin can
# add the header without an EnvoyFilter.
# Set to "" to switch the echo off; the id is still reported either way.
# Default: X-GPUStack-Request-Id
requestIDResponseHeader: X-GPUStack-Request-Id

# Optional: byte cap for the non-streaming sniff path. It bounds both the
# accumulated response buffer and the gzip-decoded size, protecting the WASM VM
# against an enormous response (OOM) and a zip bomb (a tiny gzip payload that
# inflates without limit). A response exceeding the cap is simply not tracked
# for usage — traffic is never blocked. Default: 10485760 (10 MiB).
maxResponseBodyBytes: 10485760

# Optional: MCP tool-call usage (see "MCP tool usage"). On by default with
# the /mcp prefix, so an MCP deployment reports without an extra CR key.
mcp:
  enabled: true
  pathPrefixes:
    - "/mcp"
  # Bounds the response buffered to detect a JSON-RPC error. Only the error
  # flag is read from it; a larger response still reports its byte counts.
  maxResponseBodyBytes: 1048576

# Optional: the proxy's own token estimate, reported as estimated_input_token
# / estimated_output_token. A real BPE count over OpenAI's o200k_base
# vocabulary of the request text (messages / system / tools / input / prompt /
# query+documents) and of the generated text, times `ratio`. Enabled by
# default: the body is already buffered for the model name, the count runs at
# report time (off the latency path), and the vocabulary is static tables in
# the module (~3 MB of data segment, nothing on the heap, nothing to load --
# shared with the router's estimator, see gpustack-generic-proxy-router/
# tokenizer/flatbpe). Set encoding to null to drop the fields entirely.
tokenEstimation:
  encoding: o200k_base   # the only vocabulary compiled in; any other name disables estimation (warning), never a load error;
                         # null = estimation off (there is no separate enabled flag)
  ratio: 1.0             # ceil(raw count x ratio): calibrate against upstream input_token on
                         # completed=true traffic (e.g. 0.8 if the model tokenizes 20% cheaper)
```

Recommended priority: `400`  
Recommended phase: `UNSPECIFIED_PHASE`

The plugin runs at `priority: 400` so it lands after `model-mapper` (cluster_name is finalised) and before `ext-auth` (the auth service sees the trust headers). It does not publish the `ai_log` filter state, so its priority is independent of `gpustack-rate-limit`'s token accounting.

## Trust header injection

For traffic destined to **GPUStack-trusted upstreams**, the plugin injects `realIPHeader` and every entry of `header_add` into the request. Both are written with **Replace** semantics so a client-supplied value cannot co-exist with the gateway-injected one.

`report_header_add` is used only for reports generated by this plugin. Reports
never inherit `header_add` or incoming request headers. GPUStack derives a
separate reporting token from its server secret and accepts only that token at
`/v2/usage/gateway-metrics`; the ordinary forwarding token, including the token
used by ext-auth, does not grant reporting authority. Never put the reporting
token in `header_add` or ext-auth's `headers_to_add`.

### Upgrading report authentication

Upgrade the backend, token-usage Wasm module and generated WasmPlugin configuration
together. Token-usage 1.7.0 is the first release that separates forwarding and
report credentials; the default module URL carries the plugin version, so a URL
still naming an older release keeps loading the old protocol.
Existing custom configurations must supply report credentials through
`report_header_add`; `header_add` no longer authenticates reports. There is no
fallback to the forwarding token. Mixed versions may fail reports with 401 and
lose usage records once the retry limit is reached.
If missing usage is unacceptable, pause inference while switching versions.

Verify that gateway instances have loaded the new module, not just the new
configuration; a cached older module ignores `report_header_add`. Custom module
URLs must identify the new artifact so the gateway does not reuse stale bytes.
After upgrading, check that ordinary-token requests to the report endpoint return
401 and that a real inference request produces a usage record. An older backend
remains vulnerable while it is still serving traffic.

Rollback requires restoring the backend, module and configuration together and
does not require a data migration; it also restores the security exposure.

### Filter ordering requirement

Trust-header injection runs in the request-headers phase and reads the Envoy `cluster_name` property to decide whether the upstream is trusted. `cluster_name` is populated only after the route has been resolved, so this plugin **must** run after the filter that resolves the route — in Higress that is `model-router` / `model-mapper`. The recommended priority of `400` puts this plugin downstream of `model-mapper` (priority `900`) and satisfies the requirement.

If the property is empty when this plugin runs (no upstream resolved yet, or an unrecognised flow), trust headers are not injected — the plugin fail-closes so the gateway-issued token cannot leak through a misordered filter chain.

### Trusted cluster matching

The plugin reads the `cluster_name` property (Envoy form `outbound|<port>|<subset>|<fqdn>`), extracts the FQDN, and matches it against:

| Pattern                       | Matches                                                              |
| ----------------------------- | -------------------------------------------------------------------- |
| `^gpustack(-\|\.\|$)`         | `gpustack`, `gpustack-server`, `gpustack-*.<ns>.svc.cluster.local`…  |
| `^model-\d+-\d+(\.\|$)`       | GPUStack model instances (`model-<id>-<instance>[.suffix]`)          |
| `^provider-\d+(\.\|$)`        | GPUStack providers (`provider-<id>[.suffix]`)                        |

Headers are injected **only** when the FQDN matches one of these patterns or one of the `additionalClusterNameRegexps`. Every other upstream gets none of them — the trust token never leaks to third-party LLM providers reached via the proxy.

### The entry of a deployment

A deployment without running instances has an entry (`model-<id>-0.static` or `.dns`) where requests wait for an instance to start. Whoever gets in there is not asked for an API key again, so the entry has a secret of its own: requests to it get the headers of `entry_header_add` instead of those of `header_add`, and no other request gets them.

The names in `header_add` and `entry_header_add` belong to the gateway. The plugin writes these headers anew on every pass: it removes the names from the request first, whatever the upstream is, and then adds those meant for that upstream. This also holds when `ai-proxy` falls back through an internal redirect, which starts with the headers of the pass before it. Do not use a name there that clients send for their own purposes, such as `authorization`.

### Threat model

Within a Kubernetes cluster the gpustack-server HTTP port is typically reachable from any pod in the cluster. A malicious in-cluster workload could therefore bypass Higress and send forged `x-gpustack-real-ip` headers directly to gpustack-server. By pairing the IP header with a pre-shared token (`header_add: x-gpustack-internal-token: <secret>`) and validating the token on the server side, gpustack-server can distinguish requests that actually came through Higress from forged direct hits.

The pre-shared token is a long-lived static secret — anyone with read access to *both* the WasmPlugin config *and* the server-side validator config can forge requests. The token still raises the bar relative to plain network reachability and is sufficient when access to request-level traces / logs is kept narrower than access to configuration.

### Secret rotation

For a custom validator that supports live rotation, static-token rotation can use
a brief overlap window:

1. Update gpustack-server's validator to accept `<old-secret>` **and** `<new-secret>`.
2. Update this plugin's `header_add` to emit `<new-secret>`.
3. After all in-flight requests have drained (usually seconds), remove `<old-secret>` from the validator.

Both ends must be able to be reconfigured without restart for this to be non-disruptive.
This procedure is not a fallback for the reporting-authentication upgrade above:
the report endpoint must never accept the ordinary forwarding token. GPUStack's
derived tokens rotate with `jwt_secret_key`, which also invalidates user sessions.

## Token Usage Injection

For **streaming** requests whose path matches `enableOnPathSuffix`, the plugin injects additional timing fields into the `usage` object of the SSE response:

| Field | Description |
| --- | --- |
| `time_to_first_token_ms` | Milliseconds from request start to first response token |
| `time_per_output_token_ms` | Average milliseconds per output token |
| `tokens_per_second` | Output token throughput (excludes time-to-first-token) |

**Streaming example** — original usage chunk:

```text
data: {"usage": {"prompt_tokens": 50, "completion_tokens": 100, "total_tokens": 150}}
```

After processing:

```text
data: {"usage": {"prompt_tokens": 50, "completion_tokens": 100, "total_tokens": 150,
       "time_to_first_token_ms": 123, "time_per_output_token_ms": 45.46, "tokens_per_second": 6.67}}
```

**Non-streaming responses are not modified.** Endpoints such as `/v1/embeddings` and `stream: false` completions are *sniffed* for usage — the proxy reads token counts for the metrics report but forwards the response body byte-for-byte to the client. The timing fields above are streaming-specific (TTFT / TPOT have no meaning when the whole response arrives at once) and are therefore not injected on this path.

### Response body handling: streaming vs non-streaming

The two paths differ in how they treat the response body and `Accept-Encoding`:

| | Streaming (SSE) | Non-streaming (single JSON) |
| --- | --- | --- |
| Body rewritten? | Yes (usage extras injected / usage-only chunk stripped) | No — forwarded verbatim |
| `Accept-Encoding` | **Stripped** from the upstream request, so the SSE body arrives as plaintext the plugin can edit | **Left intact** — upstream may `gzip` and the client keeps compression |
| Usage parsing | Incremental, per SSE chunk | Chunks are buffered, then decoded (per the upstream `Content-Encoding`) and parsed **once** at end-of-stream |

Why the split matters: a non-streaming JSON body carries `usage` at the very **tail**, after a potentially huge payload (e.g. embedding vectors), so Envoy delivers it across several chunks and it is frequently `gzip`-compressed. Parsing per-chunk on the raw (compressed, fragmented) bytes would never find `usage`. The plugin therefore accumulates the full body and decodes it locally. Only `identity` and `gzip` content-encodings are supported; any other encoding (e.g. `br`) is logged and the request is reported without token counts (fail-open, traffic is never blocked).

Both the accumulated buffer and the gzip-decoded output are bounded by `maxResponseBodyBytes` (default 10 MiB). This protects the WASM VM from an OOM on an enormous response and from a zip bomb (a tiny compressed payload that inflates without limit). A body that exceeds the cap is dropped from usage tracking — it is never buffered further and the request is reported without token counts, but traffic still flows untouched.

## Image metering

Reports for an image endpoint (`imageOnPathSuffix`: `/images/generations`, `/images/edits`) carry `media_count` and `media_pixels`, the billable units of image generation, which has no token usage. The semantics are those of the GPUStack server's own inference proxy, so a request is metered the same whichever way it reaches the model (gpustack/gpustack#6663). One deliberate difference: a 2xx JSON body with a top-level `error` and no `data` meters `0` here, while the server's non-streaming path ignores `error` and meters `n`.

| Response | `media_count` |
| --- | --- |
| 2xx JSON body | `len(data)`: the images the upstream returned, which can be fewer than `n` |
| 2xx JSON body with `data: null` or no `data` array | the requested `n`, as on the server (`if data is not None`) |
| 2xx JSON body that is not one complete JSON object (cut short, trailing bytes, not an object) | `0`: the server's `json.loads` fails and it meters nothing |
| 2xx SSE stream | the distinct `data[].index` values that reached a non-empty `finish_reason`, plus final frames that carry none: every `data[]` object of a vLLM-Omni `"type": "image"` frame, and one per OpenAI `image_generation.completed` / `image_edit.completed` event |
| 2xx body with a truthy top-level `error` (the server's `payload.get("error")`; `null`, `false`, `""`, `0`, `{}` and `[]` are not failures) | the images it finished; `0` if none |
| 2xx stream that finished no image without an error (e.g. progress or usage only), ended by `[DONE]` or a usage event | the requested `n` |
| 2xx stream that ended without `[DONE]` or a usage event | the images it finished; `0` if none |
| 2xx body the upstream compressed although asked not to | the requested `n`: the body is not decoded (see below) |
| 2xx header-only response | `0` |
| non-2xx, upstream reset, client disconnect before end-of-stream | `0` |

`media_pixels` is `media_count × width × height`. The dimensions come from the request's `size`, with an explicit positive `width` / `height` overriding that side (SGLang diffusion renders them over `size`); it is `0` when no concrete width and height are known (`auto`, absent, or one side only), and `media_count` stays authoritative then. Both saturate at the server's BIGINT range. `n`, `size`, `width` and `height` are read from the JSON body, or from the text fields of an `images/edits` multipart form (a repeated field keeps its last value, as the server's `FormData.get()` does; `model` keeps its first); a missing or invalid `n` is the OpenAI default of `1`.

**Memory.** An image body is large: a `b64_json` response or an `images/edits` upload with an image and mask runs to tens of MB, and Proxy-Wasm buffers per worker VM per in-flight request. Nothing on this path holds one:

- *Request.* For JSON, the image parameters come from the body the plugin already buffers for `model` (no extra copy). An `images/edits` upload is not buffered at all: see the multipart note under Implementation Notes.
- *Response.* The body is **not buffered**. Each chunk is forwarded untouched and observed by a constant-memory JSON/SSE scanner that keeps container depth, the current key, and only the short scalars `data[].index` / `data[].finish_reason`, the top-level `type` and `error`, at most 32 bytes each; string contents such as base64 are skipped with `bytes.IndexByte` once past 32 bytes, never stored (a 20 MiB body scans in under 1 ms natively, see `BenchmarkScan20MiB*`). The only allocation that grows is the set of finished indexes, bounded at 4096 entries. A non-2xx body is not read at all.
- *Compression.* An image request has `Accept-Encoding` stripped upstream, streamed or not, as streamed text requests do: the wrapper hands a plugin no compressed body, and only the body says how many images came back (fewer than `n` is a valid answer) or that a stream failed part way. The client loses response compression on these endpoints, which costs little on base64 of already-compressed PNG/JPEG data. An upstream that compresses anyway is metered at the requested `n`.

## Video metering

Reports for video endpoints (`videoOnPathSuffix`: `/videos/sync`, `/videos`) carry generic physical-unit quantities (`media_count`, `output_duration_ms`, and raw `media_width` / `media_height`) without injecting `stream_options` or estimating prompt tokens:

- **Synchronous (`POST /videos/sync`)**: parses requested count, per-clip duration, and raw `width`/`height` from JSON or streaming `multipart/form-data`; binary video responses pass through with zero buffering while observing `endOfStream` so mid-stream client disconnects do not meter.
- **Asynchronous (`POST /videos`, `GET /videos/{id}`, `GET /videos/{id}/content`)**:
  - `POST /videos` buffers small JSON job-creation responses (up to `64 KiB`, rejecting truncated bodies with a warning log) to emit `video_job_event: "created"` (`video_job_id`, `video_origin_job_id`, `model_instance_id`, and requested quantities) so the GPUStack server records the pending job under its original creator.
  - `GET /videos/{id}` (stripped of `Accept-Encoding`, bounded to `64 KiB` uncompressed JSON) emits a supplementary `video_job_event: "completed"` **only** when the response explicitly reports `status: "completed"` or `"succeeded"` (oversized, non-JSON, compressed, or non-completed responses are silently skipped).
  - `GET /videos/{id}/content` (excluding preview/thumbnail/spritesheet queries, `204`, and `206` range probes) observes full `2xx` delivery with zero buffering (`endOfStream`) to emit a `video_job_event: "delivered"` marker so `VideoUsageReconciler` can still poll upstream for actual output quantities and fall back to requested parameters only when the job is gone or unpollable. Mid-stream client disconnects emit nothing.
  - `DELETE /videos/{id}` passes through untouched with zero plugin reports. All non-success terminal states (`failed` / `cancelled` / `expired`) and unpolled/abandoned jobs remain owned authoritatively by the server's `VideoUsageReconciler`; conditional ledger updates guarantee at-most-once metering.
- **Multi-output & unknown duration**: `output_duration_ms` records total generated duration (`media_count × per_clip_duration_ms`). Missing duration or dimensions are omitted (`NULL` on the server) rather than guessing defaults or reporting `0`.

## Audio metering

Reports for audio endpoints (`audioOnPathSuffix`: `/audio/speech`, `/audio/transcriptions`, `/audio/translations`) carry generic physical audio units without injecting `stream_options` or estimating prompt tokens:

- **TTS (`/audio/speech`)**: counts Unicode characters (`utf8.RuneCountInString`) of the `input` field (both JSON and `multipart/form-data`, omitting `input_characters` with a warning if a multipart `input` exceeds the `64 KiB` scan limit instead of under-reporting a truncated prefix) into `input_characters`; binary audio responses pass through with zero buffering while observing `endOfStream` so mid-stream client disconnects do not meter.
- **STT (`/audio/transcriptions`, `/audio/translations`)**: multipart audio uploads stream through unbuffered (never retaining audio files in Wasm memory). 2xx responses are inspected through a bounded **Head 16 KiB + Tail 16 KiB** streaming window (at most `32 KiB` in Wasm memory) without blocking delivery: JSON responses (including long `verbose_json` payloads) extract `input_duration_ms` by precedence `usage.seconds` → top-level `duration` → `max(segments[].end)`; SRT/WebVTT responses approximate duration from the last timestamp. When duration cannot be measured (e.g. plain `text`), `input_duration_ms` is omitted (`NULL` on the server).

## MCP tool usage

An MCP `tools/call` is metered per call, not per token. The plugin reads the
JSON-RPC body for `method` and `params.name`, then reports one
`call_type=mcp_tool` row with the server, the tool, the outcome, the request
and response byte counts and the session id. Discovery methods
(`server/discover`, `initialize`, `tools/list`, `ping`) are not calls and
produce no row.

| Field | Meaning |
| --- | --- |
| `call_type` | `mcp_tool`. Absent on a model report; the server defaults it to `model`. |
| `mcp_server_id` | The server id recovered from Envoy's `route_name` (`mcp-server-<id>`). |
| `tool_name` | The namespaced `provider___tool` name, built from the path's slug and `params.name`, so a hub call and a direct provider call land on one row shape. |
| `mcp_session_id` | `Mcp-Session-Id`, read from the request and overridden by the response header when the upstream issues one. |
| `input_bytes` / `output_bytes` | Request body size as forwarded and the sum of every response chunk. The hub router has already stripped the provider namespace from the request body, so input is the rewritten size. |
| `status_code` | The resolved outcome, `200` or `500`, matching the server's two-valued column. A JSON-RPC `error` or a `result.isError: true` on an HTTP 200 is a failed call and maps to `500`; without that, the call would file as a success. |
| `mcp_error` | `true` when the response body carried a JSON-RPC `error` or a tool result with `isError: true`. Explicit, so a reader can tell a transport failure from a tool failure. |
| `model` | The MCP server slug, or `mcp-server-<id>` when the path named no slug: a snapshot the server can resolve to the display name from `mcp_server_id`. |
| `user_id` / `access_key` / `api_key_id` | The caller identity, from the same headers and by the same rules as on a model report (see [Consumer Identity](#consumer-identity)). |

`user_id`, `access_key`, `organization_id`, `attributes`, `request_id`,
`request_path` and `request_method` are reported exactly as on a model row.
The token fields are present but zero: an MCP call has no token usage.

Reporting is best-effort and shares the model path's bounded batch queue:
reports are grouped into batches, retried a bounded number of times, and
never block the response. A report that cannot be delivered is dropped, not
retried forever. A response larger than `mcp.maxResponseBodyBytes` is still
counted in `output_bytes`; only its `mcp_error` flag is left unknown. Only
the method, the tool name and the error flag are read from the body — tool
arguments and results are never stored or reported.

## Metrics Reporting

When `endpoint` is configured, the plugin POSTs a JSON payload to the endpoint at the end of every response whose cluster name matches the GPUStack pattern. Requests that do not match are silently skipped.

### Cluster Name Format

The cluster name is read from the Envoy property `cluster_name`. Envoy encodes it as `outbound|<port>|<subset>|<fqdn>`. GPUStack sets the FQDN to one of:

| FQDN pattern | Meaning |
| --- | --- |
| `model-<model_id>-<instance_id>.static` | Request routed to a specific model instance |
| `provider-<provider_id>.static` | Request routed via a provider |

Full cluster name examples: `outbound|80||model-1-2.static`, `outbound|80||provider-5.static`.

### Consumer Identity

User ID and access key are read from the `x-mse-consumer` request header, which is set by the Higress auth plugin. The header value has the format:

```text
[<access_key>.]gpustack-<user_id>
```

| Header value | `user_id` | `access_key` |
| --- | --- | --- |
| `mykey.gpustack-42` | 42 | `mykey` |
| `gpustack-42` | 42 | — |
| `mykey` | — | `mykey` |
| `none` | — | — |

The key's row id is read from the `X-GPUStack-Api-Key-Id` request header
(gpustack/gpustack#7584), which `gpustack-ext-auth` relays from the server's
`/token-auth` response or stamps itself on a local skip. It is reported as
`api_key_id` and **removed from the request in the same step**, so it never
reaches the model provider; the strip happens on every request the plugin
sees, tracked or not. Unlike `access_key`, the id names one row for all time:
a custom key deleted and recreated under the same access key is a new row,
and only the id tells which one a report belongs to. A header that is absent
or not a plain positive integer is treated as absent, never as an error, and
the server's flush then falls back to the access key -- which is also what
happens with an older `gpustack-ext-auth` that neither relays nor stamps it.

### Payload

```json
{
  "model": "qwen3-0.6b",
  "input_token": 50,
  "output_token": 100,
  "total_token": 150,
  "input_cached_token": 10,
  "request_count": 1,
  "completed": true,
  "output_chunk_count": 87,
  "request_content_bytes": 2048,
  "estimated_input_token": 498,
  "estimated_output_token": 103,
  "started_at": 1746518400123,
  "completed_at": 1746518402456,
  "status_code": 200,
  "media_count": 2,
  "media_pixels": 2097152,
  "ttft_ms": 123,
  "request_id": "3f9c1b2e-77a4-4f21-9a0e-1c5d8e2b4a67",
  "request_path": "/v1/chat/completions",
  "request_method": "POST",
  "upstream_response_id": "chatcmpl-Bx1kQZ2v",
  "model_id": 3,
  "model_route_id": 1,
  "user_id": 42,
  "access_key": "mykey",
  "api_key_id": 58,
  "organization_id": "org-7"
}
```

#### Field reference

| Field | Always present | Meaning |
| --- | --- | --- |
| `model` | yes | Model name from the request (or upstream usage payload as fallback). |
| `input_token` / `output_token` / `total_token` / `input_cached_token` | yes (may be `0`) | Token counts from the upstream usage chunk. `0` does not necessarily mean the request was free — see `completed` below. `input_token` is normalized to the OpenAI `prompt_tokens` semantics (total input tokens): for Anthropic responses it includes `cache_read_input_tokens` and `cache_creation_input_tokens`. |
| `request_count` | yes (always `1`) | Reserved for future per-batch reporting. |
| `completed` | yes | `true` iff the response reached its normal terminus — independent of whether any tokens were emitted. Set when the body callback observes `endOfStream=true` (covers SSE streams and non-streaming JSON), or when the body-skip fast path (TTS/STT/image) observed a 2xx upstream status. `false` indicates a mid-stream client disconnect or upstream reset, or that the gateway answered with an error of its own because the upstream did not (its error body reaches `endOfStream` too, but does not count). Crucially: a TTS request that completes normally has all token fields `0` but `completed: true`; an LLM stream cut mid-flight also has token fields `0` but `completed: false`. |
| `output_chunk_count` | yes (may be `0`) | Number of streaming delta chunks observed with non-empty content. Always populated; useful for output-token estimation when `completed=false` and for calibrating the `chunks → tokens` ratio when `completed=true`. |
| `request_content_bytes` | yes (may be `0`) | Sum of `messages[].content`, `input[].content`, and top-level `system` text-block byte lengths from the request. Excludes images / audio / file blocks. `0` for unrecognized request shapes (e.g. multipart/form-data). |
| `estimated_input_token` | when estimated | The proxy's own BPE count of the request text (`tokenEstimation`: o200k_base by default, times `ratio`). Same fields as `request_content_bytes` reads plus tool schemas, Anthropic `tool_use` / `tool_result`, `prompt`, rerank `query` / `documents`. **Not the upstream's number** — it sits beside `input_token`, never replaces it. Absent when estimation is off, the body was not a recognised text shape (multipart, TTS), the request is metered as media (`imageOnPathSuffix` / `videoOnPathSuffix` / `audioOnPathSuffix`: media operations carry no token usage, so their reports carry no estimate and `request_content_bytes` / `output_chunk_count` stay `0`), the text passed the 4 MiB cap (a prefix count would be a lower bound, so it is refused instead), or the encoder failed. |
| `estimated_output_token` | when estimated | The same count over the **generated** text: streaming deltas accumulated across the stream and counted once at the end (BPE merges across chunk boundaries, so a per-chunk sum would over-count by ~one token per chunk), or the non-streaming body's `choices[].message` / Anthropic `content[]` / Responses `output[]` text. Absent when estimation is off, no response text was seen (upstream error, TTS/embeddings), the body exceeded `maxResponseBodyBytes`, or the generated text passed the 4 MiB text cap (a prefix would under-count). |
| `started_at` / `completed_at` | yes | UnixMilli wall-clock stamps at request entry (after path/cluster filtering) and at report dispatch. Both are emitted because request-rate accounting attributes events at start (e.g. QPS / `QueryLimits`) while token-rate accounting attributes events at completion (e.g. `TokenLimits` / calendar `TokenQuota`); a stream that crosses a calendar boundary lands in the period it ends in. |
| `status_code` | when response headers were seen | The HTTP status the upstream sent (`200`, `429`, `503`, …), read from `:status` in the response-headers phase; or, when `response.code_details` is not `via_upstream`, the error status the gateway answered with instead. It is what separates the failures `completed: false` lumps together — a client cancel (still `200`, cut mid-body), an upstream `429` and an upstream `5xx` differ only here. When the upstream resets before the first byte or takes too long, Envoy synthesises a 503/504 **after** the connection was opened, so the row *is* written (`upstream.address` is set), with that status and `completed: false`. An upstream that itself answers 503 is reported with `completed: true` once its body ended, which tells the two apart. **Absent** means no response headers were seen at all, e.g. a client that left first; it is never sent as `0`. Plugin-raised local replies (rate-limit 429, ext-auth 401/403) are not reported at all, see below. On a fallback each attempt reports its own code. For provider-routed traffic the value is what `gpustack-ai-proxy` left on the wire: it remaps a provider `401`/`403` to `502` (gpustack/gpustack#6646) before this filter runs on the encoder chain, so a provider credential failure is reported as `502`. |
| `media_count` / `media_pixels` | media endpoints only (may be `0`) | Output item count (images or video clips) and total image pixels (`media_count × width × height` for image endpoints). Present on image and video reports, and absent for text/audio endpoints. |
| `output_duration_ms` / `media_width` / `media_height` | video endpoints only | Total generated duration in milliseconds (`media_count × per_clip_duration_ms`) and raw pixel dimensions (omitted when unknown). See [Video metering](#video-metering). |
| `video_job_id` / `video_origin_job_id` / `video_job_event` / `model_instance_id` | async video endpoints only | Coordinates `POST /v1/videos` creation (`video_job_event: "created"`), supplementary metadata-bearing completions (`video_job_event: "completed"` from completed `GET /v1/videos/{id}` responses), and full non-preview download markers (`video_job_event: "delivered"` from `GET /v1/videos/{id}/content`) with the server's `video_usage_jobs` ledger (including the target instance ID parsed from `model-<model_id>-<instance_id>`). Never emitted on `DELETE` or non-success statuses. |
| `input_characters` / `input_duration_ms` | audio endpoints only | TTS input character count (`/audio/speech`) and STT audio duration in milliseconds (`/audio/transcriptions`, `/audio/translations`, omitted when unknown). See [Audio metering](#audio-metering). |
| `ttft_ms` | streaming only | Milliseconds from request entry to the **first response body chunk**. The same value the client is handed as `usage.time_to_first_token_ms`; see the caveat under [Locating a request](#locating-a-request). Omitted on the non-streaming path, which never sees intermediate chunks. There is deliberately no `duration_ms` beside it — `completed_at - started_at` is the request duration, and a third number would only be one that can disagree with them. |
| `request_id` | when Envoy generated one | Envoy's `x-request-id`, captured at request entry. Present regardless of endpoint or outcome. **Not unique per report** — see below. |
| `request_path` | when the request carried a path | The URI path of the request as this plugin sees it (`/v1/chat/completions`), without its query string, captured in the request header phase. Present regardless of endpoint or outcome. The server classifies the operation from it, so an endpoint its enum does not know yet is still recorded with its path. It is the live `:path` at this plugin's position in the chain, taken as is: a path-driven alias or video request (`/model/proxy/2-7/v1/videos/…`) is already normalised to its `/v1/…` form by `gpustack-generic-proxy-router` (priority 900), and a fallback re-entry reports the path of that pass — each pass is its own report, with its own `status_code`. |
| `request_method` | when the request carried a method | The HTTP method the caller used (`POST`), upper-cased at capture so the server stores one form. Recorded beside the path: the two together are the endpoint — the same path is a different operation under another method. |
| `upstream_response_id` | when the upstream minted one | The model's own id for this response: `id` (Chat Completions and every non-streaming body), `response.id` (Responses API), `message.id` (Anthropic `message_start`), `request_id` (raw DashScope). Whatever the upstream puts there is taken verbatim — vLLM stamps an `id` on embeddings responses too (`embd-…`), and that is a usable id, not a misread. Absent when the upstream mints none (OpenAI's own embeddings shape), when the endpoint returns no JSON at all (TTS / image), and when no response arrived. |
| `model_id` / `provider_id` | mutually exclusive | Derived from the Envoy cluster name (`outbound\|<port>\|\|model-<id>-<instance>` or `provider-<id>`). |
| `model_route_id` | when matched | Derived from the Envoy `route_name` property; formats `ai-route-route-<id>.internal` and `ai-route-route-<id>.fallback.internal` (suffix optional). |
| `user_id` / `access_key` | when present | Parsed from the `x-mse-consumer` header. |
| `api_key_id` | when the `X-GPUStack-Api-Key-Id` header was present | The key's row id (`api_keys.id`), as a plain integer from the header. Lets the server settle a report on the exact key row when a custom key has been recreated under the same access key (gpustack/gpustack#7584). Absent when the header is absent, unreadable or not a plain positive integer; the server then falls back to the access key. The header is stripped before the request goes upstream. Present on MCP reports too. |
| `organization_id` | when present | Verbatim string copy of the inbound request header named by `organizationIDHeader` (default `X-Organization-Id`). Omitted entirely when the header is absent or empty — the proxy never invents or defaults a value. |
| `call_type` | MCP only | `mcp_tool`. Absent on a model report, which the server reads as `model`. |
| `mcp_server_id` | MCP, when the route named one | The MCP server id from `route_name` (`mcp-server-<id>`). |
| `tool_name` | MCP only | The namespaced `provider___tool` name, built from the path's slug and `params.name`. |
| `mcp_session_id` | MCP, when one was seen | `Mcp-Session-Id`, from the request or the response. |
| `input_bytes` / `output_bytes` | MCP only | Request and response body sizes in bytes. |
| `mcp_error` | MCP failures only | `true` when the JSON-RPC response carried an `error` object or a tool result with `isError: true`. `status_code` is then `500`, since the transport may still have been a 200. |

`input_cached_token` aggregates cached prompt tokens from OpenAI/vLLM (`usage.prompt_tokens_details.cached_tokens`) and Anthropic (`cache_read_input_tokens`); cache-creation tokens are excluded because they are new tokens being written, not a hit.

The HTTP call is fire-and-forget (async via `DispatchHttpCall`); it does not block the response to the client.

### Locating a request

Two ids are reported, because neither alone covers what a caller has in hand.

`request_id` is Envoy's `x-request-id`. It exists for **every** tracked request — embeddings and TTS as much as chat, a stream cut halfway as much as one that finished, a request rejected before it ever reached a model — and it is the same value the Envoy access log already carries, so one quoted id resolves in both places. That is what makes it the id to key an audit lookup on.

**It is not a unique key**, and a consumer storing it must index rather than constrain it. `x-request-id` identifies a *downstream request*, while this report is emitted once per filter-chain run — and a fallback pass is an internal redirect of the same downstream request, so two reports can legitimately carry one value. That is a feature for locating (both attempts surface under the id the caller holds) and a schema error waiting to happen for anyone who reaches for a `UNIQUE` column.

It is not visible to the caller by default: Envoy only returns `x-request-id` downstream when the HCM sets `always_set_request_id_in_response`, which defaults to false. Rather than require an EnvoyFilter, the plugin writes the value onto the response itself under `requestIDResponseHeader` (default `X-GPUStack-Request-Id`). A distinct name rather than plain `x-request-id` because some upstreams put an `x-request-id` of their own on the response, and reusing the name would leave the caller unable to tell whose id they are holding. The header is set with Replace semantics, so the value read by the caller is always the one the report carries.

The echo happens in the response-headers phase, so it also lands on a **local reply** — an `ext-auth` 401 carries the header even though [no usage row is written for it](#local-reply-responses-are-not-reported). Being able to quote an id for a refused request is worth more than keeping header and row in exact correspondence; the id still resolves in the access log.

Which rejections those are follows from the filter order and is narrower than it looks. Envoy runs a local reply through the encoder filters *preceding* the one that raised it, and the encoder chain is the reverse of the request chain — so this phase is reached only for a reply raised by a plugin sitting after token-usage (`400`) in the request chain, i.e. at a lower priority: `gpustack-ext-auth` (`360`), `gpustack-ai-proxy` (`100`). A rejection from higher up — `gpustack-rate-limit` at `600` — preempts this plugin's request phase altogether, so such a request is never tracked and carries no header at all.

`upstream_response_id` is what the caller actually reads off an SDK response (`chatcmpl-…`, `resp_…`, `msg_…`, and `embd-…` from a vLLM embeddings call), and the only id a third-party provider can be asked about. It is captured from the first response payload that carries one and short-circuited afterwards, so a stream pays one JSON probe rather than one per chunk.

The probe is deliberately shape-agnostic: it takes any top-level string `id` rather than gating on the endpoint. An upstream that stamps an id on a response has given that response an id, and suppressing it because the path was `/v1/embeddings` would discard a locating id for exactly the endpoint where no other one exists. The one thing it does check is the JSON type — a numeric `id` is not taken, since gjson would render it as a plausible-looking string that means something else.

The fourth path, DashScope's `request_id`, is a hedge rather than one that runs today. This plugin does **not** see raw provider bodies: Higress sorts wasm plugins by descending priority for the request chain and Envoy runs encoder filters in reverse of it, so on the response path `gpustack-ai-proxy` (priority `100`) runs *before* this plugin (`400`) and has already mapped Qwen's `request_id` onto `id`. What the probe covers is ai-proxy's `protocol: original`, a supported setting that forwards the provider body untouched — if it were ever turned on, the symptom would be this id silently disappearing. It is probed last so a converted body's own `id` always wins.

**Caveat on `ttft_ms`.** It measures the first *response body chunk*, not the first *token*. For OpenAI that chunk is usually a role-only delta and for the Responses API it is `event: response.created`, so the value is a few milliseconds optimistic against a strict time-to-first-token. It is reported with those semantics on purpose: it is the number the client is already handed as `usage.time_to_first_token_ms`, and two figures under one name that disagree would be worse than one that is slightly loose about what it measures.

### Reliability of usage data

The plugin guarantees that streaming requests under `enableUsageOnPathSuffix` have `stream_options.include_usage: true` injected into the request body, **regardless of what the client sent**. If the client originally sent `include_usage: false`, the plugin sniffs the upstream usage chunk for telemetry and then **strips that chunk from the response** before it reaches the client — the client's contract is preserved while the proxy keeps reliable usage data. This is documented as the "sniff-but-don't-leak" pattern and applies only to OpenAI-shape upstreams (Anthropic `/messages` emits usage as an inherent part of the SSE protocol and is not modified).

Even with the force-injection in place, a small fraction of requests will still report `completed: false`:

| Trigger | Effect |
| --- | --- |
| Client disconnects mid-stream | Envoy resets the upstream stream; `endOfStream=true` is never delivered to the body callback. |
| Upstream 5xx / connection reset before completion | Body never reaches its end; usage chunk also never emitted. |
| Request travels through a non-OpenAI-shape upstream (e.g. Anthropic) and is cut early | The plugin captures `input_tokens` from `message_start` greedily, so `input_token` is usually populated even on cancel; `output_token` may still be missing. |

For zero-buffered binary media responses (TTS `/audio/speech` and sync video `/videos/sync`) the plugin passes chunks straight through without buffering while observing `endOfStream=true`, so mid-stream client disconnects report `completed: false` and do not meter output. For STT responses, the plugin observes a bounded Head 16 KiB + Tail 16 KiB streaming window to extract `input_duration_ms` (or omits it when unmeasured). Image endpoints observe uncompressed 2xx bodies via a streaming scanner to their end, so a reset mid-body reports `completed: false` and no images (see [Image metering](#image-metering)).

#### Local-reply responses are not reported

Requests that never reached an upstream — e.g. rejected by `gpustack-rate-limit` (429), `route_not_found`, or any other filter that calls `SendHttpResponseWithDetail` — are deliberately excluded from the metrics report. The proxy detects them via the Envoy `upstream.address` property: when no upstream connection was ever made, the property is empty and the report is skipped. (We don't use `response_code_details` because Higress's filter ordering puts token-usage before rate-limit in the response phase, and Envoy only finalizes `response_code_details` at stream destruction — i.e. after our `onHttpStreamDone` has already run. `upstream.address` is set the moment Envoy opens the upstream connection and is reliably populated by the time we read it.) The originating filter is responsible for its own observability (e.g. rate-limit emits `rejected_total` directly), so reporting these here would just duplicate the count and pollute "average tokens per request" aggregations with token=0 entries that never hit an LLM. Upstream-origin 4xx/5xx responses keep `upstream.address` populated and **are** reported (they represent real LLM-bound traffic, even if it failed).

**Downstream contract for `completed: false`**

The proxy never folds an estimate into `input_token` / `output_token` / `total_token` — those are what the upstream reported, and a consumer must be able to tell measured from estimated. It does offer its own estimate beside them (`estimated_input_token` / `estimated_output_token`, see `tokenEstimation`), which is the recommended fallback. Recommended strategy on the consumer side:

| Field | Strategy when `completed: false` |
| --- | --- |
| `input_token` | If non-zero (Anthropic case), trust it. Otherwise use `estimated_input_token` when present; fall back to a per-tenant, per-model byte→token ratio over `request_content_bytes` only when it is absent (English text is roughly `bytes / 4`, Chinese is closer to `bytes / 2`, code is closer to `bytes / 3`). |
| `output_token` | Use `estimated_output_token` when present (the generated text is counted as it streamed, so a mid-stream cancel still has the tokens emitted so far). Otherwise apply a per-model `chunks → tokens` ratio to `output_chunk_count` (OpenAI-style streams emit roughly one token per chunk; speculative decoding can emit several at once but the deviation is bounded). |
| `total_token` | Sum of the two. |
| `input_cached_token` | Trust if non-zero; otherwise leave at `0`. |
| Billing policy | Some operators charge interrupted streams at 100% of the estimate (defends against cancel-to-evade abuse), some charge at 50%, some not at all. The proxy emits enough signal to support any of these — it does not pick one. |

Calibrating the estimate: `tokenEstimation.ratio` is the one knob. On `completed: true` traffic take the median of upstream `input_token / estimated_input_token` per model (the error is close to a constant per model vocabulary — a bytes heuristic's error instead varies with content type), and set `ratio` to it; the same vocabulary and ratio drive `gpustack-lb`'s `contextTokens` routing, so one calibration serves both. `request_content_bytes` and `output_chunk_count` remain on the report as the raw signals behind the older fallbacks above.

## Notes

- **`enableOnPathSuffix`** controls which paths trigger metrics tracking (response body is read to extract token counts). Metrics reporting also requires the cluster name to match the GPUStack pattern.
- **`enableUsageOnPathSuffix`** controls which paths get `stream_options.include_usage: true` automatically injected into streaming request bodies. This is only needed for OpenAI-compatible APIs; Anthropic's `/messages` endpoint includes usage natively and is excluded from the default list.
- Multipart/form-data requests (`images/edits`, `videos` / `videos/sync`, TTS `/audio/speech`, and STT) are supported: `model` (plus image/video metering parameters and TTS `input` text) is read from the form as it streams past without buffering uploaded files. Binary media responses pass through unbuffered with `endOfStream` tracking, and STT responses are inspected via a bounded Head 16 KiB + Tail 16 KiB window.
- If the response carries `Content-Type: application/json` despite `stream: true` in the request (e.g. an error response), the plugin treats it as non-streaming.
- **`imageOnPathSuffix`** selects the image endpoints whose reports carry `media_count` / `media_pixels`. Their response body is observed by a streaming scanner, never buffered.
- **`videoOnPathSuffix`** selects the video generation endpoints (`/videos/sync`, `/videos`) metered by `media_count`, `output_duration_ms`, and raw `media_width`/`media_height`. Sync binary responses pass through zero-buffered with `endOfStream` tracking; async `POST /videos` creation responses (capped at `64 KiB`) emit `video_job_event: "created"`, completed `GET /videos/{id}` JSON responses (`<= 64 KiB`) emit supplementary `video_job_event: "completed"` with actual quantities, and full non-preview `2xx` `GET /videos/{id}/content` downloads emit `video_job_event: "delivered"`, while `DELETE` and non-success statuses pass through untouched.
- **`audioOnPathSuffix`** selects the audio endpoints (`/audio/speech`, `/audio/transcriptions`, `/audio/translations`) metered by `input_characters` (TTS) or `input_duration_ms` (STT). TTS responses and STT multipart uploads stay zero-buffered; STT responses use a bounded Head 16 KiB + Tail 16 KiB streaming window.
- **`mcp`** selects the MCP paths whose `tools/call` requests are reported with `call_type=mcp_tool`. On by default for `/mcp`; discovery methods are never reported. See [MCP tool usage](#mcp-tool-usage).
- `tokenEstimation` (default on) adds `estimated_input_token` / `estimated_output_token` to every report whose request body is a recognised text shape. It is a real BPE count (`gpustack-generic-proxy-router/tokenizer`, shared with the lb plugin's `contextTokens` rule) — see Implementation Notes.


## Implementation Notes

Design decisions and hazards (agent guidance, migrated from the
repository-level AGENTS.md — see that file for repo-wide policies).

Collects token usage stats from AI API responses. Key non-obvious behaviors:

- Processes requests with `Content-Type: application/json` or `multipart/form-data`, plus bodyless `GET /videos/{id}` and full non-preview `GET /videos/{id}/content` follow-ups for supplementary async video completion signals
- For multipart requests, model name is extracted from the form field named `"model"`
- **The report is sent from the plugin context, off a host shared queue — never from the stream that produced it.** `reportMetrics` parks the marshalled report on `gpustack_token_usage_pending_reports` and the plugin context's 500 ms tick sends it ([report_dispatch.go](extensions/gpustack-token-usage/report_dispatch.go)). The reason is not the stream's teardown, which cannot cancel a callout: `proxy_http_call` dispatches on `contextOrEffectiveContext() -> root_context()`, so an HTTP callout always belongs to the **plugin** context, and a stream context's own `http_request_` map is empty. What cancels a callout is the plugin context going away — and this plugin used to hand the host a reason to take it away every 1000 requests (`WithRebuildAfterRequests`): the rebuild replaces the handle, the old one is released with its last in-flight stream, and `WasmBase::startShutdown` deletes the plugin context and cancels every callout it still owns, the report that stream had just posted. Mounted fail-open, nothing surfaces but an `upstream_rq_cancelled` on the usage cluster and a row that never arrives (gpustack/gpustack#7273). Three things follow, and all three are load-bearing:
  - The queue is a **host shared queue**, not a slice in VM memory, because a shared queue is process-wide and outlives a VM rebuild. That is what lets the plugin ask for a rebuild at all.
  - The plugin owns the rebuild decision: `WithRebuildAfterRequests` / `WithRebuildMaxMemBytes` are gone, and the same two thresholds (1000 requests, 200 MiB of linear memory) are checked in `noteRequestForRebuild` and acted on **only at a safe point** — queue drained, nothing in flight. Do not hand them back to the wrapper: it acts on them wherever it likes.
  - The **ask is made from a stream, not from the plugin context**: the host's `Context::setProperty` opens with `getRequestStreamInfo(); if (!stream_info) return WasmResult::NotFound;` and the `wasm_need_rebuild` branch sits below that early return, so `proxywasm.SetProperty` from a tick does nothing on a real host (the Go test emulator accepts it from any context, which is why `TestRebuildIsRequestedFromAStreamContext` asserts the tick never asks). The tick decides *when* it is safe and arms; the next request's header phase — `noteRequestForRebuild`, on the same worker thread's VM, so the two never interleave — writes the flag. If the write fails, dispatch resumes and the ask is retried on a later stream.
  - Once a safe point is reached this VM **stops dispatching**, in two stages with two different bounds. Waiting for a stream to ask is bounded at 5 s (`rebuildArmedMax`) and giving up is free — nothing has been asked of the host, so dispatch simply resumes and the ask waits for the next stream. After a stream has written the flag the hold lasts until the host rebuilds (`rebuildHoldMax`, 5 min, with a warning at 30 s): the flag cannot be withdrawn and the host rebuilds at the next stream it creates, so on that VM the only way to lose nothing is to dispatch nothing. Past that valve the plugin resumes dispatching, logs an error and never asks again — the price is that a rebuild landing afterwards can cancel what is then in flight. A stream still running on the old VM parks its report on the shared queue instead of putting it in flight, and the next VM drains it. Without the hold, the last tick before teardown is exactly the loss being fixed.
  **Batches, and at-least-once.** Reports are grouped by endpoint (service, port, path, headers, timeout) and up to `maxReportsPerBatch` (100) of them travel in one callout, whose body is a JSON array of the report bodies; a tick takes at most `maxReportsPerTick` (1280) reports off the queue. The timeout is part of the grouping because a batch is sent with the longest timeout of its reports: two rules that differ only in `timeout_ms` are two batches, so neither rule's timeout is stretched by the other and each slot is held for its own timeout. A batch that fails — a non-2xx answer, a dispatch the host refuses, a callout the host never answers — is put back on the queue with its `attempts` raised, up to `maxReportAttempts` (3); past that the reports are given up on and logged (one line per tick, however many). A dispatch the host refuses fails synchronously, and the drain then stops dequeuing for the rest of the tick: the failed batch is already back on the queue, and taking it again in the same tick would spend the retry budget before the endpoint gets a tick to recover. The reaper is the exception — a batch it requeued at the start of the tick already waited out its timeout plus grace, so it may be retried in that tick. Delivery is therefore **at-least-once**: the plugin retries a failed batch, and nothing downstream rewrites a body, so a retry is byte-identical to the first attempt. Making that idempotent is the server's half: it deduplicates on `request_id` inside its ingest buffer window (about 10 s), so a retry that lands inside the window cannot count a request twice. A fallback pass reports twice under the same `request_id`; if both land inside the window the second is dropped — an accepted trade for idempotent retries. The Go SDK has no `proxy_on_http_call_failure`, so a batch the host fails rather than answers never runs its callback; `rebuildForceAfter` (30 s) bounds how long that can hold up a rebuild, at the cost of the batches then in flight.
  **Backpressure, not just a per-tick cap.** The plugin never has more than `maxCalloutsInFlight` (64) **batches** outstanding — per VM, so 64 concurrent requests carrying up to 100 reports each: a backlog — a burst, or the seconds a hold parks reports for — waits on the shared queue until a slot frees, instead of becoming thousands of concurrent requests against the usage service (with a 5 s callout timeout and a slow endpoint, a per-tick cap alone would still reach ~12,800 in flight). Because callouts are only answered between ticks, this also bounds what one tick dispatches. A callout the host never answers would otherwise hold a slot for the life of the VM, so past its own timeout plus `inFlightGrace` (1 s) the slot is reaped, its reports go back on the queue as a retry, and a late answer finds nothing to release. A dequeue that fails for any reason other than an empty queue is logged (once per standing condition) rather than read as "nothing to do": the host distinguishes `Empty` from `NotFound`, and a queue that is gone would otherwise stop dispatching silently.
  **Not covered:** a rebuild the plugin did not ask for — crash recovery, or any memory policy the host applies on its own. Those tear the VM down without warning, and no in-plugin mechanism can hold them; what the plugin can do is keep its own 200 MiB threshold armed early enough that the host's own ceiling is not reached.
  The queue and its drain are plugin-wide and registered **once per plugin start**, not once per parsed rule: `parseConfig` runs for the global config and again for every `_rules_` entry, and the wrapper keeps every tick function it is handed until the next start, so a per-parse registration would drain the queue once per rule. A `PrePluginStartOrReload` hook (`onPluginStartOrReload`) is where a plugin start begins — it first puts the reports of every batch the previous plugin context still had in flight back on the shared queue, attempts unchanged (the outcome of a dispatch the start interrupted is unknown, and the queue is what survives the start), then clears the per-start registration and the counters the previous context owned. A late answer finds a generation that no longer matches, so it neither releases a slot nor requeues the same reports a second time; the next start registers the queue under the same name and drains what was returned. A rule with no `endpoint` reports nothing and must leave the queue alone; un-registering on its parse would silence every other rule. A failed queue registration fails the plugin start instead of leaving a plugin that reports nothing.
- **Multipart bodies are streamed, not buffered.** `startMultipartScan` sets everything that touches headers (accept-encoding strip, base metrics) in the header phase, because headers go upstream with the first body chunk. `onStreamingRequestBody` feeds each chunk to `multipartFieldScanner` ([multipart_stream.go](extensions/gpustack-token-usage/multipart_stream.go)) and passes it on unchanged. The scanner keeps only a delimiter-sized carry, part headers up to 8 KiB and the wanted field values up to 1 KiB each; file parts are walked over, never copied. `TestMultipartStreamMatchesBufferedReader` checks it against `mime/multipart` at every chunk split, and `TestMultipartStreamDoesNotRetainUploads` pins memory. Delimiters and part headers follow `mime/multipart` (a `\r\n--boundary` followed by anything but space, tab, CR, LF or `--` is content; headers are parsed with `textproto`, and a `quoted-printable` part is decoded as `NextPart` does, line by line, with the 1 KiB limit on the decoded value), but line endings must be **CRLF**: `mime/multipart` also accepts bare LF, real clients do not send it, and an LF-only body reads as having no fields (`TestMultipartStreamRequiresCRLF`). Fields are published after every chunk, not only at end of stream, so an upstream that answers mid-upload (a 413) still gets the model reported. JSON requests still buffer (they may need `stream_options` injected). The router still buffers multipart for its own model lookup, so this removes one copy, not all of them.
- Streaming detection uses `stream` field from **request body** (not response `Content-Type`)
- Auto-injects `stream_options.include_usage: true` into request body when needed
- If request has `stream: true` but response `Content-Type: application/json`, treats as non-streaming
- **Streaming vs non-streaming response handling diverges sharply (don't collapse them):**
  - *Streaming (SSE)*: the plugin **rewrites** chunks (injects TTFT/TPOT/TPS into usage, strips the include_usage chunk). To get plaintext it can edit, `processRequestBody` **strips `accept-encoding` from the upstream request** when `IsStreamingResponse && ProcessBody`. Usage parsed incrementally per chunk in `processTokenUsage`.
    - **SSE parsing is event-aware (don't revert to a naive `TrimPrefix("data: ")`).** Each `\n\n`-delimited block is split by `splitSSEEvent` into the non-data prefix lines (`event:` / `id:` / comments) and the concatenated `data:` payload. The OpenAI **Responses API** emits `event: <type>\ndata: {...}` blocks — a bare `TrimPrefix` left the `event:` line in front of the JSON, so `json.Valid` failed and the block was mis-buffered as an "incomplete chunk", corrupting the stream and losing usage entirely. `reassembleSSEEvent` re-emits the prefix so Responses clients that dispatch on the event type still work.
    - **Usage lives at two paths**, resolved by `usageJSONPath`: top-level `usage` (Chat Completions, vLLM, Anthropic `message_delta`) or `response.usage` (Responses API). Extras (`process_data_with_token`) are injected at whichever path matched. The Responses `response.completed` event embeds the whole response object so it is large and frequently split across Envoy delivery chunks — `mergeSSEEventState` (the pure core of `mergeLargeUsageChunks`, unit-tested in [sse_event_test.go](extensions/gpustack-token-usage/sse_event_test.go)) buffers the **whole raw block, event prefix included**, until the data payload parses as JSON.
    - **A cumulative usage stream reports the *last* qualifying chunk, not the first.** vLLM's `continuous_usage_stats` puts a `usage` object on every chunk, counting up from `completion_tokens: 0`; the plain OpenAI shape sends exactly one usage chunk at the end. `getUsageExtra` computes the timing extras once, on the first chunk carrying usage, and from then on returns that cached map — which used to freeze the counts at that first frame too (gpustack/gpustack#7181). Now, once the cache exists, every later chunk whose `object` is `chat.completion.chunk` or `text_completion` **and** whose `usage.completion_tokens` is a number re-parses the usage and overwrites `FinalUsageKey` when the total is positive; last frame wins, because the counts are cumulative. Responses API (`response.usage.output_tokens`), Anthropic (`usage.output_tokens`) and Gemini (`usageMetadata`) never carry `usage.completion_tokens`, so they never take this path. The `object` whitelist is observed-upstreams-only, not a safety boundary: a server that labels chunks `chat.completion` or omits `object` stays on first-frame behavior until seen. **The timing extras are still those of the first frame**, so on a cumulative stream `time_per_output_token_ms` and `tokens_per_second` read 0 (both need `output_tokens > 1`; before the guard `tokens_per_second` could come out negative); recomputing them from the final frame is the open follow-up. An upstream reporting per-chunk *deltas* rather than cumulative counts would be under-counted by last-wins as much as by first-wins; none is known. `TestStreamingReportUsesFinalCumulativeUsage` and `TestTextCompletionCumulativeUsageReport` pin the counts, `TestCumulativeStreamTimingExtrasAreNotNegative` the guard.
    - **`mergeSSEEventState` forwards any non-`data:` block verbatim** (SSE control lines, keep-alive comments, and non-SSE JSON bodies such as a rate-limit rejection). This is a behavior change from the old code, which ran `json.Valid` on the whole block and **ate** anything non-JSON into `IncompleteChunkData`. Net effect: a single-chunk rejection body (JSON *or* plain text) now passes through to the client instead of being silently dropped — see the rate-limit "Rejection delivery hazards" note below, which the old eating behavior motivated.
    - `isOutputDeltaChunk` also counts Responses-API deltas (any event `type` ending in `.delta` carrying a non-empty string `delta`).
  - *Non-streaming (embeddings, `stream:false`, or a `stream:true` request answered with one JSON body)*: **sniff-only — body forwarded byte-for-byte**, so `accept-encoding` is left intact and the client keeps gzip+chunked. `handleNonStreamingResponseBody` buffers raw chunks into `NonStreamBodyBufferKey`, then at `endOfStream` calls `decodeResponseBody` (per `Content-Encoding` captured in `ResponseContentEncodingKey`) and parses usage once. **No `tokens_per_second` injection on this path** (TTFT/TPOT are meaningless for a one-shot response; the field is client-only and not in the metrics report, so dropping it was confirmed safe). The old per-chunk parse silently lost usage for gzipped/large embeddings responses — the usage tail landed in a compressed, fragmented chunk gjson couldn't read.
  - `decodeResponseBody` supports only `identity`/`gzip`; other encodings (e.g. `br`) log a warn and the request is reported without tokens (fail-open). It's a pure function (no host calls) so it's unit-tested in [decode_response_test.go](extensions/gpustack-token-usage/decode_response_test.go).
  - **Both the accumulated buffer and the gzip-decoded output are capped by `maxResponseBodyBytes` (config field, default 10 MiB / `defaultMaxResponseBodyBytes`).** The buffer cap guards against an OOM from an enormous response; the decode cap (an `io.LimitReader(r, max+1)` with an explicit overflow check) guards against a zip bomb — a tiny gzip payload inflating without limit. `BufferExceededKey` latches once the buffer overflows so later chunks short-circuit. Over-cap bodies are dropped from usage tracking (no tokens recorded) but never blocked. The identity path isn't separately decode-capped because the raw buffer cap already bounds it; only gzip needs the second cap because compressed bytes inflate.
- `enableOnPathSuffix` values must start with `/`
- Real IP extracted via `net.SplitHostPort` to strip port from `source.address`
- Cluster name property (`cluster_name`) is parsed to extract model/provider IDs for metrics; requests whose cluster name doesn't match the expected format are skipped
- **`request_path` is the live `:path` at this plugin's position in the chain, taken as is.** `gpustack-generic-proxy-router` (priority 900, ahead of this plugin at 400) rewrites `:path` for a path-driven alias and a video follow-up — `/model/proxy/2-7/v1/videos/vid_1` becomes `/v1/videos/vid_1` — so those requests are reported under their normalised `/v1/…` form, which is also the form the server classifies an operation from. A fallback pass is an internal redirect: Envoy replays the request as the previous attempt's filters left it, so `:path` there may be an endpoint ai-proxy converted, and that pass reports exactly that — each pass is its own report (its own `status_code`), and the path of that pass is the coherent value for it. Nothing is carried across passes on purpose. The only channel that survives a redirect is a request header (filter state and this plugin's context start over), a header is client-seedable, and the caller's original spelling is not worth either the trust question or a header reaching the upstream; the router's own `x-gpustack-video-path` marker is the router's, and this plugin does not read it. `requestPath` reduces the header with `url.ParseRequestURI` — the query is cut, an absolute URI is reduced to its path, and the escaped spelling is kept (`%2F` is not a separator the caller sent). `request_method` is read from `:method` in the same phase; a redirect never changes it.
- **Two ids are reported so an operator can locate an audit row from what a caller has in hand.** `request_id` is Envoy's `x-request-id`, captured in `prepareMetrics`; it exists for every tracked request regardless of endpoint or outcome and matches the access log, which is what makes it the lookup key. Envoy does *not* return it downstream (`always_set_request_id_in_response` defaults to false), so `echoRequestID` writes it onto the response under `requestIDResponseHeader` (default `X-GPUStack-Request-Id`, `""` disables) — a distinct name because some upstreams set an `x-request-id` of their own on the response. That echo runs in the response-header phase, which also fires for a **local reply**, so a rate-limit 429 carries the header even though `reportMetrics` deliberately writes no row for it. `upstream_response_id` is the model's own id, probed by `upstreamResponseID` (pure, tested in [response_id_test.go](extensions/gpustack-token-usage/response_id_test.go)) at `id` → `response.id` → `message.id` → `request_id` and short-circuited once captured. **This plugin does not see raw provider bodies** — Higress sorts wasm plugins descending by priority for the request chain (`push_context.go`, `iPriority > jPriority`) and Envoy reverses that for encoder filters, so ai-proxy (priority 100) runs *ahead* of token-usage (400) on the response path and has already mapped qwen's `request_id` onto `id`. The `request_id` probe is a hedge for ai-proxy's `protocol: original` passthrough (supported, not emitted by gpustack today), ordered last so a converted body's own `id` wins. The probe is otherwise **deliberately shape-agnostic — do not gate it on the endpoint**: vLLM stamps an `id` on embeddings responses (`embd-…`, see `embeddingsBody()` in [decode_response_test.go](extensions/gpustack-token-usage/decode_response_test.go)) where OpenAI's shape has none, and that is the only id an embeddings call has to be located by. The string-type check is what bounds it instead, since gjson's `String()` renders a numeric `id`/`index` as a plausible fake.
- **`status_code` is captured from `:status` in `onHttpResponseHeaders` (`captureResponseStatusCode` → `ResponseStatusCodeKey`), never read in `onHttpStreamDone`.** Same reason `reportMetrics` avoids `response_code_details`: Envoy finalizes `response_code` at stream destruction, after `onHttpStreamDone` has already run, so the property would read empty exactly when the report is built. The header, by contrast, is guaranteed present in the response-headers phase. It is a `*int` with `omitempty` and `parseStatusCode` (pure, tested in [status_code_test.go](extensions/gpustack-token-usage/status_code_test.go)) refuses empty / non-numeric / out-of-range values: an upstream reset before any response header leaves the key unset, and the server must see no status, not a `0` no HTTP exchange produces. **The capture is gated on `wrapper.IsResponseFromUpstream()`** (`response.code_details == "via_upstream"`, the discriminator ai-proxy uses too). Without the gate a reset-before-headers or a response timeout — both of which happen *after* the upstream connection was opened, so `upstream.address` is set and `reportMetrics` does write a row — would capture Envoy's synthesised 503/504 and file a transport failure as an upstream HTTP error. That status goes to `LocalFailureKey` instead (`localFailure`, any non-2xx local reply): `reportMetrics` then sends it with `completed=false`, whatever the body callback saw of the local error body. The pure decision is `upstreamStatusCode` (regression-tested in the same file). The two 2xx checks in that phase (`is2xx`) read the same captured value, so the phase makes one header read instead of three. Local replies still produce no report, so the field never carries a rate-limit 429 or ext-auth 401 — those stay with the filter that raised them. **Position on the encoder chain matters**: ai-proxy (priority 100) runs ahead of this plugin on the response path and has already remapped a provider 401/403 to 502, so that is the value reported.
- **`ttft_ms` is on the report but measures the first response *chunk*, not the first token** — usually a role-only delta, or `event: response.created` on the Responses API. Kept that way on purpose: it is the same number the client already sees as `usage.time_to_first_token_ms`, and two figures under one name that disagree is worse than one that is slightly optimistic. Streaming only. **No `duration_ms` field**: `started_at`/`completed_at` are both on the wire and both stored, so a duration would only be a third number that can disagree with them.
- **Token estimation (`tokenEstimation`) is a real BPE count, kept apart from the upstream numbers.** The estimator lives in `gpustack-generic-proxy-router/tokenizer` (imported through a local `replace`, like the LB plugins import `wire`) so this plugin and the lb's `contextTokens` rule estimate the same request identically; do not fork it. The flow: `processRequestBody` extracts the request text with `tokenizer.RequestText` into `RequestTextKey` (only a recognised shape — chat / messages / responses / completions / embeddings / rerank — is kept; multipart never is; nothing is collected at all without a reporting endpoint, since the report is the only consumer); output collection is independent of that recognition (a `/responses` continuation carrying only `previous_response_id` still gets an `estimated_output_token`), and an oversized SSE event the bufferer forwards verbatim marks the output as cut, so the estimate is omitted rather than published as a prefix; `accumulateOutputText` appends each streaming delta's text to `OutputTextKey` (`rewriteCompleteSSEEvents` calls it next to `countOutputDeltaChunk`), and the non-streaming path stores `tokenizer.ResponseText(body)` at end-of-stream; `reportMetrics` → `estimateTokens` (pure) counts both sides **once, at report time**, so the encode never sits on the request's latency path. Deltas are appended and counted once rather than per chunk because BPE merges across chunk boundaries (a per-chunk sum over-reports by ~one token per chunk). **Never fold the estimate into `input_token` / `output_token`** — a consumer must be able to tell measured from estimated; the `estimated_*` fields are `*int64` with `omitempty`, so "not estimated" and "estimated as 0" stay distinct. A tokenizer failure drops both fields and logs a warning, never reports zeros. With `n > 1` the choices are accumulated per choice index (`tokenizer.AppendDeltaEach` streaming, `tokenizer.ResponseTextEach` for a non-streaming body), all drawing on the one cap, and each is counted on its own, then summed, so fragments of different answers never merge. Text is capped at `tokenizer.MaxTextBytes` (4 MiB) on both sides; and either side past the cap is **refused** rather than counted from a prefix: no `estimated_input_token` for an input over the cap, no `estimated_output_token` when output text was dropped at the cap (`OutputTruncatedKey`). Images are never tokenised (only counted as parts, for lb's `hasImage`); the chat template's framing tokens are not reproduced — that is part of the per-model error `ratio` absorbs. The vocabulary is static tables in the module (`tokenizer/flatbpe`, ~3 MB of module data, nothing on the heap, nothing to load): it adds nothing to a rebuild and needs no per-worker budget. Capacity-wise what this plugin holds is its **request and response body copies** (the request copy is its own: model, stream options and the estimate text), see gpustack-lb's README under *Body copies and capacity planning*.

- **Image metering never buffers an image body.** `prepareImageResponse` decides at response headers: a non-2xx or header-only response is not read; a compressed 2xx body (`IsBinaryResponseBody`: the wrapper never hands those over) is metered at the requested `n`; anything else gets an `imageResponseScanner` that `onStreamingResponseBody` feeds and returns each chunk unchanged. The scanner ([image_usage.go](extensions/gpustack-token-usage/image_usage.go)) is a byte-at-a-time JSON tokenizer with SSE framing in front: fixed-size arrays for the container stack and the current keys, scalars captured up to `imageScalarCap`, string bodies past that skipped with `bytes.IndexByte` (`skippable`). `TestScannerFastPathMatchesByteLoop` checks the fast path against the plain byte loop on random bodies; keep it passing if either side changes. The fast path caches the next quote / backslash / line ending per chunk, so a string full of `\/` escapes is still one pass (`TestScannerEscapedSlashesStayLinear`). Keys are JSON-unescaped before matching (`\u0064ata` is `data`, as `json.loads` sees it). An SSE event's facts (finished images, `error`, `usage`) are staged and committed only when its payload closed as one complete JSON object: the server drops an event `json.loads` rejects. Do not replace it with gjson on a buffered body — that is the 10–30 MB-per-request copy the image path exists to avoid. Its allocation behaviour is pinned by `TestScannerDoesNotRetainLargeBodies`. `computeImageUsage` is the pure decision and is kept identical to the server's `compute_image_usage` / failed-stream rules; the parsing tests reuse the server's cases.
- **An image request strips `Accept-Encoding`** (`captureImageRequest`), streamed or not, for the same reason streamed text requests do: a gzip'd body is invisible to the plugin, so `len(data)` and a mid-stream `error` could not be read. Image metering also **takes precedence over the text path** when a path is in both lists (`prepareStream` is skipped), since `prepareImageResponse` returns before the text response handling.
- The SSE framing in the scanner treats `\r\n` as one line ending (`afterCR`); without it, the `\n` after a `\r` reads as a blank line and ends a multi-line event early.

Config fields: `realIPToHeader`, `enableOnPathSuffix`, `imageOnPathSuffix`, `videoOnPathSuffix`, `audioOnPathSuffix`, `organizationIDHeader`, `requestIDResponseHeader`, `maxResponseBodyBytes`, `tokenEstimation.encoding` (null = off) / `.ratio`, `mcp.enabled`, `mcp.pathPrefixes`, `mcp.maxResponseBodyBytes`
