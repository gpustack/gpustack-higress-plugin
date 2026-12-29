package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

// Video metering using generic physical-unit fields (media_count,
// output_duration_ms, media_width, media_height) plus async coordination
// (video_job_id, video_origin_job_id,
// video_job_event="created"|"completed"|"delivered", model_instance_id) on the
// usage report.
//
// Design:
//   - POST /v1/videos/sync: zero response-body buffering; emits media_count,
//     total output_duration_ms (count * per_clip_ms, omitted when unknown),
//     and raw media_width / media_height only on 2xx completion (endOfStream).
//     Non-2xx and mid-stream client disconnects emit nothing.
//   - POST /v1/videos: reads bounded JSON creation response (<= 64 KiB; a
//     truncated response is safely rejected with a warning log) for the native
//     task id and emits video_job_event="created" with requested parameters,
//     route, and target instance/provider metadata.
//   - GET /v1/videos/{id} (supplementary completed signal): strips
//     Accept-Encoding and observes small uncompressed JSON responses (<= 64 KiB;
//     oversized or non-JSON responses are silently skipped). Emits
//     video_job_event="completed" with actual upstream output quantities ONLY
//     when status is explicitly "completed" or "succeeded" so jobs deleted
//     shortly after completion are still metered accurately. Never reports
//     "failed" or "cancelled".
//   - GET /v1/videos/{id}/content (delivery marker): excludes
//     preview/thumbnail/spritesheet queries and partial 206 / empty 204
//     responses; uses zero-buffered streaming passthrough and emits
//     video_job_event="delivered" only on full 2xx endOfStream completion so
//     VideoUsageReconciler can still poll upstream for actual output quantities
//     and fall back to requested parameters only when the job is gone/unpollable.
//   - DELETE /v1/videos/{id}: passed through untouched with zero plugin usage
//     reports. All non-success terminal states (failed/cancelled/expired) and
//     unpolled/abandoned jobs remain owned authoritatively by the GPUStack
//     server's VideoUsageReconciler.

const (
	videoModeNone    = ""
	videoModeSync    = "sync"
	videoModeCreate  = "create"
	videoModeStatus  = "status"
	videoModeContent = "content"

	videoEventCreated   = "created"
	videoEventDelivered = "delivered"
	videoEventCompleted = "completed"

	// videoMaxUnixMilli matches the server's _MAX_UNIX_MILLI (9999-12-30 UTC).
	videoMaxUnixMilli = int64(253402128000000)

	// videoJSONResponseCap caps bytes buffered from small POST /v1/videos
	// creation and GET /v1/videos/{id} status JSON responses so a mislabelled
	// binary response cannot exhaust wasm memory.
	videoJSONResponseCap = 64 * 1024
	// videoMultipartFieldLimit bounds multipart text fields (including nested
	// JSON strings such as target/extra_params) while uploaded reference media
	// parts are skipped unread.
	videoMultipartFieldLimit = 16 * 1024
	// videoJobKeyMaxLen matches video_usage_jobs.job_key VARCHAR(255).
	videoJobKeyMaxLen = 255
	// videoDimensionMax matches 32-bit signed INTEGER columns.
	videoDimensionMax = math.MaxInt32

	videoWrappedIDPrefix = "gpustack_"
)

// videoRequestParams holds billing-relevant parameters of a video request.
// DurationMs is the per-clip requested duration in milliseconds.
type videoRequestParams struct {
	Count      int64
	DurationMs int64
	Width      int64
	Height     int64
}

// videoResponseMeta holds fields extracted from a POST /v1/videos creation
// or GET /v1/videos/{id} status JSON response.
type videoResponseMeta struct {
	ID            string
	Model         string
	Status        string
	NumOutputs    int64
	DurationMs    int64
	Width         int64
	Height        int64
	CompletedAtMs int64
}

var videoRequestFields = []string{
	"num_outputs",
	"n",
	"num_outputs_per_prompt",
	"duration_s",
	"seconds",
	"duration_seconds",
	"duration",
	"size",
	"width",
	"height",
	"fps",
	"num_frames",
	"target",
	"extra_params",
}

var videoJSONRequestPaths = []string{
	"num_outputs",
	"n",
	"num_outputs_per_prompt",
	"duration_s",
	"seconds",
	"target",
	"extra_params",
	"duration_seconds",
	"duration",
	"num_frames",
	"fps",
	"size",
	"width",
	"height",
}

