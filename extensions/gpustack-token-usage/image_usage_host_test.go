package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"mime/multipart"
	"strings"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// These drive the plugin through the host emulator, request headers to
// stream done, and assert on the report it POSTs: the image fields only
// mean something together with the phase wiring (path match, body read or
// not, completion, status capture).

var imageHostConfig = json.RawMessage(`{
	"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"}
}`)

type imageExchange struct {
	path        string
	contentType string
	body        []byte
	status      string
	// respHeaders are added to :status; a content-type is set by default.
	respHeaders [][2]string
	// chunks of the response body; nil for a header-only response.
	chunks [][]byte
	// abandon stops before end-of-stream, as a client disconnect does.
	abandon bool
}

func runImageExchange(t *testing.T, x imageExchange) gjson.Result {
	t.Helper()
	host, status := wasmtest.NewTestHost(imageHostConfig)
	if status != types.OnPluginStartStatusOK {
		t.Fatalf("plugin start: %v", status)
	}
	defer host.Reset()
	host.InitHttp()
	if err := host.SetClusterName("outbound|80||model-7-flux.static"); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80")); err != nil {
		t.Fatal(err)
	}
	if err := host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream")); err != nil {
		t.Fatal(err)
	}

	host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"},
		{":method", "POST"},
		{":path", x.path},
		{"content-type", x.contentType},
		{"accept-encoding", "gzip"},
	})
	host.CallOnHttpRequestBody(x.body)

	respHeaders := append([][2]string{{":status", x.status}}, x.respHeaders...)
	host.CallOnHttpResponseHeaders(respHeaders, wasmtest.WithEndOfStream(x.chunks == nil))
	for i, chunk := range x.chunks {
		last := i == len(x.chunks)-1 && !x.abandon
		host.CallOnHttpStreamingResponseBody(chunk, last)
	}
	host.CompleteHttp()

	callouts := host.GetHttpCalloutAttributes()
	if len(callouts) != 1 {
		t.Fatalf("got %d usage reports; want 1", len(callouts))
	}
	return gjson.ParseBytes(callouts[0].Body)
}

func jsonType() [][2]string { return [][2]string{{"content-type", "application/json"}} }
func sseType() [][2]string  { return [][2]string{{"content-type", "text/event-stream"}} }

func assertImageReport(t *testing.T, report gjson.Result, count, pixels int64) {
	t.Helper()
	if !report.Get("image_count").Exists() || !report.Get("image_pixel_count").Exists() {
		t.Fatalf("report lacks image fields: %s", report.Raw)
	}
	if got := report.Get("image_count").Int(); got != count {
		t.Errorf("image_count = %d; want %d (report %s)", got, count, report.Raw)
	}
	if got := report.Get("image_pixel_count").Int(); got != pixels {
		t.Errorf("image_pixel_count = %d; want %d", got, pixels)
	}
	// Image generation has no token usage, so the report carries nothing
	// a consumer could read as tokens: not this plugin's own estimate,
	// and not the byte / chunk factors the server estimates from when a
	// report is incomplete (its estimator has no operation guard).
	if report.Get("estimated_input_token").Exists() || report.Get("estimated_output_token").Exists() {
		t.Errorf("image report carries a token estimate: %s", report.Raw)
	}
	for _, f := range []string{"request_content_bytes", "output_chunk_count"} {
		if got := report.Get(f).Int(); got != 0 {
			t.Errorf("%s = %d on an image report; want 0", f, got)
		}
	}
}

