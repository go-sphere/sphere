package log_test

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/go-sphere/sphere/log"
)

// TestStdioStackStartsAtTheCallSite pins that the stack attr begins at the code
// that logged, as the zapx stack does, instead of at runtime/debug.Stack and the
// log package's own frames.
func TestStdioStackStartsAtTheCallSite(t *testing.T) {
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	lg := log.NewLogger(log.NewStdioBackend(log.WithStackAt(log.LevelError)))
	lg.Error("boom")
	os.Stderr = orig
	_ = w.Close()
	raw, _ := io.ReadAll(r)
	out := string(raw)

	_, stack, ok := strings.Cut(out, "stack=")
	if !ok {
		t.Fatalf("no stack attr in %q", out)
	}
	// The attr is quoted, so frames are separated by a literal \n.
	frames := strings.Split(stack, "\\n")
	if len(frames) < 2 || !strings.Contains(frames[1], "TestStdioStackStartsAtTheCallSite") {
		t.Fatalf("stack does not begin at the logging code; first frames: %q", frames[:min(len(frames), 4)])
	}
}
