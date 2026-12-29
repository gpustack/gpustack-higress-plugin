package main

import (
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
	"unsafe"

	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm"
	"github.com/higress-group/proxy-wasm-go-sdk/proxywasm/types"
	"github.com/higress-group/wasm-go/pkg/wrapper"
	"github.com/tidwall/gjson"
)

// Audio metering using generic physical-unit fields: input_characters (TTS)
// and input_duration_ms (STT).
//
// Mirrors gpustack/schemas/audio.py:
//   - POST /v1/audio/speech: counts Unicode characters in request `input`
//     (both JSON and multipart/form-data); passes the binary audio response
//     through with zero buffering while observing endOfStream so client
//     disconnects mid-stream do not meter.
//   - POST /v1/audio/transcriptions & /v1/audio/translations: streams multipart
//     uploads with zero buffering; inspects 2xx responses through a bounded
//     Head 16 KiB + Tail 16 KiB streaming window (never buffering more than
//     32 KiB) so long verbose_json transcripts and SRT/WebVTT subtitle outputs
//     still extract duration accurately. Matches touching a truncated window
//     boundary without a JSON delimiter are rejected so cut numbers are never
//     misreported. Note: for payloads > 32 KiB the head and tail windows are
//     disjoint, so a usage block sitting exclusively in the middle gap is
//     omitted (recorded as unknown/NULL) rather than misreported. Unmeasured
//     responses omit input_duration_ms (NULL on the server) rather than
//     reporting 0.

const (
	audioModeNone          = ""
	audioModeSpeech        = "speech"
	audioModeTranscription = "transcription"

	// audioWindowSize bounds both the head and tail sliding windows copied
	// from streaming STT responses (max 32 KiB total in WASM memory).
	audioWindowSize = 16 * 1024
	// audioSpeechMultipartFieldLimit bounds the `input` text field scanned from
	// a multipart/form-data TTS request while keeping WASM memory bounded.
	audioSpeechMultipartFieldLimit = 64 * 1024
)

var (
	// Matches `"usage": { ... "seconds": 123.45 }` inside a JSON window.
	audioUsageSecondsRe = regexp.MustCompile(`"usage"\s*:\s*\{[^{}]*"seconds"\s*:\s*"?([0-9]+(?:\.[0-9]+)?)"?`)
	// Matches `"duration": 123.45` inside a JSON window.
	audioDurationFieldRe = regexp.MustCompile(`"duration"\s*:\s*"?([0-9]+(?:\.[0-9]+)?)"?`)
	// Matches `"end": 123.45` inside verbose_json segments tail window.
	audioSegmentEndRe = regexp.MustCompile(`"end"\s*:\s*"?([0-9]+(?:\.[0-9]+)?)"?`)
	// Matches SRT / WebVTT timestamps: HH:MM:SS,mmm, HH:MM:SS.mmm, or MM:SS.mmm.
	audioSubtitleTimestampRe = regexp.MustCompile(`(?:(\d{1,3}):)?(\d{2}):(\d{2})[.,](\d{3})`)
)

// classifyAudioRequest maps an HTTP method and raw URI path to an audio
// metering mode. Only POST requests are metered.
func classifyAudioRequest(method, rawURI string, suffixes []string) string {
	if strings.ToUpper(strings.TrimSpace(method)) != "POST" {
		return audioModeNone
	}
	u, err := url.ParseRequestURI(rawURI)
	if err != nil {
		return audioModeNone
	}
	cleanPath := strings.TrimRight(u.Path, "/")
	if cleanPath == "" {
		return audioModeNone
	}

	bestSuffix := ""
	for _, suffix := range suffixes {
		s := strings.TrimRight(suffix, "/")
		if s != "" && len(s) > len(bestSuffix) && strings.HasSuffix(cleanPath, s) {
			bestSuffix = s
		}
	}
	if bestSuffix == "" {
		return audioModeNone
	}
	lower := strings.ToLower(bestSuffix)
	if strings.HasSuffix(lower, "/speech") {
		return audioModeSpeech
	}
	if strings.HasSuffix(lower, "/transcriptions") || strings.HasSuffix(lower, "/translations") {
		return audioModeTranscription
	}
	return audioModeNone
}

// countAudioSpeechCharacters counts Unicode code points in a TTS `input` text.
func countAudioSpeechCharacters(input string) int64 {
	if input == "" {
		return 0
	}
	return int64(utf8.RuneCountInString(input))
}

// parseAudioSpeechCharactersJSON counts Unicode code points in the `input`
// string field of a `/v1/audio/speech` JSON request body.
func parseAudioSpeechCharactersJSON(body []byte) int64 {
	if len(body) == 0 {
		return 0
	}
	res := gjson.GetBytes(body, "input")
	if res.Type != gjson.String {
		return 0
	}
	return countAudioSpeechCharacters(res.String())
}