// isVideoPreviewQuery reports whether a GET /v1/videos/{id}/content query
// requests a non-billable preview asset (e.g. thumbnail, spritesheet, preview).
func isVideoPreviewQuery(q url.Values) bool {
	for _, v := range q["variant"] {
		trimmed := strings.TrimSpace(v)
		if trimmed != "" && !strings.EqualFold(trimmed, "video") {
			return true
		}
	}
	for _, v := range q["preview"] {
		trimmed := strings.ToLower(strings.TrimSpace(v))
		if trimmed == "1" || trimmed == "true" || trimmed == "yes" {
			return true
		}
	}
	return false
}

// classifyVideoRequest maps an HTTP method and raw URI path to a video
// metering mode and (for GET follow-ups) the path job ID.
//
// Tracked modes:
//   - POST .../videos/sync -> (videoModeSync, "")
//   - POST .../videos -> (videoModeCreate, "")
//   - GET  .../videos/{id} -> (videoModeStatus, id)
//   - GET  .../videos/{id}/content (excluding preview variants) -> (videoModeContent, id)
//
// DELETE and all other methods/paths return (videoModeNone, "") and pass
// through untouched.
func classifyVideoRequest(method, rawURI string, suffixes []string) (string, string) {
	upperMethod := strings.ToUpper(strings.TrimSpace(method))
	if upperMethod != "POST" && upperMethod != "GET" {
		return videoModeNone, ""
	}
	u, err := url.ParseRequestURI(rawURI)
	if err != nil {
		return videoModeNone, ""
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if cleanPath == "" {
		return videoModeNone, ""
	}

	if upperMethod == "POST" {
		bestSuffix := ""
		for _, suffix := range suffixes {
			s := strings.TrimRight(suffix, "/")
			if s != "" && len(s) > len(bestSuffix) && strings.HasSuffix(cleanPath, s) {
				bestSuffix = s
			}
		}
		if bestSuffix == "" {
			return videoModeNone, ""
		}
		if strings.HasSuffix(bestSuffix, "/sync") {
			return videoModeSync, ""
		}
		return videoModeCreate, ""
	}

	// GET follow-up matching: <suffix>/<id> or <suffix>/<id>/content.
	bestMode := videoModeNone
	bestID := ""
	bestSuffixLen := 0
	for _, suffix := range suffixes {
		s := strings.TrimRight(suffix, "/")
		if s == "" || strings.HasSuffix(s, "/sync") {
			continue
		}
		needle := s + "/"
		idx := strings.LastIndex(cleanPath, needle)
		if idx < 0 {
			continue
		}
		rest := cleanPath[idx+len(needle):]
		if rest == "" {
			continue
		}
		if strings.HasSuffix(rest, "/content") {
			jobID := rest[:len(rest)-len("/content")]
			if jobID == "" || jobID == "sync" || strings.Contains(jobID, "/") {
				continue
			}
			if isVideoPreviewQuery(u.Query()) {
				return videoModeNone, ""
			}
			if len(s) > bestSuffixLen {
				bestMode = videoModeContent
				bestID = jobID
				bestSuffixLen = len(s)
			}
		} else if !strings.Contains(rest, "/") {
			if rest == "sync" {
				continue
			}
			if len(s) > bestSuffixLen {
				bestMode = videoModeStatus
				bestID = rest
				bestSuffixLen = len(s)
			}
		}
	}
	return bestMode, bestID
}

// stripWrappedVideoID defensively removes a self-routing prefix
// (`gpustack_<route>-<target>_<origin>`) if the caller or an upstream left one
// on the ID.
func stripWrappedVideoID(id string) string {
	id = strings.TrimSpace(id)
	if !strings.HasPrefix(id, videoWrappedIDPrefix) {
		return id
	}
	rest := id[len(videoWrappedIDPrefix):]
	sep := strings.IndexByte(rest, '_')
	if sep <= 0 || sep == len(rest)-1 {
		return id
	}
	return rest[sep+1:]
}

// stableVideoTarget derives a stable target namespace token from Envoy's
// cluster_name (e.g. "inst-42" or "provider-5") instead of the raw FQDN so the
// ledger key does not depend on cluster transport suffixes (.static / .dns).
func stableVideoTarget(clusterName string) string {
	if instID := parseModelInstanceID(clusterName); instID != nil {
		return fmt.Sprintf("inst-%d", *instID)
	}
	if _, provID := parseClusterName(clusterName); provID != nil {
		return fmt.Sprintf("provider-%d", *provID)
	}
	fqdn := extractClusterFQDN(clusterName)
	for _, suffix := range []string{".static", ".dns", ".internal"} {
		if strings.HasSuffix(fqdn, suffix) {
			return strings.TrimSuffix(fqdn, suffix)
		}
	}
	return fqdn
}

// buildVideoJobKey builds a deterministic deduplication key for a newly
// created async video job, scoped by route, stable target, and native job ID
// (never user_id or access_key).
func buildVideoJobKey(modelRouteID *int64, clusterName, originVideoID string) string {
	origin := stripWrappedVideoID(originVideoID)
	if origin == "" {
		return ""
	}
	var routeID int64
	if modelRouteID != nil {
		routeID = *modelRouteID
	}
	target := stableVideoTarget(clusterName)
	raw := fmt.Sprintf("%d:%s:%s", routeID, target, origin)
	if len(raw) <= videoJobKeyMaxLen {
		return raw
	}
	sum := sha256.Sum256([]byte(raw))
	return fmt.Sprintf("%d:sha256:%s", routeID, hex.EncodeToString(sum[:]))
}

func parsePositiveVideoFloat(raw gjson.Result) (float64, bool) {
	switch raw.Type {
	case gjson.Number:
		f := raw.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			return 0, false
		}
		return f, true
	case gjson.String:
		s := strings.TrimSpace(raw.String())
		if s == "" {
			return 0, false
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			return 0, false
		}
		return f, true
	}
	return 0, false
}

