package pinnedfs

import (
	"crypto/sha256"
	"encoding/hex"
)

// Digest returns the lowercase hex-encoded SHA-256 of data.
func Digest(data []byte) string {
	value := sha256.Sum256(data)
	return hex.EncodeToString(value[:])
}

// ValidLowerHex reports whether value has exact length size and consists
// solely of lowercase hexadecimal digits.
func ValidLowerHex(value string, size int) bool {
	if len(value) != size {
		return false
	}
	for _, ch := range value {
		if !(ch >= '0' && ch <= '9') && !(ch >= 'a' && ch <= 'f') {
			return false
		}
	}
	return true
}
