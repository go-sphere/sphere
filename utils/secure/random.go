package secure

import "github.com/go-sphere/sphere/utils/internal/randtext"

// RandString generates a random string of the specified length using alphanumeric characters.
// It uses crypto/rand as the entropy source with rejection sampling to avoid modulo bias,
// producing cryptographically secure, unpredictable strings suitable for tokens, passwords,
// or other security-sensitive applications.
// If length is less than or equal to 0, RandString returns an empty string.
// A failing system entropy source aborts the process inside crypto/rand; it
// cannot be recovered.
func RandString(length int) string {
	const chars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	return randtext.String(chars, length)
}