func secondsToMs(seconds float64) int64 {
	ms := math.Round(seconds * 1000.0)
	if math.IsNaN(ms) || ms <= 0 {
		return 0
	}
	if ms >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(ms)
}

func parsePositiveVideoInt(raw gjson.Result) int64 {
	switch raw.Type {
	case gjson.Number:
		f := raw.Float()
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 1 || f != math.Trunc(f) {
			return 0
		}
		if f >= float64(math.MaxInt64) {
			return math.MaxInt64
		}
		return int64(f)
	case gjson.String:
		v, err := strconv.ParseInt(strings.TrimSpace(raw.String()), 10, 64)
		if err != nil || v < 1 {
			return 0
		}
		return v
	}
	return 0
}

func boundedVideoDim(v int64) int64 {
	if v <= 0 || v > videoDimensionMax {
		return 0
	}
	return v
}

func parseShortEdgeAspectRatio(shortEdgeRaw, ratioRaw gjson.Result) (int64, int64, bool) {
	edge := boundedVideoDim(parsePositiveVideoInt(shortEdgeRaw))
	if edge <= 0 || ratioRaw.Type != gjson.String {
		return 0, 0, false
	}
	ratio := strings.TrimSpace(ratioRaw.String())
	if ratio == "" || strings.EqualFold(ratio, "auto") {
		return 0, 0, false
	}
	left, right, ok := strings.Cut(ratio, ":")
	if !ok {
		return 0, 0, false
	}
	rw, errW := strconv.ParseFloat(strings.TrimSpace(left), 64)
	rh, errH := strconv.ParseFloat(strings.TrimSpace(right), 64)
	if errW != nil || errH != nil || math.IsNaN(rw) || math.IsNaN(rh) || math.IsInf(rw, 0) || math.IsInf(rh, 0) || rw <= 0 || rh <= 0 {
		return 0, 0, false
	}
	var w, h int64
	if rw >= rh {
		h = edge
		w = int64(math.Round(float64(edge) * rw / rh))
	} else {
		w = edge
		h = int64(math.Round(float64(edge) * rh / rw))
	}
	w = boundedVideoDim(w)
	h = boundedVideoDim(h)
	return w, h, w > 0 && h > 0
}

