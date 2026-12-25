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

// TestStringIsUniform pins the rejection of bytes that would bias the modulo
// mapping. With 200 characters and no rejection the first 56 are drawn twice as
// often as the rest, 44% of the time instead of 28%.
func TestStringIsUniform(t *testing.T) {
	alphabet := make([]byte, 200)
	for i := range alphabet {
		alphabet[i] = byte(i)
	}
	const draws = 50_000
	low := 0
	got := String(string(alphabet), draws)
	for i := range len(got) {
		if got[i] < 56 {
			low++
		}
	}
	if share := float64(low) / draws; share < 0.26 || share > 0.30 {
		t.Fatalf("the first 56 of 200 characters make up %.3f of the output, want 0.28", share)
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
