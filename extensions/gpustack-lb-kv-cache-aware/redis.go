package main

// The read side of the KV index.
//
// One EVAL reads every block key in one round trip: the hot path already pays
// one callout for /tokenize, and up to 128 sequential HGETALLs would be worse
// than the callout itself. The script returns, per key, the field/value pairs
// flattened behind a length -- the same "no mixed types" discipline
// gpustack-lb's scripts use.

import (
	"fmt"
	"strconv"

	"github.com/tidwall/resp"
)

type respValue = resp.Value

// blockLookupScript:
//
//	KEYS: gpustack:kv:block:{model}@{hash}, one per block
//	reply: for each key, count, then count*2 field/value strings
//
// ⚠️ All keys must live in one Redis slot. The collector's key format is fixed
// (`gpustack:kv:block:model@hash`, no hash tag), so this requires a standalone
// Redis -- the deployment shape aistack ships. On a Redis Cluster the script
// is rejected with CROSSSLOT, which degrades to "no opinion" rather than a
// failed request.
const blockLookupScript = `
local out = {}
for i = 1, #KEYS do
  local flat = redis.call('HGETALL', KEYS[i])
  out[#out + 1] = string.format('%d', #flat)
  for j = 1, #flat do
    out[#out + 1] = flat[j]
  end
end
return out
`

func toInterfaces(values []string) []interface{} {
	out := make([]interface{}, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}

// decodeBlockReply turns the flattened reply into one field->value map per
// key.
//
// **Pure**, and it fails the whole reply rather than returning a partial one:
// a short or malformed array means the layout is not what the script
// promises, and reading a misaligned tail as another key's fields would
// attribute blocks to the wrong instance.
func decodeBlockReply(numKeys int, response resp.Value) ([]map[string]string, error) {
	if err := response.Error(); err != nil {
		return nil, err
	}
	arr := response.Array()

	out := make([]map[string]string, 0, numKeys)
	pos := 0
	for keyIndex := 0; keyIndex < numKeys; keyIndex++ {
		if pos >= len(arr) {
			return nil, fmt.Errorf("reply ended before key %d of %d", keyIndex+1, numKeys)
		}
		count, err := strconv.Atoi(arr[pos].String())
		if err != nil || count < 0 {
			return nil, fmt.Errorf("unparseable field count %q", arr[pos].String())
		}
		pos++
		if pos+count*2 > len(arr) {
			return nil, fmt.Errorf("reply too short for key %d: need %d values, have %d",
				keyIndex+1, count*2, len(arr)-pos)
		}
		fields := make(map[string]string, count)
		for i := 0; i < count; i++ {
			field := arr[pos].String()
			value := arr[pos+1].String()
			fields[field] = value
			pos += 2
		}
		out = append(out, fields)
	}
	if pos != len(arr) {
		return nil, fmt.Errorf("reply has %d trailing values", len(arr)-pos)
	}
	return out, nil
}