func resolveVideoDimensions(sizeRaw, widthRaw, heightRaw gjson.Result) (int64, int64, bool) {
	var w, h int64
	if sizeRaw.Type == gjson.String {
		if sw, sh, ok := parseImageSize(sizeRaw.String()); ok {
			w, h = boundedVideoDim(sw), boundedVideoDim(sh)
		}
	}
	if ew := boundedVideoDim(parsePositiveVideoInt(widthRaw)); ew > 0 {
		w = ew
	}
	if eh := boundedVideoDim(parsePositiveVideoInt(heightRaw)); eh > 0 {
		h = eh
	}
	if w <= 0 || h <= 0 {
		return 0, 0, false
	}
	return w, h, true
}

// resolveNestedJSONMapping coerces a JSON object or JSON-encoded object string
// (up to videoMultipartFieldLimit bytes) into a gjson.Result object, matching
// the server's _as_mapping helper.
func resolveNestedJSONMapping(raw gjson.Result) gjson.Result {
	if raw.IsObject() {
		return raw
	}
	if raw.Type == gjson.String {
		s := strings.TrimSpace(raw.String())
		if len(s) > 0 && len(s) <= videoMultipartFieldLimit && gjson.Valid(s) {
			parsed := gjson.Parse(s)
			if parsed.IsObject() {
				return parsed
			}
		}
	}
	return gjson.Result{}
}

// parseVideoRequestJSON extracts video metering parameters in one read-only
// scan over body without copying large inline base64 strings (e.g. H3
// conditions). Supports both object and JSON-encoded string forms for `target`
// and `extra_params`.
func parseVideoRequestJSON(body []byte) videoRequestParams {
	if len(body) == 0 {
		return videoRequestParams{Count: 1}
	}
	bodyJSON := unsafe.String(unsafe.SliceData(body), len(body))
	res := gjson.GetMany(bodyJSON, videoJSONRequestPaths...)

	targetRes := resolveNestedJSONMapping(res[5])
	extraRes := resolveNestedJSONMapping(res[6])

	count := parsePositiveVideoInt(res[0])
	if count <= 0 {
		count = parsePositiveVideoInt(res[1])
	}
	if count <= 0 {
		count = parsePositiveVideoInt(res[2])
	}
	if count <= 0 {
		count = 1
	}

	var durationMs int64
	for _, candidate := range []gjson.Result{
		res[3],
		res[4],
		targetRes.Get("duration_seconds"),
		extraRes.Get("duration_seconds"),
		extraRes.Get("duration"),
		res[7],
		res[8],
	} {
		if secs, ok := parsePositiveVideoFloat(candidate); ok {
			durationMs = secondsToMs(secs)
			break
		}
	}
	if durationMs == 0 {
		frames, okF := parsePositiveVideoFloat(res[9])
		if !okF && extraRes.Exists() {
			frames, okF = parsePositiveVideoFloat(extraRes.Get("num_frames"))
		}
		fps, okFPS := parsePositiveVideoFloat(res[10])
		if !okFPS && extraRes.Exists() {
			fps, okFPS = parsePositiveVideoFloat(extraRes.Get("fps"))
		}
		if okF && okFPS {
			durationMs = secondsToMs(frames / fps)
		}
	}

	w, h, ok := resolveVideoDimensions(res[11], res[12], res[13])
	if !ok && extraRes.Exists() {
		w, h, ok = resolveVideoDimensions(extraRes.Get("size"), extraRes.Get("width"), extraRes.Get("height"))
	}
	if !ok && targetRes.Exists() {
		w, h, _ = parseShortEdgeAspectRatio(targetRes.Get("short_edge"), targetRes.Get("aspect_ratio"))
	}

	return videoRequestParams{
		Count:      count,
		DurationMs: durationMs,
		Width:      w,
		Height:     h,
	}
}

