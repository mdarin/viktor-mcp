package memory

import (
	"strings"
	"testing"
)

// Короткие тексты батчатся по счётчику (как раньше, до 32).
func TestNextBatchEnd_ShortTextsBatchByCount(t *testing.T) {
	texts := make([]string, 100)
	for i := range texts {
		texts[i] = "x"
	}
	want := []int{32, 64, 96, 100}
	start := 0
	for i, w := range want {
		end := nextBatchEnd(texts, start)
		if end != w {
			t.Fatalf("батч %d: end=%d, want %d", i, end, w)
		}
		start = end
	}
}

// Длинные чанки (4000 симв.) батчатся по объёму: 4 × 4000 = 16000 (cap).
func TestNextBatchEnd_LongTextsBatchByVolume(t *testing.T) {
	texts := make([]string, 10)
	for i := range texts {
		texts[i] = strings.Repeat("x", 4000)
	}
	for _, c := range []struct{ start, want int }{{0, 4}, {4, 8}, {8, 10}} {
		if end := nextBatchEnd(texts, c.start); end != c.want {
			t.Fatalf("start=%d: end=%d, want %d", c.start, end, c.want)
		}
	}
}

// Чанк больше cap'а идёт один, следующие за ним — обычным батчем.
func TestNextBatchEnd_OversizedChunkGoesAlone(t *testing.T) {
	texts := []string{strings.Repeat("x", 20000), "short", "short"}
	if end := nextBatchEnd(texts, 0); end != 1 {
		t.Fatalf("oversized: end=%d, want 1", end)
	}
	if end := nextBatchEnd(texts, 1); end != 3 {
		t.Fatalf("after oversized: end=%d, want 3", end)
	}
}

func TestNextBatchEnd_Empty(t *testing.T) {
	if end := nextBatchEnd(nil, 0); end != 0 {
		t.Fatalf("empty: end=%d, want 0", end)
	}
}
