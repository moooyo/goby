package pinnedfs

import (
	"crypto/sha256"
	"encoding/hex"
)

// Identity uniquely identifies an open inode on a mounted filesystem.
type Identity struct {
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

// TrackedFile records the observed presence, inode identity, and SHA-256
// digest of an owned regular file inside a pinned root directory.
type TrackedFile struct {
	Present  bool
	Identity Identity
	Digest   string
}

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

// RebindDevice verifies that actual resides on rootDev with the same inode as
// stored (handling Linux dm/LVM device-number changes across host reboots) and
// updates stored.Device to rootDev when needed. It returns ok=false if stored
// is zero or the inode or root device does not match.
func RebindDevice(stored *Identity, actual Identity, rootDev uint64) (rebound bool, ok bool) {
	if stored == nil || stored.Device == 0 || stored.Inode == 0 || actual.Device != rootDev || actual.Inode != stored.Inode {
		return false, false
	}
	if stored.Device != rootDev {
		stored.Device = rootDev
		return true, true
	}
	return false, true
}