// videoRequestFromMultipart parses video metering parameters from extracted
// multipart text fields (nested JSON strings in target / extra_params are
// parsed safely up to videoMultipartFieldLimit).
func videoRequestFromMultipart(fields map[string]string) videoRequestParams {
	strResult := func(key string) gjson.Result {
		v, ok := fields[key]
		if !ok || v == "" {
			return gjson.Result{}
		}
		return gjson.Result{Type: gjson.String, Str: v}
	}

	targetRes := resolveNestedJSONMapping(strResult("target"))
	extraRes := resolveNestedJSONMapping(strResult("extra_params"))

	count := parsePositiveVideoInt(strResult("num_outputs"))
	if count <= 0 {
		count = parsePositiveVideoInt(strResult("n"))
	}
	if count <= 0 {
		count = parsePositiveVideoInt(strResult("num_outputs_per_prompt"))
	}
	if count <= 0 {
		count = 1
	}

	var durationMs int64
	for _, candidate := range []gjson.Result{
		strResult("duration_s"),
		strResult("seconds"),
		targetRes.Get("duration_seconds"),
		extraRes.Get("duration_seconds"),
		extraRes.Get("duration"),
		strResult("duration_seconds"),
		strResult("duration"),
	} {
		if secs, ok := parsePositiveVideoFloat(candidate); ok {
			durationMs = secondsToMs(secs)
			break
		}
	}
	if durationMs == 0 {
		frames, okF := parsePositiveVideoFloat(strResult("num_frames"))
		if !okF && extraRes.Exists() {
			frames, okF = parsePositiveVideoFloat(extraRes.Get("num_frames"))
		}
		fps, okFPS := parsePositiveVideoFloat(strResult("fps"))
		if !okFPS && extraRes.Exists() {
			fps, okFPS = parsePositiveVideoFloat(extraRes.Get("fps"))
		}
		if okF && okFPS {
			durationMs = secondsToMs(frames / fps)
		}
	}

	w, h, ok := resolveVideoDimensions(strResult("size"), strResult("width"), strResult("height"))
	if !ok && extraRes.Exists() {
		w, h, ok = resolveVideoDimensions(extraRes.Get("size"), extraRes.Get("width"), extraRes.Get("height"))
	}
	if !ok && targetRes.Exists() {
		w, h, _ = parseShortEdgeAspectRatio(targetRes.Get("short_edge"), targetRes.Get("aspect_ratio"))
	}

	return videoRequestParams{
		Count:      count,
		DurationMs: durationMs,
		Width:      w,
		Height:     h,
	}
}

// videoResponseBuffer accumulates at most videoJSONResponseCap bytes of a
// small POST /v1/videos creation JSON response.
type videoResponseBuffer struct {
	buf       []byte
	truncated bool
}

func (b *videoResponseBuffer) Feed(chunk []byte) {
	if b.truncated || len(chunk) == 0 {
		return
	}
	rem := videoJSONResponseCap - len(b.buf)
	if len(chunk) > rem {
		b.buf = append(b.buf, chunk[:rem]...)
		b.truncated = true
		return
	}
	b.buf = append(b.buf, chunk...)
}

func parseVideoTimestampMs(raw gjson.Result) int64 {
	if !raw.Exists() || raw.Type == gjson.Null || raw.Type == gjson.True || raw.Type == gjson.False {
		return 0
	}
	toBoundedMs := func(v float64) int64 {
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return 0
		}
		var ms float64
		if v < 100_000_000_000 {
			ms = math.Round(v * 1000.0)
		} else {
			ms = math.Round(v)
		}
		if math.IsNaN(ms) || math.IsInf(ms, 0) || ms <= 0 || ms > float64(videoMaxUnixMilli) {
			return 0
		}
		return int64(ms)
	}
	switch raw.Type {
	case gjson.Number:
		return toBoundedMs(raw.Float())
	case gjson.String:
		s := strings.TrimSpace(raw.String())
		if s == "" {
			return 0
		}
		if v, err := strconv.ParseFloat(s, 64); err == nil {
			return toBoundedMs(v)
		}
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
			if t, err := time.Parse(layout, s); err == nil {
				ms := t.UnixMilli()
				if ms > 0 && ms <= videoMaxUnixMilli {
					return ms
				}
				return 0
			}
		}
	}
	return 0
}

