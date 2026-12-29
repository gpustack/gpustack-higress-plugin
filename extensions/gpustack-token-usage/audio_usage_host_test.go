package main

import (
	"bytes"
	"mime/multipart"
	"strings"
	"testing"
)

func TestAudioSpeechThroughHost(t *testing.T) {
	reports := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/audio/speech",
		contentType: "application/json",
		body:        []byte(`{"model":"cosyvoice","input":"Hello 世界!"}`),
		status:      "200",
		respHeaders: [][2]string{{"content-type", "audio/mpeg"}},
		respChunks:  [][]byte{[]byte("ID3-binary-audio")},
	})
	if len(reports) != 1 {
		t.Fatalf("expected 1 report, got %d", len(reports))
	}
	r := reports[0]
	if !r.Get("completed").Bool() {
		t.Fatalf("expected completed=true, got %s", r.Raw)
	}
	if r.Get("model").String() != "cosyvoice" {
		t.Fatalf("expected model=cosyvoice, got %s", r.Raw)
	}
	if r.Get("input_characters").Int() != 9 {
		t.Fatalf("expected input_characters=9, got %s", r.Raw)
	}
	if r.Get("input_duration_ms").Exists() {
		t.Fatalf("expected no input_duration_ms on TTS, got %s", r.Raw)
	}
	if r.Get("estimated_input_token").Exists() {
		t.Fatalf("expected no token estimate on TTS, got %s", r.Raw)
	}

	// Client disconnect mid-stream must NOT meter TTS input_characters.
	disconnected := runVideoExchange(t, videoExchange{
		method:              "POST",
		path:                "/v1/audio/speech",
		contentType:         "application/json",
		body:                []byte(`{"model":"cosyvoice","input":"Hello 世界!"}`),
		status:              "200",
		respHeaders:         [][2]string{{"content-type", "audio/mpeg"}},
		respChunks:          [][]byte{[]byte("partial-audio")},
		disconnectMidStream: true,
	})
	if len(disconnected) != 1 || disconnected[0].Get("completed").Bool() || disconnected[0].Get("input_characters").Exists() {
		t.Fatalf("disconnected TTS should not meter input_characters: %+v", disconnected)
	}

	// Multipart TTS (both streaming and buffered) must count Unicode characters in `input`.
	var mpBody bytes.Buffer
	mw := multipart.NewWriter(&mpBody)
	_ = mw.WriteField("model", "cosyvoice")
	_ = mw.WriteField("input", "Hello 世界!你好")
	_ = mw.Close()

	for _, streamReq := range []bool{true, false} {
		mpReports := runVideoExchange(t, videoExchange{
			method:      "POST",
			path:        "/v1/audio/speech",
			contentType: mw.FormDataContentType(),
			body:        mpBody.Bytes(),
			streamReq:   streamReq,
			status:      "200",
			respHeaders: [][2]string{{"content-type", "audio/mpeg"}},
			respChunks:  [][]byte{[]byte("ID3-binary-audio")},
		})
		if len(mpReports) != 1 {
			t.Fatalf("multipart TTS (streamReq=%v) expected 1 report, got %d", streamReq, len(mpReports))
		}
		mr := mpReports[0]
		if !mr.Get("completed").Bool() || mr.Get("model").String() != "cosyvoice" {
			t.Fatalf("multipart TTS (streamReq=%v) bad metadata: %s", streamReq, mr.Raw)
		}
		if mr.Get("input_characters").Int() != 11 {
			t.Fatalf("multipart TTS (streamReq=%v) expected input_characters=11, got %s", streamReq, mr.Raw)
		}
	}

	// Oversized multipart TTS `input` (> 64 KiB scan limit) must omit input_characters
	// instead of silently under-reporting from a clipped prefix (both streaming and buffered).
	var overBody bytes.Buffer
	overMW := multipart.NewWriter(&overBody)
	_ = overMW.WriteField("model", "cosyvoice")
	_ = overMW.WriteField("input", strings.Repeat("a", audioSpeechMultipartFieldLimit+128))
	_ = overMW.Close()

	for _, streamReq := range []bool{true, false} {
		overReports := runVideoExchange(t, videoExchange{
			method:      "POST",
			path:        "/v1/audio/speech",
			contentType: overMW.FormDataContentType(),
			body:        overBody.Bytes(),
			streamReq:   streamReq,
			status:      "200",
			respHeaders: [][2]string{{"content-type", "audio/mpeg"}},
			respChunks:  [][]byte{[]byte("ID3-binary-audio")},
		})
		if len(overReports) != 1 {
			t.Fatalf("oversized multipart TTS (streamReq=%v) expected 1 report, got %d", streamReq, len(overReports))
		}
		or := overReports[0]
		if !or.Get("completed").Bool() || or.Get("model").String() != "cosyvoice" {
			t.Fatalf("oversized multipart TTS (streamReq=%v) bad metadata: %s", streamReq, or.Raw)
		}
		if or.Get("input_characters").Exists() {
			t.Fatalf("oversized multipart TTS (streamReq=%v) must omit input_characters on truncation, got %s", streamReq, or.Raw)
		}
	}
}

