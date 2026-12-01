package main

import (
	"encoding/json"
	"testing"
)

func i64(n int64) *int64 { return &n }
func b(v bool) *bool     { return &v }

func TestMeasurementsFromContext(t *testing.T) {
	cases := []struct {
		name string
		rc   RequestContext
		want requestMeasurements
	}{
		{name: "empty context", rc: RequestContext{}},
		{name: "length only", rc: RequestContext{LengthBytes: i64(123)}, want: requestMeasurements{length: 123, hasLength: true}},
		{name: "zero length and zero tokens are measurements", rc: RequestContext{LengthBytes: i64(0), EstimatedTokens: i64(0), HasImage: b(false)}, want: requestMeasurements{hasLength: true, hasTokens: true, hasImage: true}},
		{name: "full", rc: RequestContext{LengthBytes: i64(10), EstimatedTokens: i64(7), HasImage: b(true)}, want: requestMeasurements{length: 10, hasLength: true, tokens: 7, hasTokens: true, image: true, hasImage: true}},
		{name: "negative tokens ignored", rc: RequestContext{EstimatedTokens: i64(-1)}, want: requestMeasurements{}},
		{name: "negative length ignored", rc: RequestContext{LengthBytes: i64(-1)}, want: requestMeasurements{}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := measurementsFromContext(c.rc); got != c.want {
				t.Fatalf("got %+v, want %+v", got, c.want)
			}
		})
	}
}

func TestRequestContextJSONRoundTrip(t *testing.T) {
	// The wire shape must keep "not measured" (nil) apart from measured zero
	// and false across the router -> lb boundary.
	rc := RequestContext{LengthBytes: i64(0), BodyModel: "m", EstimatedTokens: i64(0), HasImage: b(false)}
	data, err := json.Marshal(rc)
	if err != nil {
		t.Fatal(err)
	}
	var back RequestContext
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.EstimatedTokens == nil || *back.EstimatedTokens != 0 || back.HasImage == nil || *back.HasImage {
		t.Fatalf("measured zero/false lost: %s", data)
	}
	var none RequestContext
	if err := json.Unmarshal([]byte(`{"lengthBytes":5}`), &none); err != nil {
		t.Fatal(err)
	}
	if none.EstimatedTokens != nil || none.HasImage != nil {
		t.Fatalf("absent fields must unmarshal to nil: %+v", none)
	}
}
