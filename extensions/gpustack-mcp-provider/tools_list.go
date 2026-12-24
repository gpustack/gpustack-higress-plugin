package main

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// filterToolsListJSON removes the tools the caller may not use from a
// JSON-RPC tools/list response. Only `result.tools` is touched: every other
// field, and every kept tool's raw bytes (schema included), survive as they
// arrived. A response with no tools array is returned unchanged, which is
// also how a notification or an unrelated message passes through.
func filterToolsListJSON(body []byte, allowed func(name string) bool) ([]byte, bool, error) {
	tools := gjson.GetBytes(body, "result.tools")
	if !tools.IsArray() {
		return body, false, nil
	}
	arr := tools.Array()
	out := body
	changed := false
	// Delete from the end so the indices of the remaining tools stay valid.
	for i := len(arr) - 1; i >= 0; i-- {
		if allowed(arr[i].Get("name").String()) {
			continue
		}
		var err error
		out, err = sjson.DeleteBytes(out, "result.tools."+strconv.Itoa(i))
		if err != nil {
			return body, false, err
		}
		changed = true
	}
	return out, changed, nil
}

// filterToolsListSSE filters a text/event-stream tools/list response. The
// stream is re-emitted with canonical `\n` framing: each event keeps its
// non-data lines (event:, id:, retry:, comments) and its data payload is
// replaced only when it is a tools/list response. A payload that cannot be
// parsed is left alone.
func filterToolsListSSE(body []byte, allowed func(name string) bool) ([]byte, bool) {
	normalized := bytes.ReplaceAll(body, []byte("\r\n"), []byte("\n"))
	normalized = bytes.ReplaceAll(normalized, []byte("\r"), []byte("\n"))
	events := bytes.Split(normalized, []byte("\n\n"))
	var out bytes.Buffer
	changed := false
	for _, event := range events {
		if len(event) == 0 {
			continue
		}
		filtered, c := filterSSEEvent(event, allowed)
		changed = changed || c
		out.Write(filtered)
		out.WriteString("\n\n")
	}
	return out.Bytes(), changed
}

// filterSSEEvent filters one event. The first data line is replaced with the
// filtered payload and the remaining data lines are dropped; a multi-line
// data payload is one JSON message either way.
func filterSSEEvent(event []byte, allowed func(name string) bool) ([]byte, bool) {
	lines := strings.Split(string(event), "\n")
	var data []string
	for _, line := range lines {
		if payload, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(payload, " "))
		}
	}
	if len(data) == 0 {
		return event, false
	}
	payload := []byte(strings.Join(data, "\n"))
	filtered, changed, err := filterToolsListJSON(payload, allowed)
	if err != nil || !changed {
		return event, false
	}
	var out strings.Builder
	wroteData := false
	for _, line := range lines {
		if strings.HasPrefix(line, "data:") {
			if !wroteData {
				out.WriteString("data: ")
				out.Write(filtered)
				out.WriteString("\n")
				wroteData = true
			}
			continue
		}
		out.WriteString(line)
		out.WriteString("\n")
	}
	result := out.String()
	// The split above lost the event's terminator; drop the final newline so
	// the caller's "\n\n" is the only one after the last line.
	return []byte(strings.TrimSuffix(result, "\n")), true
}