// Parse extracts metadata from a complete JSON response. If the response
// exceeded videoJSONResponseCap and was truncated, Parse refuses to parse
// partial tokens and returns an empty videoResponseMeta.
func (b *videoResponseBuffer) Parse() videoResponseMeta {
	if b.truncated || len(b.buf) == 0 {
		return videoResponseMeta{}
	}
	bodyJSON := unsafe.String(unsafe.SliceData(b.buf), len(b.buf))
	res := gjson.GetMany(
		bodyJSON,
		"id",
		"model",
		"num_outputs",
		"duration_s",
		"seconds",
		"duration_seconds",
		"duration",
		"size",
		"width",
		"height",
		"data",
		"status",
		"completed_at",
		"finished_at",
	)
	numOutputs := parsePositiveVideoInt(res[2])
	if numOutputs == 0 && res[10].IsArray() {
		if n := int64(len(res[10].Array())); n > 0 {
			numOutputs = n
		}
	}
	meta := videoResponseMeta{
		ID:         strings.TrimSpace(res[0].String()),
		Model:      strings.TrimSpace(res[1].String()),
		Status:     strings.TrimSpace(res[11].String()),
		NumOutputs: numOutputs,
	}
	for _, idx := range []int{3, 4, 5, 6} {
		if secs, ok := parsePositiveVideoFloat(res[idx]); ok {
			meta.DurationMs = secondsToMs(secs)
			break
		}
	}
	if w, h, ok := resolveVideoDimensions(res[7], res[8], res[9]); ok {
		meta.Width, meta.Height = w, h
	}
	for _, idx := range []int{12, 13} {
		if ms := parseVideoTimestampMs(res[idx]); ms > 0 {
			meta.CompletedAtMs = ms
			break
		}
	}
	return meta
}

func isFullVideoContent2xx(ctx wrapper.HttpContext) bool {
	code, ok := ctx.GetContext(ResponseStatusCodeKey).(int)
	if !ok {
		return false
	}
	// Exclude 204 No Content (empty) and 206 Partial Content (Range probes/scrubbing).
	return code >= 200 && code < 300 && code != 204 && code != 206
}

func isIdentityContentEncoding(ce string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(ce))
	return trimmed == "" || trimmed == "identity"
}