func TestImageReportsThroughTheHost(t *testing.T) {
	px := int64(1024 * 1024)
	genBody := []byte(`{"model":"flux","prompt":"a cat","n":4,"size":"1024x1024"}`)
	streamBody := []byte(`{"model":"flux","prompt":"a cat","n":4,"size":"1024x1024","stream":true}`)
	b64 := strings.Repeat("QUJDRA==", 1<<16)
	errEvent := []byte(sseEvent(map[string]any{"error": map[string]any{"message": "boom", "code": 503}}))

	cases := []struct {
		name          string
		x             imageExchange
		count, pixels int64
	}{
		{
			name: "json response counts len(data), not n",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: genBody,
				status: "200", respHeaders: jsonType(), chunks: splitEvery([]byte(imagesBody(2, b64)), 4096)},
			count: 2, pixels: 2 * px,
		},
		{
			name: "stream meters finished images",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, nil))), []byte(sseEvent(imageChunk(0, "stop"))),
					[]byte(sseEvent(imageChunk(1, "stop")) + "data: [DONE]\n\n"),
				}},
			count: 2, pixels: 2 * px,
		},
		{
			name: "stream error after one image meters that image",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, "stop"))), []byte(sseEvent(imageChunk(1, nil))), errEvent,
				}},
			count: 1, pixels: px,
		},
		{
			name: "stream error before any image meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{errEvent}},
			count: 0, pixels: 0,
		},
		{
			name: "clean progress-only stream falls back to n",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, nil))), []byte("data: [DONE]\n\n"),
				}},
			count: 4, pixels: 4 * px,
		},
		{
			name: "progress-only stream cut before [DONE] meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, nil))), []byte(sseEvent(imageChunk(1, nil))),
				}},
			count: 0, pixels: 0,
		},
		{
			name: "stream cut before [DONE] meters finished images",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, "stop"))), []byte(sseEvent(imageChunk(1, nil))),
				}},
			count: 1, pixels: px,
		},
		{
			name: "stream ending on a usage event without [DONE] meters n",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, nil))),
					[]byte(sseEvent(map[string]any{"created": 1, "usage": map[string]any{"total_tokens": 7}})),
				}},
			count: 4, pixels: 4 * px,
		},
		{
			name: "stream ending on an empty usage object meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, nil))),
					[]byte(sseEvent(map[string]any{"created": 1, "object": "list", "usage": map[string]any{}})),
				}},
			count: 0, pixels: 0,
		},
		{
			name: "[DONE] split across chunks with CRLF still counts",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{
					[]byte(sseEvent(imageChunk(0, nil))), []byte("data: [DO"), []byte("NE]\r\n\r\n"),
				}},
			count: 4, pixels: 4 * px,
		},
		{
			name: "abandoned stream meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: streamBody,
				status: "200", respHeaders: sseType(), chunks: [][]byte{[]byte(sseEvent(imageChunk(0, "stop")))}, abandon: true},
			count: 0, pixels: 0,
		},
		{
			name: "non-2xx meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: genBody,
				status: "503", respHeaders: jsonType(), chunks: [][]byte{[]byte(`{"error":{"message":"busy"}}`)}},
			count: 0, pixels: 0,
		},
		{
			name: "json data null falls back to n",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: genBody,
				status: "200", respHeaders: jsonType(), chunks: [][]byte{[]byte(`{"created":1,"data":null,"usage":{}}`)}},
			count: 4, pixels: 4 * px,
		},
		{
			name: "json empty data array meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: genBody,
				status: "200", respHeaders: jsonType(), chunks: [][]byte{[]byte(`{"created":1,"data":[]}`)}},
			count: 0, pixels: 0,
		},
		{
			name: "compressed 2xx falls back to n",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: genBody,
				status: "200", respHeaders: [][2]string{{"content-type", "application/json"}, {"content-encoding", "gzip"}},
				chunks: [][]byte{[]byte("\x1f\x8b...")}},
			count: 4, pixels: 4 * px,
		},
		{
			name: "header-only 2xx meters nothing",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json", body: genBody,
				status: "200", respHeaders: jsonType()},
			count: 0, pixels: 0,
		},
		{
			name: "multipart edit reads n and size past the upload",
			x: func() imageExchange {
				body, ct := editBody(t, 2, "512x512")
				return imageExchange{path: "/v1/images/edits", contentType: ct, body: body,
					status: "200", respHeaders: jsonType(), chunks: [][]byte{[]byte(imagesBody(2, "aGk="))}}
			}(),
			count: 2, pixels: 2 * 512 * 512,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wasmtest.RunGoTest(t, func(t *testing.T) {
				report := runImageExchange(t, c.x)
				assertImageReport(t, report, c.count, c.pixels)
				if report.Get("model").String() != "flux" {
					t.Errorf("model = %q", report.Get("model").String())
				}
			})
		})
	}
}

