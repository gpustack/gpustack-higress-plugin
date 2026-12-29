package main

import (
	"strings"
	"testing"
)

func TestClassifyVideoRequest(t *testing.T) {
	suffixes := []string{"/videos/sync", "/videos"}
	cases := []struct {
		method   string
		uri      string
		wantMode string
		wantID   string
	}{
		{"POST", "/v1/videos/sync", videoModeSync, ""},
		{"POST", "/v1/videos/sync?foo=1", videoModeSync, ""},
		{"POST", "/model/proxy/21/v1/videos/sync", videoModeSync, ""},
		{"POST", "/v1/videos", videoModeCreate, ""},
		{"POST", "/v1/videos/", videoModeCreate, ""},
		// Supplementary completed follow-ups (GET status and non-preview GET /content).
		{"GET", "/v1/videos/vid_123", videoModeStatus, "vid_123"},
		{"GET", "/v1/videos/gpustack_21-7_vid_123?poll=1", videoModeStatus, "gpustack_21-7_vid_123"},
		{"GET", "/model/proxy/21/v1/videos/vid_123", videoModeStatus, "vid_123"},
		{"GET", "/v1/videos/vid_123/content", videoModeContent, "vid_123"},
		{"GET", "/v1/videos/vid_123/content?variant=video", videoModeContent, "vid_123"},
		// Preview/thumbnail/spritesheet queries MUST NOT meter.
		{"GET", "/v1/videos/vid_123/content?variant=preview", videoModeNone, ""},
		{"GET", "/v1/videos/vid_123/content?variant=thumbnail", videoModeNone, ""},
		{"GET", "/v1/videos/vid_123/content?variant=spritesheet", videoModeNone, ""},
		{"GET", "/v1/videos/vid_123/content?preview=true", videoModeNone, ""},
		// DELETE and non-matching routes pass through untouched.
		{"DELETE", "/v1/videos/vid_123", videoModeNone, ""},
		{"GET", "/v1/videos/sync", videoModeNone, ""},
		{"GET", "/v1/videos/sync/content", videoModeNone, ""},
		{"GET", "/v1/videos", videoModeNone, ""},
		{"POST", "/v1/videos/vid_123", videoModeNone, ""},
		{"POST", "/v1/images/generations", videoModeNone, ""},
	}
	for _, tc := range cases {
		mode, id := classifyVideoRequest(tc.method, tc.uri, suffixes)
		if mode != tc.wantMode || id != tc.wantID {
			t.Errorf("classifyVideoRequest(%q, %q) = (%q, %q); want (%q, %q)",
				tc.method, tc.uri, mode, id, tc.wantMode, tc.wantID)
		}
	}
}

func TestBuildVideoJobKeyStableTargetAndLengthCap(t *testing.T) {
	routeID := int64(21)
	instClusterStatic := "outbound|80||model-7-42.static"
	instClusterDNS := "outbound|80||model-7-42.dns"

	fromStatic := buildVideoJobKey(&routeID, instClusterStatic, "vid_abc_123")
	fromDNS := buildVideoJobKey(&routeID, instClusterDNS, "gpustack_21-42_vid_abc_123")
	if fromStatic != fromDNS {
		t.Fatalf("job_key mismatch across transport suffix: %q vs %q", fromStatic, fromDNS)
	}
	if fromStatic != "21:inst-42:vid_abc_123" {
		t.Fatalf("unexpected instance job_key: %q", fromStatic)
	}

	provKey := buildVideoJobKey(&routeID, "outbound|443||provider-5.dns", "vid_sora_1")
	if provKey != "21:provider-5:vid_sora_1" {
		t.Fatalf("unexpected provider job_key: %q", provKey)
	}

	// Non-numeric model cluster fallback still strips transport suffixes (.static / .dns).
	fallbackStatic := buildVideoJobKey(&routeID, "outbound|80||model-7-minimax-h3.static", "vid_fb")
	fallbackDNS := buildVideoJobKey(&routeID, "outbound|80||model-7-minimax-h3.dns", "vid_fb")
	if fallbackStatic != "21:model-7-minimax-h3:vid_fb" || fallbackStatic != fallbackDNS {
		t.Fatalf("unexpected fallback job_key: static=%q dns=%q", fallbackStatic, fallbackDNS)
	}

	overlong := strings.Repeat("x", 300)
	hashed := buildVideoJobKey(&routeID, instClusterStatic, overlong)
	if len(hashed) > videoJobKeyMaxLen {
		t.Fatalf("hashed job_key length %d exceeds %d", len(hashed), videoJobKeyMaxLen)
	}
	if !strings.HasPrefix(hashed, "21:sha256:") {
		t.Fatalf("expected sha256 prefix, got %q", hashed)
	}
}

