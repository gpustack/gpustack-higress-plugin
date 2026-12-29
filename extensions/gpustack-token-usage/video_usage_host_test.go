package main

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

var videoHostConfig = json.RawMessage(`{
	"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"}
}`)

type videoExchange struct {
	clusterName string
	method      string
	path        string
	contentType string
	reqHeaders  [][2]string
	body        []byte
	streamReq   bool
	status      string
	respHeaders [][2]string
	respChunks  [][]byte
	// disconnectMidStream delivers respChunks with endOfStream=false to simulate
	// a client disconnecting before the response completes.
	disconnectMidStream bool
}

func runVideoExchange(t *testing.T, x videoExchange) []gjson.Result {
	t.Helper()
	host, status := wasmtest.NewTestHost(videoHostConfig)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	defer host.Reset()
	host.InitHttp()
	clusterName := x.clusterName
	if clusterName == "" {
		clusterName = "outbound|80||model-7-42.static"
	}
	if err := host.SetClusterName(clusterName); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"route_name"}, []byte("ai-route-route-21.internal")); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80")); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream")); err != nil {
		t.Fatal(err)
	}

	reqHeaders := [][2]string{
		{":authority", "gateway"},
		{":method", x.method},
		{":path", x.path},
		{"accept-encoding", "gzip"},
	}
	if x.contentType != "" {
		reqHeaders = append(reqHeaders, [2]string{"content-type", x.contentType})
	}
	reqHeaders = append(reqHeaders, x.reqHeaders...)

	host.CallOnHttpRequestHeaders(reqHeaders)
	if len(x.body) > 0 {
		if x.streamReq {
			for i := 0; i < len(x.body); i += 4096 {
				end := i + 4096
				if end > len(x.body) {
					end = len(x.body)
				}
				host.CallOnHttpStreamingRequestBody(x.body[i:end], end == len(x.body))
			}
		} else {
			host.CallOnHttpRequestBody(x.body)
		}
	}

	respHeaders := append([][2]string{{":status", x.status}}, x.respHeaders...)
	host.CallOnHttpResponseHeaders(respHeaders, wasmtest.WithEndOfStream(len(x.respChunks) == 0))
	for i, chunk := range x.respChunks {
		eos := i == len(x.respChunks)-1 && !x.disconnectMidStream
		host.CallOnHttpStreamingResponseBody(chunk, eos)
	}
	host.CompleteHttp()

	callouts := drainPendingReports(t, host)
	reports := make([]gjson.Result, 0, len(callouts))
	for _, c := range callouts {
		reports = append(reports, firstReport(t, c.Body))
	}
	return reports
}

func TestVideoSyncThroughHost(t *testing.T) {
	// Multipart upload with a large reference image skipped unread and a binary mp4 response.
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "minimax-h3")
	_ = mw.WriteField("seconds", "5")
	_ = mw.WriteField("n", "2")
	_ = mw.WriteField("width", "768")
	_ = mw.WriteField("height", "1344")
	part, _ := mw.CreateFormFile("input_reference", "ref.png")
	_, _ = part.Write([]byte(strings.Repeat("PNGDATA", 10000)))
	_ = mw.Close()

	reports := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/videos/sync",
		contentType: mw.FormDataContentType(),
		body:        body.Bytes(),
		streamReq:   true,
		status:      "200",
		respHeaders: [][2]string{{"content-type", "video/mp4"}},
		respChunks:  [][]byte{[]byte("ftypmp42binary")},
	})
	if len(reports) != 1 {
		t.Fatalf("got %d reports; want 1", len(reports))
	}
	r := reports[0]
	if r.Get("media_count").Int() != 2 || r.Get("output_duration_ms").Int() != 10000 {
		t.Fatalf("unexpected sync quantities: %s", r.Raw)
	}
	if r.Get("media_width").Int() != 768 || r.Get("media_height").Int() != 1344 {
		t.Fatalf("unexpected sync dimensions: %s", r.Raw)
	}
	if r.Get("video_job_event").Exists() || r.Get("estimated_input_token").Exists() {
		t.Fatalf("unexpected extra fields on sync video report: %s", r.Raw)
	}

	// Failed sync video emits no report.
	failed := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/videos/sync",
		contentType: "application/json",
		body:        []byte(`{"model":"minimax-h3","seconds":5}`),
		status:      "500",
		respHeaders: [][2]string{{"content-type", "application/json"}},
		respChunks:  [][]byte{[]byte(`{"error":"oom"}`)},
	})
	if len(failed) != 0 {
		t.Fatalf("failed sync video emitted %d reports; want 0", len(failed))
	}

	// Client disconnect mid-stream emits no report (zero-buffered endOfStream check).
	disconnected := runVideoExchange(t, videoExchange{
		method:              "POST",
		path:                "/v1/videos/sync",
		contentType:         "application/json",
		body:                []byte(`{"model":"minimax-h3","seconds":5}`),
		status:              "200",
		respHeaders:         [][2]string{{"content-type", "video/mp4"}},
		respChunks:          [][]byte{[]byte("partial-mp4")},
		disconnectMidStream: true,
	})
	if len(disconnected) != 0 {
		t.Fatalf("disconnected sync video emitted %d reports; want 0", len(disconnected))
	}
}