// prepareVideoResponse configures response handling for tracked video endpoints:
//   - /v1/videos/sync and /v1/videos/{id}/content use zero-buffered streaming
//     passthrough so mid-stream client disconnects never meter;
//   - POST /v1/videos and GET /v1/videos/{id} observe small uncompressed JSON
//     responses through a bounded 64 KiB buffer.
func prepareVideoResponse(ctx wrapper.HttpContext, mode string) types.Action {
	switch mode {
	case videoModeSync:
		if !is2xx(ctx) {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		if !ctx.HasResponseBody() {
			ctx.SetContext(ResponseCompletedKey, true)
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		ctx.SetContext(MediaPassthroughStreamKey, true)
		return types.ActionContinue
	case videoModeContent:
		if !isFullVideoContent2xx(ctx) || !ctx.HasResponseBody() {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		ctx.SetContext(MediaPassthroughStreamKey, true)
		return types.ActionContinue
	case videoModeCreate, videoModeStatus:
		ct, _ := proxywasm.GetHttpResponseHeader("content-type")
		if mode == videoModeCreate {
			ctx.SetContext(VideoResponseContentTypeKey, ct)
		}
		if !is2xx(ctx) || !ctx.HasResponseBody() || ctx.IsBinaryResponseBody() {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		if !strings.Contains(strings.ToLower(ct), "application/json") {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		if ce, _ := proxywasm.GetHttpResponseHeader("content-encoding"); !isIdentityContentEncoding(ce) {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		ctx.SetContext(VideoResponseBufKey, &videoResponseBuffer{})
		return types.ActionContinue
	default:
		ctx.DontReadResponseBody()
		return types.ActionContinue
	}
}

func setOptionalMediaDims(m *ModelUsageMetrics, w, h int64) {
	if w > 0 && h > 0 {
		wc, hc := w, h
		m.MediaWidth = &wc
		m.MediaHeight = &hc
	}
}

// applyVideoReport populates generic media fields (and async creation or
// supplementary completion metadata) and returns whether the report should be
// posted to the server.
func applyVideoReport(
	m *ModelUsageMetrics,
	ctx wrapper.HttpContext,
	mode, clusterName string,
	modelRouteID *int64,
	completed bool,
) bool {
	params, ok := ctx.GetContext(VideoRequestParamsKey).(videoRequestParams)
	if !ok {
		params = videoRequestParams{Count: 1}
	}
	var resp videoResponseMeta
	var truncated bool
	if buf, ok := ctx.GetContext(VideoResponseBufKey).(*videoResponseBuffer); ok {
		truncated = buf.truncated
		resp = buf.Parse()
	}
	if m.Model == "" && resp.Model != "" {
		m.Model = resp.Model
	}

	switch mode {
	case videoModeSync:
		if !completed || !is2xx(ctx) {
			return false
		}
		count := params.Count
		if count < 1 {
			count = 1
		}
		totalMs := saturatingMul(count, params.DurationMs)
		m.Completed = true
		m.MediaCount = &count
		if totalMs > 0 {
			m.OutputDurationMs = &totalMs
		}
		setOptionalMediaDims(m, params.Width, params.Height)
		return true

	case videoModeCreate:
		if !is2xx(ctx) {
			return false
		}
		if resp.ID == "" {
			respCT := ctx.GetStringContext(VideoResponseContentTypeKey, "")
			statusCode, _ := ctx.GetContext(ResponseStatusCodeKey).(int)
			proxywasm.LogWarnf(
				"video create response rejected (missing job id; job will not enter ledger): truncated=%v content_type=%q status=%d",
				truncated,
				respCT,
				statusCode,
			)
			return false
		}
		originID := stripWrappedVideoID(resp.ID)
		jobKey := buildVideoJobKey(modelRouteID, clusterName, originID)
		if jobKey == "" {
			return false
		}
		count := params.Count
		if resp.NumOutputs > 0 {
			count = resp.NumOutputs
		}
		if count < 1 {
			count = 1
		}
		perClipMs := params.DurationMs
		if resp.DurationMs > 0 {
			perClipMs = resp.DurationMs
		}
		totalMs := saturatingMul(count, perClipMs)
		w, h := params.Width, params.Height
		if resp.Width > 0 && resp.Height > 0 {
			w, h = resp.Width, resp.Height
		}
		event := videoEventCreated
		m.Completed = true
		m.MediaCount = &count
		if totalMs > 0 {
			m.OutputDurationMs = &totalMs
		}
		setOptionalMediaDims(m, w, h)
		m.VideoJobID = &jobKey
		m.VideoOriginJobID = &originID
		m.ModelInstanceID = parseModelInstanceID(clusterName)
		m.VideoJobEvent = &event
		return true

	case videoModeStatus:
		if !completed || !is2xx(ctx) {
			return false
		}
		// Only emit a supplementary completed signal; failed/cancelled/pending
		// and truncated responses are skipped and left to VideoUsageReconciler.
		if !strings.EqualFold(resp.Status, "completed") && !strings.EqualFold(resp.Status, "succeeded") {
			return false
		}
		rawID := resp.ID
		if rawID == "" {
			rawID = ctx.GetStringContext(VideoPathJobIDKey, "")
		}
		originID := stripWrappedVideoID(rawID)
		jobKey := buildVideoJobKey(modelRouteID, clusterName, originID)
		if jobKey == "" {
			return false
		}
		event := videoEventCompleted
		m.Completed = true
		if resp.NumOutputs > 0 {
			cnt := resp.NumOutputs
			m.MediaCount = &cnt
			if resp.DurationMs > 0 {
				totalMs := saturatingMul(cnt, resp.DurationMs)
				m.OutputDurationMs = &totalMs
			}
		} else if resp.DurationMs > 0 {
			// Per-clip duration without explicit output count; server multiplies
			// by the ledger's requested_count.
			perClipMs := resp.DurationMs
			m.OutputDurationMs = &perClipMs
		}
		setOptionalMediaDims(m, resp.Width, resp.Height)
		if resp.CompletedAtMs > 0 {
			m.CompletedAt = resp.CompletedAtMs
		}
		m.VideoJobID = &jobKey
		m.VideoOriginJobID = &originID
		m.ModelInstanceID = parseModelInstanceID(clusterName)
		m.VideoJobEvent = &event
		proxywasm.LogDebugf("video %s event emitted: job_key=%s origin_id=%s cluster=%s", event, jobKey, originID, clusterName)
		return true

	case videoModeContent:
		if !completed || !isFullVideoContent2xx(ctx) {
			return false
		}
		originID := stripWrappedVideoID(ctx.GetStringContext(VideoPathJobIDKey, ""))
		jobKey := buildVideoJobKey(modelRouteID, clusterName, originID)
		if jobKey == "" {
			return false
		}
		event := videoEventDelivered
		m.Completed = true
		m.VideoJobID = &jobKey
		m.VideoOriginJobID = &originID
		m.ModelInstanceID = parseModelInstanceID(clusterName)
		m.VideoJobEvent = &event
		proxywasm.LogDebugf("video %s event emitted: job_key=%s origin_id=%s cluster=%s", event, jobKey, originID, clusterName)
		return true
	}
	return false
}