// An image request is sent upstream without accept-encoding, streamed or not,
// so its body reaches the plugin readable: a compressed one could only be
// metered at the requested n. A non-streaming text request keeps it.
func TestImageRequestStripsAcceptEncoding(t *testing.T) {
	for _, c := range []struct {
		path     string
		body     string
		wantKept bool
	}{
		{"/v1/images/generations", `{"model":"flux","n":1,"stream":true}`, false},
		{"/v1/images/generations", `{"model":"flux","n":1}`, false},
		{"/v1/embeddings", `{"model":"flux","input":"hi"}`, true},
	} {
		wasmtest.RunGoTest(t, func(t *testing.T) {
			host, _ := wasmtest.NewTestHost(imageHostConfig)
			defer host.Reset()
			host.InitHttp()
			_ = host.SetClusterName("outbound|80||model-7-flux.static")
			host.CallOnHttpRequestHeaders([][2]string{
				{":authority", "gateway"}, {":method", "POST"}, {":path", c.path},
				{"content-type", "application/json"}, {"accept-encoding", "gzip"},
			})
			host.CallOnHttpRequestBody([]byte(c.body))
			kept := false
			for _, h := range host.GetRequestHeaders() {
				if strings.EqualFold(h[0], "accept-encoding") {
					kept = true
				}
			}
			if kept != c.wantKept {
				t.Errorf("%s %s: accept-encoding kept = %v; want %v", c.path, c.body, kept, c.wantKept)
			}
		})
	}
}

// An image path also listed for the text path is still metered by its
// images, and gets no stream_options injected.
func TestImagePathTakesPrecedenceOverTextPath(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		cfg := json.RawMessage(`{
			"enableOnPathSuffix": ["/images/generations"],
			"enableUsageOnPathSuffix": ["/images/generations"],
			"endpoint": {"service_name": "gpustack.static", "service_port": 80, "path": "/v2/usage/gateway-metrics"}
		}`)
		host, _ := wasmtest.NewTestHost(cfg)
		defer host.Reset()
		host.InitHttp()
		_ = host.SetClusterName("outbound|80||model-7-flux.static")
		_ = host.SetProperty([]string{"upstream", "address"}, []byte("10.0.0.1:80"))
		_ = host.SetProperty([]string{"response", "code_details"}, []byte("via_upstream"))
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/images/generations"},
			{"content-type", "application/json"},
		})
		host.CallOnHttpRequestBody([]byte(`{"model":"flux","n":2,"size":"512x512","stream":true}`))
		if gjson.GetBytes(host.GetRequestBody(), "stream_options").Exists() {
			t.Errorf("stream_options injected into an image request: %s", host.GetRequestBody())
		}
		host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "text/event-stream"}})
		host.CallOnHttpStreamingResponseBody([]byte(sseEvent(imageChunk(0, "stop"))+sseEvent(imageChunk(1, "stop"))), true)
		host.CompleteHttp()
		callouts := host.GetHttpCalloutAttributes()
		if len(callouts) != 1 {
			t.Fatalf("got %d reports", len(callouts))
		}
		assertImageReport(t, gjson.ParseBytes(callouts[0].Body), 2, 2*512*512)
	})
}

// Text endpoints keep the payload they always sent.
func TestNonImageReportHasNoImageFields(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		report := runImageExchange(t, imageExchange{
			path: "/v1/embeddings", contentType: "application/json", body: []byte(`{"model":"flux","input":"hi"}`),
			status: "200", respHeaders: jsonType(),
			chunks: [][]byte{[]byte(`{"data":[{"embedding":[0.1]}],"usage":{"prompt_tokens":1,"total_tokens":1}}`)},
		})
		if report.Get("image_count").Exists() || report.Get("image_pixel_count").Exists() {
			t.Errorf("embeddings report carries image fields: %s", report.Raw)
		}
		// The token estimate is skipped for image endpoints only.
		if !report.Get("estimated_input_token").Exists() {
			t.Errorf("embeddings report lost its token estimate: %s", report.Raw)
		}
	})
}

func splitEvery(b []byte, n int) [][]byte {
	var out [][]byte
	for len(b) > n {
		out = append(out, b[:n])
		b = b[n:]
	}
	return append(out, b)
}

func editBody(t *testing.T, n int, size string) ([]byte, string) {
	t.Helper()
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	img, _ := w.CreateFormFile("image", "in.png")
	_, _ = img.Write(bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 1<<16))
	mask, _ := w.CreateFormFile("mask", "mask.png")
	_, _ = mask.Write(bytes.Repeat([]byte{0}, 1<<14))
	for _, f := range [][2]string{{"model", "flux"}, {"prompt", "add a hat"}, {"n", fmt.Sprint(n)}, {"size", size}} {
		fw, _ := w.CreateFormField(f[0])
		fmt.Fprint(fw, f[1])
	}
	w.Close()
	return buf.Bytes(), "multipart/form-data; boundary=" + w.Boundary()
}
