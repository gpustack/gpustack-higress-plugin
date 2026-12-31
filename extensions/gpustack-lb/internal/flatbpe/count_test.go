package flatbpe

import "testing"

func TestCount(t *testing.T) {
	for text, want := range map[string]int64{
		"": 0, "你好": 1, "hello world": 2, "antidisestablishmentarianism": 6, "お誕生日おめでとう": 8, "2 + 2 = 4": 7,
	} {
		if n, ok := Count(text, 100); !ok || n != want {
			t.Errorf("%q: got %d, want %d", text, n, want)
		}
	}
}
