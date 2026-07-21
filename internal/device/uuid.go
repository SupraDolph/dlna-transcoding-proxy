package device

import (
	"crypto/sha1"
	"fmt"
)

// namespaceUUID is a fixed, arbitrary namespace for this project (generated
// once, not a well-known UUID). It only needs to be stable across builds so
// that "uuid: auto" always derives the same UDN for a given renderer name.
var namespaceUUID = [16]byte{
	0x6f, 0x1a, 0x3c, 0x9e, 0x2d, 0x44, 0x4b, 0x8a,
	0x9b, 0x77, 0x51, 0xe3, 0x0a, 0x8f, 0x2c, 0x10,
}

// DeriveUUID computes a stable RFC 4122 version-5 (SHA-1 name-based) UUID
// from the renderer's config name, e.g. "AVR171" -> always the same UUID.
// This lets "uuid: auto" avoid persisting any state to disk, in keeping
// with the stateless requirement.
func DeriveUUID(name string) string {
	h := sha1.New()
	h.Write(namespaceUUID[:])
	h.Write([]byte(name))
	sum := h.Sum(nil) // 20 bytes, we use the first 16

	var b [16]byte
	copy(b[:], sum[:16])

	b[6] = (b[6] & 0x0f) | 0x50 // version 5
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant

	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
