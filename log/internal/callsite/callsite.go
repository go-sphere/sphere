// Package callsite finds the code that called into the log package tree, past
// any number of facade, wrapper and backend frames. The standard library's log
// and log/slog count as part of the tree, because both can feed a backend.
package callsite

import (
	"reflect"
	"runtime"
	"strings"
	"sync"
)

type marker struct{}

// root is the import path of the log package; the tree is root and every
// package below it except external test packages.
var root = strings.TrimSuffix(reflect.TypeFor[marker]().PkgPath(), "/internal/callsite")

// Frame returns the first stack frame whose function lies outside the log
// package tree, or ok=false when the whole stack is inside it.
func Frame() (frame runtime.Frame, ok bool) {
	f, _, found := findFrame(3)
	return f, found
}

// FrameSkip returns the first stack frame outside the log package tree along
// with how many logical frames above the caller lie inside the log tree.
func FrameSkip() (frame runtime.Frame, skip int, ok bool) {
	return findFrame(3)
}

// inside remembers the program counters found to be in the log tree. Resolving
// one to its function is most of the cost of finding the caller, and they are
// only as many as the tree has call instructions.
var inside sync.Map // uintptr -> struct{}

func findFrame(callersSkip int) (frame runtime.Frame, skip int, ok bool) {
	// Enough for a direct call, a slog call and a couple of wrapping backends;
	// unwinding frames nobody looks at is not free.
	var stackBuf [8]uintptr
	pcs := stackBuf[:]
	for {
		n := runtime.Callers(callersSkip, pcs)
		// Callers returns one program counter for each logical frame, inlined
		// ones included, so each can be resolved by itself.
		for i, pc := range pcs[:n] {
			if _, ok := inside.Load(pc); ok {
				continue
			}
			f, _ := runtime.CallersFrames(pcs[i : i+1]).Next()
			if !inTree(f.Function) {
				return f, i, true
			}
			inside.Store(pc, struct{}{})
		}
		if n < len(pcs) {
			return runtime.Frame{}, 0, false
		}
		pcs = make([]uintptr, 2*len(pcs))
	}
}

// inTree reports whether function, a fully qualified name such as
// "example.com/pkg.(*T).M.func1", belongs to a package in the log tree, or to
// the standard library's log or log/slog.
func inTree(function string) bool {
	pkg := function
	if bracket := strings.IndexByte(pkg, '['); bracket >= 0 {
		pkg = pkg[:bracket]
	}
	base := strings.LastIndexByte(pkg, '/') + 1
	if dot := strings.IndexByte(pkg[base:], '.'); dot >= 0 {
		pkg = pkg[:base+dot]
	}
	switch pkg {
	case root, "log", "log/slog":
		return true
	}
	return strings.HasPrefix(pkg, root+"/") && !strings.HasSuffix(pkg, "_test")
}
