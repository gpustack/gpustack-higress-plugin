package main

import (
	"errors"
	"testing"

	"github.com/tidwall/resp"
)

func TestDecodeBlockReply(t *testing.T) {
	reply := resp.ArrayValue([]resp.Value{
		resp.IntegerValue(2),
		resp.StringValue("model-1-1"), resp.StringValue("1700000000"),
		resp.StringValue("model-1-2"), resp.StringValue("1700000001"),
		resp.IntegerValue(0),
	})

	fields, err := decodeBlockReply(2, reply)
	if err != nil {
		t.Fatal(err)
	}
	if len(fields) != 2 {
		t.Fatalf("got %d field maps, want 2", len(fields))
	}
	if fields[0]["model-1-1"] != "1700000000" || fields[0]["model-1-2"] != "1700000001" {
		t.Errorf("first key fields = %v", fields[0])
	}
	if len(fields[1]) != 0 {
		t.Errorf("second key should be empty, got %v", fields[1])
	}
}

func TestDecodeBlockReplyRejectsMalformedReplies(t *testing.T) {
	cases := map[string]struct {
		numKeys int
		reply   resp.Value
	}{
		"error reply":   {1, resp.ErrorValue(errors.New("boom"))},
		"missing key":   {2, resp.ArrayValue([]resp.Value{resp.IntegerValue(0)})},
		"short fields":  {1, resp.ArrayValue([]resp.Value{resp.IntegerValue(2), resp.StringValue("f")})},
		"trailing data": {1, resp.ArrayValue([]resp.Value{resp.IntegerValue(0), resp.StringValue("extra")})},
		"bad count":     {1, resp.ArrayValue([]resp.Value{resp.StringValue("nope")})},
	}
	for name, tc := range cases {
		if _, err := decodeBlockReply(tc.numKeys, tc.reply); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
