package log

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"math"
	"os"
	"strings"
	"testing"
)

// captureStdout redirects os.Stdout while fn runs and returns what was written.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	defer func() { os.Stdout = orig }()

	fn()
	_ = w.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	return buf.String()
}

func TestStdioBackendMinLevel(t *testing.T) {
	b := NewStdioBackend(WithMinLevel(LevelWarn))
	out := captureStdout(t, func() {
		b.Log(context.Background(), LevelDebug, "debug msg")
		b.Log(context.Background(), LevelInfo, "info msg")
		b.Log(context.Background(), LevelWarn, "warn msg")
	})
	if strings.Contains(out, "debug msg") || strings.Contains(out, "info msg") {
		t.Fatalf("entries below MinLevel should be discarded, got: %q", out)
	}
	if !strings.Contains(out, "warn msg") {
		t.Fatalf("entries at or above MinLevel should be emitted, got: %q", out)
	}
}

func TestStdioBackendStackAtDoesNotFilter(t *testing.T) {
	// WithStackAt must not act as a level filter (BUG-16).
	b := NewStdioBackend(WithStackAt(LevelError))
	out := captureStdout(t, func() {
		b.Log(context.Background(), LevelInfo, "info msg")
	})
	if !strings.Contains(out, "info msg") {
		t.Fatalf("WithStackAt must not filter out lower-level entries, got: %q", out)
	}
}

func TestStdioBackendAddCaller(t *testing.T) {
	b := NewStdioBackend(AddCaller())
	out := captureStdout(t, func() {
		b.Log(context.Background(), LevelInfo, "with caller")
	})
	if !strings.Contains(out, "caller=") {
		t.Fatalf("AddCaller should emit a caller field, got: %q", out)
	}

	b2 := NewStdioBackend()
	out2 := captureStdout(t, func() {
		b2.Log(context.Background(), LevelInfo, "no caller")
	})
	if strings.Contains(out2, "caller=") {
		t.Fatalf("caller field should be absent by default, got: %q", out2)
	}
}

// panicMarshaler panics while being formatted, standing in for a value whose
// Stringer or MarshalJSON has a bug of its own.
type panicMarshaler struct{}

func (panicMarshaler) String() string { panic("marshal boom") }

// TestLogSurvivesPanickingAttr pins that a log statement cannot abort the
// goroutine that made it. Attribute values are arbitrary caller data, and
// logging happens on error paths — the worst possible moment to raise a second
// failure. Backends must degrade to a diagnostic instead.
func TestLogSurvivesPanickingAttr(t *testing.T) {
	backend := &StdioBackend{}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a panicking attribute escaped the backend: %v", r)
		}
	}()
	backend.Log(context.Background(), LevelError, "request failed", Any("payload", panicMarshaler{}))
}

// TestLogSurvivesPanickingBackendAttr pins that the recovery path is itself
// safe: the fallback re-renders the backend-level attrs (and formats the panic
// value), so when one of those is the value that panicked, a second panic must
// not escape past the consumed recover.
func TestLogSurvivesPanickingBackendAttr(t *testing.T) {
	b := NewStdioBackend(WithAttrs(map[string]any{"broken": panicMarshaler{}}))

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a panicking backend-level attr escaped the backend: %v", r)
		}
	}()

	out := captureStderr(t, func() {
		b.Log(context.Background(), LevelError, "request failed")
	})
	if out == "" {
		t.Fatal("a diagnostic line must still be emitted")
	}
}

// TestLogSurvivesSelfReferentialValue pins the case that cannot be recovered at
// all: fmt.Sprint has no cycle detection, so a self-referential container
// recurses until the goroutine stack is exhausted, and a stack overflow is
// fatal to the whole process. It has to be prevented before formatting starts.
func TestLogSurvivesSelfReferentialValue(t *testing.T) {
	cyclic := map[string]any{}
	cyclic["self"] = cyclic

	backend := &StdioBackend{}
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("a cyclic attribute escaped the backend: %v", r)
		}
	}()
	backend.Log(context.Background(), LevelError, "cyclic", Any("payload", cyclic))
}

// TestFormatAnyKeepsOrdinaryValues pins that the cycle guard does not degrade
// values that are merely nested.
func TestFormatAnyKeepsOrdinaryValues(t *testing.T) {
	nested := map[string]any{
		"a": []int{1, 2, 3},
		"b": map[string]string{"k": "v"},
	}
	shared := map[string]string{"x": "y"}
	// The same value twice side by side is not a cycle.
	sideBySide := []any{shared, shared}

	for _, v := range []any{42, "text", nested, sideBySide} {
		if got := formatAny(v); strings.Contains(got, "unformattable") {
			t.Errorf("formatAny(%v) = %q, want the value formatted", v, got)
		}
	}
}

// captureStderr mirrors captureStdout for entries the backend routes to stderr
// (LevelError and above).
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	orig := os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stderr = w
	defer func() { os.Stderr = orig }()

	fn()
	_ = w.Close()

	var buf bytes.Buffer
	if _, err := io.Copy(&buf, r); err != nil {
		t.Fatalf("io.Copy: %v", err)
	}
	return buf.String()
}

