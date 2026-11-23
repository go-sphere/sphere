package log

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/go-sphere/sphere/log/internal/safefmt"
)

// selfReferentialValuer resolves to a group that contains itself. The cycle
// runs through slog.KindGroup, never through a reflect container, so only the
// group path's depth bound can cut it.
type selfReferentialValuer struct{}

func (selfReferentialValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.Any("self", selfReferentialValuer{}))
}

// TestFormatSlogValueBoundsGroupCycles pins that a LogValuer resolving to a
// group containing itself is reported as unformattable instead of recursing
// until the goroutine stack is exhausted, which is fatal to the process and
// cannot be recovered.
func TestFormatSlogValueBoundsGroupCycles(t *testing.T) {
	got := formatSlogValue(Any("g", selfReferentialValuer{}).Value)
	if !strings.Contains(got, "unformattable") {
		t.Fatalf("formatSlogValue = %q, want the placeholder for a cyclic group", got)
	}
}

// branchingValuer resolves to a group that contains itself twice, so each
// level doubles the work the depth bound alone would allow.
type branchingValuer struct{}

func (branchingValuer) LogValue() slog.Value {
	return slog.GroupValue(slog.Any("a", branchingValuer{}), slog.Any("b", branchingValuer{}))
}

// TestFormatSlogValueBoundsBranchingGroupCycles pins that a self-referential
// group with more than one member is cut off by the node budget instead of
// doing 2^maxFormatDepth work.
func TestFormatSlogValueBoundsBranchingGroupCycles(t *testing.T) {
	done := make(chan string, 1)
	go func() { done <- formatSlogValue(Any("g", branchingValuer{}).Value) }()
	select {
	case got := <-done:
		if !strings.Contains(got, "unformattable") {
			t.Fatalf("formatSlogValue = %q, want the placeholder for a cyclic group", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("formatSlogValue did not return within 5s")
	}
}

// TestFormatSlogValueBoundsDeepGroups pins the other half of the bound: a group
// nested deeper than maxFormatDepth is truncated rather than formatted.
func TestFormatSlogValueBoundsDeepGroups(t *testing.T) {
	attr := String("leaf", "value")
	for range maxFormatDepth + 1 {
		attr = Attr{Key: "g", Value: slog.GroupValue(attr)}
	}
	if got := formatSlogValue(attr.Value); !strings.Contains(got, "unformattable") {
		t.Fatalf("formatSlogValue = %q, want the placeholder for a too-deep group", got)
	}
}

// TestFormatAnyAliasingSubSliceIsNotACycle pins that a slice's identity is not
// just the backing-array base: a sub-slice that merely aliases an ancestor
// shares that base without forming a cycle, and fmt.Sprint terminates on it.
func TestFormatAnyAliasingSubSliceIsNotACycle(t *testing.T) {
	s := make([]any, 3)
	s[2] = s[0:1]

	if got := formatAny(s); strings.Contains(got, "unformattable") {
		t.Fatalf("formatAny = %q, want the aliasing slice formatted", got)
	}

	cyclic := make([]any, 1)
	cyclic[0] = cyclic
	if got := formatAny(cyclic); !strings.Contains(got, "unformattable") {
		t.Fatalf("formatAny = %q, want a genuine self-reference rejected", got)
	}
}

// TestQuoteIfNeededEscapesStructuralAndControlCharacters pins that values which
// would otherwise change the shape of a logfmt line — or inject terminal
// escapes — are quoted. A group value must not be indistinguishable from two
// members, and a control character must not be able to forge a line.
func TestQuoteIfNeededEscapesStructuralAndControlCharacters(t *testing.T) {
	for _, in := range []string{"a,b", "a}b", "a{b", "a\nb", "a=b", "a b", "\x1b[31mred", "\x00", `a"b`, ""} {
		if got := quoteIfNeeded(in); got == in {
			t.Errorf("quoteIfNeeded(%q) = %q, want it escaped", in, got)
		}
	}
	if got := quoteIfNeeded("plain"); got != "plain" {
		t.Errorf("quoteIfNeeded(plain) = %q, want it unchanged", got)
	}
}

// TestFormatGroupQuotesKeysAndValues pins that group keys take the same escaping
// as values, so a key containing a delimiter cannot break the group structure.
func TestFormatGroupQuotesKeysAndValues(t *testing.T) {
	got := formatSlogValue(Group("g", String("k,x", "a,b")).Value)
	if !strings.Contains(got, `"k,x"`) || !strings.Contains(got, `"a,b"`) {
		t.Fatalf("formatSlogValue = %q, want key and value quoted", got)
	}
}

// holder is a Stringer and an error that points into a graph with cycles, as a
// protobuf message or an error carrying an *http.Request does. fmt calls its
// method and never looks inside, so the cycle is harmless and the text must not
// be replaced by a placeholder.
type holder struct {
	self *holder
	text string
}

func (h *holder) String() string { return h.text }

type holderErr struct{ *holder }

func (e holderErr) Error() string { return e.text }

// TestFormatAnyFollowsFmtNotTheObjectGraph pins that the cycle guard refuses
// only what fmt would really recurse through. Values with a String or Error
// method are formatted by calling it, and a pointer below the top level is
// printed as an address, so neither is walked.
func TestFormatAnyFollowsFmtNotTheObjectGraph(t *testing.T) {
	h := &holder{text: "hello"}
	h.self = h

	if got := formatAny(h); got != "hello" {
		t.Errorf("formatAny(Stringer holding a cycle) = %q, want its String text", got)
	}
	e := holderErr{h}
	if got := formatAny(e); got != "hello" {
		t.Errorf("formatAny(error holding a cycle) = %q, want its Error text", got)
	}
	if got := formatAny(fmt.Errorf("call: %w", e)); got != quoteIfNeeded("call: hello") {
		t.Errorf("formatAny(wrapped error) = %q, want the wrapped message", got)
	}
	// A struct with a pointer cycle through a field is printed with the pointer
	// as an address, which cannot recurse.
	type plain struct {
		Next *plain
		ID   int
	}
	p := &plain{ID: 7}
	p.Next = p
	if got := formatAny(p); strings.Contains(got, "unformattable") {
		t.Errorf("formatAny(pointer cycle through a field) = %q, want it formatted", got)
	}
	// What fmt does recurse through is still refused.
	m := map[string]any{}
	m["self"] = m
	if got := formatAny(m); !strings.Contains(got, "unformattable") {
		t.Errorf("formatAny(self-referencing map) = %q, want the unformattable placeholder", got)
	}
}

// TestFormatAnyFormatsDeepErrorChain pins that an error chain is formatted by
// its Error method, however long: the structural depth bound does not apply to
// a value fmt formats by calling a method.
func TestFormatAnyFormatsDeepErrorChain(t *testing.T) {
	err := errors.New("root")
	for i := range 400 {
		err = fmt.Errorf("layer %d: %w", i, err)
	}
	if got := formatAny(err); got != quoteIfNeeded(err.Error()) {
		t.Fatalf("formatAny = %q, want the error message", got)
	}
}

// TestFormatAnyBoundsNestedContainers pins the structural depth bound, which
// applies to the containers fmt recurses through: a slice in an interface in a
// slice costs two levels per nesting, so 60 levels fit under the bound of 128
// and 70 do not.
func TestFormatAnyBoundsNestedContainers(t *testing.T) {
	nest := func(n int) any {
		var v any = "leaf"
		for range n {
			v = []any{v}
		}
		return v
	}
	if got := formatAny(nest(60)); strings.Contains(got, "unformattable") {
		t.Errorf("formatAny(60 nested slices) = %q, want it formatted", got)
	}
	if got := formatAny(nest(70)); !strings.Contains(got, "unformattable") {
		t.Errorf("formatAny(70 nested slices) = %q, want the placeholder", got)
	}
}

// TestFormatAnyWalksSharedSubtreesOnce pins that the cycle check stays linear
// on values whose subtrees are shared rather than cyclic: each level below holds
// the previous one twice, so a 50-level value has 50 distinct slices but 2^50
// paths. Only the check is timed: fmt itself would print every path.
func TestFormatAnyWalksSharedSubtreesOnce(t *testing.T) {
	var d any = []any{"leaf"}
	for range 50 {
		d = []any{d, d}
	}
	done := make(chan bool, 1)
	go func() {
		_, ok := safefmt.Check(d)
		done <- ok
	}()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("Check refused a value with shared subtrees that has no cycle")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Check did not finish on a value with shared subtrees")
	}
}

func TestFormatGroupSkipsEmptyAndInlinesEmptyKeyMembers(t *testing.T) {
	got := formatSlogValue(Group("outer",
		slog.Attr{},
		String("", "ignored"),
		Group("empty"),
		Group("empty_zero", slog.Attr{}),
		Group("", String("a", "1"), Int("b", 2)),
		String("c", "3"),
	).Value)
	if want := "{a=1,b=2,c=3}"; got != want {
		t.Fatalf("formatSlogValue = %q, want %q", got, want)
	}
}
