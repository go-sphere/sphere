package randtext

import (
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	const digits = "0123456789"
	for _, length := range []int{1, 6, 64, 65, 5000} {
		got := String(digits, length)
		if len(got) != length {
			t.Fatalf("String(digits, %d) has length %d", length, len(got))
		}
		if i := strings.IndexFunc(got, func(r rune) bool { return !strings.ContainsRune(digits, r) }); i >= 0 {
			t.Fatalf("String(digits, %d) contains %q, outside the alphabet", length, got[i])
		}
	}
	for _, length := range []int{0, -1} {
		if got := String(digits, length); got != "" {
			t.Fatalf("String(digits, %d) = %q, want empty", length, got)
		}
	}
}

// TestStringUsesWholeAlphabet draws enough characters that a missing or
// unreachable symbol (an off-by-one in the rejection bound) cannot hide, for
// alphabets on both sides of the rejection path: 256 has no rejected bytes.
func TestStringUsesWholeAlphabet(t *testing.T) {
	full := make([]byte, 256)
	for i := range full {
		full[i] = byte(i)
	}
	for _, alphabet := range []string{"ab", "0123456789", "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789", string(full)} {
		got := String(alphabet, 200*len(alphabet))
		for i := range len(alphabet) {
			if !strings.Contains(got, alphabet[i:i+1]) {
				t.Fatalf("a %d-character alphabet never produced %q", len(alphabet), alphabet[i])
			}
		}
	}
}