// audioResponseBuffer maintains a bounded Head (16 KiB) + Tail (16 KiB)
// streaming window over a 2xx transcription response without blocking or
// buffering the full payload.
type audioResponseBuffer struct {
	isJSON    bool
	head      []byte
	tail      []byte
	truncated bool
}

func (b *audioResponseBuffer) Feed(chunk []byte) {
	if len(chunk) == 0 {
		return
	}
	if !b.truncated {
		rem := audioWindowSize - len(b.head)
		if len(chunk) <= rem {
			b.head = append(b.head, chunk...)
			return
		}
		if rem > 0 {
			b.head = append(b.head, chunk[:rem]...)
			chunk = chunk[rem:]
		}
		b.truncated = true
		// Seed tail with the end of head so patterns straddling the 16 KiB
		// boundary remain intact when the payload is slightly over 16 KiB.
		if len(chunk) >= audioWindowSize {
			b.tail = append(b.tail[:0], chunk[len(chunk)-audioWindowSize:]...)
			return
		}
		keepFromHead := audioWindowSize - len(chunk)
		if keepFromHead > len(b.head) {
			keepFromHead = len(b.head)
		}
		b.tail = make([]byte, 0, audioWindowSize)
		b.tail = append(b.tail, b.head[len(b.head)-keepFromHead:]...)
		b.tail = append(b.tail, chunk...)
		return
	}

	if len(chunk) >= audioWindowSize {
		b.tail = append(b.tail[:0], chunk[len(chunk)-audioWindowSize:]...)
		return
	}
	total := len(b.tail) + len(chunk)
	if total <= audioWindowSize {
		b.tail = append(b.tail, chunk...)
		return
	}
	drop := total - audioWindowSize
	copy(b.tail, b.tail[drop:])
	b.tail = b.tail[:len(b.tail)-drop]
	b.tail = append(b.tail, chunk...)
}

// ParseDurationMs extracts audio duration in milliseconds from either a JSON
// response (full or Head+Tail windowed) or an SRT/WebVTT subtitle response.
// Returns 0 when duration cannot be determined (unknown).
func (b *audioResponseBuffer) ParseDurationMs() int64 {
	if len(b.head) == 0 {
		return 0
	}
	if b.isJSON {
		if !b.truncated {
			return parseAudioTranscriptionDurationMs(b.head)
		}
		return parseWindowedAudioJSONDurationMs(b.head, b.tail)
	}
	if len(b.tail) > 0 {
		if ms := parseAudioSubtitleDurationMs(b.tail); ms > 0 {
			return ms
		}
	}
	return parseAudioSubtitleDurationMs(b.head)
}

func parseAudioTranscriptionDurationMs(body []byte) int64 {
	if len(body) == 0 {
		return 0
	}
	bodyJSON := unsafe.String(unsafe.SliceData(body), len(body))
	res := gjson.GetMany(bodyJSON, "usage.seconds", "duration", "segments.#.end")
	if secs, ok := parsePositiveVideoFloat(res[0]); ok {
		return secondsToMs(secs)
	}
	if secs, ok := parsePositiveVideoFloat(res[1]); ok {
		return secondsToMs(secs)
	}
	if res[2].IsArray() {
		var maxEnd float64
		res[2].ForEach(func(_, val gjson.Result) bool {
			if secs, ok := parsePositiveVideoFloat(val); ok && secs > maxEnd {
				maxEnd = secs
			}
			return true
		})
		if maxEnd > 0 {
			return secondsToMs(maxEnd)
		}
	}
	return 0
}

func isJSONNumberTerminator(b byte) bool {
	switch b {
	case ',', '}', ']', ' ', '\t', '\r', '\n':
		return true
	}
	return false
}