func TestAudioTranscriptionThroughHost(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "whisper-large-v3")
	part, _ := mw.CreateFormFile("file", "clip.wav")
	_, _ = part.Write([]byte("RIFF....WAVE"))
	_ = mw.Close()

	reports := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/audio/transcriptions",
		contentType: mw.FormDataContentType(),
		body:        body.Bytes(),
		streamReq:   true,
		status:      "200",
		respHeaders: [][2]string{{"content-type", "application/json"}},
		respChunks:  [][]byte{[]byte(`{"text":"hello","duration":18.75}`)},
	})
	if len(reports) != 1 {
		t.Fatalf("expected 1 report, got %d", len(reports))
	}
	r := reports[0]
	if !r.Get("completed").Bool() {
		t.Fatalf("expected completed=true, got %s", r.Raw)
	}
	if r.Get("model").String() != "whisper-large-v3" {
		t.Fatalf("expected model=whisper-large-v3, got %s", r.Raw)
	}
	if r.Get("input_duration_ms").Int() != 18750 {
		t.Fatalf("expected input_duration_ms=18750, got %s", r.Raw)
	}
	if r.Get("input_characters").Exists() {
		t.Fatalf("expected no input_characters on STT, got %s", r.Raw)
	}
}

func TestAudioTranscriptionPlainTextOmitsUnknownDurationAndParsesSRT(t *testing.T) {
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	_ = mw.WriteField("model", "whisper-large-v3")
	_ = mw.Close()

	// Plain text without timestamps omits input_duration_ms (server stores NULL = unknown).
	reports := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/audio/transcriptions",
		contentType: mw.FormDataContentType(),
		body:        body.Bytes(),
		streamReq:   true,
		status:      "200",
		respHeaders: [][2]string{{"content-type", "text/plain"}},
		respChunks:  [][]byte{[]byte("hello world")},
	})
	if len(reports) != 1 {
		t.Fatalf("expected 1 report, got %d", len(reports))
	}
	r := reports[0]
	if !r.Get("completed").Bool() {
		t.Fatalf("expected completed=true, got %s", r.Raw)
	}
	if r.Get("input_duration_ms").Exists() {
		t.Fatalf("expected omitted input_duration_ms (unknown) on plain text, got %s", r.Raw)
	}

	// SRT subtitle response approximates duration from the last timestamp.
	srtReports := runVideoExchange(t, videoExchange{
		method:      "POST",
		path:        "/v1/audio/transcriptions",
		contentType: mw.FormDataContentType(),
		body:        body.Bytes(),
		streamReq:   true,
		status:      "200",
		respHeaders: [][2]string{{"content-type", "text/plain"}},
		respChunks:  [][]byte{[]byte("1\n00:00:00,000 --> 00:00:09,500\nhello world\n")},
	})
	if len(srtReports) != 1 || srtReports[0].Get("input_duration_ms").Int() != 9500 {
		t.Fatalf("expected srt input_duration_ms=9500, got %+v", srtReports)
	}
}