// TestStdioBackendStackAtAttachesStack pins that WithStackAt actually emits a
// stack trace at and above the configured level, and nothing below it.
func TestStdioBackendStackAtAttachesStack(t *testing.T) {
	b := NewStdioBackend(WithStackAt(LevelError))

	out := captureStdout(t, func() {
		b.Log(context.Background(), LevelInfo, "no stack here")
	})
	if strings.Contains(out, "stack=") {
		t.Errorf("entry below the stack level should not carry a stack, got: %q", out)
	}

	errOut := captureStderr(t, func() {
		b.Log(context.Background(), LevelError, "stack expected")
	})
	if !strings.Contains(errOut, "stack=") {
		t.Errorf("entry at the stack level should carry a stack, got: %q", errOut)
	}
	// This test lives in package log, which the stack trim treats as the log
	// package tree, so only the frames above it remain; that the stack begins at
	// the caller is pinned from outside the package (stdio_stack_test.go).
	if !strings.Contains(errOut, "goroutine ") || strings.Contains(errOut, "runtime/debug.Stack") {
		t.Errorf("stack should be a trimmed goroutine trace, got: %q", errOut)
	}
}

// TestStdioBackendStackAtDoesNotMutateCallerAttrs pins that attaching the stack
// does not write into a slice the caller may reuse.
func TestStdioBackendStackAtDoesNotMutateCallerAttrs(t *testing.T) {
	b := NewStdioBackend(WithStackAt(LevelError))
	attrs := make([]Attr, 1, 8)
	attrs[0] = String("key", "value")

	_ = captureStderr(t, func() {
		b.Log(context.Background(), LevelError, "msg", attrs...)
	})

	if len(attrs) != 1 {
		t.Fatalf("caller slice length changed to %d", len(attrs))
	}
	if attrs[0].Key != "key" {
		t.Errorf("caller slice was mutated: %+v", attrs[0])
	}
}

// TestStdioBackendRendersPresetAttrsInKeyOrder pins the rendering of
// backend-level attrs, which are formatted once when options are applied: keys
// are sorted, values are quoted when needed, and With adds to the set without
// changing the parent.
func TestStdioBackendRendersPresetAttrsInKeyOrder(t *testing.T) {
	parent := NewStdioBackend(WithAttrs(map[string]any{"b": 2, "a": "x y"}))
	child := parent.With(WithAttrs(map[string]any{"c": 3, "b": 4}))

	out := captureStdout(t, func() {
		parent.Log(context.Background(), LevelInfo, "p")
		child.Log(context.Background(), LevelInfo, "c", String("d", "5"))
	})
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 2 {
		t.Fatalf("lines = %q", lines)
	}
	if !strings.HasSuffix(lines[0], ` msg=p a="x y" b=2`) {
		t.Errorf("parent line = %q", lines[0])
	}
	if !strings.HasSuffix(lines[1], ` msg=c a="x y" b=4 c=3 d=5`) {
		t.Errorf("child line = %q", lines[1])
	}
}

// TestStdioBackendClampsOutOfRangeLevels pins that a level below LevelDebug is
// written as debug and one above LevelError as error, on error's stream.
func TestStdioBackendClampsOutOfRangeLevels(t *testing.T) {
	b := NewStdioBackend()
	out := captureStdout(t, func() {
		b.Log(context.Background(), Level(-1), "low")
	})
	if !strings.Contains(out, "level=debug msg=low") {
		t.Errorf("below-debug line = %q, want level=debug", out)
	}
	errOut := captureStderr(t, func() {
		b.Log(context.Background(), Level(127), "high")
	})
	if !strings.Contains(errOut, "level=error msg=high") {
		t.Errorf("above-error line = %q, want level=error on stderr", errOut)
	}
}

// TestStdioBackendClampsStackLevel pins that a stack level above LevelError
// attaches stacks at error, as the zapx backend does.
func TestStdioBackendClampsStackLevel(t *testing.T) {
	b := NewStdioBackend(WithStackAt(Level(127)))
	errOut := captureStderr(t, func() {
		b.Log(context.Background(), LevelError, "stack expected")
	})
	if !strings.Contains(errOut, "stack=") {
		t.Errorf("error entry should carry a stack, got: %q", errOut)
	}
}

