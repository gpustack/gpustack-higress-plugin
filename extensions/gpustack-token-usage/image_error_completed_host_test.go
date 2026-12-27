package main

import "testing"

// ref gpustack/gpustack#7528: an upstream error whose body reached its end is
// completed=true for chat, embeddings and rerank. Image generation skipped
// its error body, so the same failure was reported completed=false.
func TestImageUpstreamErrorCompletedLikeOtherOperations(t *testing.T) {
	errBody := []byte(`{"error":{"message":"boom","type":"server_error"}}`)
	cases := []struct {
		name string
		x    imageExchange
		want bool
	}{
		{
			name: "chat 500 with a body",
			x: imageExchange{path: "/v1/chat/completions", contentType: "application/json",
				body:   []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`),
				status: "500", respHeaders: jsonType(), chunks: [][]byte{errBody}},
			want: true,
		},
		{
			name: "embeddings 500 with a body",
			x: imageExchange{path: "/v1/embeddings", contentType: "application/json",
				body:   []byte(`{"model":"m","input":"hi"}`),
				status: "500", respHeaders: jsonType(), chunks: [][]byte{errBody}},
			want: true,
		},
		{
			name: "image generation 500 with a body",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json",
				body:   []byte(`{"model":"flux","prompt":"a cat","n":4,"size":"1024x1024"}`),
				status: "500", respHeaders: jsonType(), chunks: [][]byte{errBody}},
			want: true,
		},
		{
			name: "image generation 503 stream error with a body",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json",
				body:   []byte(`{"model":"flux","prompt":"a cat","stream":true}`),
				status: "503", respHeaders: jsonType(), chunks: [][]byte{errBody}},
			want: true,
		},
		{
			name: "image generation 500 whose body was abandoned",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json",
				body:   []byte(`{"model":"flux","prompt":"a cat"}`),
				status: "500", respHeaders: jsonType(), chunks: [][]byte{errBody[:10]}, abandon: true},
			want: false,
		},
		{
			name: "image generation header-only 500",
			x: imageExchange{path: "/v1/images/generations", contentType: "application/json",
				body:   []byte(`{"model":"flux","prompt":"a cat"}`),
				status: "500", respHeaders: jsonType(), chunks: nil},
			want: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			report := runImageExchange(t, c.x)
			if got := report.Get("completed").Bool(); got != c.want {
				t.Errorf("completed = %v, want %v (report %s)", got, c.want, report.Raw)
			}
			if c.x.path == "/v1/images/generations" {
				if got := report.Get("image_count").Int(); got != 0 {
					t.Errorf("image_count = %d on a failed image request; want 0", got)
				}
			}
		})
	}
}
