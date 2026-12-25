package log_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"maps"
	"testing"
	"testing/slogtest"
	"time"

	"github.com/go-sphere/sphere/log"
	"github.com/go-sphere/sphere/log/logbuffer"
)

// lastEntry returns the newest entry of buf as its decoded JSON.
func lastEntry(t *testing.T, buf *logbuffer.Buffer) map[string]any {
	t.Helper()
	entries, _ := buf.History(0, 1, log.LevelDebug)
	if len(entries) != 1 {
		t.Fatal("no entry was recorded")
	}
	raw, err := json.Marshal(entries[0])
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.NewDecoder(bytes.NewReader(raw)).Decode(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

// TestSlogHandlerConformance runs the standard library's handler suite. The
// case about a zero Record.Time is skipped: a backend stamps its own time.
func TestSlogHandlerConformance(t *testing.T) {
	var buf *logbuffer.Buffer
	slogtest.Run(t, func(t *testing.T) slog.Handler {
		buf = logbuffer.New(1)
		return log.NewSlogHandler(buf)
	}, func(t *testing.T) map[string]any {
		if t.Name() == "TestSlogHandlerConformance/zero-time" {
			t.Skip("backends stamp their own time")
		}
		entry := lastEntry(t, buf)
		out := map[string]any{slog.TimeKey: entry["time"], slog.LevelKey: entry["level"], slog.MessageKey: entry["message"]}
		if attrs, ok := entry["attrs"].(map[string]any); ok {
			maps.Copy(out, attrs)
		}
		return out
	})
}

// TestSlogHandlerDerivedHandlersAreIndependent pins that handlers derived from
// one parent do not write into each other's attrs.
func TestSlogHandlerDerivedHandlersAreIndependent(t *testing.T) {
	buf := logbuffer.New(4)
	// Three steps leave spare capacity in a slice grown by append, which is where
	// siblings would meet.
	attrs := slog.New(log.NewSlogHandler(buf)).With("p", 1).With("q", 1).With("r", 1)
	groups := slog.New(log.NewSlogHandler(buf)).WithGroup("g").WithGroup("h")
	a, b := attrs.With("a", 1), attrs.With("b", 1)
	c, d := groups.WithGroup("c"), groups.WithGroup("d")
	for _, tc := range []struct {
		logger *slog.Logger
		want   string
	}{
		{a, `{"a":1,"p":1,"q":1,"r":1,"x":1}`},
		{b, `{"b":1,"p":1,"q":1,"r":1,"x":1}`},
		{c, `{"g":{"h":{"c":{"x":1}}}}`},
		{d, `{"g":{"h":{"d":{"x":1}}}}`},
		{attrs.With("x", 0), `{"p":1,"q":1,"r":1,"x":1}`},
	} {
		tc.logger.Info("m", "x", 1)
		if got, _ := json.Marshal(lastEntry(t, buf)["attrs"]); string(got) != tc.want {
			t.Errorf("attrs = %s, want %s", got, tc.want)
		}
	}
}

func TestSlogHandlerMapsLevels(t *testing.T) {
	buf := logbuffer.New(1)
	logger := slog.New(log.NewSlogHandler(buf))
	for level, want := range map[slog.Level]string{
		slog.LevelDebug - 4: "debug",
		slog.LevelDebug:     "debug",
		slog.LevelInfo:      "info",
		slog.LevelInfo + 1:  "info",
		slog.LevelWarn:      "warn",
		slog.LevelError:     "error",
		slog.LevelError + 4: "error",
	} {
		logger.Log(t.Context(), level, "m")
		if got := lastEntry(t, buf)["level"]; got != want {
			t.Errorf("slog level %v = %v, want %s", level, got, want)
		}
	}

	warn := slog.New(log.NewSlogHandler(logbuffer.New(1, log.WithMinLevel(log.LevelWarn))))
	if warn.Enabled(t.Context(), slog.LevelWarn-1) || !warn.Enabled(t.Context(), slog.LevelWarn) {
		t.Error("Enabled does not follow the backend's minimum level")
	}
	if !slog.New(log.NewSlogHandler(newSlogCapable())).Enabled(t.Context(), slog.LevelDebug) {
		t.Error("a backend without a level check must receive every level")
	}
}

// TestSlogRecordsAreWrittenLikeEntries pins that a record sent through the
// bridge of a combined backend reaches every child and carries the request's
// attrs, as an entry logged through a Logger does.
func TestSlogRecordsAreWrittenLikeEntries(t *testing.T) {
	first, second := logbuffer.New(1), logbuffer.New(1)
	type traceKey struct{}
	extract := func(ctx context.Context) []log.Attr { return []log.Attr{log.Any("trace_id", ctx.Value(traceKey{}))} }
	backend := log.WrapBackendWithContextMerge(log.NewMultiBackend(newSlogCapable(), first, second), extract)
	bridge, ok := backend.(log.SlogBackend)
	if !ok {
		t.Fatalf("%T is not a SlogBackend", backend)
	}
	ctx := context.WithValue(t.Context(), traceKey{}, "t1")
	ctx = log.ContextWithAttrs(ctx, log.String("request_id", "r1"), log.String("k", "ctx"))
	bridge.SlogLogger(log.WithName("lib")).WithGroup("g").InfoContext(ctx, "hello", "at", time.Second, "k", "call")
	want := `{"g":{"at":1000000000,"k":"call"},"k":"ctx","request_id":"r1","trace_id":"t1"}`
	for _, buf := range []*logbuffer.Buffer{first, second} {
		entry := lastEntry(t, buf)
		if got, _ := json.Marshal(entry["attrs"]); string(got) != want || entry["name"] != "lib" {
			t.Errorf("name %v, attrs %s, want lib, %s", entry["name"], got, want)
		}
	}
}
