package main

import (
	"bytes"
	"mime/multipart"
	"testing"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	wasmtest "github.com/higress-group/wasm-go/pkg/test"
	"github.com/tidwall/gjson"
)

// streamUpload sends body in chunk-sized pieces, as Envoy does for a large
// upload, and fails if the plugin holds any piece back.
func streamUpload(t *testing.T, path, ct string, body []byte, chunk int, resp []byte) gjson.Result {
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
	if a := host.CallOnHttpRequestHeaders([][2]string{
		{":authority", "gateway"}, {":method", "POST"}, {":path", path},
		{"content-type", ct}, {"accept-encoding", "gzip"},
	}); a != types.ActionContinue {
		t.Fatalf("request headers: %v; want Continue", a)
	}
	pieces := splitEvery(body, chunk)
	for i, p := range pieces {
		if a := host.CallOnHttpStreamingRequestBody(p, i == len(pieces)-1); a != types.ActionContinue {
			t.Fatalf("chunk %d/%d held back: %v", i+1, len(pieces), a)
		}
	}
	host.CallOnHttpResponseHeaders([][2]string{{":status", "200"}, {"content-type", "application/json"}})
	host.CallOnHttpStreamingResponseBody(resp, true)
	host.CompleteHttp()
	callouts := host.GetHttpCalloutAttributes()
	if len(callouts) != 1 {
		t.Fatalf("got %d usage reports; want 1", len(callouts))
	}
	return gjson.ParseBytes(callouts[0].Body)
}

func TestMultipartUploadIsStreamed(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		t.Run("image edit", func(t *testing.T) {
			body, ct := editBody(t, 2, "512x512")
			report := streamUpload(t, "/v1/images/edits", ct, body, 64<<10, []byte(`{"created":1}`))
			if m := report.Get("model").String(); m != "flux" {
				t.Errorf("model = %q; want flux (%s)", m, report.Raw)
			}
			assertImageReport(t, report, 2, 2*512*512)
		})
		t.Run("transcription", func(t *testing.T) {
			var buf bytes.Buffer
			w := multipart.NewWriter(&buf)
			f, _ := w.CreateFormFile("file", "a.wav")
			_, _ = f.Write(bytes.Repeat([]byte("RIFF"), 1<<18))
			_ = w.WriteField("model", "whisper-1")
			w.Close()
			report := streamUpload(t, "/v1/audio/transcriptions", "multipart/form-data; boundary="+w.Boundary(),
				buf.Bytes(), 64<<10, []byte(`{"text":"hi"}`))
			if m := report.Get("model").String(); m != "whisper-1" {
				t.Errorf("model = %q; want whisper-1 (%s)", m, report.Raw)
			}
		})
	})
}

func TestJSONRequestIsStillBuffered(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		host, _ := wasmtest.NewTestHost(imageHostConfig)
		defer host.Reset()
		host.InitHttp()
		a := host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/chat/completions"},
			{"content-type", "application/json"},
		})
		if a != types.HeaderStopIteration {
			t.Fatalf("request headers: %v; want HeaderStopIteration", a)
		}
		host.CallOnHttpRequestBody([]byte(`{"model":"qwen","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
		if got := gjson.GetBytes(host.GetRequestBody(), "stream_options.include_usage"); !got.Bool() {
			t.Errorf("stream_options not injected: %s", host.GetRequestBody())
		}
	})
}

// An upstream can answer before the upload ends (a 413 mid-upload), and the
// rest of the request body then never arrives. A model already read must
// still reach the report.
func TestMultipartModelSurvivesEarlyResponse(t *testing.T) {
	wasmtest.RunGoTest(t, func(t *testing.T) {
		var buf bytes.Buffer
		w := multipart.NewWriter(&buf)
		_ = w.WriteField("model", "whisper-1")
		f, _ := w.CreateFormFile("file", "a.wav")
		_, _ = f.Write(bytes.Repeat([]byte("RIFF"), 1<<18))
		w.Close()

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
		host.CallOnHttpRequestHeaders([][2]string{
			{":authority", "gateway"}, {":method", "POST"}, {":path", "/v1/audio/transcriptions"},
			{"content-type", "multipart/form-data; boundary=" + w.Boundary()},
		})
		// Only the first 64 KiB arrive; no end of stream.
		host.CallOnHttpStreamingRequestBody(buf.Bytes()[:64<<10], false)
		host.CallOnHttpResponseHeaders([][2]string{{":status", "413"}, {"content-type", "application/json"}})
		host.CallOnHttpStreamingResponseBody([]byte(`{"error":"too large"}`), true)
		host.CompleteHttp()

		callouts := host.GetHttpCalloutAttributes()
		if len(callouts) != 1 {
			t.Fatalf("got %d usage reports; want 1", len(callouts))
		}
		if m := gjson.GetBytes(callouts[0].Body, "model").String(); m != "whisper-1" {
			t.Errorf("model = %q; want whisper-1 (%s)", m, callouts[0].Body)
		}
	})
}