func TestParseVideoRequestJSON(t *testing.T) {
	t.Run("openai standard and custom width/height", func(t *testing.T) {
		body := []byte(`{"model":"h3","seconds":"4.08","size":"1280x720","width":900,"height":600,"n":2}`)
		p := parseVideoRequestJSON(body)
		if p != (videoRequestParams{Count: 2, DurationMs: 4080, Width: 900, Height: 600}) {
			t.Fatalf("got %+v", p)
		}
	})

	t.Run("sglang h3 target with large inline base64 conditions", func(t *testing.T) {
		hugeB64 := strings.Repeat("QUJDRA==", 1<<17) // ~1 MiB
		body := []byte(`{"model":"minimax-h3","num_outputs_per_prompt":2,"target":{"duration_seconds":6,"short_edge":720,"aspect_ratio":"16:9"},"conditions":[{"image":"` + hugeB64 + `"}]}`)
		p := parseVideoRequestJSON(body)
		if p != (videoRequestParams{Count: 2, DurationMs: 6000, Width: 1280, Height: 720}) {
			t.Fatalf("got %+v", p)
		}
	})

	t.Run("json-encoded string target and extra_params match server _as_mapping", func(t *testing.T) {
		body := []byte(`{"model":"minimax-h3","target":"{\"duration_seconds\":5,\"short_edge\":720,\"aspect_ratio\":\"16:9\"}"}`)
		p := parseVideoRequestJSON(body)
		if p != (videoRequestParams{Count: 1, DurationMs: 5000, Width: 1280, Height: 720}) {
			t.Fatalf("string target got %+v", p)
		}

		extraStr := []byte(`{"model":"omni","extra_params":"{\"duration\":4.5,\"width\":768,\"height\":1344}"}`)
		ep := parseVideoRequestJSON(extraStr)
		if ep != (videoRequestParams{Count: 1, DurationMs: 4500, Width: 768, Height: 1344}) {
			t.Fatalf("string extra_params got %+v", ep)
		}
	})

	t.Run("vllm-omni extra_params and frames fallback", func(t *testing.T) {
		p := parseVideoRequestJSON([]byte(`{"extra_params":{"duration":5.5,"width":768,"height":1344}}`))
		if p != (videoRequestParams{Count: 1, DurationMs: 5500, Width: 768, Height: 1344}) {
			t.Fatalf("got %+v", p)
		}

		frames := parseVideoRequestJSON([]byte(`{"num_frames":96,"fps":24}`))
		if frames.DurationMs != 4000 {
			t.Fatalf("frames duration = %d; want 4000", frames.DurationMs)
		}
		noFPS := parseVideoRequestJSON([]byte(`{"num_frames":96}`))
		if noFPS.DurationMs != 0 {
			t.Fatalf("missing fps should stay 0, got %d", noFPS.DurationMs)
		}
	})

	t.Run("sglang num_outputs and vllm-omni duration_s", func(t *testing.T) {
		p := parseVideoRequestJSON([]byte(`{"model":"h3","num_outputs":3,"duration_s":5.2,"size":"1280x720"}`))
		if p != (videoRequestParams{Count: 3, DurationMs: 5200, Width: 1280, Height: 720}) {
			t.Fatalf("got %+v", p)
		}
	})

	t.Run("conservative defaults on missing/malformed", func(t *testing.T) {
		p := parseVideoRequestJSON([]byte(`{"seconds":"auto","size":"auto","width":-5,"height":true,"n":0}`))
		if p != (videoRequestParams{Count: 1, DurationMs: 0, Width: 0, Height: 0}) {
			t.Fatalf("got %+v", p)
		}
	})
}

