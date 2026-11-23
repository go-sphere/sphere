// Package safefmt formats arbitrary values with fmt without risking the
// unbounded recursion fmt has on cyclic values.
package safefmt

import (
	"fmt"
	"reflect"
)

// maxDepth bounds how deep Sprint will look before refusing to format a value.
// It counts reflection levels of the containers fmt recurses through (structs,
// arrays, slices, maps and the interfaces inside them); a value formatted by
// calling a method, such as an error chain, is not walked and is not bound by
// it. Cycles are caught by identity, not by this bound.
const maxDepth = 128

// Check reports whether v can be formatted safely with fmt.Sprint. If v is
// cyclic or deeper than maxDepth reflection levels it returns a
// "<unformattable T: ...>" placeholder and false; otherwise it returns ("", true).
func Check(v any) (string, bool) {
	// fmt.Sprint has no cycle detection, so a self-referential container recurses
	// until the goroutine stack is exhausted. That failure is fatal and cannot be
	// recovered — unlike a panic from a MarshalJSON, which the backend catches —
	// so it has to be prevented rather than handled. Values that are cyclic or
	// implausibly deep are reported instead of formatted.
	var w formatWalk
	if _, ok := w.walk(reflect.ValueOf(v), 0); !ok {
		return fmt.Sprintf("<unformattable %T: cyclic or deeper than %d levels>", v, maxDepth), false
	}
	return "", true
}

// Sprint returns fmt.Sprint(v), or a "<unformattable T: ...>" placeholder when
// v is cyclic or deeper than maxDepth reflection levels. The check follows what
// fmt itself traverses: a value with an Error, String or Format method is
// formatted by calling it, and fmt does not look inside, so neither does the
// check; and fmt follows a pointer only at the top level, printing any other as
// an address. Only containers that fmt really recurses through (structs,
// arrays, slices, maps and the interfaces inside them) can make it recurse
// without end.
func Sprint(v any) string {
	if msg, ok := Check(v); !ok {
		return msg
	}
	return fmt.Sprint(v)
}

// containerKey identifies a container. For slices the length is part of the
// identity: rv.Pointer() is the backing array's base address, which an
// aliasing sub-slice (s[0:1] inside s) shares with its ancestor without forming
// a cycle, while a genuine self-reference has both the same base and the same
// length. Non-slice containers use -1. The type separates a pointer to a struct
// from a pointer to its first field, which share an address.
type containerKey struct {
	ptr    uintptr
	length int
	typ    reflect.Type
}

// hasFormatMethod reports whether fmt formats rv by calling a method of it. fmt
// does so for any value it can reach through an exported path.
func hasFormatMethod(rv reflect.Value) bool {
	if !rv.IsValid() || !rv.CanInterface() {
		return false
	}
	switch rv.Interface().(type) {
	case error, fmt.Stringer, fmt.Formatter:
		return true
	}
	return false
}

// formatWalk checks whether a value can be handed to fmt.Sprint without risking
// unbounded recursion. Active containers on the current path live in a small
// fixed stack buffer first and spill to onPath only when deeper than 8, so
// everyday errors and small structs allocate zero maps. verified maps shared
// subtrees to their heights once depth warrants memoization.
type formatWalk struct {
	stackBuf [8]containerKey
	stackLen int
	onPath   map[containerKey]struct{}
	verified map[containerKey]int
}

// walk reports whether rv, found depth levels down, is formattable and, if so,
// how many levels lie below it.
func (w *formatWalk) walk(rv reflect.Value, depth int) (height int, ok bool) {
	if depth > maxDepth {
		return 0, false
	}
	if hasFormatMethod(rv) {
		return 0, true
	}
	switch rv.Kind() {
	case reflect.Invalid:
		return 0, true
	case reflect.Interface:
		if rv.IsNil() {
			return 0, true
		}
		return w.child(rv.Elem(), depth)
	case reflect.Pointer, reflect.Map, reflect.Slice:
		if rv.IsNil() {
			return 0, true
		}
		if rv.Kind() == reflect.Pointer {
			// fmt prints a pointer below the top level as an address, and the top
			// level only dereferences to an array, slice, struct or map.
			switch rv.Elem().Kind() {
			case reflect.Array, reflect.Slice, reflect.Struct, reflect.Map:
				if depth > 0 {
					return 0, true
				}
			default:
				return 0, true
			}
		}
		key := containerKey{ptr: rv.Pointer(), length: -1, typ: rv.Type()}
		if rv.Kind() == reflect.Slice {
			key.length = rv.Len()
		}
		if w.onPath != nil {
			if _, ok := w.onPath[key]; ok {
				return 0, false
			}
		} else {
			for i := range w.stackLen {
				if w.stackBuf[i] == key {
					return 0, false
				}
			}
		}
		if w.verified != nil {
			if h, ok := w.verified[key]; ok {
				return h, depth+h <= maxDepth
			}
		}
		if w.onPath != nil {
			w.onPath[key] = struct{}{}
			defer delete(w.onPath, key)
		} else if w.stackLen < len(w.stackBuf) {
			w.stackBuf[w.stackLen] = key
			w.stackLen++
			defer func() {
				w.stackLen--
				if w.onPath != nil {
					delete(w.onPath, key)
				}
			}()
		} else {
			w.onPath = make(map[containerKey]struct{}, w.stackLen+4)
			for i := range w.stackLen {
				w.onPath[w.stackBuf[i]] = struct{}{}
			}
			w.onPath[key] = struct{}{}
			defer delete(w.onPath, key)
		}

		switch rv.Kind() {
		case reflect.Pointer:
			height, ok = w.child(rv.Elem(), depth)
		case reflect.Map:
			ok = true
			iter := rv.MapRange()
			for ok && iter.Next() {
				height, ok = w.maxChild(height, iter.Key(), depth)
				if ok {
					height, ok = w.maxChild(height, iter.Value(), depth)
				}
			}
		default: // slice
			height, ok = w.elems(rv, depth)
		}
		if ok && (depth > 0 || w.onPath != nil) {
			if w.verified == nil {
				w.verified = make(map[containerKey]int)
			}
			w.verified[key] = height
		}
		return height, ok
	case reflect.Array:
		return w.elems(rv, depth)
	case reflect.Struct:
		ok = true
		for i := 0; ok && i < rv.NumField(); i++ {
			height, ok = w.maxChild(height, rv.Field(i), depth)
		}
		return height, ok
	default:
		return 0, true
	}
}

// child walks rv as the child of a value at depth and returns its height as
// seen from that parent.
func (w *formatWalk) child(rv reflect.Value, depth int) (int, bool) {
	h, ok := w.walk(rv, depth+1)
	return h + 1, ok
}

// maxChild walks rv as a child of a value at depth and folds its height into
// height.
func (w *formatWalk) maxChild(height int, rv reflect.Value, depth int) (int, bool) {
	h, ok := w.child(rv, depth)
	return max(height, h), ok
}

func (w *formatWalk) elems(rv reflect.Value, depth int) (height int, ok bool) {
	ok = true
	for i := 0; ok && i < rv.Len(); i++ {
		height, ok = w.maxChild(height, rv.Index(i), depth)
	}
	return height, ok
}
