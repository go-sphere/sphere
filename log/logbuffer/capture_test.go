package logbuffer

import (
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/go-sphere/sphere/log"
)

type namedString string

// TestBufferBoundsTextSize pins that no text in an entry grows past the limit,
// whichever way it got there: requests decide how long a path or a User-Agent
// is, and the ring only counts entries.
func TestBufferBoundsTextSize(t *testing.T) {
	huge := strings.Repeat("x", 1<<20)
	b := New(1, log.WithAttrs(map[string]any{"preset": huge}))
	log.NewLogger(b).Info(huge,
		log.String("string", huge),
		log.Any("named", namedString(huge)),
		log.Err(errors.New(huge)),
		log.Any("json", []string{huge}),
		log.Any("text", []any{func() {}, huge}),
		log.Group("g", log.String("inner", huge)),
	)
	entries, _ := b.History(0, 1, log.LevelDebug)
	raw, err := json.Marshal(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	if limit := 8 * (maxTextBytes + 100); len(raw) > limit {
		t.Errorf("entry is %d bytes of JSON, want at most %d", len(raw), limit)
	}
	if got := strings.Count(string(raw), "...[truncated]"); got != 8 {
		t.Errorf("%d texts are marked as truncated, want 8", got)
	}
}

func TestCaptureCutsBetweenCharacters(t *testing.T) {
	exact := strings.Repeat("x", maxTextBytes)
	for in, want := range map[string]string{
		"":                                     "",
		exact:                                  exact,
		exact + "x":                            exact + "...[truncated]",
		exact[2:] + "报告":                       exact[2:] + "...[truncated]",
		strings.Repeat("\x80", maxTextBytes+1): strings.Repeat("\x80", maxTextBytes-4) + "...[truncated]",
	} {
		if got := capture(in); got != want {
			t.Errorf("capture of %d bytes = %d bytes ending in %q", len(in), len(got), got[max(0, len(got)-20):])
		}
	}
}

// TestBufferDoesNotKeepTheSourceOfAShortText pins that a short text cut out of
// a large one, as a path is out of a request line, does not keep the large one
// alive.
func TestBufferDoesNotKeepTheSourceOfAShortText(t *testing.T) {
	const entries, size = 64, 1 << 20
	b := New(entries)
	heap := func() uint64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	before := heap()
	for range entries {
		line := strings.Repeat("x", size)
		log.NewLogger(b).Info(line[:10], log.String("path", line[:10]))
	}
	if after := heap(); after > before+entries*size/4 {
		t.Errorf("the ring keeps %d MiB alive", (after-before)>>20)
	}
	runtime.KeepAlive(b)
}

func TestNestedViewKeepsParentAttrs(t *testing.T) {
	b := New(1)
	view := b.With(log.WithAttrs(map[string]any{"a": 1, "b": 1})).With(log.WithAttrs(map[string]any{"b": 2}))
	log.NewLogger(view).Info("m")
	entries, _ := b.History(0, 1, log.LevelDebug)
	if attrs := entries[0].Attrs; attrs["a"] != 1 || attrs["b"] != 2 {
		t.Errorf("attrs = %v, want a=1 b=2", attrs)
	}
}

// TestSubscribeTruncatedOnlyWhenEntriesAreMissing pins the boundary: a cursor
// just before the oldest retained entry has missed nothing.
func TestSubscribeTruncatedOnlyWhenEntriesAreMissing(t *testing.T) {
	b := New(3)
	for range 5 {
		log.NewLogger(b).Info("m")
	}
	for from, want := range map[uint64]bool{1: true, 2: false, 3: false, 5: false} {
		sub := b.Subscribe(SubscribeOptions{FromSeq: from})
		sub.Cancel()
		if sub.Truncated != want {
			t.Errorf("FromSeq %d: Truncated = %v, want %v", from, sub.Truncated, want)
		}
	}
}
