// Package randtext draws random strings from crypto/rand. It backs the
// exported generators in utils/secure, utils/encoding/numconv and
// utils/exp/captcha, so they share one sampling loop.
package randtext

import "crypto/rand"

// String returns length characters drawn uniformly from alphabet, which must
// hold between 1 and 256 single-byte characters. A non-positive length
// returns "". Bytes that would bias the modulo mapping are rejected and drawn
// again.
func String(alphabet string, length int) string {
	if length <= 0 {
		return ""
	}
	base := len(alphabet)
	// Largest multiple of base in [0, 256], so the modulo mapping stays uniform.
	maxByte := 256 - (256 % base)
	res := make([]byte, length)
	var stackBuf [64]byte
	buf := stackBuf[:]
	if length > len(stackBuf) {
		buf = make([]byte, min(length+length/8+8, 1024))
	}
	for i := 0; i < length; {
		need := min(len(buf), (length-i)+(length-i)/8+4)
		// rand.Read never returns an error: it fills the buffer or aborts the
		// process when the system entropy source fails.
		_, _ = rand.Read(buf[:need])
		for _, b := range buf[:need] {
			if int(b) >= maxByte {
				continue
			}
			res[i] = alphabet[int(b)%base]
			i++
			if i == length {
				break
			}
		}
	}
	return string(res)
}