// parsePositiveFloatMatch extracts numeric matches from a JSON window while
// rejecting matches whose value touches a truncated window boundary (e.g.
// `"duration":123.45` cut after `123` at the 16 KiB head edge).
func parsePositiveFloatMatch(re *regexp.Regexp, data []byte, takeMax, truncatedEnd, truncatedStart bool) float64 {
	if len(data) == 0 {
		return 0
	}
	matches := re.FindAllSubmatchIndex(data, -1)
	var best float64
	for _, loc := range matches {
		if len(loc) < 4 || loc[2] < 0 || loc[3] < 0 {
			continue
		}
		fullStart, fullEnd := loc[0], loc[1]
		numStart, numEnd := loc[2], loc[3]
		// If the tail window was truncated at the start and the match begins at
		// byte 0, the key itself may be a suffix of a different field.
		if truncatedStart && fullStart == 0 {
			continue
		}
		// Ensure a quoted number has a closing quote, or an unquoted number is
		// followed by a valid JSON delimiter (not cut off at a truncated head
		// boundary).
		quoted := numStart > fullStart && data[numStart-1] == '"'
		if quoted {
			if fullEnd == numEnd || data[fullEnd-1] != '"' {
				continue
			}
		} else {
			if fullEnd < len(data) {
				if !isJSONNumberTerminator(data[fullEnd]) {
					continue
				}
			} else if truncatedEnd {
				// Number runs right up to a truncated window boundary: reject
				// rather than misreport a truncated prefix (e.g. 123.45 -> 123).
				continue
			}
		}
		f, err := strconv.ParseFloat(string(data[numStart:numEnd]), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 {
			continue
		}
		if !takeMax {
			return f
		}
		if f > best {
			best = f
		}
	}
	return best
}

func parseWindowedAudioJSONDurationMs(head, tail []byte) int64 {
	// 1. Prefer usage.seconds (typically at tail, check both tail and head).
	if secs := parsePositiveFloatMatch(audioUsageSecondsRe, tail, false, false, true); secs > 0 {
		return secondsToMs(secs)
	}
	if secs := parsePositiveFloatMatch(audioUsageSecondsRe, head, false, true, false); secs > 0 {
		return secondsToMs(secs)
	}
	// 2. Top-level duration (Whisper verbose_json emits it near the head).
	if secs := parsePositiveFloatMatch(audioDurationFieldRe, head, false, true, false); secs > 0 {
		return secondsToMs(secs)
	}
	if secs := parsePositiveFloatMatch(audioDurationFieldRe, tail, false, false, true); secs > 0 {
		return secondsToMs(secs)
	}
	// 3. Fallback to maximum segment end timestamp in the tail window.
	if maxEnd := parsePositiveFloatMatch(audioSegmentEndRe, tail, true, false, true); maxEnd > 0 {
		return secondsToMs(maxEnd)
	}
	if maxEnd := parsePositiveFloatMatch(audioSegmentEndRe, head, true, true, false); maxEnd > 0 {
		return secondsToMs(maxEnd)
	}
	return 0
}

// parseAudioSubtitleDurationMs extracts an approximate duration (ms) from the
// largest timestamp in an SRT or WebVTT transcript window.
func parseAudioSubtitleDurationMs(window []byte) int64 {
	if len(window) == 0 {
		return 0
	}
	matches := audioSubtitleTimestampRe.FindAllSubmatch(window, -1)
	var maxMs int64
	for _, m := range matches {
		if len(m) < 5 {
			continue
		}
		var hours int64
		if len(m[1]) > 0 {
			h, err := strconv.ParseInt(string(m[1]), 10, 64)
			if err != nil {
				continue
			}
			hours = h
		}
		minutes, errM := strconv.ParseInt(string(m[2]), 10, 64)
		seconds, errS := strconv.ParseInt(string(m[3]), 10, 64)
		millis, errMs := strconv.ParseInt(string(m[4]), 10, 64)
		if errM != nil || errS != nil || errMs != nil {
			continue
		}
		totalMs := ((hours*3600 + minutes*60 + seconds) * 1000) + millis
		if totalMs > maxMs {
			maxMs = totalMs
		}
	}
	return maxMs
}

func prepareAudioResponse(ctx wrapper.HttpContext, mode string) types.Action {
	switch mode {
	case audioModeSpeech:
		if !is2xx(ctx) {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		if !ctx.HasResponseBody() {
			ctx.SetContext(ResponseCompletedKey, true)
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		// Zero-buffered streaming passthrough: observe endOfStream without
		// buffering binary audio bytes so mid-stream client disconnects do not meter.
		ctx.SetContext(MediaPassthroughStreamKey, true)
		return types.ActionContinue
	case audioModeTranscription:
		if !is2xx(ctx) {
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		if !ctx.HasResponseBody() || ctx.IsBinaryResponseBody() {
			ctx.SetContext(ResponseCompletedKey, true)
			ctx.DontReadResponseBody()
			return types.ActionContinue
		}
		ct, _ := proxywasm.GetHttpResponseHeader("content-type")
		isJSON := strings.Contains(strings.ToLower(ct), "application/json")
		ctx.SetContext(AudioResponseBufKey, &audioResponseBuffer{isJSON: isJSON})
		return types.ActionContinue
	default:
		ctx.DontReadResponseBody()
		return types.ActionContinue
	}
}

func applyAudioReport(m *ModelUsageMetrics, ctx wrapper.HttpContext, mode string, completed bool) {
	if !completed || !is2xx(ctx) {
		return
	}
	switch mode {
	case audioModeSpeech:
		chars, ok := ctx.GetContext(AudioSpeechCharsKey).(int64)
		// A negative sentinel indicates the multipart `input` field exceeded
		// the scan limit and was truncated; omit input_characters instead of
		// silently under-reporting from a clipped prefix.
		if ok && chars < 0 {
			return
		}
		m.InputCharacters = &chars
	case audioModeTranscription:
		var durationMs int64
		if buf, ok := ctx.GetContext(AudioResponseBufKey).(*audioResponseBuffer); ok {
			durationMs = buf.ParseDurationMs()
		}
		// Omit input_duration_ms when unmeasured so the server records NULL
		// (unknown) instead of conflating it with 0 seconds.
		if durationMs > 0 {
			m.InputDurationMs = &durationMs
		}
	}
}
