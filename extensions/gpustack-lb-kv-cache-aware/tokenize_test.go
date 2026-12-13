package main

import (
	"strings"
	"testing"
)

func TestDecodeTokens(t *testing.T) {
	tokens, err := decodeTokens(200, []byte(`{"count":2,"tokens":[1,2]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(tokens) != 2 || tokens[0] != 1 || tokens[1] != 2 {
		t.Fatalf("tokens = %v", tokens)
	}
}

func TestDecodeTokensRejectsBadReplies(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"non-200":      {500, `{"tokens":[1]}`},
		"bad json":     {200, `not json`},
		"empty tokens": {200, `{"tokens":[]}`},
		"out of range": {200, `{"tokens":[4294967296]}`},
	} {
		if _, err := decodeTokens(tc.status, []byte(tc.body)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestBuildTokenizeRequestChatForwardsMessages(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	prompt, messages, chat := tokenizeInput(body)
	if !chat || prompt != "" || len(messages) == 0 {
		t.Fatalf("chat input = (%q, %q, %v)", prompt, messages, chat)
	}

	req, err := buildTokenizeRequest("m", prompt, messages)
	if err != nil {
		t.Fatal(err)
	}
	got := string(req)
	if !strings.Contains(got, `"messages":[{"role":"user","content":"hi"}]`) {
		t.Fatalf("messages were not forwarded verbatim: %s", got)
	}
	if !strings.Contains(got, `"add_generation_prompt":true`) {
		t.Fatalf("chat request must ask for the generation prompt: %s", got)
	}
	if strings.Contains(got, `"prompt"`) {
		t.Fatalf("chat request must not carry a rendered prompt: %s", got)
	}
}

func TestTokenizeInputCompletion(t *testing.T) {
	prompt, messages, chat := tokenizeInput([]byte(`{"prompt":"hello"}`))
	if chat || messages != nil || prompt != "hello" {
		t.Fatalf("completion input = (%q, %q, %v)", prompt, messages, chat)
	}
}

func TestTokenizeInputAbstainsWithoutText(t *testing.T) {
	prompt, messages, chat := tokenizeInput([]byte(`{"messages":[]}`))
	if prompt != "" || messages != nil || chat {
		t.Fatalf("empty messages = (%q, %q, %v)", prompt, messages, chat)
	}
}

func TestTokenizeTargetPrefersInstance(t *testing.T) {
	cands := []candidate{
		{Cluster: "outbound|443||api.example.com", Kind: "provider"},
		{Cluster: "outbound|80||model-1-1.static", Kind: "instance"},
	}
	if got := tokenizeTarget(cands); got.Cluster != "outbound|80||model-1-1.static" {
		t.Fatalf("tokenize target = %q, want the instance", got.Cluster)
	}
}

func TestBuildBlockKeys(t *testing.T) {
	keys, index := buildBlockKeys("m", []uint64{1, 2, 2})
	if len(keys) != 2 {
		t.Fatalf("keys = %v, want one per distinct hash", keys)
	}
	if _, ok := index[blockKey("m", 1)]; !ok {
		t.Fatalf("missing key for hash 1: %v", keys)
	}
}

func TestBuildBlockKeysSkipsEmptyModel(t *testing.T) {
	keys, index := buildBlockKeys("", []uint64{1})
	if len(keys) != 0 || len(index) != 0 {
		t.Fatalf("an empty model must produce no keys, got %v", keys)
	}
}

func TestKVScoresLongestPrefixOnly(t *testing.T) {
	hashes := []uint64{1, 2, 3, 4}
	models := []string{"m", "m", "m"}
	keys, index := buildBlockKeys("m", hashes)

	// Candidate a holds blocks 1..2, b holds all four, c holds nothing.
	fields := make([]map[string]string, len(keys))
	for i := range fields {
		fields[i] = map[string]string{}
	}
	fields[index[blockKey("m", 1)]]["model-1-1"] = "100"
	fields[index[blockKey("m", 2)]]["model-1-1"] = "100"
	for _, hash := range hashes {
		fields[index[blockKey("m", hash)]]["model-1-2"] = "100"
	}

	cands := []candidate{
		{Cluster: "outbound|80||model-1-1.static"},
		{Cluster: "outbound|80||model-1-2.static"},
		{Cluster: "outbound|80||model-1-3.static"},
	}
	scores := kvScores(cands, models, "m", hashes, index, fields)

	if scores[cands[0].Key()] != 0.5 {
		t.Errorf("a = %v, want 0.5", scores[cands[0].Key()])
	}
	if scores[cands[1].Key()] != 1.0 {
		t.Errorf("b = %v, want 1.0", scores[cands[1].Key()])
	}
	if _, ok := scores[cands[2].Key()]; ok {
		t.Error("a candidate with no blocks must be absent from the map")
	}
}

// Standardized block hashes are independent, so a later block alone proves
// nothing about the earlier ones. A pod holding block 3 but not block 1 must
// not be credited with a prefix.
func TestKVScoresRequiresContiguousPrefix(t *testing.T) {
	hashes := []uint64{1, 2, 3}
	models := []string{"m"}
	keys, index := buildBlockKeys("m", hashes)

	fields := make([]map[string]string, len(keys))
	for i := range fields {
		fields[i] = map[string]string{}
	}
	fields[index[blockKey("m", 2)]]["model-1-1"] = "100"
	fields[index[blockKey("m", 3)]]["model-1-1"] = "100"

	cands := []candidate{{Cluster: "outbound|80||model-1-1.static"}}
	scores := kvScores(cands, models, "m", hashes, index, fields)
	if _, ok := scores[cands[0].Key()]; ok {
		t.Fatalf("a suffix-only hit must not score: %v", scores)
	}
}

// A shorter prompt's single first block is still a valid prefix.
func TestKVScoresAcceptsShorterPrefix(t *testing.T) {
	hashes := []uint64{1, 2, 3}
	models := []string{"m"}
	keys, index := buildBlockKeys("m", hashes)

	fields := make([]map[string]string, len(keys))
	for i := range fields {
		fields[i] = map[string]string{}
	}
	fields[index[blockKey("m", 1)]]["model-1-1"] = "100"

	cands := []candidate{{Cluster: "outbound|80||model-1-1.static"}}
	scores := kvScores(cands, models, "m", hashes, index, fields)
	if scores[cands[0].Key()] != 1.0/3.0 {
		t.Fatalf("score = %v, want 1/3", scores[cands[0].Key()])
	}
}

// Tokens from one model's tokenizer do not describe another model's blocks.
func TestKVScoresSkipsOtherModels(t *testing.T) {
	hashes := []uint64{1}
	models := []string{"other"}
	keys, index := buildBlockKeys("m", hashes)

	fields := make([]map[string]string, len(keys))
	for i := range fields {
		fields[i] = map[string]string{}
	}
	fields[index[blockKey("m", 1)]]["model-1-1"] = "100"

	cands := []candidate{{Cluster: "outbound|80||model-1-1.static"}}
	scores := kvScores(cands, models, "m", hashes, index, fields)
	if len(scores) != 0 {
		t.Fatalf("a candidate on another model must be skipped, got %v", scores)
	}
}