func TestVideoRequestFromMultipart(t *testing.T) {
	p := videoRequestFromMultipart(map[string]string{
		"model":                  "minimax-h3",
		"num_outputs_per_prompt": "2",
		"target":                 `{"duration_seconds":5,"short_edge":768,"aspect_ratio":"1:1"}`,
	})
	if p != (videoRequestParams{Count: 2, DurationMs: 5000, Width: 768, Height: 768}) {
		t.Fatalf("got %+v", p)
	}
}

func TestVideoResponseBufferCapAndParse(t *testing.T) {
	var buf videoResponseBuffer
	buf.Feed([]byte(`{"id":"vid_9","model":"h3","status":"completed","duration_s":"4.25","size":"1920x1080","num_outputs":2,"completed_at":1700000123}`))
	meta := buf.Parse()
	if meta != (videoResponseMeta{
		ID:            "vid_9",
		Model:         "h3",
		Status:        "completed",
		NumOutputs:    2,
		DurationMs:    4250,
		Width:         1920,
		Height:        1080,
		CompletedAtMs: 1700000123000,
	}) {
		t.Fatalf("got %+v", meta)
	}

	// RFC3339 and out-of-range timestamps are handled safely.
	var rfcBuf videoResponseBuffer
	rfcBuf.Feed([]byte(`{"id":"vid_rfc","status":"succeeded","finished_at":"2026-06-01T12:00:00Z"}`))
	if rfcMeta := rfcBuf.Parse(); rfcMeta.CompletedAtMs != 1780315200000 || rfcMeta.Status != "succeeded" {
		t.Fatalf("unexpected RFC3339 meta: %+v", rfcMeta)
	}
	var badTsBuf videoResponseBuffer
	badTsBuf.Feed([]byte(`{"id":"vid_bad","status":"completed","completed_at":99999999999999999999}`))
	if badMeta := badTsBuf.Parse(); badMeta.CompletedAtMs != 0 {
		t.Fatalf("out-of-range timestamp should be ignored, got %d", badMeta.CompletedAtMs)
	}

	// Oversized body (> 64 KiB) is truncated and Parse MUST refuse partial tokens.
	var capped videoResponseBuffer
	prefix := `{"id":"vid_trunc","duration_s":123.`
	padding := strings.Repeat(" ", videoJSONResponseCap-len(prefix)+16)
	capped.Feed([]byte(prefix + padding))
	if len(capped.buf) != videoJSONResponseCap || !capped.truncated {
		t.Fatalf("expected truncation at %d, got len=%d truncated=%v", videoJSONResponseCap, len(capped.buf), capped.truncated)
	}
	if got := capped.Parse(); got != (videoResponseMeta{}) {
		t.Fatalf("truncated buffer must return empty meta, got %+v", got)
	}

	// OpenAI-style data array count fallback when num_outputs is absent.
	var dataBuf videoResponseBuffer
	dataBuf.Feed([]byte(`{"id":"vid_10","seconds":6,"data":[{"url":"a"},{"url":"b"}]}`))
	dataMeta := dataBuf.Parse()
	if dataMeta.NumOutputs != 2 || dataMeta.DurationMs != 6000 {
		t.Fatalf("expected NumOutputs=2 DurationMs=6000 from data array, got %+v", dataMeta)
	}
}

func TestParseModelInstanceID(t *testing.T) {
	if got := parseModelInstanceID("outbound|80||model-7-42.static"); got == nil || *got != 42 {
		t.Fatalf("expected 42, got %v", got)
	}
	if got := parseModelInstanceID("outbound|80||model-7-99.dns"); got == nil || *got != 99 {
		t.Fatalf("expected 99, got %v", got)
	}
	if got := parseModelInstanceID("outbound|80||provider-5.static"); got != nil {
		t.Fatalf("expected nil for provider cluster, got %d", *got)
	}
	if got := parseModelInstanceID("outbound|80||model-7-minimax-h3.static"); got != nil {
		t.Fatalf("expected nil for non-numeric instance suffix, got %d", *got)
	}
}