func TestStdioBackendIsolatesPerKeyPresetPanicAndUsesSafefmtInRecover(t *testing.T) {
	b := NewStdioBackend(nil, WithAttrs(map[string]any{
		"a":      "ok",
		"broken": panicMarshaler{},
		"c":      "kept",
	}), nil)
	out := captureStdout(t, func() {
		b.Log(context.Background(), LevelInfo, "hello")
	})
	if !strings.Contains(out, "a=ok") || !strings.Contains(out, "c=kept") || !strings.Contains(out, "broken=") {
		t.Fatalf("preset attrs lost sibling keys: %q", out)
	}

	// Verify recover() path inside renderAttrValueSafely / safefmt handles cyclic values.
	cyclic := map[string]any{}
	cyclic["self"] = cyclic
	got := renderAttrValueSafely(cyclic)
	if !strings.Contains(got, "unformattable") {
		t.Fatalf("renderAttrValueSafely(cyclic) = %q, want unformattable", got)
	}
	if gotPanic := renderAttrValueSafely(panicMarshaler{}); !strings.Contains(gotPanic, "PANIC") {
		t.Fatalf("renderAttrValueSafely(panicMarshaler) = %q", gotPanic)
	}
}

type inlineGroupValuer struct{}

func (inlineGroupValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.String("resolved_inline", "yes"))
}

type scalarValuer struct{}

func (scalarValuer) LogValue() slog.Value {
	return slog.StringValue("resolved_scalar")
}

type cyclicInlineValuer struct{}

func (c cyclicInlineValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.Any("", c))
}

func TestStdioBackendSkipsEmptyAttrsAndInlinesEmptyKeyGroups(t *testing.T) {
	b := NewStdioBackend(
		WithAttrs(map[string]any{
			"":             "ignored_preset",
			"empty_preset": slog.GroupValue(),
			"keep":         "ok",
		}),
	).With(
		WithAttrs(map[string]any{
			"": slog.GroupValue(String("preset_inlined", "p")),
		}),
	)

	out := captureStdout(t, func() {
		b.Log(context.Background(), LevelInfo, "hello",
			slog.Attr{},
			String("", "ignored"),
			Group("empty"),
			Group("empty_zero", slog.Attr{}),
			Group("empty_nested", Group("inner")),
			Group("", String("inlined", "1"), Int("n", 2), slog.Attr{}, Group("empty_inner")),
			Group("outer", slog.Attr{}, Group("", String("k", "v")), Group("empty"), Int("m", 3)),
			Any("", inlineGroupValuer{}),
			Any("", scalarValuer{}),
			Float64("nan", math.NaN()),
			Float64("pos_inf", math.Inf(1)),
			Float64("neg_inf", math.Inf(-1)),
		)
	})

	line := strings.TrimSpace(out)
	wantSuffix := ` msg=hello preset_inlined=p keep=ok inlined=1 n=2 outer={k=v,m=3} resolved_inline=yes nan=NaN pos_inf=+Inf neg_inf=-Inf`
	if !strings.HasSuffix(line, wantSuffix) {
		t.Fatalf("line = %q, want suffix %q", line, wantSuffix)
	}
	for _, unwanted := range []string{`""=`, `empty=`, `empty_zero=`, `empty_nested=`, `empty_preset=`, `empty_inner=`, `ignored`, `resolved_scalar`} {
		if strings.Contains(line, unwanted) {
			t.Fatalf("line %q unexpectedly contained %q", line, unwanted)
		}
	}

	cyclicOut := captureStdout(t, func() {
		NewStdioBackend().Log(context.Background(), LevelInfo, "cyclic", Any("", cyclicInlineValuer{}))
	})
	if !strings.Contains(cyclicOut, "attr_error=") || !strings.Contains(cyclicOut, "unformattable") {
		t.Fatalf("cyclic inline output = %q, want attr_error with unformattable", cyclicOut)
	}
}

func TestStdioBackendDisableStackClearsInheritedStackAt(t *testing.T) {
	parent := NewStdioBackend(WithStackAt(LevelError))
	child := parent.With(DisableStack())
	reEnabled := child.With(WithStackAt(LevelError))

	parentOut := captureStderr(t, func() {
		parent.Log(context.Background(), LevelError, "parent_err")
	})
	if !strings.Contains(parentOut, "stack=") {
		t.Fatalf("parent should still emit stack, got %q", parentOut)
	}

	childOut := captureStderr(t, func() {
		child.Log(context.Background(), LevelError, "child_err")
	})
	if strings.Contains(childOut, "stack=") {
		t.Fatalf("child with DisableStack emitted unexpected stack: %q", childOut)
	}

	reEnabledOut := captureStderr(t, func() {
		reEnabled.Log(context.Background(), LevelError, "re_err")
	})
	if !strings.Contains(reEnabledOut, "stack=") {
		t.Fatalf("re-enabled child should emit stack again, got %q", reEnabledOut)
	}
}

// TestStackOptionsLastOneWins pins the order of the two stack options within
// one call.
func TestStackOptionsLastOneWins(t *testing.T) {
	t.Parallel()

	if o := NewOptions(DisableStack(), WithStackAt(LevelWarn)); o.DisableStack || o.AddStackAt == nil || *o.AddStackAt != LevelWarn {
		t.Errorf("WithStackAt last: options = %+v, want stacks at warn", o)
	}
	if o := NewOptions(WithStackAt(LevelWarn), DisableStack()); !o.DisableStack || o.AddStackAt != nil {
		t.Errorf("DisableStack last: options = %+v, want no stacks", o)
	}
}