func TestVideoAsyncCreateAndSupplementaryCompletedThroughHost(t *testing.T) {
	// 1. POST /v1/videos -> created event with generic physical-unit fields and stable job_key.
	created := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/videos",
		contentType: "application/json",
		body:        []byte(`{"model":"minimax-h3","seconds":5,"n":2,"size":"1280x720"}`),
		status:      "200",
		respHeaders: [][2]string{{"content-type", "application/json"}},
		respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"queued"}`)},
	})
	if len(created) != 1 {
		t.Fatalf("POST /v1/videos got %d reports; want 1", len(created))
	}
	r := created[0]
	if r.Get("video_job_event").String() != "created" || r.Get("video_job_id").String() != "21:inst-42:vid_42" {
		t.Fatalf("bad create report: %s", r.Raw)
	}
	if r.Get("media_count").Int() != 2 || r.Get("output_duration_ms").Int() != 10000 {
		t.Fatalf("bad create quantities: %s", r.Raw)
	}
	if r.Get("media_width").Int() != 1280 || r.Get("media_height").Int() != 720 {
		t.Fatalf("bad create dimensions: %s", r.Raw)
	}
	if r.Get("video_origin_job_id").String() != "vid_42" || r.Get("model_instance_id").Int() != 42 {
		t.Fatalf("expected origin_job_id=vid_42 and model_instance_id=42, got: %s", r.Raw)
	}

	// 2. Oversized POST /v1/videos response (> 64 KiB) is safely rejected (0 reports).
	oversized := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/videos",
		contentType: "application/json",
		body:        []byte(`{"model":"minimax-h3","seconds":5}`),
		status:      "200",
		respHeaders: [][2]string{{"content-type", "application/json"}},
		respChunks:  [][]byte{[]byte(`{"id":"vid_big","pad":"` + strings.Repeat("a", videoJSONResponseCap+128) + `"}`)},
	})
	if len(oversized) != 0 {
		t.Fatalf("truncated create response emitted %d reports; want 0", len(oversized))
	}

	// 3. GET /v1/videos/{id} with status=completed emits a supplementary completed signal
	// matching the created job_key and actual output quantities.
	statusCompleted := runVideoExchange(t, videoExchange{
		method:      "GET",
		path:        "/v1/videos/vid_42",
		status:      "200",
		respHeaders: [][2]string{{"content-type", "application/json"}},
		respChunks:  [][]byte{[]byte(`{"id":"vid_42","model":"minimax-h3","status":"completed","duration_s":5.04,"num_outputs":2,"size":"1920x1080","completed_at":1700000123}`)},
	})
	if len(statusCompleted) != 1 {
		t.Fatalf("GET completed status got %d reports; want 1", len(statusCompleted))
	}
	sc := statusCompleted[0]
	if sc.Get("video_job_event").String() != "completed" || sc.Get("video_job_id").String() != "21:inst-42:vid_42" {
		t.Fatalf("bad status completed report: %s", sc.Raw)
	}
	if sc.Get("media_count").Int() != 2 || sc.Get("output_duration_ms").Int() != 10080 {
		t.Fatalf("bad status completed quantities: %s", sc.Raw)
	}
	if sc.Get("media_width").Int() != 1920 || sc.Get("media_height").Int() != 1080 {
		t.Fatalf("bad status completed dimensions: %s", sc.Raw)
	}
	if sc.Get("completed_at").Int() != 1700000123000 || sc.Get("upstream_response_id").Exists() {
		t.Fatalf("bad status completed metadata: %s", sc.Raw)
	}

	// 4. GET /v1/videos/{wrapped_id} with status=succeeded and no explicit num_outputs
	// sends per-clip output_duration_ms (server multiplies by requested_count) and strips prefix.
	statusSucceeded := runVideoExchange(t, videoExchange{
		method:      "GET",
		path:        "/v1/videos/gpustack_21-42_vid_42",
		status:      "200",
		respHeaders: [][2]string{{"content-type", "application/json"}},
		respChunks:  [][]byte{[]byte(`{"status":"succeeded","seconds":6}`)},
	})
	if len(statusSucceeded) != 1 {
		t.Fatalf("GET succeeded status got %d reports; want 1", len(statusSucceeded))
	}
	ss := statusSucceeded[0]
	if ss.Get("video_job_event").String() != "completed" || ss.Get("video_job_id").String() != "21:inst-42:vid_42" {
		t.Fatalf("bad wrapped status report: %s", ss.Raw)
	}
	if ss.Get("media_count").Exists() || ss.Get("output_duration_ms").Int() != 6000 {
		t.Fatalf("expected per-clip output_duration_ms=6000 without media_count, got: %s", ss.Raw)
	}

	// 5. Full non-preview GET /v1/videos/{id}/content (200 endOfStream) emits a
	// zero-buffered delivered marker without overriding quantities so the server
	// reconciler can still poll upstream for actuals (and fall back on 404).
	contentDelivered := runVideoExchange(t, videoExchange{
		method:      "GET",
		path:        "/v1/videos/vid_42/content",
		status:      "200",
		respHeaders: [][2]string{{"content-type", "video/mp4"}},
		respChunks:  [][]byte{[]byte("ftypmp42"), []byte("full-video-bytes")},
	})
	if len(contentDelivered) != 1 {
		t.Fatalf("GET full /content got %d reports; want 1", len(contentDelivered))
	}
	cc := contentDelivered[0]
	if cc.Get("video_job_event").String() != "delivered" || cc.Get("video_job_id").String() != "21:inst-42:vid_42" {
		t.Fatalf("bad content delivered report: %s", cc.Raw)
	}
	if cc.Get("media_count").Exists() || cc.Get("output_duration_ms").Exists() {
		t.Fatalf("/content should not fabricate quantities, got: %s", cc.Raw)
	}

	// 6. Non-completed status, failed/cancelled status, truncated/compressed status,
	// preview /content, partial 206 / empty 204 / disconnected /content, and ALL
	// DELETE requests MUST emit zero plugin reports.
	silentFollowups := []videoExchange{
		{
			method:      "GET",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "application/json"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"in_progress"}`)},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "application/json"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"failed"}`)},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "application/json"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"cancelled"}`)},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42",
			status:      "500",
			respHeaders: [][2]string{{"content-type", "application/json"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"completed"}`)},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "application/json"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"completed","pad":"` + strings.Repeat("z", videoJSONResponseCap+64) + `"}`)},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "application/json"}, {"content-encoding", "gzip"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"completed"}`)},
		},
		{
			method:              "GET",
			path:                "/v1/videos/vid_42/content",
			status:              "200",
			respHeaders:         [][2]string{{"content-type", "video/mp4"}},
			respChunks:          [][]byte{[]byte("partial-mp4")},
			disconnectMidStream: true,
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42/content",
			status:      "206",
			respHeaders: [][2]string{{"content-type", "video/mp4"}},
			respChunks:  [][]byte{[]byte("range-probe")},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42/content",
			status:      "204",
			respHeaders: nil,
			respChunks:  nil,
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42/content?variant=preview",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "video/mp4"}},
			respChunks:  [][]byte{[]byte("preview-bytes")},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42/content?variant=thumbnail",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "image/jpeg"}},
			respChunks:  [][]byte{[]byte("thumb-bytes")},
		},
		{
			method:      "GET",
			path:        "/v1/videos/vid_42/content?variant=spritesheet",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "image/jpeg"}},
			respChunks:  [][]byte{[]byte("sprite-bytes")},
		},
		{
			method:      "DELETE",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "application/json"}},
			respChunks:  [][]byte{[]byte(`{"id":"vid_42","status":"cancelled"}`)},
		},
		{
			method:      "DELETE",
			path:        "/v1/videos/vid_42",
			status:      "204",
			respHeaders: nil,
			respChunks:  nil,
		},
		{
			method:      "DELETE",
			path:        "/v1/videos/vid_42",
			status:      "200",
			respHeaders: [][2]string{{"content-type", "text/plain"}},
			respChunks:  [][]byte{[]byte("deleted")},
		},
	}
	for _, ex := range silentFollowups {
		got := runVideoExchange(t, ex)
		if len(got) != 0 {
			t.Fatalf("follow-up %s %s (status=%s) emitted %d reports; want 0 (%+v)", ex.method, ex.path, ex.status, len(got), got)
		}
	}
}
