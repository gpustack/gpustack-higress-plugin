package main

import (
	"strings"
	"testing"
)

func TestClassifyAudioRequest(t *testing.T) {
	suffixes := []string{"/audio/speech", "/audio/transcriptions", "/audio/translations"}
	cases := []struct {
		method string
		uri    string
		want   string
	}{
		{"POST", "/v1/audio/speech", audioModeSpeech},
		{"POST", "/v1-openai/audio/speech?foo=1", audioModeSpeech},
		{"POST", "/v1/audio/transcriptions", audioModeTranscription},
		{"POST", "/v1/audio/translations", audioModeTranscription},
		{"GET", "/v1/audio/speech", audioModeNone},
		{"POST", "/v1/chat/completions", audioModeNone},
	}
	for _, tc := range cases {
		if got := classifyAudioRequest(tc.method, tc.uri, suffixes); got != tc.want {
			t.Errorf("classifyAudioRequest(%q, %q) = %q, want %q", tc.method, tc.uri, got, tc.want)
		}
	}
}

func TestParseAudioSpeechCharactersJSON(t *testing.T) {
	if got := parseAudioSpeechCharactersJSON([]byte(`{"model":"tts-1","input":"Hello 世界!"}`)); got != 9 {
		t.Fatalf("got %d, want 9", got)
	}
	if got := parseAudioSpeechCharactersJSON([]byte(`{"model":"tts-1","input":""}`)); got != 0 {
		t.Fatalf("got %d, want 0", got)
	}
	if got := parseAudioSpeechCharactersJSON([]byte(`{"model":"tts-1","input":123}`)); got != 0 {
		t.Fatalf("got %d, want 0", got)
	}
}

func TestParseAudioTranscriptionDurationMs(t *testing.T) {
	cases := []struct {
		name string
		body string
		want int64
	}{
		{
			name: "usage.seconds takes precedence",
			body: `{"text":"hi","duration":9.0,"usage":{"type":"duration","seconds":12.345}}`,
			want: 12345,
		},
		{
			name: "whisper verbose_json duration",
			body: `{"text":"hi","duration":42.5}`,
			want: 42500,
		},
		{
			name: "segments fallback",
			body: `{"text":"hi","segments":[{"end":1.2},{"end":5.75}]}`,
			want: 5750,
		},
		{
			name: "plain json without duration",
			body: `{"text":"hello"}`,
			want: 0,
		},
		{
			name: "negative duration ignored",
			body: `{"text":"hello","duration":-3.5}`,
			want: 0,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseAudioTranscriptionDurationMs([]byte(tc.body)); got != tc.want {
				t.Fatalf("got %d, want %d", got, tc.want)
			}
		})
	}
}

func TestAudioResponseBufferHeadTailWindowAndSubtitles(t *testing.T) {
	// Huge verbose_json (> 64 KiB) with usage.seconds in the tail window.
	buf := &audioResponseBuffer{isJSON: true}
	padding := strings.Repeat(`{"text":"word ","start":0.1,"end":0.2},`, 3000) // > 100 KiB
	hugeJSON := `{"text":"long audio","segments":[` + padding + `{"text":"final","start":119.5,"end":123.45}],"usage":{"type":"duration","seconds":124.5}}`
	for i := 0; i < len(hugeJSON); i += 4096 {
		end := i + 4096
		if end > len(hugeJSON) {
			end = len(hugeJSON)
		}
		buf.Feed([]byte(hugeJSON[i:end]))
	}
	if !buf.truncated || len(buf.head) != audioWindowSize || len(buf.tail) != audioWindowSize {
		t.Fatalf("expected head=%d tail=%d truncated=true, got head=%d tail=%d truncated=%v",
			audioWindowSize, audioWindowSize, len(buf.head), len(buf.tail), buf.truncated)
	}
	if got := buf.ParseDurationMs(); got != 124500 {
		t.Fatalf("huge verbose_json usage.seconds = %d; want 124500", got)
	}

	// Huge verbose_json without usage/duration falls back to tail segments[].end.
	segBuf := &audioResponseBuffer{isJSON: true}
	segJSON := `{"text":"long audio","segments":[` + padding + `{"text":"final","start":119.5,"end":123.45}]}`
	segBuf.Feed([]byte(segJSON))
	if got := segBuf.ParseDurationMs(); got != 123450 {
		t.Fatalf("huge verbose_json tail segment end = %d; want 123450", got)
	}

	// SRT and WebVTT subtitle duration extraction.
	srtBuf := &audioResponseBuffer{isJSON: false}
	srtBuf.Feed([]byte("1\n00:00:01,000 --> 00:00:04,500\nHello\n\n2\n00:02:10,250 --> 00:02:15,750\nWorld\n"))
	if got := srtBuf.ParseDurationMs(); got != 135750 {
		t.Fatalf("srt duration = %d; want 135750", got)
	}

	vttBuf := &audioResponseBuffer{isJSON: false}
	vttBuf.Feed([]byte("WEBVTT\n\n00:00.500 --> 00:12.345\nShort\n"))
	if got := vttBuf.ParseDurationMs(); got != 12345 {
		t.Fatalf("vtt duration = %d; want 12345", got)
	}

	// A `"duration":123.45` value straddling the 16 KiB head window edge must
	// NOT be misreported as 123000ms (truncated prefix).
	edgeBuf := &audioResponseBuffer{isJSON: true}
	keyPart := `,"duration":123.`
	padLen := audioWindowSize - len(`{"text":"`) - len(`"`) - len(keyPart)
	edgePayload := `{"text":"` + strings.Repeat("a", padLen) + `"` + keyPart + `45,"rest":"` + strings.Repeat("b", audioWindowSize+512) + `"}`
	edgeBuf.Feed([]byte(edgePayload))
	if !edgeBuf.truncated {
		t.Fatalf("expected edgePayload to truncate")
	}
	if got := edgeBuf.ParseDurationMs(); got != 0 {
		t.Fatalf("duration straddling 16 KiB head edge must be rejected (0), got %d", got)
	}
}
